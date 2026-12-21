# shellcheck shell=sh
# backup.sh・restore.sh が読む（POSIX sh）。リポジトリの一番上で使う。

# .env から、秘密でない設定だけを読む
env_setting() {
  [ -f .env ] || return 0
  sed -n "s/^$1=//p" .env | tail -n 1 | tr -d '\r' | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/"
}

# docker compose が読むファイルの並びを、docker compose と同じ順で決める：
#   環境変数の COMPOSE_FILE → .env の COMPOSE_FILE → docker-compose.yml（と、あれば docker-compose.override.yml）
# その後ろに backup/compose.yml を足して、COMPOSE_FILE に入れる。
# 環境変数で COMPOSE_FILE を渡すと、docker compose は .env の COMPOSE_FILE も override も読まなくなる。
# 読まないと、ネットワークの名前を替えている環境でも本体の名前（backend-db-network）につながり、同じ機械の
# 別の環境の DB に届いてしまう（Docs/AuroraLoginMove.md 3.8）。
use_backup_compose() {
  sep=${COMPOSE_PATH_SEPARATOR:-$(env_setting COMPOSE_PATH_SEPARATOR)}
  [ -n "$sep" ] || sep=:
  files=${COMPOSE_FILE:-$(env_setting COMPOSE_FILE)}
  if [ -z "$files" ]; then
    for base in compose docker-compose; do
      for ext in yaml yml; do
        if [ -z "$files" ] && [ -f "$base.$ext" ]; then
          files=$base.$ext
          for oext in yaml yml; do
            if [ -f "$base.override.$oext" ]; then
              files="$files$sep$base.override.$oext"
              break
            fi
          done
        fi
      done
    done
  fi
  [ -n "$files" ] || files=docker-compose.yml
  COMPOSE_FILE="$files${sep}backup/compose.yml"
  COMPOSE_PATH_SEPARATOR=$sep
  export COMPOSE_FILE COMPOSE_PATH_SEPARATOR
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

# この環境の compose のプロジェクト名（docker compose 自身に聞く。読めなければ、環境変数・.env・ディレクトリ名）
project_name() {
  n=$(docker compose config 2>/dev/null | sed -n 's/^name: //p' | head -n 1)
  [ -n "$n" ] || n=${COMPOSE_PROJECT_NAME:-$(env_setting COMPOSE_PROJECT_NAME)}
  [ -n "$n" ] || n=$(basename "$(pwd)")
  printf %s "$n" | tr 'A-Z' 'a-z' | tr -cd 'a-z0-9_-'
}

# 同じプロジェクト名のコンテナが、別のディレクトリ（＝元の環境）にあれば、その場所を出す。
# 同じ名前で up すると、そのコンテナとボリューム（DB）を取り替えて、元の環境に戻してしまう
project_elsewhere() {
  here=$(pwd)
  here_p=$(pwd -P)
  docker ps -a --filter "label=com.docker.compose.project=$1" \
    --format '{{.Label "com.docker.compose.project.working_dir"}}' 2>/dev/null |
    sort -u | grep -v -x -e "$here" -e "$here_p" -e '' || true
}

# このプロジェクトのボリュームがあるか（コンテナが無くても、DB のボリュームが残っていることがある）
project_volumes() {
  docker volume ls -q --filter "label=com.docker.compose.project=$1" 2>/dev/null | head -n 3
}
