#!/bin/bash
# バックアップと戻すの中身（Docs/AuroraLoginMove.md 3 章）。backup.sh・restore.sh（と .bat）が、
# postgres:16 のコンテナの中で動かす。ホストには Docker のほか何も要らない（setup と同じ考え）。
#
#   tool.sh backup         鍵・.env・auth_db（BACKUP_SCOPE=all なら作品も）を 1 つにまとめて暗号化し、/out に置く
#   tool.sh check          /out/$BACKUP_FILE_NAME を開いて中身を確かめる（戻さない）
#   tool.sh extract-env    確かめてから、.env を /work/.env に置く（restore の 1 段目）
#   tool.sh restore        確かめてから、DB と edge の鍵を戻し、戻ったことを確かめる（restore の 2 段目）
#   tool.sh record-check   /out/$BACKUP_FILE_NAME を確かめたことを site_backups に書く（restore --check のあと）
#   tool.sh restore-accounts  確かめてから、この鯖の auth_db と profile_db だけを戻す（restore.sh --accounts-only。ID 鯖へ移す日の戻し方）
#
# 秘密値（鍵・.env の中身・合言葉）は表示しない。平文は /tmp と /stage-mem（どちらも tmpfs）にだけ置く。
# 作品まで入る --all は大きいので、取るときは /stage（run --rm で消える無名ボリューム。ディスクの上）に置く。
#
# 終わりの番号：0 できた／1 失敗／3 何も変える前に止めた（restore.sh は前の .env を戻す）／4 記録しなかった（record-check）
set -euo pipefail
umask 077

die() {
  echo "backup: エラー: $*" >&2
  exit 1
}
# 何も変える前に止める
refuse() {
  echo "backup: エラー: $*" >&2
  exit 3
}
note() { echo "backup: $*" >&2; }

PASS_SRC=/run/backup-pass
PASS=/tmp/pass
STAGE_MEM=/stage-mem/payload
STAGE_DISK=/stage/payload
STAGE=$STAGE_MEM
# これより大きいファイルを開くときは、メモリではなく /stage に置く
MEM_MAX=$((512 * 1024 * 1024))
# 暗号化（openssl enc。AES-256-CBC、合言葉から PBKDF2 で鍵を作る）。改ざんは目録の SHA-256 で見つける
ENC=(-aes-256-cbc -pbkdf2 -iter 600000 -md sha256)
# atomosidea-<鯖の印 8 文字>-<日時>-<範囲>.tar.enc。鯖の印はノード ID の先頭 8 文字（Aurora-Link の鍵が無ければ
# "db" と DB の識別子の SHA-256 の先頭 6 文字）。同じ置き場所を 2 つの鯖で使っても、消すのは自分の印のものだけ
NAME_RE='^atomosidea-([a-z0-9]{8})-([0-9]{8})-[0-9]{6}-(keys|all)\.tar\.enc$'
EDGE_FILES=(identity.json state.json release-code.txt)
# --all で増える DB（ホスト名:DB 名）
EXTRA_DBS=(app-db:app_db profile-db:profile_db team-db:team_db)
# ID 鯖（ID_SERVER=true。作品を置かない鯖。Docs/AuroraLoginIdServer.md 11 章の L-1-7）：作品の DB と保存場所は無いので探さない
# （--all でも鍵・.env・auth_db だけ）。Aurora-Link は必須なので、鍵が無いバックアップは置かない
id_server() { [ "${BACKUP_ID_SERVER:-false}" = true ]; }
if id_server; then EXTRA_DBS=(); fi
COUNT_TABLES=(users auth_aurora_grants auth_aurora_accounts)

cleanup() { rm -rf /tmp/pass "$STAGE_MEM" "$STAGE_DISK" 2>/dev/null || true; }
trap cleanup EXIT

# 合言葉：1 行目だけ。改行と CR を落とす（Windows で作ったファイルでも同じ合言葉になるように）
load_pass() {
  [ -r "$PASS_SRC" ] || die "合言葉のファイルが読めません（BACKUP_PASSPHRASE_FILE）。"
  head -n 1 "$PASS_SRC" | tr -d '\r\n' >"$PASS"
  local n
  n=$(wc -c <"$PASS")
  [ "$n" -ge 12 ] || die "合言葉が短すぎます（12 文字以上にしてください）。"
}

# 16 進の文字列をバイトにする
hex2bin() { printf "$(printf %s "$1" | sed 's/../\\x&/g')"; }

# Ed25519 の種（標準入力の 32 バイト）から公開鍵（32 バイト）を作る
ed_pub() {
  { printf '\x30\x2e\x02\x01\x00\x30\x05\x06\x03\x2b\x65\x70\x04\x22\x04\x20' && cat; } |
    openssl pkey -inform DER -pubout -outform DER | tail -c 32
}

# identity.json のノード ID（公開鍵の SHA-256 の先頭 20 バイトを小文字 base32。aurora-link の identity.NodeIDFromEdPub）
node_id_of() {
  local f=$1 b64 n
  [ -f "$f" ] || return 0
  b64=$(sed -n 's/.*"ed25519_seed"[[:space:]]*:[[:space:]]*"\([A-Za-z0-9+/=]*\)".*/\1/p' "$f" | head -n 1)
  [ -n "$b64" ] || die "identity.json の形が違います（ed25519_seed が無い）。"
  n=$(printf %s "$b64" | base64 -d 2>/dev/null | wc -c)
  [ "$n" -eq 32 ] || die "identity.json の形が違います（種が 32 バイトでない）。"
  printf %s "$b64" | base64 -d | ed_pub | openssl dgst -sha256 -binary | head -c 20 | base32 | tr 'A-Z' 'a-z' | tr -d '=\n'
}

# .env の値（KEY=value。前後の引用符と CR を落とす）
env_value() {
  sed -n "s/^$2=//p" "$1" | tail -n 1 | tr -d '\r' | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"
}

# AURORA_LOGIN_SIGNING_KEY の指紋（公開鍵の SHA-256 の先頭 8 バイトの 16 進。auth-service の kidOf）。無ければ空
kid_of_env() {
  local k
  k=$(env_value "$1" AURORA_LOGIN_SIGNING_KEY)
  [[ $k =~ ^[0-9a-fA-F]{64}$ ]] || return 0
  hex2bin "$k" | ed_pub | sha256sum | cut -c1-16
}

sha_of() { sha256sum "$1" | cut -d' ' -f1; }

# 書き出し（pg_dump -Fc）の中の表の行数（同じ書き出しから数えるので、取っている最中の書き込みとずれない）
rows_in_dump() {
  pg_restore --data-only --table="$2" -f - "$1" 2>/dev/null |
    awk '/^COPY /{c=1;next} /^\\\.$/{c=0;next} c{n++} END{print n+0}'
}


json_get() { sed -n "s/^  \"$2\": \"\{0,1\}\([^\",]*\)\"\{0,1\},\{0,1\}$/\1/p" "$1" | head -n 1; }
json_count() { sed -n "s/^    \"$2\": \([0-9]*\),\{0,1\}$/\1/p" "$1" | head -n 1; }

# ---------------------------------------------------------------- つなぐ DB がこの環境のものか
#
# backup/compose.yml は docker-compose.yml の backend-db-network（名前が決まっている）につなぐ。COMPOSE_FILE や
# override を落とすと、同じ機械の別の環境（別のプロジェクト）の auth-db に名前が届いてしまう。
# backup.sh・restore.sh が「この環境の DB のコンテナの IP」を docker compose ps で調べて BACKUP_DB_IPS で渡すので、
# 名前を引いた IP がすべてその中にあるときだけ、その IP につなぐ。
declare -A DBH=()
resolve_db() {
  local svc=$1 want="" item ips="" ip first=""
  for item in ${BACKUP_DB_IPS:-}; do
    [ "${item%%=*}" = "$svc" ] && want="$want,${item#*=}"
  done
  [ -n "${want//,/}" ] || refuse "$svc がこの環境（compose のプロジェクト）で動いていません（docker compose up -d $svc で起こしてから）。"
  for _ in $(seq 1 30); do
    ips=$(getent ahostsv4 "$svc" 2>/dev/null | awk '{print $1}' | sort -u)
    [ -n "$ips" ] && break
    sleep 1
  done
  [ -n "$ips" ] || refuse "$svc の名前が引けません（ネットワークにつながっていません）。"
  for ip in $ips; do
    case ",$want," in
      *",$ip,"*) first=${first:-$ip} ;;
      *) refuse "$svc の名前が、この環境ではない DB（$ip）にも届いています。別の環境の DB につながるおそれがあるので止めました（COMPOSE_FILE・docker-compose.override.yml・ネットワークの名前を確かめてください）。" ;;
    esac
  done
  DBH[$svc]=$first
  note "つなぐ DB：$svc = $first（この環境のコンテナ）"
}
dbh() { printf %s "${DBH[$1]:?$1 を先に確かめていません}"; }

psql_auth() { psql -h "$(dbh auth-db)" -d auth_db -v ON_ERROR_STOP=1 -X -q -At "$@"; }

# DB の public の表のうち、行があるものの数。psql が失敗したら（空とは言えないので）止める
nonempty_tables() {
  local out
  out=$(psql -h "$1" -d "$2" -v ON_ERROR_STOP=1 -X -q -At <<'SQL'
SELECT format('SELECT 1 FROM %I.%I LIMIT 1', schemaname, tablename) FROM pg_tables WHERE schemaname = 'public' \gexec
SQL
) || refuse "$2 が空かどうかを確かめられませんでした（psql が失敗しました）。"
  printf '%s' "$out" | grep -c . || true
}

# Aurora-Link を使う設定か（COMPOSE_PROFILES に aurora。backup/compose.yml が compose の解いた値を渡す）
aurora_in_use() {
  id_server && return 0
  case ",${BACKUP_PROFILES:-}," in
    *,aurora,* | *,\*,*) return 0 ;;
  esac
  return 1
}

# 平文の置き場所を決めて作る（mem はメモリ。tmpfs でなければ止める）
use_stage() {
  if [ "$1" = mem ]; then
    [ "$(stat -f -c %T /stage-mem 2>/dev/null)" = tmpfs ] || die "/stage-mem が tmpfs ではありません（backup/compose.yml が古い）。"
    STAGE=$STAGE_MEM
  else
    STAGE=$STAGE_DISK
  fi
  rm -rf "$STAGE" && mkdir -p "$STAGE"
}

# auth_db の表の行数（表が無ければ 0）
count_table() {
  if [ "$(psql_auth -c "SELECT to_regclass('public.$1') IS NOT NULL")" = t ]; then
    psql_auth -c "SELECT count(*) FROM $1"
  else
    echo 0
  fi
}

wait_db() {
  for _ in $(seq 1 60); do
    pg_isready -q -h "$(dbh "$1")" -d "$2" && return 0
    sleep 1
  done
  die "$1 に届きません（docker compose up -d $1 で起こしてください）。"
}

# ---------------------------------------------------------------- バックアップ

do_backup() {
  local scope=${BACKUP_SCOPE:-keys}
  case "$scope" in keys | all) ;; *) die "BACKUP_SCOPE は keys か all です。" ;; esac
  if id_server && [ "$scope" = all ]; then
    note "ID 鯖なので、作品（app_db など・backend/storage_data）は取りません（鍵・.env・auth_db だけ）。"
    scope=keys
  fi
  [ -d /out ] && [ -w /out ] || die "置き場所（BACKUP_DIR）に書けません。"
  [ -f /env/.env ] || die ".env がありません。"
  load_pass
  resolve_db auth-db
  wait_db auth-db auth_db
  if [ "$scope" = all ]; then
    local hd
    for hd in "${EXTRA_DBS[@]}"; do resolve_db "${hd%%:*}"; done
    use_stage disk
  else
    use_stage mem # 鍵と .env だけなので、ディスクに平文を置かない
  fi
  mkdir -p "$STAGE/edge" "$STAGE/db"

  # 1. 鯖の鍵（edge の /data）。無ければ Aurora-Link を使っていない鯖
  local f
  for f in "${EDGE_FILES[@]}"; do
    [ -f "/edge/$f" ] && cp "/edge/$f" "$STAGE/edge/$f"
  done
  local node_id=""
  if [ -f "$STAGE/edge/identity.json" ]; then
    node_id=$(node_id_of "$STAGE/edge/identity.json")
  elif aurora_in_use; then
    # compose のファイル（ボリュームを替える override）を取り違えると、空のボリュームを読むことがある
    refuse "Aurora-Link を使う設定（COMPOSE_PROFILES に aurora か ID 鯖）なのに、鯖の鍵（identity.json）が見つかりません。鍵の入らないバックアップは置きません（compose のファイルと aurora_edge_data のボリュームを確かめてください。edge を一度も起こしていないなら、先に docker compose up -d）。"
  else
    note "注意：Aurora-Link の鍵（identity.json）がありません（COMPOSE_PROFILES に aurora が無いので、Aurora-Link を使っていない鯖として取ります）。"
  fi

  # 2. DB（auth_db。all ならほかの DB も）
  pg_dump -h "$(dbh auth-db)" -Fc -d auth_db -f "$STAGE/db/auth_db.dump" || die "auth_db を書き出せませんでした。"
  if [ "$scope" = all ]; then
    local hd
    for hd in "${EXTRA_DBS[@]}"; do
      pg_dump -h "$(dbh "${hd%%:*}")" -Fc -d "${hd#*:}" -f "$STAGE/db/${hd#*:}.dump" || die "${hd#*:} を書き出せませんでした。"
    done
  fi

  # 3. .env（丸ごと）
  cp /env/.env "$STAGE/env"
  local kid
  kid=$(kid_of_env "$STAGE/env")

  # 4. 目録（秘密値は入れない。指紋とノード ID は秘密ではない）
  local now stamp
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  stamp=$(date -u +%Y%m%d-%H%M%S)
  {
    echo "{"
    echo "  \"format\": 1,"
    echo "  \"created_at\": \"$now\","
    echo "  \"scope\": \"$scope\","
    echo "  \"commit\": \"$(printf %s "${BACKUP_COMMIT:-unknown}" | tr -cd '0-9a-zA-Z._-' | cut -c1-64)\","
    echo "  \"node_id\": \"$node_id\","
    echo "  \"login_kid\": \"$kid\","
    echo "  \"storage\": $([ "$scope" = all ] && [ -d /storage ] && echo true || echo false),"
    echo "  \"counts\": {"
    local t sep=""
    for t in "${COUNT_TABLES[@]}"; do
      printf '%s    "%s": %s' "$sep" "$t" "$(rows_in_dump "$STAGE/db/auth_db.dump" "$t")"
      sep=$',\n'
    done
    printf '\n  },\n'
    echo "  \"files\": {"
    sep=""
    while IFS= read -r f; do
      printf '%s    "%s": "%s"' "$sep" "$f" "$(sha_of "$STAGE/$f")"
      sep=$',\n'
    done < <(cd "$STAGE" && find . -type f ! -name manifest.json | sed 's|^\./||' | sort)
    printf '\n  }\n}\n'
  } >"$STAGE/manifest.json"

  # 5. 1 つの tar にして暗号化（作品の保存場所はコピーせず、そのまま tar に流す）
  local label
  label=$(site_label "$node_id")
  local name="atomosidea-$label-$stamp-$scope.tar.enc"
  local part="/out/.$name.part"
  local storage_args=()
  if [ "$scope" = all ] && [ -d /storage ]; then storage_args=(-C / storage); fi
  if ! tar -cf - -C "$STAGE" . "${storage_args[@]}" | openssl enc -e "${ENC[@]}" -salt -pass "file:$PASS" -out "$part"; then
    rm -f "$part"
    die "暗号化したファイルを書けませんでした。"
  fi
  chmod 600 "$part"
  chown "${HOST_UID:-0}:${HOST_GID:-0}" "$part" 2>/dev/null || true
  mv "$part" "/out/$name"
  local bytes
  bytes=$(stat -c %s "/out/$name")

  # 6. 記録（管理画面の知らせと、許可の前の確かめに使う。Docs/AuroraLoginMove.md 3.6・3.7）。消すより先に書く
  record backup "$node_id" "$kid" "$scope" "$bytes" "${BACKUP_COMMIT:-unknown}" "$name"

  # 7. 古いものを消す（この鯖の印のものだけ。毎日・毎週・毎月の数だけ残す）
  prune "$scope" "$label"

  if [ -n "$node_id" ]; then
    echo "backup: できました：$name（$bytes バイト、範囲 $scope。Aurora-Link の鍵が入っています）"
  else
    echo "backup: 取りました（Aurora-Link の鍵は入っていません。Aurora-Link を使っていない鯖として）：$name（$bytes バイト、範囲 $scope）"
  fi
  echo "backup:   ノード ID：${node_id:-なし}　ログインの鍵の指紋：${kid:-なし}"
}

# ファイル名に入れる鯖の印（8 文字）
site_label() {
  if [ -n "$1" ]; then
    printf %s "${1:0:8}"
  else
    printf 'db%s' "$(psql_auth -c "SELECT system_identifier FROM pg_control_system()" | sha256sum | cut -c1-6)"
  fi
}

# site_backups に 1 行書く。表が無ければ（auth-service が古い・まだ起きていない）注意だけ
record() {
  local kind=$1 node=$2 kid=$3 scope=$4 bytes=$5 commit=$6 file=$7 at=${8:-now}
  if [ "$(psql_auth -c "SELECT to_regclass('public.site_backups') IS NOT NULL")" != t ]; then
    note "注意：auth_db に site_backups の表がありません（auth-service を新しくして起動すると作られます）。記録は書きませんでした。"
    return 0
  fi
  psql_auth -v kind="$kind" -v node="$node" -v kid="$kid" -v scope="$scope" -v bytes="$bytes" -v at="$at" \
    -v commit="$(printf %s "$commit" | tr -cd '0-9a-zA-Z._-' | cut -c1-64)" -v file="$file" <<'SQL' >/dev/null
INSERT INTO site_backups (at, kind, node_id, login_kid, scope, bytes, git_commit, file)
VALUES (:'at'::timestamptz, :'kind', :'node', :'kid', :'scope', :'bytes'::bigint, :'commit', :'file');
SQL
}

# 残す：日ごと・ISO 週ごと・月ごとに一番新しいものを、新しい順に BACKUP_KEEP（日,週,月）個まで。
# 見るのは、この鯖の印（$2）と範囲（$1）の名前のものだけ。日付の読めない名前や、前の形の名前（印の無いもの）は消さない
prune() {
  local scope=$1 label=$2 kd kw km
  IFS=, read -r kd kw km <<<"${BACKUP_KEEP:-7,4,3}"
  [[ ${kd:-} =~ ^[0-9]+$ && ${kw:-} =~ ^[0-9]+$ && ${km:-} =~ ^[0-9]+$ ]] || die "BACKUP_KEEP は「日,週,月」の 3 つの数です（例 7,4,3）。"
  [ "$kd" -ge 1 ] || die "BACKUP_KEEP の日の数は 1 以上にしてください。"
  declare -A sd=() sw=() sm=()
  local nd=0 nw=0 nm=0 f day week month keep
  while IFS= read -r f; do
    [[ $f =~ $NAME_RE ]] || continue
    [ "${BASH_REMATCH[1]}" = "$label" ] && [ "${BASH_REMATCH[3]}" = "$scope" ] || continue
    day=${BASH_REMATCH[2]}
    month=${day:0:6}
    week=$(date -u -d "${day:0:4}-${day:4:2}-${day:6:2}" +%G%V 2>/dev/null) || continue
    keep=0
    if [ -z "${sd[$day]:-}" ] && [ "$nd" -lt "$kd" ]; then sd[$day]=1 nd=$((nd + 1)) keep=1; fi
    if [ -z "${sw[$week]:-}" ] && [ "$nw" -lt "$kw" ]; then sw[$week]=1 nw=$((nw + 1)) keep=1; fi
    if [ -z "${sm[$month]:-}" ] && [ "$nm" -lt "$km" ]; then sm[$month]=1 nm=$((nm + 1)) keep=1; fi
    if [ "$keep" -eq 0 ]; then
      rm -f "/out/$f"
      note "古いバックアップを消しました：$f"
    fi
  done < <(ls -1 /out | sort -r)
}

# ---------------------------------------------------------------- 開いて確かめる（3.5）

# /out/$BACKUP_FILE_NAME を $STAGE に開き、壊れていないか・鍵が目録と同じかを確かめる
open_and_check() {
  local name=${BACKUP_FILE_NAME:-}
  [ -n "$name" ] && [ "${name#*/}" = "$name" ] || die "バックアップのファイル名がありません。"
  [ -f "/out/$name" ] || die "ファイルが見つかりません：$name"
  load_pass
  # 平文はメモリに開く（--all の大きなものだけ /stage）
  if [ "$(stat -f -c %T /stage-mem 2>/dev/null)" = tmpfs ] && [ "$(stat -c %s "/out/$name")" -le "$MEM_MAX" ]; then
    use_stage mem
  else
    use_stage disk
  fi
  if ! openssl enc -d "${ENC[@]}" -pass "file:$PASS" -in "/out/$name" 2>/dev/null | tar -xf - -C "$STAGE" 2>/dev/null; then
    die "開けませんでした（合言葉が違うか、ファイルが壊れています）。"
  fi
  local m="$STAGE/manifest.json"
  [ -f "$m" ] || die "目録（manifest.json）がありません。Atomosidea のバックアップではないか、壊れています。"
  [ "$(json_get "$m" format)" = 1 ] || die "知らない形のバックアップです。"

  # 目録の SHA-256 と中身
  local line f want got n=0
  while IFS= read -r line; do
    f=$(printf %s "$line" | sed -n 's/^    "\([^"]*\)": "\([0-9a-f]\{64\}\)",\{0,1\}$/\1/p')
    want=$(printf %s "$line" | sed -n 's/^    "\([^"]*\)": "\([0-9a-f]\{64\}\)",\{0,1\}$/\2/p')
    [ -n "$f" ] || continue
    case "$f" in /* | *..*) die "目録のファイル名がおかしいです。" ;; esac
    [ -f "$STAGE/$f" ] || die "目録にある $f がありません（壊れています）。"
    got=$(sha_of "$STAGE/$f")
    [ "$got" = "$want" ] || die "$f が目録と合いません（壊れているか、書き換えられています）。"
    n=$((n + 1))
  done <"$m"
  [ "$n" -ge 2 ] || die "目録にファイルがありません。"
  [ -f "$STAGE/env" ] || die ".env が入っていません。"
  [ -f "$STAGE/db/auth_db.dump" ] || die "auth_db が入っていません。"

  # DB の書き出しが読める
  local d
  for d in "$STAGE"/db/*.dump; do
    pg_restore --list "$d" >/dev/null 2>&1 || die "$(basename "$d") が読めません（壊れています）。"
  done

  # 鍵が目録と同じ
  local node kid mnode mkid
  mnode=$(json_get "$m" node_id)
  mkid=$(json_get "$m" login_kid)
  node=$(node_id_of "$STAGE/edge/identity.json")
  kid=$(kid_of_env "$STAGE/env")
  [ "$node" = "$mnode" ] || die "鯖の鍵（identity.json）のノード ID が目録と違います。"
  [ "$kid" = "$mkid" ] || die "ログインの鍵（AURORA_LOGIN_SIGNING_KEY）の指紋が目録と違います。"

  # 行数が目録と同じ
  local t
  for t in "${COUNT_TABLES[@]}"; do
    [ "$(rows_in_dump "$STAGE/db/auth_db.dump" "$t")" = "$(json_count "$m" "$t")" ] || die "auth_db の $t の行数が目録と違います。"
  done
}

print_summary() {
  local m="$STAGE/manifest.json" t
  echo "backup: 確かめました：${BACKUP_FILE_NAME}"
  echo "backup:   取った日時：$(json_get "$m" created_at)　範囲：$(json_get "$m" scope)　コミット：$(json_get "$m" commit)"
  echo "backup:   ノード ID：$(json_get "$m" node_id)　ログインの鍵の指紋：$(json_get "$m" login_kid)"
  printf 'backup:   行数：'
  for t in "${COUNT_TABLES[@]}"; do printf '%s=%s ' "$t" "$(json_count "$m" "$t")"; done
  echo
  # restore.sh・restore.bat が読む行（ASCII）
  echo "backup:   scope=$(json_get "$m" scope) commit=$(json_get "$m" commit) node_id=$(json_get "$m" node_id) login_kid=$(json_get "$m" login_kid)"
}

do_check() {
  open_and_check
  print_summary
}

do_extract_env() {
  open_and_check
  print_summary
  [ -d /work ] || die "リポジトリが見えません。"
  if [ -e /work/.env ] && [ "${BACKUP_FORCE:-0}" != 1 ]; then
    die "この機械にはもう .env があります（上書きするなら --force）。"
  fi
  cp "$STAGE/env" /work/.env.restore-tmp
  chmod 600 /work/.env.restore-tmp
  chown "${HOST_UID:-0}:${HOST_GID:-0}" /work/.env.restore-tmp 2>/dev/null || true
  mv /work/.env.restore-tmp /work/.env
  echo "backup: .env を置きました（600）。"
}

# ---------------------------------------------------------------- 戻す（3.4）

restore_db() {
  local host=$1 db=$2 dump=$3
  wait_db "$host" "$db"
  pg_restore -h "$(dbh "$host")" -d "$db" --clean --if-exists --single-transaction --exit-on-error "$dump" ||
    die "$db を戻せませんでした。"
  note "$db を戻しました。"
}

do_restore() {
  open_and_check
  print_summary
  local m="$STAGE/manifest.json" scope
  scope=$(json_get "$m" scope)

  # この機械の .env が、バックアップの .env と同じか（extract-env で置いたもの）
  [ -f /env/.env ] || refuse ".env がありません（restore.sh が先に置きます）。"
  if [ "$(sha_of /env/.env)" != "$(sha_of "$STAGE/env")" ] && [ "${BACKUP_FORCE:-0}" != 1 ]; then
    refuse "この機械の .env がバックアップの .env と違います（restore.sh は .env も戻します。手で直したなら --force）。"
  fi

  # 1. 上書きしてよいかを、何も変える前に確かめる（間違えて動いている鯖に流さないように）
  resolve_db auth-db
  wait_db auth-db auth_db
  local hd
  if [ "$scope" = all ]; then
    for hd in "${EXTRA_DBS[@]}"; do
      if [ -f "$STAGE/db/${hd#*:}.dump" ]; then
        resolve_db "${hd%%:*}"
        wait_db "${hd%%:*}" "${hd#*:}"
      fi
    done
  fi
  if [ "${BACKUP_FORCE:-0}" != 1 ]; then
    local users n
    users=$(count_table users)
    [ "$users" = 0 ] || refuse "この機械の auth_db には、もうアカウントがあります（$users 人）。上書きするなら --force。"
    if [ "$scope" = all ]; then
      for hd in "${EXTRA_DBS[@]}"; do
        [ -n "${DBH[${hd%%:*}]:-}" ] || continue
        n=$(nonempty_tables "$(dbh "${hd%%:*}")" "${hd#*:}")
        [ "$n" = 0 ] || refuse "この機械の ${hd#*:} には、もうデータがあります（$n 個の表）。上書きするなら --force。"
      done
      if [ -d "$STAGE/storage" ] && [ -n "$(ls -A /storage 2>/dev/null)" ]; then
        refuse "backend/storage_data が空ではありません。上書きするなら --force。"
      fi
    fi
  fi
  # 別の鯖の鍵があるなら、--force でも、上書きされるノード ID の先頭 8 文字を打ってもらう
  local cur mnode
  mnode=$(json_get "$m" node_id)
  cur=$(node_id_of /edge/identity.json)
  if [ -n "$cur" ] && [ "$cur" != "$mnode" ]; then
    [ "${BACKUP_FORCE:-0}" = 1 ] || refuse "この機械には、別の鯖の鍵（identity.json）があります。上書きするなら --force。"
    if [ -f "$STAGE/edge/identity.json" ]; then confirm_node "$cur" "$mnode"; fi
  fi

  # 2. DB
  restore_db auth-db auth_db "$STAGE/db/auth_db.dump"
  if [ "$scope" = all ]; then
    for hd in "${EXTRA_DBS[@]}"; do
      [ -f "$STAGE/db/${hd#*:}.dump" ] && restore_db "${hd%%:*}" "${hd#*:}" "$STAGE/db/${hd#*:}.dump"
    done
  fi

  # 3. 鯖の鍵（edge の /data。edge は uid 65532 で、/data にしか書けない）
  if [ -f "$STAGE/edge/identity.json" ]; then
    local f
    for f in "${EDGE_FILES[@]}"; do
      if [ -f "$STAGE/edge/$f" ]; then
        cp "$STAGE/edge/$f" "/edge/.$f.restore"
        chmod 600 "/edge/.$f.restore"
        chown 65532:65532 "/edge/.$f.restore"
        mv "/edge/.$f.restore" "/edge/$f"
      fi
    done
    chown 65532:65532 /edge
    chmod 700 /edge
    note "Aurora-Link の鍵と設定を戻しました。"
  fi

  # 4. 作品の保存場所（all のとき）
  if [ "$scope" = all ] && [ -d "$STAGE/storage" ]; then
    [ -d /storage ] || die "作品の保存場所（backend/storage_data）が見えません。"
    cp -a "$STAGE/storage/." /storage/
    note "作品の保存場所を戻しました。"
  fi

  # 5. 戻ったことを確かめる（3.5）
  verify_restored "$m"

  # 6. 戻したバックアップの記録を書く（書き出しは記録より先なので、戻した DB にはこのバックアップの行が無い。
  #    無いままだと、戻した直後から許可が止まる。3.7）
  record backup "$(json_get "$m" node_id)" "$(json_get "$m" login_kid)" "$scope" \
    "$(stat -c %s "/out/$BACKUP_FILE_NAME")" "$(json_get "$m" commit)" "$BACKUP_FILE_NAME" "$(json_get "$m" created_at)"
  echo "backup: 戻しました。ノード ID：$(json_get "$m" node_id)　ログインの鍵の指紋：$(json_get "$m" login_kid)"
}

# ---------------------------------------------------------------- アカウントの DB だけ戻す（Docs/AuroraLoginIdServer.md 4.3）
#
# ID 鯖へまとめて移す日に、メンテナンスを解く前なら、移す前の --all のバックアップから本番の auth_db と profile_db を戻す
# （まとめて移す道具は profile_db の表示名も書き換えるので、両方を戻す。作品の DB（app_db・team_db）・保存場所・.env・鍵は
# 戻さない。メンテナンス中は書き込みを止めているので、作品は移す前と同じ）。
# 守り：この鯖の .env が MAINTENANCE_MODE=true のときだけ（メンテナンスを解いたあとに流すと、そのあとのログイン・許可・
# 名前の変更が消え、ID 鯖と中身が分かれる）。この鯖の今の鍵（ノード ID とログインの鍵）と同じバックアップだけを受け付け、
# ノード ID の先頭 8 文字を打ってもらう。
do_restore_accounts() {
  open_and_check
  print_summary
  local m="$STAGE/manifest.json" cur mnode
  [ "$(env_value /env/.env MAINTENANCE_MODE)" = true ] ||
    refuse "この鯖はメンテナンス中ではありません（.env の MAINTENANCE_MODE=true のときだけ戻せます）。メンテナンスを解いたあとは戻さず、前へ直してください。"
  mnode=$(json_get "$m" node_id)
  cur=$(node_id_of /edge/identity.json)
  [ -n "$cur" ] || refuse "この機械に Aurora-Link の鍵（identity.json）がありません。アカウントの DB だけ戻すのは、鍵のある鯖（本番）でだけ使います。"
  [ "$cur" = "$mnode" ] || refuse "このバックアップは、この鯖のものではありません（ノード ID ${mnode:-なし}。この鯖は $cur）。"
  [ "$(kid_of_env /env/.env)" = "$(json_get "$m" login_kid)" ] ||
    refuse "このバックアップのログインの鍵が、この鯖の .env と違います（鍵を替える前のものか、ほかの鯖のもの）。"
  local with_profile=0
  if ! id_server; then
    [ -f "$STAGE/db/profile_db.dump" ] ||
      refuse "このバックアップには profile_db がありません（--all で取ったものを使ってください。表示名を戻すのに要ります）。"
    with_profile=1
  fi
  local got=${BACKUP_CONFIRM_NODE:-}
  note "この鯖（ノード ID $cur）の auth_db$([ "$with_profile" = 1 ] && echo "・profile_db") を、バックアップ（$(json_get "$m" created_at)）のものに戻します。そのあとのアカウント・プロフィールの変更は消えます。"
  if [ -z "$got" ] && [ -t 0 ]; then
    printf 'backup: よければ、この鯖のノード ID の先頭 8 文字を打ってください：' >&2
    read -r got || true
  fi
  [ "$got" = "${cur:0:8}" ] || refuse "ノード ID の先頭 8 文字が合いません。戻すなら、それを --confirm-node で渡してください。"
  resolve_db auth-db
  wait_db auth-db auth_db
  if [ "$with_profile" = 1 ]; then
    resolve_db profile-db
    wait_db profile-db profile_db
  fi
  # どちらかが途中で失敗しても、同じコマンドを流し直せば両方そろう（どちらも丸ごと戻すだけ）
  restore_db auth-db auth_db "$STAGE/db/auth_db.dump"
  [ "$with_profile" = 1 ] && restore_db profile-db profile_db "$STAGE/db/profile_db.dump"
  local t want n
  for t in "${COUNT_TABLES[@]}"; do
    want=$(json_count "$m" "$t")
    n=$(count_table "$t")
    [ "$n" = "$want" ] || die "戻した auth_db の $t の行数（$n）が目録（$want）と違います。"
  done
  record backup "$mnode" "$(json_get "$m" login_kid)" "$(json_get "$m" scope)" \
    "$(stat -c %s "/out/$BACKUP_FILE_NAME")" "$(json_get "$m" commit)" "$BACKUP_FILE_NAME" "$(json_get "$m" created_at)"
  echo "backup: アカウントの DB（auth_db$([ "$with_profile" = 1 ] && echo "・profile_db")）を戻しました（行数が目録と同じ）。作品の DB・保存場所・.env・鍵は変えていません。"
}

# 上書きされる鯖のノード ID（$1）の先頭 8 文字を、BACKUP_CONFIRM_NODE（restore.sh --confirm-node）か、打って入れてもらう
confirm_node() {
  local cur=$1 to=$2 got=${BACKUP_CONFIRM_NODE:-}
  note "この機械には、別の鯖の鍵があります（ノード ID $cur）。"
  note "これを、バックアップの鍵（ノード ID ${to:-なし}）で上書きします。上書きした鍵は戻せません。"
  if [ -z "$got" ] && [ -t 0 ]; then
    printf 'backup: よければ、上書きされるノード ID の先頭 8 文字を打ってください：' >&2
    read -r got || true
  fi
  [ "$got" = "${cur:0:8}" ] ||
    refuse "上書きされるノード ID の先頭 8 文字が合いません。上書きするなら、それを --confirm-node で渡してください。"
}

verify_restored() {
  local m=$1 t want got
  if [ -n "$(json_get "$m" node_id)" ]; then
    [ "$(node_id_of /edge/identity.json)" = "$(json_get "$m" node_id)" ] || die "戻した identity.json のノード ID が目録と違います。"
  fi
  [ "$(kid_of_env /env/.env)" = "$(json_get "$m" login_kid)" ] || die "この機械の .env のログインの鍵が目録と違います。"
  for t in "${COUNT_TABLES[@]}"; do
    want=$(json_count "$m" "$t")
    got=$(count_table "$t")
    [ "$got" = "$want" ] || die "戻した auth_db の $t の行数（$got）が目録（$want）と違います。"
  done
  note "確かめました：ノード ID・ログインの鍵・auth_db の行数が目録と同じです。"
}

do_record_check() {
  open_and_check
  print_summary
  local m="$STAGE/manifest.json"
  # この鯖の今の鍵（ノード ID とログインの鍵）と同じバックアップのときだけ書く。ほかの鯖のものや、鍵を替える前の
  # ものを確かめても、この鯖が戻せることにはならない
  if [ "$(node_id_of /edge/identity.json)" != "$(json_get "$m" node_id)" ] ||
    [ "$(kid_of_env /env/.env)" != "$(json_get "$m" login_kid)" ]; then
    note "このバックアップの鍵は、この鯖の今の鍵と違います（ほかの鯖のものか、鍵を替える前のもの）。確かめた記録は書きませんでした。"
    exit 4
  fi
  resolve_db auth-db
  wait_db auth-db auth_db
  record check "$(json_get "$m" node_id)" "$(json_get "$m" login_kid)" "$(json_get "$m" scope)" \
    "$(stat -c %s "/out/$BACKUP_FILE_NAME")" "$(json_get "$m" commit)" "$BACKUP_FILE_NAME"
  echo "backup: 確かめたことを記録しました（管理画面の「戻せるか確かめた日」）。"
}

case "${1:-}" in
  backup) do_backup ;;
  check) do_check ;;
  extract-env) do_extract_env ;;
  restore) do_restore ;;
  restore-accounts) do_restore_accounts ;;
  record-check) do_record_check ;;
  prune) prune "${2:?}" "${3:?}" ;;        # 試験用（backup/test/test-tool.sh）
  node-id) node_id_of "${2:?}" && echo ;; # 試験用
  kid) kid_of_env "${2:?}" ;;             # 試験用
  *) die "使い方：tool.sh backup|check|extract-env|restore|restore-accounts|record-check" ;;
esac
