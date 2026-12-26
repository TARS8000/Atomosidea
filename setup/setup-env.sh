#!/bin/sh
# .env を作る・足りないところを埋める（setup.sh / setup.bat が setup/compose.yml のコンテナの中で動かす）。
#
# - .env が無ければ .env.example から作り、空の秘密値を全部ランダムな値（16 進 64 文字）にする
# - .env があれば、入っている値は変えない。空の秘密値と、.env.example に増えた項目だけ足す
#   （DB はパスワードを最初の起動でしか覚えないので、入っている値を作り直すと DB に入れなくなる）
# - 値は表示しない（変数名だけ）
#
# 環境変数 GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET を渡すと、それを書く（聞かれない）。
# 引数 --yes（-y）で何も聞かない。端末につながっていないときも聞かない。
# 引数 --id で ID 鯖（作品を置かない、ログイン専用の鯖。Docs/AuroraLoginIdServer.md 1.3）の .env にする：
#   ID_SERVER=true・COMPOSE_FILE=compose.id.yml は必ず書く。AURORA_LOGIN_ENABLED=true・LOCAL_REGISTRATION_ENABLED=false・
#   GOOGLE_CREATE_ACCOUNTS=false（移し終わるまで一般の人を作らない。4.3 の 2）は、新しく作るときと、値が空のときだけ書く。
set -eu
umask 077
export LC_ALL=C
cd /work

die() {
  echo "setup: エラー: $*" >&2
  exit 1
}

yes=0
id_server=0
for a in "$@"; do
  case "$a" in
    -y | --yes) yes=1 ;;
    --id) id_server=1 ;;
    *) die "知らない引数です: $a（使えるのは --yes・--id）" ;;
  esac
done
interactive=0
if [ "$yes" -eq 0 ] && [ -t 0 ] && [ -t 1 ]; then
  interactive=1
fi

[ -f .env.example ] || die ".env.example が見つかりません（リポジトリの一番上で実行してください）"

CR=$(printf '\r')

# ランダムな値で埋める変数（backend/secret-check/check-secrets.sh が見るものと、任意の秘密値）
is_secret() {
  case "$1" in
    POSTGRES_PASSWORD | *_DB_PASSWORD | JWT_SECRET | ADMIN_REGISTRATION_CODE | MINIO_ROOT_USER | MINIO_ROOT_PASSWORD | \
      *_MINIO_ACCESS_KEY_ID | *_MINIO_SECRET_ACCESS_KEY | *_ACCESS_KEY | *_SECRET_KEY | \
      REDIS_PASSWORD | SFSP_API_KEY | INTERNAL_API_KEY | MFA_ENCRYPTION_KEY | MONITOR_PASSWORD | AURORA_LINK_KEY | AURORA_AUTH_KEY | AURORA_LOGIN_SIGNING_KEY)
      return 0
      ;;
  esac
  return 1
}

# 以前の .env.example にあった、公開されている見本の値（check-secrets.sh と同じ）
is_sample_value() {
  case "$1" in
    your-* | your_* | change-me* | changeme* | minioadmin* | sfsp-*-access-key | sfsp-*-secret-key* | *_strong_password | sfsp_worker_password)
      return 0
      ;;
  esac
  return 1
}

rand_hex() {
  r=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
  [ "${#r}" -eq 64 ] || die "乱数を作れませんでした"
  printf '%s' "$r"
}

# get_val <変数名> <ファイル>：最初の「変数名=」の値（行末の CR は除く）
get_val() {
  sed -n "s/^$1=//p" "$2" | head -n 1 | tr -d '\r'
}

# Google の値は .env にそのまま書くので、空白・# ・$ などは受け付けない
check_google() {
  case "$2" in
    *[!A-Za-z0-9._-]*) die "$1 に使えない文字があります（英数字と . _ - だけ）" ;;
  esac
}

if [ -f .env ]; then
  src=.env
  new=0
  echo "setup: .env があります。入っている値は変えず、空の秘密値と足りない項目だけ埋めます。"
else
  src=.env.example
  new=1
  echo "setup: .env を新しく作ります。秘密値は全部ランダムに作ります。"
fi

google_id=${GOOGLE_CLIENT_ID:-}
google_secret=${GOOGLE_CLIENT_SECRET:-}
local_reg=""

if [ -n "$google_id" ] || [ -n "$google_secret" ]; then
  [ -n "$google_id" ] && [ -n "$google_secret" ] || die "GOOGLE_CLIENT_ID と GOOGLE_CLIENT_SECRET は両方渡してください"
elif [ "$interactive" -eq 1 ] && [ -z "$(get_val GOOGLE_CLIENT_ID "$src")" ]; then
  echo
  echo "Google でログインできるようにするなら、Google Cloud の OAuth クライアント ID とシークレットを入れてください。"
  echo "使わないなら何も入れずに Enter（あとで .env に書けます）。"
  printf 'クライアント ID: '
  read -r google_id || google_id=""
  if [ -n "$google_id" ]; then
    printf 'クライアント シークレット（表示されません）: '
    stty -echo 2>/dev/null || true
    read -r google_secret || google_secret=""
    stty echo 2>/dev/null || true
    echo
    [ -n "$google_secret" ] || die "シークレットが空です"
  fi
fi
[ -z "$google_id" ] || check_google GOOGLE_CLIENT_ID "$google_id"
[ -z "$google_secret" ] || check_google GOOGLE_CLIENT_SECRET "$google_secret"

if [ "$new" -eq 1 ] && [ "$interactive" -eq 1 ] && [ "$id_server" -eq 0 ]; then
  echo
  echo "一般の人がユーザー名とパスワードで登録できるようにしますか？"
  echo "（いいえでも、管理者は登録できます。Google ログインを入れたなら Google でも登録できます）"
  printf '[y/N]: '
  read -r ans || ans=""
  case "$ans" in
    y | Y | yes | YES) local_reg=true ;;
    *) local_reg=false ;;
  esac
fi

filled=""   # ランダムに埋めた秘密値
added=""    # .env.example から足した項目
samples=""  # 見本の値のままの秘密値
seen=" "

# decide <変数名> <今の値>：書く値を nv に入れる
decide() {
  nv=$2
  case "$1" in
    GOOGLE_CLIENT_ID) [ -z "$google_id" ] || nv=$google_id ;;
    GOOGLE_CLIENT_SECRET) [ -z "$google_secret" ] || nv=$google_secret ;;
    LOCAL_REGISTRATION_ENABLED) [ -z "$local_reg" ] || nv=$local_reg ;;
  esac
  if [ "$id_server" -eq 1 ]; then
    case "$1" in
      ID_SERVER) nv=true ;;
      COMPOSE_FILE) nv=compose.id.yml ;;
      AURORA_LOGIN_ENABLED) { [ "$new" -eq 1 ] || [ -z "$nv" ]; } && nv=true ;;
      LOCAL_REGISTRATION_ENABLED | GOOGLE_CREATE_ACCOUNTS) { [ "$new" -eq 1 ] || [ -z "$nv" ]; } && nv=false ;;
    esac
  fi
  if is_secret "$1"; then
    if [ -z "$nv" ]; then
      nv=$(rand_hex)
      filled="$filled $1"
    elif is_sample_value "$nv"; then
      samples="$samples $1"
    fi
  fi
}

tmp=$(mktemp .env.setup-tmp.XXXXXX)
trap 'rm -f "$tmp"' EXIT

while IFS= read -r line || [ -n "$line" ]; do
  cr=""
  case "$line" in
    *"$CR")
      cr=$CR
      line=${line%"$CR"}
      ;;
  esac
  case "$line" in
    [A-Z]*=*)
      key=${line%%=*}
      case "$key" in
        *[!A-Z0-9_]*) ;;
        *)
          case "$seen" in
            *" $key "*) ;;
            *)
              seen="$seen$key "
              decide "$key" "${line#*=}"
              line="$key=$nv"
              ;;
          esac
          ;;
      esac
      ;;
  esac
  printf '%s%s\n' "$line" "$cr" >>"$tmp"
done <"$src"

# .env.example に増えた項目を足す
if [ "$new" -eq 0 ]; then
  header=0
  while IFS= read -r line || [ -n "$line" ]; do
    line=${line%"$CR"}
    case "$line" in
      [A-Z]*=*) ;;
      *) continue ;;
    esac
    key=${line%%=*}
    case "$key" in *[!A-Z0-9_]*) continue ;; esac
    case "$seen" in *" $key "*) continue ;; esac
    if [ "$header" -eq 0 ]; then
      printf '\n# --- setup が .env.example から足した項目（%s） ---\n' "$(date +%Y-%m-%d)" >>"$tmp"
      header=1
    fi
    seen="$seen$key "
    decide "$key" "${line#*=}"
    printf '%s=%s\n' "$key" "$nv" >>"$tmp"
    added="$added $key"
  done <.env.example
fi

# ID 鯖：.env.example に（コメントでしか）無い項目を足す
if [ "$id_server" -eq 1 ]; then
  header=0
  for key in ID_SERVER COMPOSE_FILE AURORA_LOGIN_ENABLED GOOGLE_CREATE_ACCOUNTS; do
    case "$seen" in *" $key "*) continue ;; esac
    if [ "$header" -eq 0 ]; then
      printf '\n# --- ID 鯖（setup --id。Docs/AuroraLoginIdServer.md 1.3） ---\n' >>"$tmp"
      header=1
    fi
    seen="$seen$key "
    new_save=$new
    new=1 # 無かった項目は新しく書く
    decide "$key" ""
    new=$new_save
    printf '%s=%s\n' "$key" "$nv" >>"$tmp"
    added="$added $key"
  done
fi

if [ "$new" -eq 1 ]; then
  mv "$tmp" .env
  echo "setup: .env を作りました（ランダムに作った秘密値 $(echo $filled | wc -w) 個）。"
elif cmp -s "$tmp" .env; then
  rm -f "$tmp"
  echo "setup: .env は変えるところがありませんでした。"
else
  backup=".env.bak-$(date +%Y%m%d-%H%M%S)"
  cp .env "$backup"
  chmod 600 "$backup" 2>/dev/null || true
  mv "$tmp" .env
  echo "setup: .env を更新しました（元の .env は $backup に残しました）。"
  [ -z "$filled" ] || echo "  ランダムに埋めた秘密値:$filled"
  [ -z "$added" ] || echo "  .env.example から足した項目:$added"
fi
trap - EXIT

if [ -n "$samples" ]; then
  echo
  echo "setup: 注意: 次の秘密値が、公開されている見本の値のままです。このままでは起動しません:$samples" >&2
  echo "setup: データを残したまま替える手順は README の「秘密値を替える」にあります（DB のパスワードは .env を書き換えるだけでは替わりません）。" >&2
fi

[ "$id_server" -eq 0 ] || echo "setup: ID 鯖の .env にしました（ID_SERVER=true・COMPOSE_FILE=compose.id.yml）。"

# 動画の変換の作業ディレクトリ（video-upload-api / video-worker が /storage にマウントする）
mkdir -p backend/video-service/upload_workdir/videos backend/video-service/upload_workdir/thumbnails
# 音楽の変換の作業ディレクトリ（music-api が /storage にマウントする。UPLOAD_DIR=/storage/music）
mkdir -p backend/music-service/upload_workdir/music

[ -z "$samples" ] || exit 3
