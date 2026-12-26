#!/bin/sh
# DB のアプリ用ロールのパスワードを .env の値に合わせる（docker-compose.yml の db-role-init が毎回の起動時に実行する）。
# 最後に、アプリのロールでは足せない team_db の列（teams.aurora_share）も足す。
#
# - init.sql はロールをパスワード無しで作成する（パスワードを SQL に直書きしない）。
# - このスクリプトは既存のボリュームにも適用されるので、.env のパスワードを変えて
#   `docker compose up -d` するだけでローテーションできる。
# - 接続は各 DB のスーパーユーザー（POSTGRES_USER / POSTGRES_PASSWORD）で行う。
# - パスワードは psql 変数（:'pw'）で渡すので、SQL インジェクションやシェルの展開は起きない。
set -eu

: "${PGUSER:?PGUSER (POSTGRES_USER) must be set}"
: "${PGPASSWORD:?PGPASSWORD (POSTGRES_PASSWORD) must be set}"
: "${AUTH_SERVICE_DB_PASSWORD:?AUTH_SERVICE_DB_PASSWORD must be set}"
# ID 鯖（ID_SERVER=true。compose.id.yml）は auth-db しか無い（Docs/AuroraLoginIdServer.md 1.3 の 4・11 章の L-1-1）
id_server=0
[ "${ID_SERVER:-false}" = "true" ] && id_server=1
if [ "$id_server" -eq 0 ]; then
  : "${TEAM_SERVICE_DB_PASSWORD:?TEAM_SERVICE_DB_PASSWORD must be set}"
  : "${SFSP_WORKER_DB_PASSWORD:?SFSP_WORKER_DB_PASSWORD must be set}"
fi

wait_for() {
  host="$1"
  db="$2"
  i=0
  until pg_isready -q -h "$host" -d "$db"; do
    i=$((i + 1))
    if [ "$i" -ge 120 ]; then
      echo "db-role-init: $host is not ready" >&2
      exit 1
    fi
    sleep 1
  done
}

# set_password <host> <db> <role> <password>
set_password() {
  host="$1"
  db="$2"
  role="$3"
  pw="$4"
  wait_for "$host" "$db"
  exists=$(psql -h "$host" -d "$db" -v ON_ERROR_STOP=1 -qtA -v role="$role" <<'SQL'
SELECT count(*) FROM pg_roles WHERE rolname = :'role';
SQL
)
  if [ "$exists" != "1" ]; then
    echo "db-role-init: role $role does not exist in $host/$db (init.sql not applied?)" >&2
    exit 1
  fi
  psql -h "$host" -d "$db" -v ON_ERROR_STOP=1 -q -v role="$role" -v pw="$pw" <<'SQL'
ALTER ROLE :"role" WITH LOGIN PASSWORD :'pw';
SQL
  echo "db-role-init: password of $role on $host synced"
}

set_password auth-db auth_db auth_service_user "$AUTH_SERVICE_DB_PASSWORD"
if [ "$id_server" -eq 1 ]; then
  echo "db-role-init: ID server: auth-db only"
  exit 0
fi
set_password team-db team_db team_service_user "$TEAM_SERVICE_DB_PASSWORD"
set_password app-db app_db sfsp_worker "$SFSP_WORKER_DB_PASSWORD"

# team_db の teams に「ほかの鯖（Aurora-Link）に見せる」印（aurora_share）を足す（backend/shared/aurorashare と同じ作り）。
# teams の持ち主はスーパーユーザーで、team-worker のロール（team_service_user）は ALTER TABLE できないので、ここで行う。
# 列がまだ無いときだけ、1 つのトランザクションで「列を足す → 今ある公開チームを TRUE（今ほかの鯖から見えているので、
# 急に見えなくならないように）→ 既定値 FALSE と NOT NULL」。列があれば何もしない（あとで外した印を戻さない）。何度実行してもよい。
psql -h team-db -d team_db -v ON_ERROR_STOP=1 -q <<'SQL'
DO $aurora_share$
BEGIN
	PERFORM pg_advisory_xact_lock(7262840117);
	IF to_regclass('public.teams') IS NOT NULL AND NOT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'teams' AND column_name = 'aurora_share'
	) THEN
		ALTER TABLE public.teams ADD COLUMN aurora_share BOOLEAN;
		UPDATE public.teams SET aurora_share = COALESCE(is_public, FALSE);
		ALTER TABLE public.teams ALTER COLUMN aurora_share SET DEFAULT FALSE;
		ALTER TABLE public.teams ALTER COLUMN aurora_share SET NOT NULL;
	END IF;
END
$aurora_share$;
SQL
echo "db-role-init: team_db teams.aurora_share ready"
