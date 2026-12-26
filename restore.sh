#!/bin/sh
# Atomosidea をバックアップから戻す（Mac / Linux。Windows は restore.bat）。Docs/AuroraLoginMove.md 3.4・3.5。
#
#   ./restore.sh --check FILE   戻さずに、開けるか・壊れていないか・鍵が目録と同じかだけ確かめる（数秒）
#   ./restore.sh FILE           新しい機械に戻す：.env を置き、DB と Aurora-Link の鍵を戻す（起動はしない）
#   ./restore.sh --start FILE   戻したあと docker compose up -d まで行う
#   ./restore.sh --accounts-only FILE 動いているこの鯖の auth_db と profile_db だけを戻す（ID 鯖へ移す日・メンテナンス中だけ）
#   --pass FILE                 合言葉のファイル（無ければ環境変数か .env の BACKUP_PASSPHRASE_FILE）
#   --force                     .env・アカウント・鍵がもうある機械に上書きする（前の .env は .env.before-restore-* に残す）
#   --confirm-node XXXXXXXX     --force で別の鯖の鍵を上書きするとき・--accounts-only のとき、そのノード ID の先頭 8 文字
#                               （渡さなければ、その場で打ってもらう）
#
# 大事：同じ鍵の鯖を 2 台同時に動かさない。古い機械が動くかもしれないなら、先に止めるかネットワークから外す。
# setup.sh は流さない（.env を作り直すと鍵が全部変わる）。リポジトリはバックアップと同じコミットで取る。
set -eu
cd "$(dirname "$0")"

usage() {
  sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
}

die() {
  echo "restore: エラー: $*" >&2
  exit 1
}

# env_setting・use_backup_compose・find_db_ips・project_name・project_elsewhere・project_volumes
. ./backup/lib.sh

check=0
accounts=0
force=0
start=0
pass=${BACKUP_PASSPHRASE_FILE:-}
confirm=""
file=""
while [ $# -gt 0 ]; do
  case "$1" in
    --check) check=1 ;;
    --accounts-only) accounts=1 ;;
    --force) force=1 ;;
    --start) start=1 ;;
    --pass) [ $# -ge 2 ] || die "--pass の後に合言葉のファイルを書いてください。"; pass=$2; shift ;;
    --confirm-node) [ $# -ge 2 ] || die "--confirm-node の後にノード ID の先頭 8 文字を書いてください。"; confirm=$2; shift ;;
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
BACKUP_CONFIRM_NODE=$confirm
export BACKUP_OUT_DIR BACKUP_FILE_NAME BACKUP_PASSPHRASE_FILE BACKUP_OUT_MODE BACKUP_REPO_DIR BACKUP_HOST_UID BACKUP_HOST_GID \
  BACKUP_FORCE BACKUP_CONFIRM_NODE

tty_flag=""
[ -t 0 ] || tty_flag="-T"

# 1 段目：開いて確かめる（本体の compose は使わない。ネットワークにもつながない）
standalone() {
  # shellcheck disable=SC2086
  env -u COMPOSE_FILE -u COMPOSE_PROJECT_NAME -u COMPOSE_PROFILES \
    docker compose -f backup/standalone.yml run --rm --quiet-pull $tty_flag check "$1"
}

# 2 段目から：この環境の compose のファイル（COMPOSE_FILE・override）に backup/compose.yml を重ねる。
# .env を置いてから決める（戻した .env の COMPOSE_FILE・COMPOSE_PROJECT_NAME を使う）
auth_db_running() { [ -f .env ] && docker compose ps --status running --services 2>/dev/null | grep -qx auth-db; }

if [ "$check" -eq 1 ]; then
  standalone check
  # この機械の鯖が動いていれば、確かめたことを記録する（管理画面の「戻せるか確かめた日」）。
  # 記録するのは、この鯖の今の鍵と同じバックアップのときだけ（tool.sh が確かめる）
  [ -f .env ] || exit 0
  use_backup_compose
  auth_db_running || exit 0
  find_db_ips
  rc=0
  # shellcheck disable=SC2086
  docker compose run --rm --no-deps $tty_flag backup record-check >/dev/null || rc=$?
  case $rc in
    0) echo "restore: 確かめたことを記録しました。" ;;
    4) echo "restore: このバックアップは、この鯖の今の鍵のものではないので、記録しませんでした。" ;;
    *) echo "restore: 注意：記録は書けませんでした。" >&2 ;;
  esac
  exit 0
fi

# アカウントの DB（auth_db・profile_db）だけ戻す（Docs/AuroraLoginIdServer.md 4.3。ID 鯖へまとめて移す日、メンテナンスを解く前だけ）
if [ "$accounts" -eq 1 ]; then
  [ -f .env ] || die "--accounts-only は、動いている鯖（.env のある機械）でだけ使います。"
  [ "$(env_setting MAINTENANCE_MODE)" = true ] ||
    die "この鯖はメンテナンス中ではありません（.env の MAINTENANCE_MODE=true のときだけ戻せます）。メンテナンスを解いたあとは戻さず、前へ直してください。"
  standalone check
  use_backup_compose
  auth_db_running || die "auth-db が動いていません。"
  find_db_ips
  stop="auth-service"
  # ps --services は動いているものしか出さないので、1 回目で止めた profile-service が 2 回目の案内から抜けていた（I5 の 5）。
  # compose に書いてあるもの（止まっているもの・消したコンテナも）で決める
  { docker compose config --no-interpolate --services 2>/dev/null; docker compose ps -a --services 2>/dev/null; } |
    grep -qx profile-service && stop="auth-service profile-service"
  echo "restore: $stop を止めます（戻しているあいだにログイン・書き込みが起きないように）。"
  # shellcheck disable=SC2086
  docker compose stop $stop || die "$stop を止められませんでした。"
  rc=0
  # shellcheck disable=SC2086
  docker compose run --rm --no-deps --quiet-pull $tty_flag backup restore-accounts || rc=$?
  if [ "$rc" -eq 3 ]; then
    echo "restore: 戻すのをやめました（DB は変えていません）。$stop は止めたままです（docker compose up -d $stop で起こす）。" >&2
    exit 1
  fi
  [ "$rc" -eq 0 ] || die "戻せませんでした（上のメッセージを見てください。同じコマンドを流し直せます）。$stop は止めたままです。"
  echo
  echo "restore: アカウントの DB を戻しました（$stop は止めたまま）。次に："
  echo "  1. .env を移す前の値に戻す（LOCAL_LOGIN_MODE=all・AURORA_LOGIN_ENABLED=false。AURORA_LOGIN_DEFAULT_HOME を消す。MAINTENANCE_MODE は true のまま）"
  echo "  2. docker compose up -d $stop"
  echo "  3. ID 鯖の取り込みを取り消す（./id-migrate.sh unimport。Docs/Auth.md の「ID 鯖へまとめて移す」）"
  exit 0
fi

# 止めたとき、置いた .env を前のものに戻す（何も変える前に止めたときだけ呼ぶ）
keep=""
put_back_env() {
  if [ -n "$keep" ]; then
    mv -f "$keep" .env
    echo "restore: .env を前のものに戻しました。" >&2
  else
    rm -f .env
    echo "restore: 置いた .env を消しました。" >&2
  fi
}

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

use_backup_compose
# 戻した .env のプロジェクト名が、同じ機械の別の環境（元の鯖など）のものなら止める。
# そのまま up すると、その環境のコンテナと DB を取り替えてしまう
project=$(project_name)
elsewhere=$(project_elsewhere "$project")
if [ -n "$elsewhere" ]; then
  put_back_env
  die "compose のプロジェクト名「$project」は、この機械の別の場所（$(echo "$elsewhere" | head -n 1)）で使われています。そのまま戻すと、その環境の DB を上書きします。.env の COMPOSE_PROJECT_NAME を替えるか、COMPOSE_PROJECT_NAME=別の名前 を付けて流してください。"
fi
if [ "$force" -eq 0 ] && [ -z "$(project_db_containers "$project")" ] &&
  [ -n "$(project_volumes "$project")" ]; then
  put_back_env
  die "compose のプロジェクト「$project」のボリュームがもうあります（別の環境のものかもしれません）。確かめてから、上書きするなら --force。"
fi
echo "restore: この環境：プロジェクト $project、ファイル $COMPOSE_FILE（$([ "$BACKUP_FILES_FROM" = label ] && echo 動いている auth-db から || echo 設定から)）"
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

# DB と鍵を戻し、戻ったことを確かめる（つなぐのは、この環境の DB のコンテナだけ）
find_db_ips
rc=0
# shellcheck disable=SC2086
docker compose run --rm --no-deps --quiet-pull $tty_flag backup restore || rc=$?
if [ "$rc" -eq 3 ]; then
  put_back_env
  die "戻すのをやめました（上のメッセージを見てください。DB と鍵は変えていません）。"
fi
[ "$rc" -eq 0 ] || die "戻せませんでした（上のメッセージを見てください）。"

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
  # 起きたばかりの edge は、まだ答えないことがある。3 秒おきに 10 回まで見る
  running=""
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    sleep 3
    running=$(docker compose exec -T aurora-edge /aurora-edge status --json 2>/dev/null | sed -n 's/.*"node_id": *"\([a-z2-7]*\)".*/\1/p' | head -n 1)
    [ -z "$running" ] || break
  done
  want=$(echo "$out" | sed -n 's/.* node_id=\([a-z2-7]*\) .*/\1/p' | head -n 1)
  if [ -n "$want" ] && [ "$running" != "$want" ]; then
    die "動いている Aurora-Link のノード ID（${running:-読めない}）が、バックアップ（$want）と違います。"
  fi
  echo "restore: 動いている Aurora-Link のノード ID がバックアップと同じです。"
fi
echo "restore: 起動しました。管理画面（/admin/aurora）で相手がつながるかを見てください。"
