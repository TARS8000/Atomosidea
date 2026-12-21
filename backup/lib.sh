# shellcheck shell=sh
# backup.sh・restore.sh が読む（POSIX sh）。リポジトリの一番上で使う。

# .env から、秘密でない設定だけを読む（docker compose と同じく、行頭の export・= の前後の空白・引用符・
# 引用符の無い値の後ろの「 # コメント」を許す）
env_setting() {
  [ -f .env ] || return 0
  v=$(sed -n "s/^[[:space:]]*\(export[[:space:]][[:space:]]*\)\{0,1\}$1[[:space:]]*=[[:space:]]*//p" .env | tail -n 1 | tr -d '\r')
  case "$v" in
    \"*) v=$(printf '%s\n' "$v" | sed 's/^"\([^"]*\)".*$/\1/') ;;
    \'*) v=$(printf '%s\n' "$v" | sed "s/^'\\([^']*\\)'.*$/\\1/") ;;
    *) v=$(printf '%s\n' "$v" | sed -e 's/[[:space:]]#.*$//' -e 's/[[:space:]]*$//') ;;
  esac
  printf '%s\n' "$v"
}

# この環境の DB のサービス（project_elsewhere などは、これらのコンテナだけを見る）
DB_SERVICES="auth-db app-db profile-db team-db"

# docker compose が読むファイルの並びを決め、その後ろに backup/compose.yml を足して COMPOSE_FILE に入れる。
#   1. この環境の auth-db が動いていれば、そのコンテナのラベル（com.docker.compose.project.config_files）。
#      docker compose が実際に使ったファイルの並びなので、いちばん確か
#   2. 動いていなければ、docker compose と同じ順で決める：環境変数の COMPOSE_FILE → .env の COMPOSE_FILE →
#      compose.yaml・compose.yml・docker-compose.yml・docker-compose.yaml の最初のものと、
#      compose.override.yml・compose.override.yaml・docker-compose.override.yml・docker-compose.override.yaml の最初のもの
# 環境変数で COMPOSE_FILE を渡すと、docker compose は .env の COMPOSE_FILE も override も読まなくなる。
# 読まないと、ネットワークやボリュームの名前を替えている環境でも本体の名前を使い、同じ機械の別の環境の DB に
# 届いたり、空の edge のボリュームを読んだりする（Docs/AuroraLoginMove.md 3.8）。
# BACKUP_BASE_FILES（backup/compose.yml を足す前）と BACKUP_FILES_FROM（label か guess）も入れる。
use_backup_compose() {
  sep=${COMPOSE_PATH_SEPARATOR:-$(env_setting COMPOSE_PATH_SEPARATOR)}
  [ -n "$sep" ] || sep=:
  files=${COMPOSE_FILE:-$(env_setting COMPOSE_FILE)}
  if [ -z "$files" ]; then
    for f in compose.yaml compose.yml docker-compose.yml docker-compose.yaml; do
      if [ -f "$f" ]; then
        files=$f
        break
      fi
    done
    [ -n "$files" ] || files=docker-compose.yml
    for f in compose.override.yml compose.override.yaml docker-compose.override.yml docker-compose.override.yaml; do
      if [ -f "$f" ]; then
        files="$files$sep$f"
        break
      fi
    done
  fi
  BACKUP_FILES_FROM=guess
  used=$(running_config_files "$files" "$sep")
  if [ -n "$used" ]; then
    files=$used
    BACKUP_FILES_FROM=label
  fi
  BACKUP_BASE_FILES=$files
  COMPOSE_FILE="$files${sep}backup/compose.yml"
  COMPOSE_PATH_SEPARATOR=$sep
  export COMPOSE_FILE COMPOSE_PATH_SEPARATOR BACKUP_BASE_FILES BACKUP_FILES_FROM
}

# このディレクトリから起こした、動いている auth-db のコンテナが覚えている compose のファイルの並び（無ければ空）
running_config_files() { # 推した並び 区切り
  p=$(project_name "$1" "$2")
  for c in $(docker ps -q --filter "label=com.docker.compose.project=$p" --filter "label=com.docker.compose.service=auth-db" 2>/dev/null); do
    wd=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}' "$c" 2>/dev/null)
    [ "$wd" = "$(pwd)" ] || [ "$wd" = "$(pwd -P)" ] || continue
    docker inspect -f '{{index .Config.Labels "com.docker.compose.project.config_files"}}' "$c" 2>/dev/null | tr ',' "$2"
    return 0
  done
}

# この環境（compose のプロジェクト）の DB のコンテナの IP を BACKUP_DB_IPS に入れる（「auth-db=IP,IP app-db=IP」）。
# tool.sh は、名前を引いた IP がこの中にあるときだけつなぐ
find_db_ips() {
  BACKUP_DB_IPS=""
  for svc in auth-db app-db profile-db team-db; do
    for c in $(docker compose ps -q "$svc" 2>/dev/null); do
      ips=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}},{{end}}' "$c" 2>/dev/null)
      BACKUP_DB_IPS="$BACKUP_DB_IPS $svc=$ips"
    done
  done
  BACKUP_DB_IPS=${BACKUP_DB_IPS# }
  export BACKUP_DB_IPS
}

# この環境の compose のプロジェクト名（docker compose 自身に聞く。読めなければ、環境変数・.env・ディレクトリ名）。
# 引数は compose のファイルの並びと区切り（省けば BACKUP_BASE_FILES。backup/compose.yml は入れない）
project_name() {
  n=$(COMPOSE_FILE=${1:-${BACKUP_BASE_FILES:-docker-compose.yml}} COMPOSE_PATH_SEPARATOR=${2:-${COMPOSE_PATH_SEPARATOR:-:}} \
    docker compose config 2>/dev/null | sed -n 's/^name: //p' | head -n 1)
  [ -n "$n" ] || n=${COMPOSE_PROJECT_NAME:-$(env_setting COMPOSE_PROJECT_NAME)}
  [ -n "$n" ] || n=$(basename "$(pwd)")
  printf %s "$n" | tr 'A-Z' 'a-z' | tr -cd 'a-z0-9_-'
}

# 同じプロジェクト名の DB のコンテナが、別のディレクトリ（＝元の環境）にあれば、その場所を出す。
# 同じ名前で up すると、そのコンテナとボリューム（DB）を取り替えて、元の環境に戻してしまう。
# 見るのは DB のサービスのコンテナだけ（監視の mon-* のように、同じ .env の名前で別のディレクトリから起こす
# ものがあるため。別の環境の DB には、tool.sh の IP の確かめでもつながらない）
project_elsewhere() {
  here=$(pwd)
  here_p=$(pwd -P)
  for svc in $DB_SERVICES; do
    docker ps -a --filter "label=com.docker.compose.project=$1" --filter "label=com.docker.compose.service=$svc" \
      --format '{{.Label "com.docker.compose.project.working_dir"}}' 2>/dev/null
  done | sort -u | grep -v -x -e "$here" -e "$here_p" -e '' || true
}

# このプロジェクトの DB のコンテナ（止まっているものも）
project_db_containers() {
  for svc in $DB_SERVICES; do
    docker ps -aq --filter "label=com.docker.compose.project=$1" --filter "label=com.docker.compose.service=$svc" 2>/dev/null
  done
}

# このプロジェクトの DB と鍵のボリュームがあるか（コンテナが無くても、ボリュームが残っていることがある）
project_volumes() {
  for v in auth_db_data app_db_data profile_db_data team_db_data aurora_edge_data; do
    docker volume ls -q --filter "label=com.docker.compose.project=$1" --filter "label=com.docker.compose.volume=$v" 2>/dev/null
  done | head -n 3
}
