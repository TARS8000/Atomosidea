#!/bin/sh
# backup/tool.sh の試験（Docker だけ要る。Linux で docker が sudo なら sudo sh backup/test/test-tool.sh）。
# 使い捨ての PostgreSQL（auth-db・app-db・profile-db・team-db の名前で 1 つ）と edge のボリュームを作り、
#   取る → 確かめる → 空の DB・空のボリュームに戻す（同じノード ID・同じ鍵・同じ行数）
#   違う合言葉・壊れたファイル・目録と違う鍵（identity.json・.env）で止まる
#   アカウントのある DB・別の鍵のある機械には --force 無しで戻さない
#   --all（作品の DB と保存場所）・残す数（7 日・4 週・3 か月）・site_backups の記録
#   ほかの鯖の印のファイルは消さない・この環境ではない DB にはつながない・--force でも別の鍵はノード ID を打たないと上書きしない
#   今の鍵と違うバックアップは「確かめた」と記録しない・鍵だけのバックアップは平文をメモリ（tmpfs）にだけ置く
# を確かめる。終わったら、作ったコンテナ・ネットワーク・ボリューム・一時ディレクトリを全部消す。
set -eu
tool_dir=$(cd "$(dirname "$0")/.." && pwd)
P=atm-bkt-$$
IMG=postgres:16
work=$(mktemp -d)
chmod 700 "$work"
fails=0

cleanup() {
  docker rm -fv "$P-db" "$P-db2" "$P-other" >/dev/null 2>&1 || true
  docker volume rm "$P-edge" "$P-edge2" "$P-edge3" >/dev/null 2>&1 || true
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

# その DB のコンテナの IP（backup.sh・restore.sh の find_db_ips と同じ形で渡す）
dbips() {
  ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}},{{end}}' "$1")
  echo "auth-db=$ip app-db=$ip profile-db=$ip team-db=$ip"
}

sql() { docker exec -i "$1" psql -q -At -U postgres -d "${3:-auth_db}" -v ON_ERROR_STOP=1 -c "$2"; }

# tool.sh をコンテナで動かす（backup/compose.yml と同じ守り）。$NET・$ENVF・$OUT・$EDGE・$STORAGE・$WORKDIR を使う
tool() {
  docker run --rm --network "$NET" --read-only --tmpfs /tmp:size=16m,mode=1777 --tmpfs "${STAGEMEM:-/stage-mem}:size=1g,mode=700" \
    --cap-drop ALL --cap-add CHOWN \
    --cap-add DAC_OVERRIDE --cap-add FOWNER --security-opt no-new-privileges:true \
    -e PGUSER=postgres -e PGPASSWORD=testpw -e BACKUP_COMMIT=test1234 -e BACKUP_SCOPE="${SCOPE:-keys}" \
    -e BACKUP_KEEP="${KEEP:-7,4,3}" -e BACKUP_FILE_NAME="${FILE:-}" -e BACKUP_FORCE="${FORCE:-0}" \
    -e BACKUP_DB_IPS="$DBIPS" -e BACKUP_CONFIRM_NODE="${CONFIRM:-}" -e BACKUP_PROFILES="${PROFILES:-}" \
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
DBIPS=$(dbips "$P-db")
want_node=$(helper -v "$work/keys:/k:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /k/identity.json)
want_kid=$(helper -v "$work/a:/k:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh kid /k/env)
[ ${#want_node} -eq 32 ] && [ ${#want_kid} -eq 16 ] || { echo "could not compute keys"; exit 1; }

# ---- 取る
if out=$(tool backup 2>&1); then ok "取れる"; else ng "取れる：$out"; fi
label=$(printf %s "$want_node" | cut -c1-8)
f=$(ls "$work/a/out" | grep -E "^atomosidea-$label-[0-9]{8}-[0-9]{6}-keys\.tar\.enc$" | head -n 1)
[ -n "$f" ] && ok "名前の形（ノード ID の先頭 8 文字が入る）" || ng "名前の形（$(ls "$work/a/out")）"
echo "$out" | grep -q "つなぐ DB：auth-db = " && ok "つないだ DB を表示する" || ng "つないだ DB を表示する：$out"

# ---- この環境ではない DB にはつながない
DBIPS="auth-db=10.255.255.1," expect_fail "名前がこの環境の DB に届かなければ止まる" "この環境ではない DB" tool backup
DBIPS="" expect_fail "この環境の DB が動いていなければ止まる" "この環境（compose のプロジェクト）で動いていません" tool backup
# 同じネットワークに、同じ名前（auth-db）の別の DB がある（COMPOSE_FILE を落として別の環境のネットワークにつながったとき）
docker run -d --name "$P-other" --network "$P-net" --network-alias auth-db "$IMG" sleep 600 >/dev/null
expect_fail "同じ名前の別の DB が見えたら止まる" "この環境ではない DB" tool backup
docker rm -fv "$P-other" >/dev/null
[ "$(ls "$work/a/out" | grep -c 'tar\.enc$')" = 1 ] && ok "止まったときは何も置かない" || ng "止まったときは何も置かない（$(ls "$work/a/out")）"
rc=0
DBIPS="" tool backup >/dev/null 2>&1 || rc=$?
[ "$rc" = 3 ] && ok "何も変える前に止めたら 3 で終わる" || ng "何も変える前に止めたら 3 で終わる（$rc）"

# ---- 鍵だけのバックアップは、平文をメモリ（tmpfs）にだけ置く
STAGEMEM=/not-used expect_fail "tmpfs が無ければ鍵だけのバックアップを取らない" "tmpfs ではありません" tool backup

# ---- Aurora-Link の鍵が無い鯖は、DB の識別子から印を作る
docker volume create "$P-edge3" >/dev/null
mkdir -p "$work/e/out"
EDGE=$P-edge3 OUT=$work/e/out tool backup >/dev/null 2>&1 || true
ls "$work/e/out" | grep -qE '^atomosidea-db[0-9a-f]{6}-[0-9]{8}-[0-9]{6}-keys\.tar\.enc$' &&
  ok "鍵の無い鯖の名前（db と DB の識別子）" || ng "鍵の無い鯖の名前（$(ls "$work/e/out")）"
# Aurora-Link を使う設定（COMPOSE_PROFILES に aurora）なのに鍵が無い（ボリュームを取り違えたときなど）
mkdir -p "$work/e2/out"
PROFILES=aurora EDGE=$P-edge3 OUT=$work/e2/out expect_fail "Aurora-Link を使う設定で鍵が無ければ止まる" "identity.json）が見つかりません" tool backup
[ -z "$(ls "$work/e2/out")" ] && ok "鍵が無くて止まったときは何も置かない" || ng "鍵が無くて止まったときは何も置かない（$(ls "$work/e2/out")）"
mkdir -p "$work/e3/out"
if out=$(PROFILES=aurora OUT=$work/e3/out tool backup 2>&1) && echo "$out" | grep -q "できました"; then ok "鍵があれば「できました」"; else ng "鍵があれば「できました」：$out"; fi
out=$(EDGE=$P-edge3 OUT=$work/e2/out tool backup 2>&1) || true
echo "$out" | grep -q "できました" && ng "鍵の無いバックアップを「できました」と言った" || ok "鍵の無いバックアップは「できました」と言わない"
[ "$(stat -c %a "$work/a/out/$f")" = 600 ] && ok "600 で置く" || ng "600 で置く"
head -c 8 "$work/a/out/$f" | grep -q Salted__ && ok "暗号化されている" || ng "暗号化されている"
row=$(sql "$P-db" "SELECT kind, node_id, login_kid, scope, git_commit, bytes > 0 FROM site_backups ORDER BY id LIMIT 1")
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
NET=$P-net2 OUT=$work/b/out EDGE=$P-edge2 STORAGE=$work/b/storage WORKDIR=$work/b/work FILE=$f DBIPS=$(dbips "$P-db2")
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
rc=0
tool restore >/dev/null 2>&1 || rc=$?
[ "$rc" = 3 ] && ok "戻さなかったら 3 で終わる（restore.sh が前の .env を戻す）" || ng "戻さなかったら 3 で終わる（$rc）"
FORCE=1 tool restore >/dev/null 2>&1 && ok "--force なら戻せる" || ng "--force なら戻せる"

# 別の鍵がある機械（users は空）
sql "$P-db2" "TRUNCATE users"
helper -v "$P-edge2:/d" "$IMG" sh -c "sed -i 's|\"ed25519_seed\": \"[^\"]*\"|\"ed25519_seed\": \"$(head -c 32 /dev/urandom | base64)\"|' /d/identity.json"
expect_fail "別の鍵のある機械には --force 無しで戻さない" "別の鯖の鍵" tool restore
other_node=$(helper -v "$P-edge2:/d:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /d/identity.json)
FORCE=1 expect_fail "--force でも、ノード ID を打たなければ別の鍵を上書きしない" "先頭 8 文字が合いません" tool restore
FORCE=1 CONFIRM=$label expect_fail "--force でも、打ったのがバックアップの方のノード ID なら上書きしない" "先頭 8 文字が合いません" tool restore
[ "$(helper -v "$P-edge2:/d:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /d/identity.json)" = "$other_node" ] &&
  ok "止めたときは鍵を変えない" || ng "止めたときは鍵を変えない"
# 今の鍵と違うバックアップは「確かめた」と記録しない（ここの鍵は別の鯖のもの）
before=$(sql "$P-db2" "SELECT count(*) FROM site_backups WHERE kind = 'check'")
rc=0
tool record-check >/dev/null 2>&1 || rc=$?
[ "$rc" = 4 ] && [ "$(sql "$P-db2" "SELECT count(*) FROM site_backups WHERE kind = 'check'")" = "$before" ] &&
  ok "今の鍵と違うバックアップは「確かめた」と記録しない" || ng "今の鍵と違うバックアップは「確かめた」と記録しない（$rc）"
if FORCE=1 CONFIRM=$(printf %s "$other_node" | cut -c1-8) tool restore >/dev/null 2>&1 &&
  [ "$(helper -v "$P-edge2:/d:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /d/identity.json)" = "$want_node" ]; then
  ok "--force と上書きされるノード ID の先頭 8 文字で上書きできる"
else
  ng "--force と上書きされるノード ID の先頭 8 文字で上書きできる"
fi
sql "$P-db2" "TRUNCATE users"
helper -v "$P-edge2:/d" "$IMG" sh -c "sed -i 's|\"ed25519_seed\": \"[^\"]*\"|\"ed25519_seed\": \"$(head -c 32 /dev/urandom | base64)\"|' /d/identity.json"

# この機械の .env がバックアップと違う
printf 'POSTGRES_USER=postgres\nAURORA_LOGIN_SIGNING_KEY=%s\n' "$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')" >"$work/b/other.env"
ENVF=$work/b/other.env expect_fail ".env が違えば戻さない" "バックアップの .env と違います" tool restore

# ---- 確かめたことの記録（restore.sh --check のあと）
NET=$P-net ENVF=$work/a/env OUT=$work/a/out EDGE=$P-edge STORAGE=$work/a/storage WORKDIR=$work/a/work FILE=$f DBIPS=$(dbips "$P-db")
tool record-check >/dev/null 2>&1 && [ "$(sql "$P-db" "SELECT count(*) FROM site_backups WHERE kind = 'check' AND node_id = '$want_node' AND login_kid = '$want_kid'")" = 1 ] &&
  ok "確かめたことを記録する" || ng "確かめたことを記録する"

# ---- --all（作品の DB と保存場所）
if out=$(SCOPE=all tool backup 2>&1); then ok "--all で取れる"; else ng "--all で取れる：$out"; fi
fa=$(ls "$work/a/out" | grep -E -- '-all\.tar\.enc$' | head -n 1)
mkdir -p "$work/c/storage" "$work/c/out" "$work/c/work"
cp "$work/a/out/$fa" "$work/c/out/"
sql "$P-db2" "DROP TABLE IF EXISTS users, auth_aurora_grants, site_backups"
helper -v "$P-edge2:/d" "$IMG" sh -c 'rm -f /d/*'
NET=$P-net2 OUT=$work/c/out EDGE=$P-edge2 STORAGE=$work/c/storage WORKDIR=$work/c/work FILE=$fa ENVF=$work/a/env DBIPS=$(dbips "$P-db2")
# 作品の DB の中を確かめられない（psql が失敗する）なら、空とは見なさずに止まる
sql "$P-db2" "DROP DATABASE team_db" postgres
expect_fail "--all で、作品の DB の中を確かめられなければ止まる" "空かどうかを確かめられませんでした" tool restore
sql "$P-db2" "CREATE DATABASE team_db" postgres
sql "$P-db2" "CREATE TABLE notes (id INT); INSERT INTO notes VALUES (1)" team_db
expect_fail "--all は、作品の DB にデータがあれば --force 無しで戻さない" "team_db には、もうデータがあります" tool restore
sql "$P-db2" "DROP TABLE notes" team_db
if out=$(tool restore 2>&1); then ok "--all を戻せる"; else ng "--all を戻せる：$out"; fi
[ "$(cat "$work/c/storage/videos/v1.mp4" 2>/dev/null)" = movie ] && ok "作品の保存場所が戻る" || ng "作品の保存場所が戻る"
[ "$(sql "$P-db2" "SELECT count(*) FROM videos" app_db)" = 1 ] && ok "作品の DB が戻る" || ng "作品の DB が戻る"

# ---- 残す数（毎日・毎週・毎月の数）
mkdir -p "$work/d/out"
for i in $(seq 0 99); do
  d=$(date -u -d "2026-12-20 - $i day" +%Y%m%d)
  : >"$work/d/out/atomosidea-aaaaaaaa-$d-030000-keys.tar.enc"
  : >"$work/d/out/atomosidea-bbbbbbbb-$d-031000-keys.tar.enc" # 同じ置き場所を使う別の鯖
done
: >"$work/d/out/atomosidea-aaaaaaaa-20200101-030000-all.tar.enc"
: >"$work/d/out/atomosidea-20200101-030000-keys.tar.enc"          # 前の形の名前（印が無い）
: >"$work/d/out/atomosidea-aaaaaaaa-20201399-030000-keys.tar.enc" # 日付が読めない
: >"$work/d/out/my-notes.txt"
if OUT=$work/d/out tool prune keys aaaaaaaa >/dev/null 2>&1; then ok "読めない日付があっても止まらない"; else ng "読めない日付があっても止まらない"; fi
kept=$(ls "$work/d/out" | sed -n 's/^atomosidea-aaaaaaaa-\(2026[0-9]*\)-030000-keys.tar.enc$/\1/p' | sort -r | tr '\n' ' ')
want="20261220 20261219 20261218 20261217 20261216 20261215 20261214 20261213 20261206 20261130 20261129 20261031 "
[ "$kept" = "$want" ] && ok "7 日・4 週・3 か月ぶん残す" || ng "7 日・4 週・3 か月ぶん残す（$kept）"
[ "$(ls "$work/d/out" | grep -c '^atomosidea-bbbbbbbb-')" = 100 ] && ok "別の鯖の印のものは消さない" || ng "別の鯖の印のものは消さない"
[ -f "$work/d/out/my-notes.txt" ] && [ -f "$work/d/out/atomosidea-aaaaaaaa-20200101-030000-all.tar.enc" ] &&
  [ -f "$work/d/out/atomosidea-20200101-030000-keys.tar.enc" ] && [ -f "$work/d/out/atomosidea-aaaaaaaa-20201399-030000-keys.tar.enc" ] &&
  ok "ほかのファイル・別の範囲・前の形の名前・読めない日付は消さない" || ng "ほかのファイル・別の範囲・前の形の名前・読めない日付は消さない"

# ---- アカウントの DB（auth_db・profile_db）だけ戻す（restore.sh --accounts-only。ID 鯖へ移す日の戻し方。Docs/AuroraLoginIdServer.md 4.3）
NET=$P-net ENVF=$work/a/env OUT=$work/a/out EDGE=$P-edge STORAGE=$work/a/storage WORKDIR=$work/a/work DBIPS=$(dbips "$P-db")
sql "$P-db" "CREATE TABLE IF NOT EXISTS users (id UUID PRIMARY KEY, username TEXT); INSERT INTO users VALUES ('11111111-1111-1111-1111-111111111111', 'たろう')" profile_db
out=$(SCOPE=all tool backup 2>&1) || ng "戻す前の --all：$out"
fm=$(ls -t "$work/a/out" | grep -E -- '-all\.tar\.enc$' | head -n 1)
FILE=$fm
# 移したつもりで、auth_db に行を足し、profile_db の名前を替え、作品の DB にも書く
sql "$P-db" "INSERT INTO users (name) VALUES ('moved')"
sql "$P-db" "UPDATE users SET username = 'たろう@ID鯖'" profile_db
sql "$P-db" "INSERT INTO videos VALUES (8)" app_db
users_before=$(sql "$P-db" "SELECT count(*) FROM users")
cp "$work/a/env" "$work/a/env-maint"
printf 'MAINTENANCE_MODE=true\n' >>"$work/a/env-maint"
CONFIRM=$label expect_fail "メンテナンス中でなければ戻さない" "メンテナンス中ではありません" tool restore-accounts
ENVF=$work/a/env-maint CONFIRM=zzzzzzzz expect_fail "ノード ID の先頭 8 文字が違えば戻さない" "先頭 8 文字が合いません" tool restore-accounts
[ "$(sql "$P-db" "SELECT count(*) FROM users")" = "$users_before" ] && [ "$(sql "$P-db" "SELECT username FROM users" profile_db)" = "たろう@ID鯖" ] &&
  ok "断ったときは DB を変えない" || ng "断ったときは DB を変えない"
ENVF=$work/a/env-maint FILE=$f CONFIRM=$label expect_fail "profile_db の無いバックアップでは戻さない" "profile_db がありません" tool restore-accounts
ENVF=$work/a/env-maint EDGE=$P-edge3 CONFIRM=$label expect_fail "鍵の無い機械では戻さない" "鍵（identity.json）がありません" tool restore-accounts
if out=$(ENVF=$work/a/env-maint CONFIRM=$label tool restore-accounts 2>&1); then ok "アカウントの DB を戻せる"; else ng "アカウントの DB を戻せる：$out"; fi
[ "$(sql "$P-db" "SELECT count(*) FROM users")" = "$((users_before - 1))" ] && ok "auth_db はバックアップの行に戻る" || ng "auth_db はバックアップの行に戻る（$(sql "$P-db" "SELECT count(*) FROM users")）"
[ "$(sql "$P-db" "SELECT username FROM users" profile_db)" = "たろう" ] && ok "profile_db の表示名も前に戻る" || ng "profile_db の表示名も前に戻る（$(sql "$P-db" "SELECT username FROM users" profile_db)）"
[ "$(sql "$P-db" "SELECT count(*) FROM videos WHERE id = 8" app_db)" = 1 ] && ok "作品の DB は戻さない" || ng "作品の DB は戻さない"
[ "$(helper -v "$P-edge:/data:ro" -v "$tool_dir:/tool:ro" "$IMG" bash /tool/tool.sh node-id /data/identity.json)" = "$want_node" ] && ok "鍵は変えない" || ng "鍵は変えない"
echo "$out" | grep -q "$key" && ng "鍵を表示した" || ok "鍵を表示しない"

echo
if [ "$fails" -eq 0 ]; then
  echo "すべて通りました。"
else
  echo "$fails 件の失敗があります。"
  exit 1
fi
