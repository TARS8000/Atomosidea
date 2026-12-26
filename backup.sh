#!/bin/sh
# Atomosidea のバックアップ（Mac / Linux。Windows は backup.bat）。要るのは Docker だけ。Docs/AuroraLoginMove.md 3 章。
#
#   ./backup.sh            鍵（Aurora-Link の identity.json・state.json）・.env・auth_db を取る
#   ./backup.sh --all      上に加えて、作品（app_db・profile_db・team_db・backend/storage_data）も取る
#   ./backup.sh --dir DIR --pass FILE --keep 7,4,3
#
# 置き場所・合言葉・残す数は、引数か、環境変数か、.env の BACKUP_DIR・BACKUP_PASSPHRASE_FILE・BACKUP_KEEP で決める。
# 置き場所はこの鯖とは別のディスクか別の機械（外付けのディスク・NAS など）。合言葉のファイルは .env と別に、600 で置く。
# 毎日 1 回動かす（cron の例は README の「バックアップ」）。DB（auth-db）が動いているときに使う。
set -eu
cd "$(dirname "$0")"

usage() {
  sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'
}

die() {
  echo "backup: エラー: $*" >&2
  exit 1
}

# env_setting・use_backup_compose・find_db_ips・is_windows_sh
. ./backup/lib.sh

scope=keys
dir=${BACKUP_DIR:-}
pass=${BACKUP_PASSPHRASE_FILE:-}
keep=${BACKUP_KEEP:-}
while [ $# -gt 0 ]; do
  case "$1" in
    --all) scope=all ;;
    --dir) [ $# -ge 2 ] || die "--dir の後に置き場所を書いてください。"; dir=$2; shift ;;
    --pass) [ $# -ge 2 ] || die "--pass の後に合言葉のファイルを書いてください。"; pass=$2; shift ;;
    --keep) [ $# -ge 2 ] || die "--keep の後に「日,週,月」を書いてください。"; keep=$2; shift ;;
    -h | --help) usage; exit 0 ;;
    *) echo "backup: 知らない引数です: $1" >&2; usage >&2; exit 2 ;;
  esac
  shift
done
[ -n "$dir" ] || dir=$(env_setting BACKUP_DIR)
[ -n "$pass" ] || pass=$(env_setting BACKUP_PASSPHRASE_FILE)
[ -n "$keep" ] || keep=$(env_setting BACKUP_KEEP)
[ -n "$keep" ] || keep=7,4,3

command -v docker >/dev/null 2>&1 || die "docker が見つかりません。"
[ -f .env ] || die ".env がありません（この鯖のリポジトリの一番上で動かしてください）。"
[ -n "$dir" ] || die "置き場所がありません（--dir か、.env の BACKUP_DIR）。"
[ -n "$pass" ] || die "合言葉のファイルがありません（--pass か、.env の BACKUP_PASSPHRASE_FILE）。"
[ -d "$dir" ] || die "置き場所 $dir がありません（外付けのディスクなら、つながっているか確かめてください）。"
[ -f "$pass" ] || die "合言葉のファイル $pass がありません。"
dir=$(cd "$dir" && pwd)
pass=$(cd "$(dirname "$pass")" && pwd)/$(basename "$pass")

# 合言葉のファイルは本人だけが読める（600 か 400）。
# Windows の Git Bash では、NTFS の権限は 600 の形に出ない（chmod しても 644 などのまま）ので、知らせるだけにする
mode=$(stat -c %a "$pass" 2>/dev/null || stat -f %Lp "$pass")
case "$mode" in
  600 | 400) ;;
  *)
    if is_windows_sh; then
      echo "backup: 注意：合言葉のファイルの権限は Windows では確かめられません。自分のユーザーのフォルダーなど、ほかの人が読めない場所に置いてください。" >&2
    else
      die "合言葉のファイルは chmod 600 にしてください（今は $mode）。"
    fi
    ;;
esac
case "$pass" in "$dir"/*) die "合言葉のファイルを、バックアップと同じ場所に置かないでください。" ;; esac

# 同じディスクは不可（機械ごと壊れたら一緒に無くなる）。止めはせず、強く知らせる
here_fs=$(df -P . 2>/dev/null | awk 'NR==2{print $1}')
dir_fs=$(df -P "$dir" 2>/dev/null | awk 'NR==2{print $1}')
if [ -n "$here_fs" ] && [ "$here_fs" = "$dir_fs" ]; then
  echo "backup: 注意：置き場所がこの鯖と同じディスク（$here_fs）です。機械ごと壊れると一緒に無くなります。別のディスクか別の機械に写してください。" >&2
fi

# この環境の compose のファイル（COMPOSE_FILE・override）の後ろに backup/compose.yml を足す
use_backup_compose
BACKUP_REPO_DIR=$(pwd)
BACKUP_HOST_UID=${SUDO_UID:-$(id -u)}
BACKUP_HOST_GID=${SUDO_GID:-$(id -g)}
BACKUP_COMMIT=$(git rev-parse HEAD 2>/dev/null || echo unknown)
BACKUP_SCOPE=$scope
BACKUP_KEEP=$keep
BACKUP_OUT_DIR=$dir
BACKUP_OUT_MODE=rw
BACKUP_PASSPHRASE_FILE=$pass
export BACKUP_REPO_DIR BACKUP_HOST_UID BACKUP_HOST_GID BACKUP_COMMIT BACKUP_SCOPE BACKUP_KEEP \
  BACKUP_OUT_DIR BACKUP_OUT_MODE BACKUP_PASSPHRASE_FILE

docker compose ps --status running --services 2>/dev/null | grep -qx auth-db ||
  die "auth-db が動いていません（docker compose up -d で起こしてから）。"
# この環境の DB のコンテナの IP（tool.sh は、これと合う DB にだけつなぐ）
project=$(project_name)
elsewhere=$(project_elsewhere "$project")
[ -z "$elsewhere" ] || die "compose のプロジェクト「$project」のコンテナは、別の場所（$(echo "$elsewhere" | head -n 1)）のものです。その環境の DB を、ここの .env と一緒に取ってしまうので止めました。"
find_db_ips
echo "backup: この環境：プロジェクト $project、ファイル $COMPOSE_FILE（$([ "$BACKUP_FILES_FROM" = label ] && echo 動いている auth-db から || echo 設定から)）" >&2

# shellcheck disable=SC2046 # 1 語か空
exec docker compose run --rm --no-deps --quiet-pull $([ -t 0 ] || echo -T) backup backup
