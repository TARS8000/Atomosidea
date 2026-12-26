package main

// まとめて移す道具（id_migrate.go。Docs/AuroraLoginIdServer.md 4.3）の試験。
// 本番の役と ID 鯖の役に、使い捨ての DB を 2 つ作る（「一般ユーザー全員」を運ぶので、ほかの試験の行と混ぜない）。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	migPass    = "migrate-passphrase-1"
	migProdKey = "prod-mfa-key-0123456789abcdefghijklmnop"
	migIDKey   = "id-mfa-key-zyxwvutsrqponmlkjihgfedcba98"
)

// migTestPool は空の DB を 1 つ作り、auth-service の表を用意する（試験の終わりに消す）。
func migTestPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	base := dbAuth
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := "mig_" + hex.EncodeToString(b)
	if _, err := base.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(os.Getenv("AURORA_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = base.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	dbAuth = pool
	if _, err := dbAuth.Exec(ctx, testUsersDDL); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuthSchema(ctx); err != nil {
		t.Fatal(err)
	}
	dbAuth = base
	return pool
}

func migRunT(t *testing.T, ctx context.Context, cmd string, dry bool, node string, in []byte) ([]byte, string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := migRun(ctx, cmd, dry, node, bytes.NewReader(in), &out, &errb)
	return out.Bytes(), out.String() + errb.String(), err
}

func isRefused(err error) bool {
	var r *errMigRefused
	return errors.As(err, &r)
}

type migSeed struct {
	admin, taro, pend, goog, mail, long, delG uuid.UUID
	taroLogin, pendLogin, mailLogin           string
	secret                                    []byte
}

// seedProd は本番の役の DB に、管理者と運ぶ人たちを入れる。
func seedProd(t *testing.T, ctx context.Context) migSeed {
	t.Helper()
	s := migSeed{admin: uuid.New(), taro: uuid.New(), pend: uuid.New(), goog: uuid.New(), mail: uuid.New(), long: uuid.New(), delG: uuid.New(),
		taroLogin: randomLoginID(t, "taro"), pendLogin: randomLoginID(t, "pend"), mailLogin: "hana@example.com"}
	h := testHash(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, '登録のときの名前', 'owner', $2, 'local', TRUE)`, s.admin, h)
	exec(`INSERT INTO users (id, username, email, password_hash, provider, created_at) VALUES ($1, 'taro_auth', $2, $3, 'local', now() - interval '300 days')`, s.taro, s.taroLogin, h)
	exec(`INSERT INTO users (id, username, email, password_hash, provider, status) VALUES ($1, 'pend', $2, $3, 'local', 'pending')`, s.pend, s.pendLogin, h)
	exec(`INSERT INTO users (id, username, email, provider, provider_id, google_name) VALUES ($1, 'user_abcd1234', 'g@example.com', 'google', 'g-123', 'G Name')`, s.goog)
	exec(`INSERT INTO users (id, username, email, password_hash, provider) VALUES ($1, $2, $2, $3, 'local')`, s.mail, s.mailLogin, h)
	exec(`INSERT INTO users (id, username, email, password_hash, provider) VALUES ($1, 'long', $2, $3, 'local')`, s.long, randomLoginID(t, "long"), h)
	exec(`INSERT INTO users (id, username, email, provider, provider_id, status) VALUES ($1, NULL, 'gone@example.com', 'google', 'g-deleted', 'deleted_data')`, s.delG)
	exec(`INSERT INTO auth_retired_login_ids (login_id) VALUES ('gone_user')`)
	// たろう：2 段階認証（予備コード 2 個）とログイン中のセッション
	s.secret = []byte("12345678901234567890")
	enc, err := encryptMFASecret(s.taro, s.secret)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO auth_mfa (user_id, secret_enc, last_step) VALUES ($1, $2, 42)`, s.taro, enc)
	exec(`INSERT INTO auth_recovery_codes (user_id, code_hash) VALUES ($1, '\x01'), ($1, '\x02')`, s.taro)
	exec(`INSERT INTO auth_sessions (id, user_id, token_hash, access_jti, access_expires_at, expires_at, absolute_expires_at)
		VALUES ($1, $2, '\x00', 'jti-taro', now() + interval '10 minutes', now() + interval '1 day', now() + interval '2 days')`, uuid.New(), s.taro)
	// pending の人は仮パスワードのまま
	exec(`INSERT INTO auth_password_state (user_id, must_change) VALUES ($1, TRUE)`, s.pend)
	return s
}

// TestIDMigrate：書き出す（--dry-run も）→ ID 鯖に取り込む → 本番を書き換える、を通す（4.3）。
func TestIDMigrate(t *testing.T) {
	ctx := testDB(t)
	base := dbAuth
	defer func() { dbAuth = base }()
	resetAdminNamesCache()
	prod, idDB := migTestPool(t, ctx), migTestPool(t, ctx)
	idNode := randomNodeID(t)

	// ---- 本番
	dbAuth = prod
	t.Setenv("ID_SERVER", "false")
	t.Setenv("MFA_ENCRYPTION_KEY", migProdKey)
	s := seedProd(t, ctx)
	var fail atomic.Bool
	var calls atomic.Int32
	longName := "とても長い名前" + strings.Repeat("あ", 30) + "@x"
	fakeProfileNames(t, map[string]string{
		s.admin.String(): "オーナー",
		s.taro.String():  "たろう",
		s.pend.String():  " ｵｰﾅｰ ",
		s.long.String():  longName + "\u200b",
	}, &fail, &calls)

	// auth_aurora_accounts を手で消したときの残り（ローカルの人の auth_aurora_account_homes の行）は、生の SQL エラーではなく
	// わかる文で止める（I5 の 4）
	leftover := func() {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display)
			VALUES ($1, $2, $2, 'rescue-test', 'ok', TRUE)`, randomNodeID(t), s.taro); err != nil {
			t.Fatal(err)
		}
	}
	clearLeftover := func() {
		t.Helper()
		if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_account_homes WHERE home_name = 'rescue-test'"); err != nil {
			t.Fatal(err)
		}
	}
	leftover()
	if _, msg, err := migRunT(t, ctx, "export", true, "", nil); !isRefused(err) || !strings.Contains(err.Error(), "auth_aurora_account_homes") {
		t.Fatalf("dry-run with a leftover home row: %v %s", err, msg)
	}
	clearLeftover()

	out, msg, err := migRunT(t, ctx, "export", true, "", nil)
	if err != nil {
		t.Fatalf("dry-run: %v %s", err, msg)
	}
	for _, want := range []string{"運ぶ人：5 人", "local active：3 人", "local pending：1 人", "google active：1 人", "2 段階認証の人：1 人",
		"仮パスワードのまま（変更を求める）：1 人", "削除したユーザー名の予約：1 件",
		"auth の名前を使う）：1 人", `"user_abcd1234"`, "user_<UUID の末尾 8 文字> にする人：1 人", "表示名が変わる人（30 文字で切った・見えない文字や @ を消した）：2 人",
		"（本番では「@ID鯖」を付けたままにする。D-2）：1 人"} {
		if !strings.Contains(msg, want) {
			t.Errorf("dry-run lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "$2a$") || strings.Contains(msg, s.mailLogin) || strings.Contains(msg, "hana") {
		t.Fatalf("dry-run shows a secret or a login ID:\n%s", msg)
	}
	if len(out) == 0 || bytes.HasPrefix(out, []byte("Salted__")) {
		t.Fatal("dry-run wrote a file")
	}
	// 合言葉が短ければ何も書き出さない
	if _, _, err := migRunT(t, ctx, "export", false, "", []byte("short\n")); !isRefused(err) {
		t.Fatalf("short passphrase: %v", err)
	}
	// profile-service に聞けなければ止める（auth の古い名前で書き出さない）
	fail.Store(true)
	if _, _, err := migRunT(t, ctx, "export", false, "", []byte(migPass+"\n")); !isRefused(err) {
		t.Fatalf("profile-service down: %v", err)
	}
	fail.Store(false)
	file, msg, err := migRunT(t, ctx, "export", false, "", []byte(migPass+"\r\n"))
	if err != nil {
		t.Fatalf("export: %v %s", err, msg)
	}
	if !bytes.HasPrefix(file, []byte("Salted__")) || bytes.Contains(file, []byte("taro")) {
		t.Fatal("the file is not encrypted")
	}
	f, err := migOpen(file, []byte(migPass))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[uuid.UUID]migUser{}
	for _, u := range f.Users {
		byID[u.ID] = u
	}
	if len(f.Users) != 5 || byID[s.admin].ID != uuid.Nil {
		t.Fatalf("users: %d admin=%v", len(f.Users), byID[s.admin].ID)
	}
	for id, want := range map[uuid.UUID]string{s.taro: "たろう", s.pend: "ｵｰﾅｰ", s.goog: "user_abcd1234", s.mail: "user_" + s.mail.String()[28:]} {
		if byID[id].Name != want {
			t.Errorf("name of %s: %q want %q", id, byID[id].Name, want)
		}
	}
	if n := byID[s.long].Name; strings.ContainsAny(n, "@\u200b") || len([]rune(n)) > 30 || !strings.HasPrefix(n, "とても長い名前") {
		t.Errorf("long name: %q", n)
	}
	if m := byID[s.taro].MFA; m == nil || string(m.Secret) != string(s.secret) || m.LastStep != 42 {
		t.Fatalf("mfa: %+v", m)
	}
	if !byID[s.pend].MustChange || byID[s.pend].Status != "pending" || byID[s.delG].ID != uuid.Nil || len(f.Retired) != 1 {
		t.Fatalf("must_change/status/deleted/retired: %+v %d", byID[s.pend], len(f.Retired))
	}
	// 違う合言葉・壊れたファイルは開かない
	if _, err := migOpen(file, []byte("wrong-passphrase-1")); err == nil {
		t.Fatal("opened with a wrong passphrase")
	}
	broken := append([]byte{}, file...)
	broken[len(broken)/2] ^= 0xff
	if _, err := migOpen(broken, []byte(migPass)); err == nil {
		t.Fatal("opened a broken file")
	}
	// ID 鯖では書き出さない
	t.Setenv("ID_SERVER", "true")
	if _, _, err := migRunT(t, ctx, "export", true, "", nil); !isRefused(err) {
		t.Fatalf("export on the ID server: %v", err)
	}

	// ---- ID 鯖：取り込む
	dbAuth = idDB
	t.Setenv("MFA_ENCRYPTION_KEY", migIDKey)
	idAdmin := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'ID の管理者', 'idadmin', $2, 'local', TRUE)`, idAdmin, testHash(t)); err != nil {
		t.Fatal(err)
	}
	// Google の確かめに使って消した人（deleted_data）は数えない（3-1）。一般の人が 1 人でもいれば止める
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, email, provider, provider_id, status) VALUES ($1, 'deleted:test', 'google', 'g-test', 'deleted_data')`, uuid.New()); err != nil {
		t.Fatal(err)
	}
	stray := newLocalUser(t, ctx, "試しの人")
	in := append([]byte(migPass+"\n"), file...)
	if _, _, err := migRunT(t, ctx, "import", false, "", in); !isRefused(err) {
		t.Fatalf("import into a non-empty DB: %v", err)
	}
	if _, err := dbAuth.Exec(ctx, "DELETE FROM users WHERE id = $1", stray); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ID_SERVER", "false")
	if _, _, err := migRunT(t, ctx, "import", false, "", in); !isRefused(err) {
		t.Fatalf("import on a work server: %v", err)
	}
	t.Setenv("ID_SERVER", "true")
	if _, _, err := migRunT(t, ctx, "import", false, "", append([]byte("wrong-passphrase-1\n"), file...)); !isRefused(err) {
		t.Fatalf("import with a wrong passphrase: %v", err)
	}
	core := newFakeCore(idNode)
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, maxAccts: 1 << 30, newDay: 1 << 30, sessMax: 24 * time.Hour,
		grace: 7 * 24 * time.Hour, cacheOK: time.Minute}
	resetPeersCache()
	_, msg, err = migRunT(t, ctx, "import", false, "", in)
	if err != nil {
		t.Fatalf("import: %v %s", err, msg)
	}
	if !strings.Contains(msg, "取り込みました：5 人（2 段階認証 1 人・仮パスワード 1 人）、予約 1 件") || !strings.Contains(msg, idNode) {
		t.Fatalf("import message: %s", msg)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users WHERE NOT is_admin AND status = 'active'"); n != 5 {
		t.Fatalf("active users on the ID server: %d", n)
	}
	var hash, idName, idStatus string
	if err := dbAuth.QueryRow(ctx, "SELECT password_hash, username, status FROM users WHERE id = $1", s.pend).Scan(&hash, &idName, &idStatus); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$2a$") || idName != "ｵｰﾅｰ" || idStatus != "active" {
		t.Fatalf("pending user on the ID server: %q %q", idName, idStatus)
	}
	if !mustChangePassword(ctx, s.pend) || mustChangePassword(ctx, s.taro) {
		t.Fatal("must_change not carried")
	}
	// 2 段階認証：ID 鯖の鍵で閉じ直してある。予備コードは 0 個でも、6 桁のコードで入れ、作り直せる（D-3）
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM auth_recovery_codes WHERE user_id = $1", s.taro); n != 0 {
		t.Fatalf("recovery codes carried: %d", n)
	}
	code := totpAt(s.secret, time.Now().Unix()/30)
	if ok, _, err := checkSecondFactor(ctx, s.taro, code); err != nil || !ok {
		t.Fatalf("totp on the ID server: %v %v", ok, err)
	}
	if codes, err := replaceRecoveryCodes(ctx, s.taro); err != nil || len(codes) == 0 {
		t.Fatalf("new recovery codes: %v", err)
	}
	t.Setenv("MFA_ENCRYPTION_KEY", migProdKey)
	if ok, _, _ := checkSecondFactor(ctx, s.taro, totpAt(s.secret, time.Now().Unix()/30+1)); ok {
		t.Fatal("the ID server's secret opens with the production key")
	}
	t.Setenv("MFA_ENCRYPTION_KEY", migIDKey)
	// 消した Google の人は運ばない（ID 鯖では同じ Google のアカウントで作り直せる。11 章の 3-2）
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users WHERE provider_id = 'g-deleted' OR id = $1", s.delG); n != 0 {
		t.Fatal("deleted Google user carried")
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM auth_retired_login_ids WHERE login_id = 'gone_user'"); n != 1 {
		t.Fatal("retired login IDs")
	}
	// 2 回目は止まる（空ではない）
	if _, _, err := migRunT(t, ctx, "import", false, "", in); !isRefused(err) {
		t.Fatalf("second import: %v", err)
	}

	// 取り消し（本番を戻したとき）：運んだ人だけ消え、管理者は残る。もう一度取り込める
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, 'peer')`, uuid.New(), s.taro); err != nil {
		t.Fatal(err)
	}
	// 登録を受け付け始めた ID 鯖・運んだ人のほかに一般ユーザーがいる ID 鯖では取り消さない（メンテナンスを解いたあと）
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "true")
	if _, _, err := migRunT(t, ctx, "unimport", false, "", in); !isRefused(err) {
		t.Fatalf("unimport while Google accounts are created: %v", err)
	}
	t.Setenv("GOOGLE_CREATE_ACCOUNTS", "false")
	t.Setenv("LOCAL_REGISTRATION_ENABLED", "true")
	if _, _, err := migRunT(t, ctx, "unimport", false, "", in); !isRefused(err) {
		t.Fatalf("unimport while registration is open: %v", err)
	}
	t.Setenv("LOCAL_REGISTRATION_ENABLED", "false")
	newcomer := newLocalUser(t, ctx, "あとから登録した人")
	if _, _, err := migRunT(t, ctx, "unimport", false, "", in); !isRefused(err) {
		t.Fatalf("unimport with a newcomer: %v", err)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users WHERE NOT is_admin AND status = 'active'"); n != 6 {
		t.Fatalf("refused unimport changed rows: %d", n)
	}
	if _, err := dbAuth.Exec(ctx, "DELETE FROM users WHERE id = $1", newcomer); err != nil {
		t.Fatal(err)
	}
	_, msg, err = migRunT(t, ctx, "unimport", false, "", in)
	if err != nil || !strings.Contains(msg, "取り込みを取り消しました：5 人の行を消し") {
		t.Fatalf("unimport: %v %s", err, msg)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users WHERE provider_id IS DISTINCT FROM 'g-test'"); n != 1 {
		t.Fatalf("users after unimport: %d", n)
	}
	for _, q := range []string{"SELECT count(*) FROM auth_mfa", "SELECT count(*) FROM auth_recovery_codes", "SELECT count(*) FROM auth_password_state", "SELECT count(*) FROM auth_aurora_grants"} {
		if n := scalar[int64](t, ctx, q); n != 0 {
			t.Errorf("after unimport %s: %d", q, n)
		}
	}
	if _, msg, err = migRunT(t, ctx, "import", false, "", in); err != nil {
		t.Fatalf("import after unimport: %v %s", err, msg)
	}
	t.Setenv("ID_SERVER", "false")
	if _, _, err := migRunT(t, ctx, "unimport", false, "", in); !isRefused(err) {
		t.Fatalf("unimport on a work server: %v", err)
	}
	t.Setenv("ID_SERVER", "true")

	// ぶつかったら全部戻す（ID 鯖の管理者が、運ぶ人と同じログイン ID）
	idDB2 := migTestPool(t, ctx)
	dbAuth = idDB2
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, password_hash, provider, is_admin) VALUES ($1, 'x', $2, $3, 'local', TRUE)`,
		uuid.New(), s.pendLogin, testHash(t)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := migRunT(t, ctx, "import", false, "", in); err == nil || isRefused(err) {
		t.Fatalf("conflict: %v", err)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users"); n != 1 {
		t.Fatalf("rows left after a conflict: %d", n)
	}

	// ---- 本番：書き換える
	dbAuth = prod
	t.Setenv("ID_SERVER", "false")
	t.Setenv("MFA_ENCRYPTION_KEY", migProdKey)
	resetAdminNamesCache()
	resetPeersCache()
	if _, _, err := migRunT(t, ctx, "rewrite", false, idNode, in); !isRefused(err) {
		t.Fatalf("rewrite without the ID server as a peer: %v", err)
	}
	core.mu.Lock()
	core.peers = []loginPeer{{NodeID: idNode, Name: "ID鯖", Online: true, RemoteLogin: true}}
	core.mu.Unlock()
	resetPeersCache()
	late := newLocalUser(t, ctx, "あとから来た人")
	if _, _, err := migRunT(t, ctx, "rewrite", false, idNode, in); !isRefused(err) {
		t.Fatalf("rewrite with a user added after export: %v", err)
	}
	if _, err := dbAuth.Exec(ctx, "DELETE FROM users WHERE id = $1", late); err != nil {
		t.Fatal(err)
	}
	if _, _, err := migRunT(t, ctx, "rewrite", false, "", in); !isRefused(err) {
		t.Fatal("rewrite without --id-node")
	}
	// 書き出したあとに戻したバックアップなどで残りの行が入っていれば、書き換えもわかる文で止める（何も変えない）
	leftover()
	if _, msg, err := migRunT(t, ctx, "rewrite", false, idNode, in); !isRefused(err) || !strings.Contains(err.Error(), "auth_aurora_account_homes") {
		t.Fatalf("rewrite with a leftover home row: %v %s", err, msg)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users WHERE provider = 'aurora'"); n != 0 {
		t.Fatalf("refused rewrite changed rows: %d", n)
	}
	clearLeftover()
	// 救済した人の行（auth_aurora_accounts）が戻っていても、書き換えは生の SQL エラーではなくわかる文で止める（PR #55 見直し）
	if _, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name) VALUES ($1, $2, $1, 'rescue-test')",
		s.taro, randomNodeID(t)); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := migRunT(t, ctx, "rewrite", false, idNode, in); !isRefused(err) || !strings.Contains(err.Error(), "救済したアカウント") {
		t.Fatalf("rewrite with a rescued row: %v %s", err, msg)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM users WHERE provider = 'aurora'"); n != 0 {
		t.Fatalf("refused rewrite changed rows: %d", n)
	}
	if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_accounts WHERE home_name = 'rescue-test'"); err != nil {
		t.Fatal(err)
	}
	_, msg, err = migRunT(t, ctx, "rewrite", false, idNode, in)
	if err != nil {
		t.Fatalf("rewrite: %v %s", err, msg)
	}
	if !strings.Contains(msg, "書き換えました：5 人を ID 鯖（ID鯖）にひもづけ、ログイン 1 件を切りました。") {
		t.Fatalf("rewrite message: %s", msg)
	}
	for id, want := range map[uuid.UUID]string{s.taro: "たろう", s.pend: "ｵｰﾅｰ@ID鯖", s.goog: "user_abcd1234"} {
		var p, pid, email, status, name string
		var ph *string
		if err := dbAuth.QueryRow(ctx, "SELECT provider, provider_id, email, status, username, password_hash FROM users WHERE id = $1", id).
			Scan(&p, &pid, &email, &status, &name, &ph); err != nil {
			t.Fatal(err)
		}
		if p != "aurora" || pid != idNode+":"+id.String() || email != pid || status != "active" || name != want || ph != nil {
			t.Errorf("rewritten %s: %s %s %s %q %v", id, p, pid, status, name, ph)
		}
	}
	if scalar[bool](t, ctx, "SELECT is_admin FROM users WHERE id = $1", s.admin) != true ||
		scalar[string](t, ctx, "SELECT provider FROM users WHERE id = $1", s.admin) != "local" {
		t.Fatal("admin changed")
	}
	for _, q := range []string{"SELECT count(*) FROM auth_mfa", "SELECT count(*) FROM auth_recovery_codes", "SELECT count(*) FROM auth_password_state",
		"SELECT count(*) FROM auth_sessions"} {
		if n := scalar[int64](t, ctx, q); n != 0 {
			t.Errorf("%s: %d", q, n)
		}
	}
	if ok, _ := redisClient.Exists(ctx, "blocklist:jti-taro").Result(); ok != 1 {
		t.Error("access token not blocklisted")
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM auth_retired_login_ids WHERE login_id = $1", s.taroLogin); n != 1 {
		t.Error("login ID not retired")
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM auth_aurora_accounts WHERE profile_name IS NOT NULL"); n != 5 {
		t.Errorf("profile names written: %d", n)
	}
	// 初めてのログインで作る行と同じ形（ID 鯖から初めて入った人を作って見比べる）
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idNode)
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	fresh := uuid.New()
	nu, err := findOrCreateAuroraAccount(ctx, bReq{Home: idNode, HomeName: "ID鯖"}, auroraAssertion{Iss: idNode, Sub: fresh.String(), Gid: uuid.NewString(), Name: "はじめて"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	shape := func(id uuid.UUID) string {
		return scalar[string](t, ctx, `SELECT concat_ws('|', u.provider, u.status, u.is_admin, u.password_hash IS NULL, u.google_name IS NULL,
			split_part(u.provider_id, ':', 1), h.home_node_id, h.home_name, h.state, h.display, h.added_by, h.home_note, h.kid, h.hid IS NULL,
			a.home_node_id, a.home_name, a.home_state, a.suspended_reason, h.home_user_id = a.home_user_id)
			FROM users u JOIN auth_aurora_account_homes h ON h.user_id = u.id JOIN auth_aurora_accounts a ON a.user_id = u.id WHERE u.id = $1`, id)
	}
	if a, b := shape(s.taro), shape(nu.ID); a != b {
		t.Fatalf("migrated rows differ from a first login:\n%s\n%s", a, b)
	}
	// 移した人は ID 鯖から入ると、同じアカウントに入る（新しく作らない）
	su, err := findOrCreateAuroraAccount(ctx, bReq{Home: idNode, HomeName: "ID鯖"}, auroraAssertion{Iss: idNode, Sub: s.taro.String(), Gid: uuid.NewString(), Name: "たろう"}, nil)
	if err != nil || su.ID != s.taro || su.Username != "たろう" {
		t.Fatalf("login of a migrated user: %+v %v", su, err)
	}
	// pending だった人も止める・救済の相手になる（3 回目 P-1）
	if p := rescueAccountProblem("aurora", false, scalar[string](t, ctx, "SELECT status FROM users WHERE id = $1", s.pend), "ok"); p != "" {
		t.Fatalf("pending user cannot be rescued: %s", p)
	}
	// 名前を合わせても変わらない（管理者と同じ名前の人は @ID鯖 のまま）
	if n := syncLinkedName(ctx, s.pend, idNode, "ｵｰﾅｰ", ""); n != "ｵｰﾅｰ@ID鯖" {
		t.Fatalf("sync of an admin-like name: %q", n)
	}
	if n := scalar[int64](t, ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'name_synced'"); n != 0 {
		t.Fatalf("names changed at the first check: %d", n)
	}
	// 2 回目はプロフィールの名前だけ（もう書き換え終わっている）。途中で落ちてプロフィールを書けなかった人を書き直す（3-7）
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_accounts SET profile_name = NULL WHERE user_id = $1", s.goog); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	_, msg, err = migRunT(t, ctx, "rewrite", false, idNode, in)
	if err != nil || !strings.Contains(msg, "もう書き換え終わっていました（5 人）") {
		t.Fatalf("second rewrite: %v %s", err, msg)
	}
	if d := calls.Load() - before; d != 1 {
		t.Fatalf("profile writes at the second rewrite: %d", d)
	}
}

// TestMigNameMarks：今の本番の名前に字形を選ぶ印（U+FE0E・U+FE0F）があれば黙って消し、絵文字どうしのつなぎは残す。
// ほかの見えない文字・点字の空白は消す（移したあとの名前は、ID 鯖の表示名の決まりに合う）。オーナーの決定・PR #53 再見直し。
func TestMigNameMarks(t *testing.T) {
	id := uuid.MustParse("01234567-89ab-7def-8123-456789abcdef")
	for in, want := range map[string]string{
		"❤\ufe0fたろう":         "❤たろう",
		"☺\ufe0e":            "☺",
		"❤\ufe0f\u200d🔥はなこ":  "❤\u200d🔥はなこ",
		"じ\u034fろう\u2800":    "じろう",
		"オー\u200dナー":         "オーナー",
		"\u2800\ufe0f\u3164": "user_89abcdef", // 空になれば最後の手
		strings.Repeat("あ", 28) + "🔥\ufe0f\u200d🔥": strings.Repeat("あ", 28) + "🔥", // 30 文字で切れてつなぎだけ残るときは落とす
	} {
		got, _ := migName(in, "", "login", id)
		if got != want {
			t.Errorf("migName(%q) = %q want %q", in, got, want)
		}
		if p := usernameProblem(got); p != "" {
			t.Errorf("migName(%q) = %q does not pass usernameProblem: %s", in, got, p)
		}
	}
	// 管理者の名前との比べも、消したあとの形で
	if got, _ := migName("オーナー\ufe0f", "", "login", id); nameKey(got) != nameKey("オーナー") {
		t.Errorf("admin comparison: %q", got)
	}
}
