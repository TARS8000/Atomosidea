#!/bin/sh
# 5 つの DB のスーパーユーザー（POSTGRES_USER）のパスワードを、コンテナの POSTGRES_PASSWORD に合わせる。
# PostgreSQL の POSTGRES_PASSWORD は最初の起動（空のボリューム）でしか効かないので、.env の POSTGRES_PASSWORD を替えたときに
# ホストで実行する（README の「秘密値を替える」）。コンテナの中からの接続はパスワードなしで通る（pg_hba.conf の trust）ので、古い値は要らない。
# 値は表示しない。
set -eu
for c in atmosidea-auth-db atmosidea-app-db atmosidea-profile-db atmosidea-team-db sfsp-db; do
  docker exec -i "$c" sh -c '
    until pg_isready -q -h 127.0.0.1; do sleep 1; done
    psql -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d postgres -v u="$POSTGRES_USER" -v pw="$POSTGRES_PASSWORD"' <<'SQL'
ALTER ROLE :"u" PASSWORD :'pw';
SQL
  echo "$c: OK"
done
