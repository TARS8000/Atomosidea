-- team-db schema for team-service
-- Teams, members, join requests, and team posts for closed/token-based content sharing.

DO $$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'team_service_user') THEN
    -- パスワードは db-role-init（backend/db-init/sync-role-passwords.sh）が .env の TEAM_SERVICE_DB_PASSWORD から設定する
    CREATE ROLE team_service_user WITH LOGIN;
  END IF;
END
$$;

GRANT CONNECT ON DATABASE team_db TO team_service_user;
GRANT USAGE, CREATE ON SCHEMA public TO team_service_user;

-- Teams (closed content collections, Discord-invite-link style)
-- is_public: 公開チームならだれでも閲覧可能。
-- auto_approve: 公開チームかつ true の場合、加入リクエストを自動承認する。
--   false の場合はホスト（owner/admin）が手動で承認する必要がある。
--   非公開チームでは always 手動承認（auto_approve は無効）。
-- allow_member_invite: true の場合、ホスト（owner）以外でもメンバーが招待URLを共有できるようにする。
-- aurora_share: true の公開チームだけを Aurora-Link でつながったほかの鯖に見せる。
CREATE TABLE IF NOT EXISTS teams (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token VARCHAR(24) NOT NULL,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    is_public BOOLEAN NOT NULL DEFAULT FALSE,
    auto_approve BOOLEAN NOT NULL DEFAULT FALSE,
    allow_member_invite BOOLEAN NOT NULL DEFAULT FALSE,
    -- ほかの鯖（Aurora-Link）に見せる印。公開チームかつ TRUE のものだけを出す（今ある DB には db-role-init が足す）
    aurora_share BOOLEAN NOT NULL DEFAULT FALSE,
    created_by UUID,
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL,
    UNIQUE (token)
);

-- Team membership (role: owner | admin | member)
CREATE TABLE IF NOT EXISTS team_members (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id UUID NOT NULL,
    role VARCHAR(20) NOT NULL DEFAULT 'member',
    joined_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL,
    UNIQUE (team_id, user_id)
);

-- Team join requests (承認型加入リクエスト管理)
-- status: pending | approved | rejected | cancelled
-- auto_approve が有効な場合はリクエスト自体が作成されず、直接 members に追加される。
CREATE TABLE IF NOT EXISTS team_join_requests (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    user_id UUID NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    requested_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL,
    reviewed_at TIMESTAMP WITH TIME ZONE,
    reviewed_by UUID,
    UNIQUE (team_id, user_id)
);

-- Team-native content posts (Phase 1)
CREATE TABLE IF NOT EXISTS team_posts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    author_id UUID NOT NULL,
    title VARCHAR(255) NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL
);

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE teams, team_members, team_posts TO team_service_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE team_join_requests TO team_service_user;
