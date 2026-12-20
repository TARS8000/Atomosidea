// Package aurorashare は「ほかの鯖（Aurora-Link）に見せる」印（aurora_share 列）の共通部品。
//
// 仕組み:
//   - videos / games / static_sites / music（app_db）と teams（team_db）に aurora_share BOOLEAN NOT NULL DEFAULT FALSE を持たせる。
//   - Aurora-Link（aurora-core）は、この鯖の匿名の公開 API の一覧に ?aurora=1 を付けて読み、各項目の aurora_share も確かめる。
//     ほかの鯖に出るのは「公開（全体公開。チーム限定・リンク限定は除く）かつ aurora_share = TRUE」のものだけ。
//   - 新しく投稿した作品・作ったチームは FALSE（見せたいものにだけ ✓ を付ける）。
//
// マイグレーション（起動時に流す。何度流してもよい・複数のサービスが同時に流してもよい）:
//   - 列がまだ無いときだけ、1 つのトランザクション（DO ブロック）で「列を足す → 今ある行の値を決める → 既定値 FALSE と NOT NULL」を行う。
//     列があれば何もしないので、利用者があとから外した印を起動のたびに戻すことはない。
//   - 今ある行の値：動画・ゲーム・静的サイトは「今ほかの鯖から見えているもの」（status='public' かつ team_id なし かつ share_token なし）を TRUE、
//     チーム（db-role-init が足す）は公開チームを TRUE（マイグレーションのせいで急に見えなくならないように）。音楽は今までほかの鯖に出ていなかったので全部 FALSE。
//   - 同時に流しても列を二重に足さないよう、advisory lock（トランザクションの終わりで外れる）で 1 つずつ行う。
//   - テーブルがまだ無ければ何もしない（そのテーブルを作るサービスがあとで起動して流す）。
package aurorashare

import "fmt"

// lockKey は pg_advisory_xact_lock のキー（このマイグレーションだけが使う値）。
const lockKey = 7262840117

// Kind は作品の種類（画面・API で使う名前）。
const (
	KindVideo      = "video"
	KindGame       = "game"
	KindStaticSite = "static-site"
	KindMusic      = "music"
)

// Table は種類 kind のテーブル名（知らない種類なら ""）。
func Table(kind string) string {
	switch kind {
	case KindVideo:
		return "videos"
	case KindGame:
		return "games"
	case KindStaticSite:
		return "static_sites"
	case KindMusic:
		return "music"
	}
	return ""
}

// migrateSQL は table に aurora_share を足す DO ブロック（backfill は今ある行の値を決める式）。
func migrateSQL(table, backfill string) string {
	return fmt.Sprintf(`DO $aurora_share$
BEGIN
	PERFORM pg_advisory_xact_lock(%d);
	IF to_regclass('public.%[2]s') IS NOT NULL AND NOT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = '%[2]s' AND column_name = 'aurora_share'
	) THEN
		ALTER TABLE public.%[2]s ADD COLUMN aurora_share BOOLEAN;
		UPDATE public.%[2]s SET aurora_share = (%[3]s);
		ALTER TABLE public.%[2]s ALTER COLUMN aurora_share SET DEFAULT FALSE;
		ALTER TABLE public.%[2]s ALTER COLUMN aurora_share SET NOT NULL;
	END IF;
END
$aurora_share$`, lockKey, table, backfill)
}

// publicNow は動画・ゲーム・静的サイトが今ほかの鯖から見えている（公開・チームなし・リンク限定でない）かの式。
const publicNow = `COALESCE(status = 'public' AND team_id IS NULL AND share_token IS NULL, FALSE)`

// MusicSchemaSQL は music に aurora_share を足す SQL（今ある曲は全部 FALSE。share_token を使わない）。
var MusicSchemaSQL = migrateSQL("music", "FALSE")

// SchemaSQL は app_db の 4 つのテーブルに aurora_share を足す SQL。aurora_share を読むサービスが起動時に流す。
// share_token を式に使うので、先に sharelink.SchemaSQL を流すこと（流さない music-api は MusicSchemaSQL だけを流す）。
var SchemaSQL = []string{
	migrateSQL("videos", publicNow),
	migrateSQL("games", publicNow),
	migrateSQL("static_sites", publicNow),
	MusicSchemaSQL,
}

// team_db の teams の列は、テーブルの持ち主（DB のスーパーユーザー）で動く db-role-init が足す
// （backend/db-init/sync-role-passwords.sh。team-worker のロールは ALTER TABLE できない）。中身はここと同じ作り。

// WantsOnlyShared は一覧の ?aurora= の値が「印のあるものだけ」を表すか。
func WantsOnlyShared(v string) bool { return v == "1" || v == "true" }
