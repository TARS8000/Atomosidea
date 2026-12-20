#!/bin/sh
# Atomosidea をバックアップから戻す（Mac / Linux。Windows は restore.bat）。Docs/AuroraLoginMove.md 3.4・3.5。
#
#   ./restore.sh --check FILE   戻さずに、開けるか・壊れていないか・鍵が目録と同じかだけ確かめる（数秒）
#   ./restore.sh FILE           新しい機械に戻す：.env を置き、DB と Aurora-Link の鍵を戻す（起動はしない）
#   ./restore.sh --start FILE   戻したあと docker compose up -d まで行う
#   --pass FILE                 合言葉のファイル（無ければ環境変数か .env の BACKUP_PASSPHRASE_FILE）
#   --force                     .env・アカウント・鍵がもうある機械に上書きする（前の .env は .env.before-restore-* に残す）
#
# 大事：同じ鍵の鯖を 2 台同時に動かさない。古い機械が動くかもしれないなら、先に止めるかネットワークから外す。
# setup.sh は流さない（.env を作り直すと鍵が全部変わる）。リポジトリはバックアップと同じコミットで取る。
set -eu
cd "$(dirname "$0")"

usage() {
  sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'
}

die() {
  echo "restore: エラー: $*" >&2
  exit 1
}

env_setting() {
  [ -f .env ] || return 0
  sed -n "s/^$1=//p" .env | tail -n 1 | tr -d '\r' | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"
}

check=0
force=0
start=0
pass=${BACKUP_PASSPHRASE_FILE:-}
file=""
while [ $# -gt 0 ]; do
  case "$1" in
    --check) check=1 ;;
    --force) force=1 ;;
    --start) start=1 ;;
    --pass) [ $# -ge 2 ] || die "--pass の後に合言葉のファイルを書いてください。"; pass=$2; shift ;;
    -h | --help) usage; exit 0 ;;
    -*) echo "restore: 知らない引数です: $1" >&2; usage >&2; exit 2 ;;
    *) [ -z "$file" ] || die "バックアップのファイルは 1 つだけ書いてください。"; file=$1 ;;
  esac
  shift
done
[ -n "$file" ] || { usage >&2; exit 2; }
[ -n "$pass" ] || pass=$(env_setting BACKUP_PASSPHRASE_FILE)
[ -n "$pass" ] || die "合言葉のファイルがありません（--pass か、環境変数 BACKUP_PASSPHRASE_FILE）。"
[ -f "$file" ] || die "ファイル $file がありません。"
[ -f "$pass" ] || die "合言葉のファイル $pass がありません。"
command -v docker >/dev/null 2>&1 || die "docker が見つかりません。"

BACKUP_OUT_DIR=$(cd "$(dirname "$file")" && pwd)
BACKUP_FILE_NAME=$(basename "$file")
BACKUP_PASSPHRASE_FILE=$(cd "$(dirname "$pass")" && pwd)/$(basename "$pass")
BACKUP_OUT_MODE=ro
BACKUP_REPO_DIR=$(pwd)
BACKUP_HOST_UID=${SUDO_UID:-$(id -u)}
BACKUP_HOST_GID=${SUDO_GID:-$(id -g)}
BACKUP_FORCE=$force
export BACKUP_OUT_DIR BACKUP_FILE_NAME BACKUP_PASSPHRASE_FILE BACKUP_OUT_MODE BACKUP_REPO_DIR BACKUP_HOST_UID BACKUP_HOST_GID BACKUP_FORCE

tty_flag=""
[ -t 0 ] || tty_flag="-T"

# 1 段目：開いて確かめる（本体の compose は使わない。ネットワークにもつながない）
standalone() {
  # shellcheck disable=SC2086
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    docker compose -f backup/standalone.yml run --rm --quiet-pull $tty_flag check "$1"
}

# 2 段目から：本体の compose に backup/compose.yml を重ねる
COMPOSE_FILE="${COMPOSE_FILE:-docker-compose.yml}${COMPOSE_PATH_SEPARATOR:-:}backup/compose.yml"
export COMPOSE_FILE

auth_db_running() { [ -f .env ] && docker compose ps --status running --services 2>/dev/null | grep -qx auth-db; }

if [ "$check" -eq 1 ]; then
  standalone check
  # この機械の鯖が動いていれば、確かめたことを記録する（管理画面の「戻せるか確かめた日」）
  if auth_db_running; then
    # shellcheck disable=SC2086
    docker compose run --rm --no-deps $tty_flag backup record-check >/dev/null || echo "restore: 注意：記録は書けませんでした。" >&2
    echo "restore: 確かめたことを記録しました。"
  fi
  exit 0
fi

if [ -f .env ]; then
  [ "$force" -eq 1 ] || die "この機械にはもう .env があります。戻すと上書きします（新しい機械に戻すときは .env の無いリポジトリで。上書きするなら --force）。"
  keep=".env.before-restore-$(date +%Y%m%d-%H%M%S)"
  cp -p .env "$keep"
  chmod 600 "$keep"
  echo "restore: 今の .env を $keep に残しました。"
fi

out=$(standalone extract-env 2>&1) || {
  echo "$out" >&2
  exit 1
}
echo "$out"
scope=$(echo "$out" | sed -n 's/.* scope=\([a-z]*\) .*/\1/p' | head -n 1)
commit=$(echo "$out" | sed -n 's/.* commit=\([0-9A-Za-z._-]*\) .*/\1/p' | head -n 1)
here=$(git rev-parse HEAD 2>/dev/null || echo unknown)
if [ -n "$commit" ] && [ "$commit" != unknown ] && [ "$commit" != "$here" ]; then
  echo "restore: 注意：このリポジトリのコミット（$here）が、バックアップを取ったとき（$commit）と違います。" >&2
  echo "restore:       違う版で戻すと DB の形が合わないことがあります。git checkout $commit をしてから戻すのが安全です。" >&2
fi

# DB だけ起こす（空のボリュームなら init.sql が流れる）
dbs="auth-db"
[ "$scope" = all ] && dbs="auth-db app-db profile-db team-db"
echo "restore: DB を起こします：$dbs"
# shellcheck disable=SC2086
docker compose up -d --wait $dbs || die "DB を起こせませんでした。"

# DB と鍵を戻し、戻ったことを確かめる
# shellcheck disable=SC2086
docker compose run --rm --no-deps --quiet-pull $tty_flag backup restore || die "戻せませんでした（上のメッセージを見てください）。"

# アプリのロールのパスワードを .env に合わせる（README の「秘密値を替える」と同じ）
# shellcheck disable=SC2086
docker compose run --rm $tty_flag db-role-init >/dev/null || die "DB のロールのパスワードを合わせられませんでした。"
echo "restore: DB のロールのパスワードを .env に合わせました。"

if [ "$start" -eq 0 ]; then
  echo
  echo "restore: 戻しました（まだ起動していません）。次に："
  echo "  1. 古い機械が止まっていることを確かめる（同じ鍵の鯖を 2 台動かさない）"
  echo "  2. この鯖の公開の接続先が変わったなら、.env の AURORA_PUBLIC_ENDPOINTS を直す"
  echo "  3. docker compose up -d --build"
  echo "  4. 管理画面（/admin/aurora）で、ノード ID とログインの鍵の指紋が上と同じか、相手が数分でつながるかを見る"
  exit 0
fi

docker compose up -d --build || die "起動できませんでした。"
if docker compose ps --status running --services 2>/dev/null | grep -qx aurora-edge; then
  sleep 3
  running=$(docker compose exec -T aurora-edge /aurora-edge status --json 2>/dev/null | sed -n 's/.*"node_id": *"\([a-z2-7]*\)".*/\1/p' | head -n 1)
  want=$(echo "$out" | sed -n 's/.* node_id=\([a-z2-7]*\) .*/\1/p' | head -n 1)
  if [ -n "$want" ] && [ "$running" != "$want" ]; then
    die "動いている Aurora-Link のノード ID（${running:-読めない}）が、バックアップ（$want）と違います。"
  fi
  echo "restore: 動いている Aurora-Link のノード ID がバックアップと同じです。"
fi
echo "restore: 起動しました。管理画面（/admin/aurora）で相手がつながるかを見てください。"
