#!/bin/sh
# backup/tool.sh の試験（Docker だけ要る。Linux で docker が sudo なら sudo sh backup/test/test-tool.sh）。
# 使い捨ての PostgreSQL（auth-db・app-db・profile-db・team-db の名前で 1 つ）と edge のボリュームを作り、
#   取る → 確かめる → 空の DB・空のボリュームに戻す（同じノード ID・同じ鍵・同じ行数）
#   違う合言葉・壊れたファイル・目録と違う鍵（identity.json・.env）で止まる
#   アカウントのある DB・別の鍵のある機械には --force 無しで戻さない
#   --all（作品の DB と保存場所）・残す数（7 日・4 週・3 か月）・site_backups の記録
# を確かめる。終わったら、作ったコンテナ・ネットワーク・ボリューム・一時ディレクトリを全部消す。
set -eu
tool_dir=$(cd "$(dirname "$0")/.." && pwd)
P=atm-bkt-$$
IMG=postgres:16
work=$(mktemp -d)
chmod 700 "$work"
fails=0

cleanup() {
  docker rm -fv "$P-db" "$P-db2" >/dev/null 2>&1 || true
  docker volume rm "$P-edge" "$P-edge2" >/dev/null 2>&1 || true
  docker network rm "$P-net" "$P-net2" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

ok() { echo "ok   - $*"; }
ng() {
  echo "FAIL - $*"
  fails=$((fails + 1))
}

# 補助のコンテナ（ネットワークなし）
helper() { docker run --rm --network none "$@"; }

start_db() { # 名前 ネットワーク
  docker network create --internal "$2" >/dev/null
  docker run -d --name "$1" --network "$2" --network-alias auth-db --network-alias app-db --network-alias profile-db \
    --network-alias team-db -e POSTGRES_PASSWORD=testpw -e POSTGRES_DB=auth_db "$IMG" >/dev/null
  i=0
  until docker exec "$1" pg_isready -q -h 127.0.0.1 -U postgres -d auth_db 2>/dev/null; do
    i=$((i + 1))
    [ "$i" -lt 60 ] || { echo "db did not start"; exit 1; }
    sleep 1
  done
  for d in app_db profile_db team_db; do docker exec "$1" psql -q -U postgres -c "CREATE DATABASE $d" >/dev/null; done
}

sql() { docker exec -i "$1" psql -q -At -U postgres -d "${3:-auth_db}" -v ON_ERROR_STOP=1 -c "$2"; }

# tool.sh をコンテナで動かす（backup/compose.yml と同じ守り）。$NET・$ENVF・$OUT・$EDGE・$STORAGE・$WORKDIR を使う
tool() {
  docker run --rm --network "$NET" --read-only --tmpfs /tmp:size=16m,mode=1777 --cap-drop ALL --cap-add CHOWN \
    --cap-add DAC_OVERRIDE --cap-add FOWNER --security-opt no-new-privileges:true \
    -e PGUSER=postgres -e PGPASSWORD=testpw -e BACKUP_COMMIT=test1234 -e BACKUP_SCOPE="${SCOPE:-keys}" \
    -e BACKUP_KEEP="${KEEP:-7,4,3}" -e BACKUP_FILE_NAME="${FILE:-}" -e BACKUP_FORCE="${FORCE:-0}" \
    -v "$tool_dir:/tool:ro" -v "$ENVF:/env/.env:ro" -v "$work/pass:/run/backup-pass:ro" -v "$OUT:/out" \
    -v "$STORAGE:/storage" -v "$EDGE:/edge" -v "$WORKDIR:/work" -v /stage \
    "$IMG" bash /tool/tool.sh "$@"
}

expect_fail() { # 説明 出力に含まれるはずの文 コマンド...
  what=$1 msg=$2
  shift 2
  if out=$("$@" 2>&1); then
    ng "$what（通ってしまった）"
  elif echo "$out" | grep -q "$msg"; then
    ok "$what"
  else
    ng "$what（別の誤り：$(echo "$out" | tail -n 1)）"
  fi
}

# ---- 準備：鯖A（取る側）
start_db "$P-db" "$P-net"
sql "$P-db" "CREATE TABLE users (id SERIAL PRIMARY KEY, name TEXT); INSERT INTO users (name) VALUES ('a'), ('b'), ('c');
  CREATE TABLE auth_aurora_grants (id INT); INSERT INTO auth_aurora_grants VALUES (1), (2);
  CREATE TABLE site_backups (id BIGSERIAL PRIMARY KEY, at TIMESTAMPTZ NOT NULL DEFAULT now(), kind TEXT NOT NULL DEFAULT 'backup',
    node_id TEXT NOT NULL DEFAULT '', login_kid TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT 'keys',
    bytes BIGINT NOT NULL DEFAULT 0, git_commit TEXT NOT NULL DEFAULT '', file TEXT NOT NULL DEFAULT '')"
sql "$P-db" "CREATE TABLE videos (id INT); INSERT INTO videos VALUES (7)" app_db

mkdir -p "$work/a/out" "$work/a/storage/videos" "$work/a/work" "$work/keys"
echo "movie" >"$work/a/storage/videos/v1.mp4"
seed=$(head -c 32 /dev/urandom | base64)
wg=$(head -c 32 /dev/urandom | base64)
printf '{\n  "v": 1,\n  "ed25519_seed": "%s",\n  "wg_private": "%s",\n  "created_at": 1\n}\n' "$seed" "$wg" >"$work/keys/identity.json"
echo '{"peers":[]}' >"$work/keys/state.json"
docker volume create "$P-edge" >/dev/null
helper -v "$P-edge:/data" -v "$work/keys:/k:ro" "$IMG" sh -c 'cp /k/identity.json /k/state.json /data/ && chown -R 65532:65532 /data && chmod 600 /data/*'
key=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
printf 'POSTGRES_USER=postgres\nAURORA_LOGIN_SIGNING_KEY=%s\nJWT_SECRET=test\n' "$key" >"$work/a/env"
printf 'correct horse battery staple\r\n' >"$work/pass"
chmod 600 "$work/pass" "$work/a/env"

NET=$P-net ENVF=$work/a/env OUT=$work/a/out EDGE=$P-edge STORAGE=$work/a/storage WORKDIR=$work/a/work
want_node=$(helper -v "$work/keys:/k:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /k/identity.json)
want_kid=$(helper -v "$work/a:/k:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh kid /k/env)
[ ${#want_node} -eq 32 ] && [ ${#want_kid} -eq 16 ] || { echo "could not compute keys"; exit 1; }

# ---- 取る
if out=$(tool backup 2>&1); then ok "取れる"; else ng "取れる：$out"; fi
f=$(ls "$work/a/out" | grep -E '^atomosidea-[0-9]{8}-[0-9]{6}-keys\.tar\.enc$' | head -n 1)
[ -n "$f" ] && ok "名前の形" || ng "名前の形（$(ls "$work/a/out")）"
[ "$(stat -c %a "$work/a/out/$f")" = 600 ] && ok "600 で置く" || ng "600 で置く"
head -c 8 "$work/a/out/$f" | grep -q Salted__ && ok "暗号化されている" || ng "暗号化されている"
row=$(sql "$P-db" "SELECT kind, node_id, login_kid, scope, git_commit, bytes > 0 FROM site_backups")
[ "$row" = "backup|$want_node|$want_kid|keys|test1234|t" ] && ok "site_backups に書く" || ng "site_backups に書く（$row）"
echo "$out" | grep -q "$key" && ng "鍵を表示した" || ok "鍵を表示しない"

# ---- 確かめる（3.5）
FILE=$f
if out=$(tool check 2>&1) && echo "$out" | grep -q "ノード ID：$want_node"; then ok "確かめられる"; else ng "確かめられる：$out"; fi
echo "$out" | grep -q "users=3 auth_aurora_grants=2 auth_aurora_accounts=0" && ok "目録の行数" || ng "目録の行数：$out"

printf 'wrong passphrase here\n' >"$work/pass2"
chmod 600 "$work/pass2"
expect_fail "違う合言葉で止まる" "開けませんでした" \
  docker run --rm --network none -e BACKUP_FILE_NAME="$f" -v "$tool_dir:/tool:ro" -v "$work/pass2:/run/backup-pass:ro" \
  -v "$work/a/out:/out:ro" -v /stage --tmpfs /tmp "$IMG" bash /tool/tool.sh check

cp "$work/a/out/$f" "$work/a/out/broken.tar.enc"
size=$(stat -c %s "$work/a/out/broken.tar.enc")
printf '\377\377\377\377' | dd of="$work/a/out/broken.tar.enc" bs=1 seek=$((size / 2)) conv=notrunc 2>/dev/null
FILE=broken.tar.enc expect_fail "壊れたファイルで止まる" "開けませんでした\|壊れて\|合いません" tool check
head -c $((size / 2)) "$work/a/out/$f" >"$work/a/out/short.tar.enc"
FILE=short.tar.enc expect_fail "途中で切れたファイルで止まる" "開けませんでした\|壊れて\|合いません" tool check

# 目録と違う鍵：中を開き、identity.json（か .env の鍵）を替え、目録の SHA-256 も合わせて詰め直す
retamper() { # 出力の名前 中で動かす sh
  helper -v "$work/a/out:/out" -v "$work/pass:/p:ro" "$IMG" bash -c '
    set -e; mkdir /t; cd /t
    tr -d "\r" < /p | head -n 1 > /tmp/p
    openssl enc -d -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 -pass file:/tmp/p -in "/out/'"$f"'" | tar -xf -
    '"$2"'
    for x in env edge/identity.json; do
      h=$(sha256sum "$x" | cut -d" " -f1)
      sed -i "s|^\(    \"$x\": \"\)[0-9a-f]*|\1$h|" manifest.json
    done
    tar -cf - . | openssl enc -e -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 -salt -pass file:/tmp/p -out "/out/'"$1"'"'
}
retamper other-node.tar.enc 'printf "{\n  \"v\": 1,\n  \"ed25519_seed\": \"%s\",\n  \"wg_private\": \"x\"\n}\n" "$(head -c 32 /dev/urandom | base64)" > edge/identity.json'
FILE=other-node.tar.enc expect_fail "目録と違う identity.json で止まる" "ノード ID が目録と違います" tool check
retamper other-kid.tar.enc 'sed -i "s/^AURORA_LOGIN_SIGNING_KEY=.*/AURORA_LOGIN_SIGNING_KEY=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d " \n")/" env'
FILE=other-kid.tar.enc expect_fail "目録と違うログインの鍵で止まる" "指紋が目録と違います" tool check
# 目録を合わせないで中身だけ替えたもの
helper -v "$work/a/out:/out" -v "$work/pass:/p:ro" "$IMG" bash -c '
  set -e; mkdir /t; cd /t; tr -d "\r" < /p | head -n 1 > /tmp/p
  openssl enc -d -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 -pass file:/tmp/p -in "/out/'"$f"'" | tar -xf -
  echo "# changed" >> env
  tar -cf - . | openssl enc -e -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 -salt -pass file:/tmp/p -out /out/bad-sum.tar.enc'
FILE=bad-sum.tar.enc expect_fail "目録の SHA-256 と合わない中身で止まる" "目録と合いません" tool check

# ---- 空の機械に戻す（3.4）
start_db "$P-db2" "$P-net2"
docker volume create "$P-edge2" >/dev/null
mkdir -p "$work/b/out" "$work/b/storage" "$work/b/work"
cp "$work/a/out/$f" "$work/b/out/"
NET=$P-net2 OUT=$work/b/out EDGE=$P-edge2 STORAGE=$work/b/storage WORKDIR=$work/b/work FILE=$f
if out=$(ENVF=/dev/null tool extract-env 2>&1) && [ -f "$work/b/work/.env" ]; then ok ".env を置ける"; else ng ".env を置ける：$out"; fi
[ "$(stat -c %a "$work/b/work/.env")" = 600 ] && ok ".env は 600" || ng ".env は 600"
cmp -s "$work/b/work/.env" "$work/a/env" && ok ".env が同じ" || ng ".env が同じ"
ENVF=/dev/null expect_fail ".env がある機械には --force 無しで置かない" "もう .env があります" tool extract-env
# 戻す前に auth-service が表を作った（空の users があるだけ）でも戻せる
sql "$P-db2" "CREATE TABLE users (id SERIAL PRIMARY KEY, name TEXT); CREATE TABLE site_backups (id BIGSERIAL PRIMARY KEY, at TIMESTAMPTZ NOT NULL DEFAULT now(), kind TEXT NOT NULL DEFAULT 'backup', node_id TEXT NOT NULL DEFAULT '', login_kid TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT 'keys', bytes BIGINT NOT NULL DEFAULT 0, git_commit TEXT NOT NULL DEFAULT '', file TEXT NOT NULL DEFAULT '')"
ENVF=$work/b/work/.env
if out=$(tool restore 2>&1); then ok "空の機械に戻せる"; else ng "空の機械に戻せる：$out"; fi
got_node=$(helper -v "$P-edge2:/d:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /d/identity.json)
[ "$got_node" = "$want_node" ] && ok "同じノード ID で戻る" || ng "同じノード ID で戻る（$got_node）"
perm=$(helper -v "$P-edge2:/d:ro" "$IMG" stat -c '%u:%g %a' /d /d/identity.json /d/state.json | tr '\n' ' ')
[ "$perm" = "65532:65532 700 65532:65532 600 65532:65532 600 " ] && ok "edge の持ち主と 600" || ng "edge の持ち主と 600（$perm）"
[ "$(sql "$P-db2" "SELECT count(*) FROM users")/$(sql "$P-db2" "SELECT count(*) FROM auth_aurora_grants")" = 3/2 ] && ok "DB の行が戻る" || ng "DB の行が戻る"
[ "$(sql "$P-db2" "SELECT count(*) FROM site_backups WHERE kind = 'backup'")" = 1 ] && ok "戻したバックアップの記録を書く" || ng "戻したバックアップの記録を書く"
expect_fail "アカウントのある DB には --force 無しで戻さない" "もうアカウントがあります" tool restore
FORCE=1 tool restore >/dev/null 2>&1 && ok "--force なら戻せる" || ng "--force なら戻せる"

# 別の鍵がある機械（users は空）
sql "$P-db2" "TRUNCATE users"
helper -v "$P-edge2:/d" "$IMG" sh -c "sed -i 's|\"ed25519_seed\": \"[^\"]*\"|\"ed25519_seed\": \"$(head -c 32 /dev/urandom | base64)\"|' /d/identity.json"
expect_fail "別の鍵のある機械には --force 無しで戻さない" "別の鯖の鍵" tool restore

# この機械の .env がバックアップと違う
printf 'POSTGRES_USER=postgres\nAURORA_LOGIN_SIGNING_KEY=%s\n' "$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')" >"$work/b/other.env"
ENVF=$work/b/other.env expect_fail ".env が違えば戻さない" "バックアップの .env と違います" tool restore

# ---- 確かめたことの記録（restore.sh --check のあと）
NET=$P-net ENVF=$work/a/env OUT=$work/a/out EDGE=$P-edge STORAGE=$work/a/storage WORKDIR=$work/a/work FILE=$f
tool record-check >/dev/null 2>&1 && [ "$(sql "$P-db" "SELECT count(*) FROM site_backups WHERE kind = 'check' AND node_id = '$want_node' AND login_kid = '$want_kid'")" = 1 ] &&
  ok "確かめたことを記録する" || ng "確かめたことを記録する"

# ---- --all（作品の DB と保存場所）
if out=$(SCOPE=all tool backup 2>&1); then ok "--all で取れる"; else ng "--all で取れる：$out"; fi
fa=$(ls "$work/a/out" | grep -E -- '-all\.tar\.enc$' | head -n 1)
mkdir -p "$work/c/storage" "$work/c/out" "$work/c/work"
cp "$work/a/out/$fa" "$work/c/out/"
sql "$P-db2" "DROP TABLE IF EXISTS users, auth_aurora_grants, site_backups"
helper -v "$P-edge2:/d" "$IMG" sh -c 'rm -f /d/*'
NET=$P-net2 OUT=$work/c/out EDGE=$P-edge2 STORAGE=$work/c/storage WORKDIR=$work/c/work FILE=$fa ENVF=$work/a/env
if out=$(tool restore 2>&1); then ok "--all を戻せる"; else ng "--all を戻せる：$out"; fi
[ "$(cat "$work/c/storage/videos/v1.mp4" 2>/dev/null)" = movie ] && ok "作品の保存場所が戻る" || ng "作品の保存場所が戻る"
[ "$(sql "$P-db2" "SELECT count(*) FROM videos" app_db)" = 1 ] && ok "作品の DB が戻る" || ng "作品の DB が戻る"

# ---- 残す数（毎日・毎週・毎月の数）
mkdir -p "$work/d/out"
for i in $(seq 0 99); do
  : >"$work/d/out/atomosidea-$(date -u -d "2026-12-20 - $i day" +%Y%m%d)-030000-keys.tar.enc"
done
: >"$work/d/out/atomosidea-20200101-030000-all.tar.enc"
: >"$work/d/out/my-notes.txt"
OUT=$work/d/out tool prune keys >/dev/null 2>&1
kept=$(ls "$work/d/out" | sed -n 's/^atomosidea-\([0-9]*\)-030000-keys.tar.enc$/\1/p' | sort -r | tr '\n' ' ')
want="20261220 20261219 20261218 20261217 20261216 20261215 20261214 20261213 20261206 20261130 20261129 20261031 "
[ "$kept" = "$want" ] && ok "7 日・4 週・3 か月ぶん残す" || ng "7 日・4 週・3 か月ぶん残す（$kept）"
[ -f "$work/d/out/my-notes.txt" ] && [ -f "$work/d/out/atomosidea-20200101-030000-all.tar.enc" ] &&
  ok "ほかのファイルと別の範囲は消さない" || ng "ほかのファイルと別の範囲は消さない"

echo
if [ "$fails" -eq 0 ]; then
  echo "すべて通りました。"
else
  echo "$fails 件の失敗があります。"
  exit 1
fi
