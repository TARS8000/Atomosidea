package main

// 今あるアカウントを ID 鯖へまとめて移す道具（Docs/AuroraLoginIdServer.md 4.3。段階 I4）。
// auth-service の同じ実行ファイルに入れ、動いているコンテナの中で動かす（DB・鍵・profile-service への道は本体と同じ）：
//
//	docker compose exec -T auth-service ./main id-migrate export [--dry-run]   本番：一般ユーザーを書き出す（暗号化した 1 ファイル）
//	docker compose exec -T auth-service ./main id-migrate import               ID 鯖：空の DB を確かめ、1 つのトランザクションで入れる
//	docker compose exec -T auth-service ./main id-migrate rewrite --id-node X  本番：ID 鯖にひもづいたアカウントに書き換える
//	docker compose exec -T auth-service ./main id-migrate unimport             ID 鯖：取り込みを取り消す（本番をアカウントの DB だけ戻したとき。メンテナンス中だけ）
//
// ホストではリポジトリの id-migrate.sh が包む。合言葉は標準入力の 1 行目、続けて（import・rewrite は）運ぶファイル。
// 書き出したファイルは標準出力、知らせは標準エラーに出す。秘密値（ハッシュ・2 段階認証の秘密・合言葉）は表示しない。
//
// 終わりの番号：0 できた／1 失敗（トランザクションは戻る）／3 何も変える前に止めた

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	idMigrateFormat  = "atomosidea-id-migrate-1"
	idMigrateMaxFile = 256 << 20
	// 暗号化は backup.sh と同じ（openssl enc -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 で開ける形）。合言葉は別にする
	idMigrateIter    = 600000
	idMigrateMinPass = 12
	// 移す名前の長さ（cleanDisplayText と同じく 30 文字。usernameProblem の上限と同じ）
	idMigrateNameRunes = 30
)

// migUser は運ぶ 1 人（本番の auth_db と profile_db から）。
type migUser struct {
	ID           uuid.UUID `json:"id"`
	LoginID      string    `json:"login_id"` // users.email の列（ローカルはログイン ID、Google は Google のメール）
	PasswordHash *string   `json:"password_hash,omitempty"`
	Provider     string    `json:"provider"` // local | google
	ProviderID   *string   `json:"provider_id,omitempty"`
	GoogleName   *string   `json:"google_name,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	Status       string    `json:"status"` // 本番での値（active | pending）。ID 鯖では active にそろえる
	Name         string    `json:"name"`   // そろえた表示名
	NameFrom     string    `json:"name_from"`
	OldName      string    `json:"old_name"` // 本番の画面に出ていた名前（profile_db。--dry-run の一覧のため）
	MFA          *migMFA   `json:"mfa,omitempty"`
	MustChange   bool      `json:"must_change,omitempty"`
}

// migMFA は 2 段階認証（TOTP の秘密は開いたもの。ID 鯖の鍵で閉じ直す。予備コードは運ばない：D-3）。
type migMFA struct {
	Secret    []byte    `json:"secret"`
	LastStep  int64     `json:"last_step"`
	EnabledAt time.Time `json:"enabled_at"`
}

type migRetired struct {
	LoginID   string    `json:"login_id"`
	RetiredAt time.Time `json:"retired_at"`
}

// 消した Google の人（deleted_data）は運ばない：ID 鯖では同じ Google のアカウントで新しいアカウントを作り直せる（11 章の 3-2）。
type migFile struct {
	Format    string       `json:"format"`
	CreatedAt time.Time    `json:"created_at"`
	Users     []migUser    `json:"users"`
	Retired   []migRetired `json:"retired"`
}

// errMigRefused は何も変える前に止めたこと（終わりの番号 3）。
type errMigRefused struct{ msg string }

func (e *errMigRefused) Error() string { return e.msg }

func migRefuse(format string, a ...any) error { return &errMigRefused{fmt.Sprintf(format, a...)} }

// ---------------------------------------------------------------- 名前（4.3 の「表示名」）

// migCleanName は証明の名前と同じ形にそろえる：30 文字で切り、見えない文字と「@」「＠」を消す。
func migCleanName(s string) string {
	return strings.TrimSpace(strings.NewReplacer("@", "", "＠", "").Replace(cleanDisplayText(s, idMigrateNameRunes)))
}

// migName は運ぶ表示名を決める。profile_db の名前 → auth の名前 → user_<UUID の末尾 8 文字>。
// ログイン ID（古い人はメールアドレス）は使わない（3 回目 P-2）。auth の名前がログイン ID と同じなら使わない。
func migName(profile, auth, loginID string, id uuid.UUID) (string, string) {
	if n := migCleanName(profile); n != "" {
		return n, "profile"
	}
	if !strings.EqualFold(strings.TrimSpace(auth), strings.TrimSpace(loginID)) {
		if n := migCleanName(auth); n != "" {
			return n, "auth"
		}
	}
	s := id.String()
	return migCleanName("user_" + s[len(s)-8:]), "fallback"
}

// ---------------------------------------------------------------- 書き出す（本番）

// migQueryRower は QueryRow だけを使う（読み取りのトランザクション・書き換えのトランザクションのどちらでも）。
type migQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// migCheckRescued は、救済した人（ローカルなのに auth_aurora_accounts の行がある人）がいれば止める。
// 書き出し（dry-run も）と書き換えの両方で数える。書き出したあとに古いバックアップを戻すと行が戻ることがあり、
// 書き換えの INSERT INTO auth_aurora_accounts が一意の制約の生の SQL エラーで止まるため（PR #55 見直し）。
func migCheckRescued(ctx context.Context, q migQueryRower) error {
	var rescued int64
	if err := q.QueryRow(ctx, `SELECT count(*) FROM users u JOIN auth_aurora_accounts a ON a.user_id = u.id
		WHERE u.provider IN ('local', 'google') AND NOT COALESCE(u.is_admin, FALSE) AND u.status <> 'deleted_data'`).Scan(&rescued); err != nil {
		return err
	}
	if rescued > 0 {
		return migRefuse("救済したアカウント（ほかの鯖のアカウントからローカルに切り替えた人）が %d 人います。まとめて移す形に入っていません。", rescued)
	}
	return nil
}

// migLeftoverHomesWhere は、運ぶ一般ユーザー（local・google、active・pending）にひもづく auth_aurora_account_homes の行の条件。
// 確かめと、止めるときに見せる SELECT で同じものを使う。
const migLeftoverHomesWhere = `u.provider IN ('local', 'google') AND NOT COALESCE(u.is_admin, FALSE) AND u.status IN ('active', 'pending')`

// migCheckLeftoverHomes は、運ぶ一般ユーザーにひもづく auth_aurora_account_homes の行が残っていないか確かめる。
// auth_aurora_accounts の行を手で消すと、起動のときの写し（aurora_homes.go）が作った行だけが残ることがあり、
// 書き換えが一意の索引（auth_aurora_account_homes_display_idx）の生の SQL エラーで止まる（I5 の 4）。前もってわかる文で止める。
func migCheckLeftoverHomes(ctx context.Context, q migQueryRower) error {
	var n int64
	if err := q.QueryRow(ctx, `SELECT count(DISTINCT h.user_id) FROM auth_aurora_account_homes h JOIN users u ON u.id = h.user_id
		WHERE `+migLeftoverHomesWhere).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return migRefuse("ローカルのアカウント %d 人に、ほかの鯖のアカウントの行（auth_aurora_account_homes）が残っています"+
			"（救済の試しなどで auth_aurora_accounts の行を手で消したときの残り）。"+
			"SELECT h.* FROM auth_aurora_account_homes h JOIN users u ON u.id = h.user_id WHERE "+migLeftoverHomesWhere+
			" で中身を確かめ、要らない行を消してから流し直してください。", n)
	}
	return nil
}

func migExport(ctx context.Context) (*migFile, error) {
	if idServer() {
		return nil, migRefuse("ID 鯖では書き出しません（書き出すのは本番＝作品鯖です）。")
	}
	tx, err := dbAuth.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// 運ぶ前に数える。知らない provider・status が 1 人でもいれば止める（2 回目 N-2）
	var bad []string
	rows, err := tx.Query(ctx, `SELECT provider, status, count(*) FROM users WHERE NOT COALESCE(is_admin, FALSE)
		AND NOT (provider IN ('local', 'google') AND status IN ('active', 'pending', 'deleted_data')) AND provider <> 'aurora'
		GROUP BY provider, status ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p, s string
		var n int64
		if err := rows.Scan(&p, &s, &n); err != nil {
			rows.Close()
			return nil, err
		}
		bad = append(bad, fmt.Sprintf("provider=%s status=%s：%d 人", p, s, n))
	}
	rows.Close()
	if len(bad) > 0 {
		return nil, migRefuse("運び方の決まっていないアカウントがあります（%s）。中身を確かめてから流してください。", strings.Join(bad, "、"))
	}
	// 救済した人（ローカルでも auth_aurora_accounts の行がある）は運ばない形がまだ無いので止める
	if err := migCheckRescued(ctx, tx); err != nil {
		return nil, err
	}
	if err := migCheckLeftoverHomes(ctx, tx); err != nil {
		return nil, err
	}

	f := &migFile{Format: idMigrateFormat, CreatedAt: time.Now().UTC(), Users: []migUser{}, Retired: []migRetired{}}
	authNames := map[uuid.UUID]string{}
	rows, err = tx.Query(ctx, `SELECT id, email, password_hash, provider, provider_id, google_name, created_at, status, COALESCE(username, '')
		FROM users WHERE provider IN ('local', 'google') AND NOT COALESCE(is_admin, FALSE) AND status IN ('active', 'pending')
		ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var u migUser
		var authName string
		if err := rows.Scan(&u.ID, &u.LoginID, &u.PasswordHash, &u.Provider, &u.ProviderID, &u.GoogleName, &u.CreatedAt, &u.Status, &authName); err != nil {
			rows.Close()
			return nil, err
		}
		authNames[u.ID] = authName
		f.Users = append(f.Users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 表示名は profile_db の名前（無ければ auth の名前）。profile-service に聞けなければ止める（auth の古い名前で上書きしないように。M-4）
	profile := map[string]string{}
	for i := 0; i < len(f.Users); i += 200 {
		end := min(i+200, len(f.Users))
		ids := make([]string, 0, end-i)
		for _, u := range f.Users[i:end] {
			ids = append(ids, u.ID.String())
		}
		names, err := profileNames(ctx, ids)
		if err != nil {
			return nil, migRefuse("profile-service から表示名を読めません（%v）。profile-service が動いているか確かめてください。", err)
		}
		for k, v := range names {
			profile[strings.ToLower(k)] = v
		}
	}
	idx := map[uuid.UUID]int{}
	for i := range f.Users {
		u := &f.Users[i]
		idx[u.ID] = i
		p := profile[u.ID.String()]
		u.OldName = p
		if p == "" && !strings.EqualFold(strings.TrimSpace(authNames[u.ID]), strings.TrimSpace(u.LoginID)) {
			u.OldName = authNames[u.ID] // ログイン ID（メールアドレス）と同じ名前は一覧に出さない
		}
		u.Name, u.NameFrom = migName(p, authNames[u.ID], u.LoginID, u.ID)
		if u.Name == "" || strings.ContainsAny(u.Name, "@＠") || usernameProblem(u.Name) != "" {
			return nil, fmt.Errorf("表示名をそろえられない人がいます（%s）", u.ID)
		}
	}

	// 2 段階認証：本番の鍵で開く（開けない人が 1 人でもいれば止める）
	rows, err = tx.Query(ctx, `SELECT m.user_id, m.secret_enc, m.last_step, m.enabled_at FROM auth_mfa m JOIN users u ON u.id = m.user_id
		WHERE u.provider IN ('local', 'google') AND NOT COALESCE(u.is_admin, FALSE) AND u.status IN ('active', 'pending')`)
	if err != nil {
		return nil, err
	}
	type mfaRow struct {
		id   uuid.UUID
		enc  []byte
		step int64
		at   time.Time
	}
	var mfas []mfaRow
	for rows.Next() {
		var r mfaRow
		if err := rows.Scan(&r.id, &r.enc, &r.step, &r.at); err != nil {
			rows.Close()
			return nil, err
		}
		mfas = append(mfas, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range mfas {
		secret, err := decryptMFASecret(r.id, r.enc)
		if err != nil {
			return nil, migRefuse("2 段階認証の秘密を開けない人がいます（%s）。MFA_ENCRYPTION_KEY が本番のものか確かめてください。", r.id)
		}
		f.Users[idx[r.id]].MFA = &migMFA{Secret: secret, LastStep: r.step, EnabledAt: r.at}
	}

	rows, err = tx.Query(ctx, `SELECT s.user_id FROM auth_password_state s JOIN users u ON u.id = s.user_id
		WHERE s.must_change AND u.provider IN ('local', 'google') AND NOT COALESCE(u.is_admin, FALSE) AND u.status IN ('active', 'pending')`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		f.Users[idx[id]].MustChange = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.Query(ctx, `SELECT login_id, retired_at FROM auth_retired_login_ids ORDER BY login_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r migRetired
		if err := rows.Scan(&r.LoginID, &r.RetiredAt); err != nil {
			rows.Close()
			return nil, err
		}
		f.Retired = append(f.Retired, r)
	}
	rows.Close()
	return f, rows.Err()
}

// migSummary は運ぶ人数（provider・status ごと）と、2 段階認証・仮パスワード・予約の数（秘密は出さない）。
func migSummary(w io.Writer, f *migFile) {
	counts := map[string]int{}
	mfa, must := 0, 0
	for _, u := range f.Users {
		counts[u.Provider+" "+u.Status]++
		if u.MFA != nil {
			mfa++
		}
		if u.MustChange {
			must++
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(w, "運ぶ人：%d 人（ID 鯖では全員 active にそろえる）\n", len(f.Users))
	for _, k := range keys {
		fmt.Fprintf(w, "  %s：%d 人\n", k, counts[k])
	}
	fmt.Fprintf(w, "2 段階認証の人：%d 人（予備コードは運ばない。作り直してもらう）\n", mfa)
	fmt.Fprintf(w, "仮パスワードのまま（変更を求める）：%d 人\n", must)
	fmt.Fprintf(w, "削除したユーザー名の予約：%d 件\n", len(f.Retired))
}

// migDryRun は --dry-run の一覧：表示名が変わる人と、auth の名前・user_<末尾 8 文字> になった人、
// 本番で「@ID鯖」を付けたままにする人（この鯖の管理者と同じ名前。D-2）。
func migDryRun(ctx context.Context, w io.Writer, f *migFile) {
	migSummary(w, f)
	var changed, fromAuth, fallback, admin []string
	keys, kerr := adminNameKeys(ctx)
	for _, u := range f.Users {
		switch u.NameFrom {
		case "auth":
			fromAuth = append(fromAuth, fmt.Sprintf("  %s：%q → %q", u.ID, u.OldName, u.Name))
		case "fallback":
			fallback = append(fallback, fmt.Sprintf("  %s：%q → %q", u.ID, u.OldName, u.Name))
		default:
			if u.OldName != u.Name {
				changed = append(changed, fmt.Sprintf("  %s：%q → %q", u.ID, u.OldName, u.Name))
			}
		}
		if kerr == nil && keys[nameKey(u.Name)] {
			admin = append(admin, fmt.Sprintf("  %s：%q", u.ID, u.Name))
		}
	}
	list := func(title string, l []string) {
		fmt.Fprintf(w, "%s：%d 人\n", title, len(l))
		for _, s := range l {
			fmt.Fprintln(w, s)
		}
	}
	list("表示名が変わる人（30 文字で切った・見えない文字や @ を消した）", changed)
	list("プロフィールの名前が無い・@ などを消すと残らない人（auth の名前を使う）", fromAuth)
	list("名前が残らず、user_<UUID の末尾 8 文字> にする人", fallback)
	if kerr != nil {
		fmt.Fprintf(w, "この鯖の管理者と同じ名前の人：管理者の名前を読めませんでした（%v）\n", kerr)
	} else {
		list("この鯖の管理者と同じ名前の人（本番では「@ID鯖」を付けたままにする。D-2）", admin)
	}
}

// ---------------------------------------------------------------- 取り込む（ID 鯖）

type migImportResult struct {
	users, mfa, must, retired int
}

func migImport(ctx context.Context, f *migFile) (migImportResult, error) {
	var r migImportResult
	if !idServer() {
		return r, migRefuse("取り込みは ID 鯖（ID_SERVER=true）でだけ流せます。")
	}
	needMFA := false
	for _, u := range f.Users {
		if u.MFA != nil {
			needMFA = true
		}
	}
	if needMFA && !mfaAvailable() {
		return r, migRefuse("ID 鯖の MFA_ENCRYPTION_KEY がありません（2 段階認証の人を閉じ直せません）。")
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 数えてから入れ終わるまで、登録・Google の新しい人を待たせる
	if _, err := tx.Exec(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return r, err
	}
	// 一般ユーザーが 0 人か（消した Google の人は行が deleted_data で残るので数えない。11 章の 3-1）
	var n int64
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM users WHERE NOT COALESCE(is_admin, FALSE) AND status <> 'deleted_data'").Scan(&n); err != nil {
		return r, err
	}
	if n > 0 {
		return r, migRefuse("ID 鯖にもう一般ユーザーが %d 人います。取り込みは空の DB にだけ流します（作った人を消すか、DB を空に戻してから）。", n)
	}
	// ぶつかったら（UNIQUE の違反）止めて全部戻す。ON CONFLICT DO NOTHING は使わない（2 回目 N-1）
	for _, u := range f.Users {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, username, email, password_hash, provider, provider_id, google_name, is_admin, status, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, FALSE, 'active', $8)`,
			u.ID, u.Name, u.LoginID, u.PasswordHash, u.Provider, u.ProviderID, u.GoogleName, u.CreatedAt); err != nil {
			return r, fmt.Errorf("%s を入れられません（ぶつかった？）：%w", u.ID, err)
		}
		r.users++
		if u.MFA != nil {
			enc, err := encryptMFASecret(u.ID, u.MFA.Secret)
			if err != nil {
				return r, err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO auth_mfa (user_id, secret_enc, enabled_at, last_step) VALUES ($1, $2, $3, $4)",
				u.ID, enc, u.MFA.EnabledAt, u.MFA.LastStep); err != nil {
				return r, err
			}
			r.mfa++
		}
		if u.MustChange {
			if _, err := tx.Exec(ctx, "INSERT INTO auth_password_state (user_id, must_change, changed_at) VALUES ($1, TRUE, now())", u.ID); err != nil {
				return r, err
			}
			r.must++
		}
	}
	for _, x := range f.Retired {
		// 予約は ID 鯖にもう同じものがあってよい（試しの人を消した名前など）
		tag, err := tx.Exec(ctx, "INSERT INTO auth_retired_login_ids (login_id, retired_at) VALUES ($1, $2) ON CONFLICT DO NOTHING", x.LoginID, x.RetiredAt)
		if err != nil {
			return r, err
		}
		r.retired += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return r, err
	}
	auroraAudit(ctx, "id_migrate_import", "", nil, fmt.Sprintf("users %d mfa %d", r.users, r.mfa))
	return r, nil
}

// migUnimport は取り込みを取り消す（ID 鯖）。本番をアカウントの DB だけ戻したとき（メンテナンスを解く前だけ）に、ID 鯖を空に戻す。
// 運んだ人の行と、その人の 2 段階認証・ログイン・許可を消す。予約（auth_retired_login_ids）は残す（害は無い）。
// 守り：ID 鯖が登録を受け始めた（移す日の手順 9 で開ける LOCAL_REGISTRATION_ENABLED・GOOGLE_CREATE_ACCOUNTS）か、
// 運んだ人のほかに一般ユーザーがいれば止める（使われ始めた ID 鯖の全員を消さないように）。
func migUnimport(ctx context.Context, f *migFile) (int, int, error) {
	if !idServer() {
		return 0, 0, migRefuse("取り消しは ID 鯖（ID_SERVER=true）でだけ流せます。")
	}
	if localRegistrationEnabled() || googleCreateAccounts() {
		return 0, 0, migRefuse("この ID 鯖は登録を受け付けています（LOCAL_REGISTRATION_ENABLED=true か GOOGLE_CREATE_ACCOUNTS が false でない）。" +
			"移し終わって使われ始めた ID 鯖では取り消しません（取り消せるのは、本番のメンテナンスを解く前だけ）。")
	}
	ids := make([]uuid.UUID, 0, len(f.Users))
	for _, u := range f.Users {
		ids = append(ids, u.ID)
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return 0, 0, err
	}
	var others int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE NOT COALESCE(is_admin, FALSE) AND status <> 'deleted_data' AND NOT (id = ANY($1))`,
		ids).Scan(&others); err != nil {
		return 0, 0, err
	}
	if others > 0 {
		return 0, 0, migRefuse("この ID 鯖には、運んだ人のほかに一般ユーザーが %d 人います（使われ始めています）。取り消しません。", others)
	}
	revoked, err := deleteSessions(ctx, tx, "user_id = ANY($1)", ids)
	if err != nil {
		return 0, 0, err
	}
	for _, q := range []string{"DELETE FROM auth_mfa WHERE user_id = ANY($1)", "DELETE FROM auth_recovery_codes WHERE user_id = ANY($1)",
		"DELETE FROM auth_password_state WHERE user_id = ANY($1)", "DELETE FROM auth_aurora_sessions WHERE user_id = ANY($1)",
		"DELETE FROM auth_aurora_grants WHERE user_id = ANY($1)"} {
		if _, err := tx.Exec(ctx, q, ids); err != nil {
			return 0, 0, err
		}
	}
	tag, err := tx.Exec(ctx, "DELETE FROM users WHERE id = ANY($1) AND NOT COALESCE(is_admin, FALSE)", ids)
	if err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	for _, s := range revoked {
		blocklistSession(ctx, s.id, s.jti, s.exp)
	}
	auroraAudit(ctx, "id_migrate_unimport", "", nil, fmt.Sprintf("users %d", tag.RowsAffected()))
	return int(tag.RowsAffected()), len(revoked), nil
}

// ---------------------------------------------------------------- 書き換える（本番）

type migRewriteResult struct {
	users, revoked, profileFailed int
	already                       bool
	homeName                      string
}

// migRewrite は本番の一般ユーザーを、ID 鯖（idNode）にひもづいたアカウントに書き換える（1 つのトランザクション。M-7・M-10）。
// 初めてのログインで作る行と同じ形を入れ、本番の 2 段階認証・予備コード・仮パスワードの行を消し、ログインを全部切る。
// もう書き換え終わっていれば、プロフィールの名前だけ書き直す（道具が途中で落ちたとき。11 章の 3-7）。
func migRewrite(ctx context.Context, f *migFile, idNode string) (migRewriteResult, error) {
	var r migRewriteResult
	if idServer() {
		return r, migRefuse("書き換えは本番（作品鯖）でだけ流します。")
	}
	if !nodeIDRe.MatchString(idNode) {
		return r, migRefuse("--id-node が ID 鯖のノード ID の形ではありません。")
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return r, migRefuse("Aurora-Link（aurora-core）に聞けません（%v）。本番に Aurora-Link を出し、ID 鯖とつないでから流してください。", err)
	}
	p, ok := lp.find(idNode)
	if !ok || !p.RemoteLogin {
		return r, migRefuse("ID 鯖（%s）が、ログイン共有をオンにした相手にいません。両方でログイン共有をオンにしてから流してください。", idNode)
	}
	r.homeName = peerNameIn(lp, idNode)
	if r.homeName == "" {
		return r, migRefuse("ID 鯖の名前が空です。管理画面で ID 鯖に名前を付けてから流してください。")
	}
	// 本番での表示名：「@ID鯖」を付けない。この鯖の管理者と同じ名前なら付けたまま（D-2）。管理者の名前を読めなければ止める
	names := make(map[uuid.UUID]string, len(f.Users))
	for _, u := range f.Users {
		n, err := defaultHomeName(ctx, u.Name, r.homeName)
		if err != nil {
			return r, migRefuse("この鯖の管理者の名前を読めません（%v）。profile-service が動いているか確かめてください。", err)
		}
		names[u.ID] = n
	}
	ids := make([]uuid.UUID, 0, len(f.Users))
	for _, u := range f.Users {
		ids = append(ids, u.ID)
	}

	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return r, err
	}
	var done int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE id = ANY($1) AND provider = 'aurora' AND provider_id = $2 || ':' || id::text`,
		ids, idNode).Scan(&done); err != nil {
		return r, err
	}
	switch {
	case done == len(ids) && len(ids) > 0:
		r.already = true
		_ = tx.Rollback(ctx)
		r.users = len(ids)
		r.profileFailed = migSyncProfiles(ctx, f.Users, names)
		return r, nil
	case done > 0:
		return r, migRefuse("一部の人だけがもう書き換わっています（%d / %d 人）。書き出したファイルとこの鯖の状態が合いません。", done, len(ids))
	}
	// 書き出したあとに増えた一般ユーザーがいれば止める（メンテナンスで登録を止めているはず）
	var extra int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE provider IN ('local', 'google') AND NOT COALESCE(is_admin, FALSE)
		AND status IN ('active', 'pending') AND NOT (id = ANY($1))`, ids).Scan(&extra); err != nil {
		return r, err
	}
	if extra > 0 {
		return r, migRefuse("書き出したあとに増えた一般ユーザーが %d 人います。メンテナンス中か確かめて、書き出しからやり直してください。", extra)
	}
	// 書き出したあとに戻したバックアップなどで、救済した人・残りの行が入っていれば、何も変えずにわかる文で止める
	if err := migCheckRescued(ctx, tx); err != nil {
		return r, err
	}
	if err := migCheckLeftoverHomes(ctx, tx); err != nil {
		return r, err
	}
	var retire []string
	for _, u := range f.Users {
		pid, err := auroraProviderID(idNode, u.ID.String())
		if err != nil {
			return r, err
		}
		// is_admin は触らない（条件で FALSE を確かめる）。pending の人も active にそろえる（3 回目 P-1）
		tag, err := tx.Exec(ctx, `UPDATE users SET provider = 'aurora', provider_id = $2, email = $2, password_hash = NULL, google_name = NULL,
			status = 'active', username = $3
			WHERE id = $1 AND provider = $4 AND email = $5 AND NOT COALESCE(is_admin, FALSE) AND status IN ('active', 'pending')`,
			u.ID, pid, names[u.ID], u.Provider, u.LoginID)
		if err != nil {
			return r, err
		}
		if tag.RowsAffected() != 1 {
			return r, migRefuse("%s が書き出したときと違います（消した・管理者にした・ログイン ID を替えた？）。書き出しからやり直してください。", u.ID)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display, added_by, home_display_name)
			VALUES ($1, $2, $2, $3, 'ok', TRUE, 'first', $4)`, idNode, u.ID, r.homeName, u.Name); err != nil {
			return r, err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name) VALUES ($1, $2, $1, $3)",
			u.ID, idNode, r.homeName); err != nil {
			return r, err
		}
		if u.Provider == "local" {
			retire = append(retire, u.LoginID)
		}
	}
	for _, q := range []string{"DELETE FROM auth_mfa WHERE user_id = ANY($1)", "DELETE FROM auth_recovery_codes WHERE user_id = ANY($1)",
		"DELETE FROM auth_password_state WHERE user_id = ANY($1)", "DELETE FROM auth_aurora_sessions WHERE user_id = ANY($1)"} {
		if _, err := tx.Exec(ctx, q, ids); err != nil {
			return r, err
		}
	}
	// 移したユーザー名を予約する（本番の管理者コードの登録・救済で同じ名前を取れないように。M-10 の 7）
	if _, err := tx.Exec(ctx, "INSERT INTO auth_retired_login_ids (login_id) SELECT unnest($1::text[]) ON CONFLICT DO NOTHING", retire); err != nil {
		return r, err
	}
	revoked, err := deleteSessions(ctx, tx, "user_id = ANY($1)", ids)
	if err != nil {
		return r, err
	}
	if err := tx.Commit(ctx); err != nil {
		return r, err
	}
	r.users, r.revoked = len(ids), len(revoked)
	// 出してあるアクセストークン（最長 15 分）もブロックリストへ
	for _, s := range revoked {
		blocklistSession(ctx, s.id, s.jti, s.exp)
	}
	for _, l := range retire {
		clearLoginFailures(ctx, l)
	}
	r.profileFailed = migSyncProfiles(ctx, f.Users, names)
	auroraAudit(ctx, "id_migrate_rewrite", idNode, nil, fmt.Sprintf("users %d sessions %d profile_failed %d", r.users, r.revoked, r.profileFailed))
	return r, nil
}

// migSyncProfiles は本番の profile_db の表示名を、そろえた名前にする。書けたら auth_aurora_accounts.profile_name に控える
// （書けなかった人は、ログイン・許可の確かめのたびに書き直す。11 章の 2-1・3-7）。書けなかった人数を返す。
func migSyncProfiles(ctx context.Context, users []migUser, names map[uuid.UUID]string) int {
	failed := 0
	for _, u := range users {
		var synced *string
		_ = dbAuth.QueryRow(ctx, "SELECT profile_name FROM auth_aurora_accounts WHERE user_id = $1", u.ID).Scan(&synced)
		if synced != nil && *synced == names[u.ID] {
			continue
		}
		if err := syncLinkedProfileName(ctx, u.ID, names[u.ID]); err != nil {
			failed++
			continue
		}
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_accounts SET profile_name = $2 WHERE user_id = $1", u.ID, names[u.ID])
	}
	return failed
}

// ---------------------------------------------------------------- 運ぶファイル

// migSeal は openssl enc -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 -salt と同じ形で閉じる。
// 中身の頭に形式と SHA-256 を書く（CBC は改ざんを見つけないので、開いたあとに確かめる）。
func migSeal(f *migFile, pass []byte) ([]byte, error) {
	body, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	plain := append([]byte(idMigrateFormat+" sha256="+hex.EncodeToString(sum[:])+"\n"), body...)
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key, iv, err := migKey(pass, salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	plain = append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, 16+len(plain))
	copy(out, "Salted__")
	copy(out[8:], salt)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out[16:], plain)
	return out, nil
}

func migKey(pass, salt []byte) ([]byte, []byte, error) {
	dk, err := pbkdf2.Key(sha256.New, string(pass), salt, idMigrateIter, 48)
	if err != nil {
		return nil, nil, err
	}
	return dk[:32], dk[32:], nil
}

var errMigOpen = errors.New("運ぶファイルを開けませんでした（合言葉が違うか、ファイルが壊れています）")

func migOpen(data, pass []byte) (*migFile, error) {
	if len(data) < 32 || string(data[:8]) != "Salted__" || (len(data)-16)%aes.BlockSize != 0 {
		return nil, errMigOpen
	}
	key, iv, err := migKey(pass, data[8:16])
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(data)-16)
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, data[16:])
	pad := int(plain[len(plain)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errMigOpen
	}
	plain = plain[:len(plain)-pad]
	head, body, ok := bytes.Cut(plain, []byte("\n"))
	want := idMigrateFormat + " sha256="
	if !ok || !strings.HasPrefix(string(head), want) {
		return nil, errMigOpen
	}
	sum := sha256.Sum256(body)
	if string(head[len(want):]) != hex.EncodeToString(sum[:]) {
		return nil, errMigOpen
	}
	var f migFile
	if err := json.Unmarshal(body, &f); err != nil || f.Format != idMigrateFormat {
		return nil, errMigOpen
	}
	return &f, nil
}

// migReadInput は標準入力の 1 行目を合言葉として読み、withFile なら残りを運ぶファイルとして読む。
func migReadInput(in io.Reader, withFile bool) ([]byte, []byte, error) {
	br := bufio.NewReader(in)
	line, err := br.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && !withFile) {
		return nil, nil, migRefuse("合言葉を読めません（標準入力の 1 行目）。")
	}
	pass := []byte(strings.TrimRight(line, "\r\n"))
	if len([]rune(string(pass))) < idMigrateMinPass {
		return nil, nil, migRefuse("合言葉が短すぎます（%d 文字以上。backup.sh とは別のものにしてください）。", idMigrateMinPass)
	}
	if !withFile {
		return pass, nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(br, idMigrateMaxFile+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > idMigrateMaxFile {
		return nil, nil, migRefuse("運ぶファイルが大きすぎます。")
	}
	return pass, data, nil
}

// ---------------------------------------------------------------- 入口

// idMigrateMain は ./main id-migrate <export|import|rewrite> の入口。終わりの番号を返す。
func idMigrateMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "使い方：id-migrate export [--dry-run] | import | unimport | rewrite --id-node <ID 鯖のノード ID>")
		return 2
	}
	fs := flag.NewFlagSet("id-migrate "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	dry := fs.Bool("dry-run", false, "書き出さずに、運ぶ人数と表示名が変わる人を出す（export）")
	idNode := fs.String("id-node", "", "ID 鯖のノード ID（rewrite）")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	ctx := context.Background()
	if err := migConnect(ctx); err != nil {
		fmt.Fprintf(stderr, "id-migrate: エラー: %v\n", err)
		return 1
	}
	err := migRun(ctx, args[0], *dry, *idNode, stdin, stdout, stderr)
	var refused *errMigRefused
	switch {
	case err == nil:
		return 0
	case errors.As(err, &refused):
		fmt.Fprintf(stderr, "id-migrate: 止めました（何も変えていません）: %v\n", err)
		return 3
	default:
		fmt.Fprintf(stderr, "id-migrate: エラー: %v\n", err)
		return 1
	}
}

func migRun(ctx context.Context, cmd string, dry bool, idNode string, stdin io.Reader, stdout, stderr io.Writer) error {
	switch cmd {
	case "export":
		if dry {
			f, err := migExport(ctx)
			if err != nil {
				return err
			}
			migDryRun(ctx, stdout, f)
			return nil
		}
		pass, _, err := migReadInput(stdin, false)
		if err != nil {
			return err
		}
		f, err := migExport(ctx)
		if err != nil {
			return err
		}
		data, err := migSeal(f, pass)
		if err != nil {
			return err
		}
		if _, err := stdout.Write(data); err != nil {
			return err
		}
		migSummary(stderr, f)
		fmt.Fprintln(stderr, "書き出しました（暗号化した 1 ファイル。ID 鯖に入れたら、本番・ID 鯖・途中の置き場から shred で消してください）。")
		return nil
	case "import":
		pass, data, err := migReadInput(stdin, true)
		if err != nil {
			return err
		}
		f, err := migOpen(data, pass)
		if err != nil {
			return migRefuse("%v", err)
		}
		r, err := migImport(ctx, f)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "取り込みました：%d 人（2 段階認証 %d 人・仮パスワード %d 人）、予約 %d 件\n",
			r.users, r.mfa, r.must, r.retired)
		if lp, err := auroraLoginPeers(ctx); err == nil {
			fmt.Fprintf(stdout, "この ID 鯖のノード ID：%s（本番の rewrite の --id-node に使う）\n", lp.Self)
		} else {
			fmt.Fprintln(stdout, "この ID 鯖のノード ID は読めませんでした（管理画面の /admin/aurora で見てください）。")
		}
		return nil
	case "unimport":
		pass, data, err := migReadInput(stdin, true)
		if err != nil {
			return err
		}
		f, err := migOpen(data, pass)
		if err != nil {
			return migRefuse("%v", err)
		}
		n, revoked, err := migUnimport(ctx, f)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "取り込みを取り消しました：%d 人の行を消し、ログイン %d 件を切りました。\n", n, revoked)
		return nil
	case "rewrite":
		if idNode == "" {
			return migRefuse("--id-node（ID 鯖のノード ID）を付けてください。")
		}
		pass, data, err := migReadInput(stdin, true)
		if err != nil {
			return err
		}
		f, err := migOpen(data, pass)
		if err != nil {
			return migRefuse("%v", err)
		}
		r, err := migRewrite(ctx, f, idNode)
		if err != nil {
			return err
		}
		if r.already {
			fmt.Fprintf(stdout, "もう書き換え終わっていました（%d 人）。プロフィールの名前だけ書き直しました。\n", r.users)
		} else {
			fmt.Fprintf(stdout, "書き換えました：%d 人を ID 鯖（%s）にひもづけ、ログイン %d 件を切りました。\n", r.users, r.homeName, r.revoked)
		}
		if r.profileFailed > 0 {
			fmt.Fprintf(stdout, "注意：%d 人はプロフィールの名前を書けませんでした（もう一度 rewrite を流すか、ログイン・確かめのたびに書き直されます）。\n", r.profileFailed)
		}
		return nil
	default:
		return migRefuse("知らないコマンドです：%s（export・import・unimport・rewrite）", cmd)
	}
}

// migConnect は本体の main と同じ環境変数で auth-db・Redis につなぎ、共通ログインの設定を読む（HTTP は待ち受けない）。
func migConnect(ctx context.Context) error {
	appURL = os.Getenv("APP_URL")
	internalAPIKey = os.Getenv("INTERNAL_API_KEY")
	profileServiceURL = strings.TrimRight(os.Getenv("PROFILE_SERVICE_URL"), "/")
	if profileServiceURL == "" {
		profileServiceURL = "http://profile-service:8084"
	}
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("auth-db につながりません：%w", err)
	}
	dbAuth = pool
	redisDB, _ := strconv.Atoi(os.Getenv("REDIS_DB"))
	redisClient = redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"), DB: redisDB,
		DialTimeout: 2 * time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second})
	if err := redisClient.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("Redis につながりません：%w", err)
	}
	if err := ensureAuthSchema(ctx); err != nil {
		return err
	}
	return loadAuroraConfig()
}
