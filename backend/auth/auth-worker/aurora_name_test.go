package main

// 共通ログインの表示名の試験（Docs/AuroraLoginIdServer.md 1.6・D-2・11 章の 2-1。段階 I3）。
// DB を使うものは AURORA_TEST_PG・AURORA_TEST_REDIS があるときだけ動く。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestNameKeyAndPlain(t *testing.T) {
	for _, c := range []struct{ a, b string }{
		{"Owner", "owner"}, {"ｏｗｎｅｒ", "OWNER"}, {" オーナー ", "オーナー"}, {"オー ナー", "オーナー"}, {"ｵｰﾅｰ", "オーナー"},
	} {
		if nameKey(c.a) != nameKey(c.b) {
			t.Errorf("nameKey(%q) != nameKey(%q)", c.a, c.b)
		}
	}
	// 見えない文字（字形を選ぶ文字・CGJ・ハングルの埋め字・ゼロ幅）は比べで消える（古い名前や Google の名前に入っていても）
	for _, v := range []string{"オーナー\ufe0f", "オー\u034fナー", "オーナー\U000E0100", "\u3164オーナー", "オーナー\uffa0", "\u115fオー\u1160ナー", "オー\u200dナー", "オーナー\u180b", "\u2800オーナー", "オー\u2800ナー"} {
		if nameKey(v) != nameKey("オーナー") {
			t.Errorf("nameKey(%q) != nameKey(オーナー)", v)
		}
		if usernameProblem(v) == "" {
			t.Errorf("usernameProblem(%q) accepted", v)
		}
		if got := plainDisplayName(v); got != "オーナー" {
			t.Errorf("plainDisplayName(%q) = %q", v, got)
		}
	}
	// 埋め字だけの名前は空に見えるので、使えず、整えると user になる
	if usernameProblem("\u3164") == "" || plainDisplayName("\u3164\ufe0f") != "user" {
		t.Error("filler-only name")
	}
	if usernameProblem("❤たろう") != "" { // 字形を選ぶ文字の無い絵文字は今のまま使える
		t.Error("plain emoji rejected")
	}
	// 点字の空白 U+2800 だけの名前も空に見えるので使えない（PR #53 再見直し）
	if usernameProblem("\u2800") == "" || usernameProblem("たろう\u2800") == "" || plainDisplayName("\u2800") != "user" {
		t.Error("braille blank")
	}
	// 絵文字に付く字形を選ぶ印（U+FE0E・U+FE0F）は断らずに黙って消す（オーナーの決定）
	for in, want := range map[string]string{"❤\ufe0fたろう": "❤たろう", " ☺\ufe0e ": "☺", "\ufe0f": ""} {
		got := stripEmojiSelectors(in)
		if got != want || (want != "" && usernameProblem(got) != "") {
			t.Errorf("stripEmojiSelectors(%q) = %q (problem %q)", in, got, usernameProblem(got))
		}
	}
	// 消したあとの形で管理者の名前と比べる
	if nameKey(stripEmojiSelectors("❤\ufe0fオーナー")) != nameKey("❤オーナー") || nameKey("❤\ufe0fオーナー") != nameKey("❤オーナー") {
		t.Error("selector not folded in the comparison")
	}
	// 絵文字どうしのつなぎ U+200D は使える・残す。絵文字でない文字のあいだのつなぎは断る・消す
	fire := stripEmojiSelectors("❤\ufe0f\u200d🔥")
	if fire != "❤\u200d🔥" || usernameProblem(fire) != "" || usernameProblem("👨\u200d👩\u200d👧") != "" {
		t.Errorf("emoji ZWJ sequence rejected: %q %q", fire, usernameProblem(fire))
	}
	if got := cleanDisplayText("❤\ufe0f\u200d🔥\u200dあ", 30); got != "❤\u200d🔥あ" {
		t.Errorf("cleanDisplayText keeps/drops ZWJ: %q", got)
	}
	for _, bad := range []string{"\u200d❤", "❤\u200d", "あ\u200d❤", "\u200d"} {
		if usernameProblem(bad) == "" {
			t.Errorf("usernameProblem(%q) accepted", bad)
		}
	}
	// 30 文字で切ってつなぎだけが最後に残るときは落とす（字形を選ぶ印は数えない）。切ったあとも表示名の決まりに合う
	for _, in := range []string{strings.Repeat("あ", 29) + "🔥\u200d🔥", strings.Repeat("あ", 28) + "🔥\ufe0f\u200d🔥", strings.Repeat("あ", 29) + "👨\u200d👩\u200d👧"} {
		got := cleanDisplayText(in, displayUserNameRunes)
		if strings.HasSuffix(got, "\u200d") || usernameProblem(got) != "" || plainDisplayName(in) != got {
			t.Errorf("cleanDisplayText(%q) = %q (problem %q)", in, got, usernameProblem(got))
		}
	}
	if got := cleanDisplayText(strings.Repeat("あ", 27)+"👨\u200d👩\u200d👧", displayUserNameRunes); got != strings.Repeat("あ", 27)+"👨\u200d👩" {
		t.Errorf("cut in the middle of a sequence: %q", got)
	}
	if nameKey("❤\u200d🔥") != nameKey("❤🔥") {
		t.Error("ZWJ not folded in the comparison")
	}
	if nameKey("owner") == nameKey("оwner") { // キリル文字の о は比べでは防がない（札で見分ける）
		t.Error("cyrillic folded")
	}
	for in, want := range map[string]string{"taro@よその鯖": "taroよその鯖", "＠taro": "taro", "  ": "user", "a\u200bb": "ab"} {
		if got := plainDisplayName(in); got != want {
			t.Errorf("plainDisplayName(%q) = %q want %q", in, got, want)
		}
	}
}

// fakeProfileNames は profile-service の POST /internal/users/names の代わり（fail なら 503）。
func fakeProfileNames(t *testing.T, names map[string]string, fail *atomic.Bool, calls *atomic.Int32) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/users/names":
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			out := map[string]string{}
			for _, id := range req.IDs {
				if n, ok := names[id]; ok {
					out[id] = n
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"names": out})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/username"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	old := profileServiceURL
	profileServiceURL = srv.URL
	t.Cleanup(func() { profileServiceURL = old })
}

// TestLinkedNameRules：@ID鯖 を付けないのは admin_only の鯖で、表示のホームが既定のホームのときだけ。
// 管理者と同じ名前（profile_db の名前でも、そろえて同じでも）なら付けたまま。管理者の名前を読めなければ付けたまま。
func TestLinkedNameRules(t *testing.T) {
	ctx := testDB(t)
	resetAdminNamesCache()
	idHome, other := randomNodeID(t), randomNodeID(t)
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idHome)
	admin := newLocalUser(t, ctx, "登録のときの名前"+uuid.NewString()[:4])
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", admin); err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	var calls atomic.Int32
	fakeProfileNames(t, map[string]string{admin.String(): "オーナー本人"}, &fail, &calls)

	t.Setenv("LOCAL_LOGIN_MODE", "all")
	if got := linkedName(ctx, "たろう", idHome, "ID鯖"); got != "たろう@ID鯖" {
		t.Fatalf("all mode: %q", got)
	}
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	if got := linkedName(ctx, "たろう", idHome, "ID鯖"); got != "たろう" {
		t.Fatalf("admin_only, default home: %q", got)
	}
	if got := linkedName(ctx, "たろう@よその鯖", idHome, "ID鯖"); got != "たろうよその鯖" {
		t.Fatalf("@ must be removed: %q", got)
	}
	if got := linkedName(ctx, "たろう", other, "ともだちの鯖"); got != "たろう@ともだちの鯖" {
		t.Fatalf("admin_only, another home: %q", got)
	}
	// 管理者の profile_db の名前と同じ（そろえて同じ）なら付けたまま（D-2）
	for _, n := range []string{"オーナー本人", " オーナー 本人 "} {
		if got := linkedName(ctx, n, idHome, "ID鯖"); got != plainDisplayName(n)+"@ID鯖" {
			t.Fatalf("admin name %q: %q", n, got)
		}
	}
	// 管理者が名前を替えた・増えた：覚えている 30 秒のあとは新しい名前で比べる
	resetAdminNamesCache()
	fakeProfileNames(t, map[string]string{admin.String(): "新しい名前"}, &fail, &calls)
	if got := linkedName(ctx, "オーナー本人", idHome, "ID鯖"); got != "オーナー本人" {
		t.Fatalf("old admin name after the admin renamed: %q", got)
	}
	if got := linkedName(ctx, "新しい名前", idHome, "ID鯖"); got != "新しい名前@ID鯖" {
		t.Fatalf("new admin name: %q", got)
	}
	// 管理者の名前を読めなければ、付けたまま（閉じる側）
	resetAdminNamesCache()
	fail.Store(true)
	if got := linkedName(ctx, "たろう", idHome, "ID鯖"); got != "たろう@ID鯖" {
		t.Fatalf("profile-service down: %q", got)
	}
	fail.Store(false)
	resetAdminNamesCache()
}

// newLinked は ID 鯖（home）のひもづいたアカウント（表示のホームは home）を作る。
func newLinked(t *testing.T, ctx context.Context, home, name string) rescueFixture {
	t.Helper()
	f := newAuroraAccount(t, ctx, home, name)
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_account_homes SET home_name = 'ID鯖', display = TRUE WHERE user_id = $1", f.userID); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestSyncLinkedName：ログイン・確かめのたびに合わせる。ホームの名前は控え、name の無い古いホームでも作り直す。
// profile_db に書けるまでやり直す（2-1）。表示のホームでないホームの名前では替えない。
func TestSyncLinkedName(t *testing.T) {
	ctx := testDB(t)
	resetAdminNamesCache()
	resetPeersCache()
	aurora = auroraConfig{enabled: true, coreURL: "http://127.0.0.1:1"}
	idHome := randomNodeID(t)
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idHome)
	t.Setenv("LOCAL_LOGIN_MODE", "all")
	var fail atomic.Bool
	var calls atomic.Int32
	fakeProfileNames(t, map[string]string{}, &fail, &calls)
	f := newLinked(t, ctx, idHome, "たろう@ID鯖")
	name := func() string { return scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", f.userID) }
	synced := func() *string {
		var s *string
		_ = dbAuth.QueryRow(ctx, "SELECT profile_name FROM auth_aurora_accounts WHERE user_id = $1", f.userID).Scan(&s)
		return s
	}

	// 古いホーム（name 無し）で、まだ名前を控えていない：何もしない
	if got := syncLinkedName(ctx, f.userID, idHome, "", ""); got != "" || name() != "たろう@ID鯖" {
		t.Fatalf("no name yet: %q %q", got, name())
	}
	// ID 鯖で名前を替えた（確かめの応答の name）：all の鯖では @ID鯖 を付けたまま
	fail.Store(true) // profile-service が落ちている
	if got := syncLinkedName(ctx, f.userID, idHome, "たろう2", ""); got != "たろう2@ID鯖" || name() != "たろう2@ID鯖" {
		t.Fatalf("renamed at home: %q %q", got, name())
	}
	if s := synced(); s != nil {
		t.Fatalf("profile name marked although profile-service was down: %v", *s)
	}
	// 次の確かめで profile_db に書ける（名前は変わっていなくても、印が無いのでやり直す。2-1）
	fail.Store(false)
	before := calls.Load()
	syncLinkedName(ctx, f.userID, idHome, "たろう2", "")
	if s := synced(); s == nil || *s != "たろう2@ID鯖" || calls.Load() == before {
		t.Fatalf("profile retry: %v", s)
	}
	// 書けたあとは呼ばない
	before = calls.Load()
	syncLinkedName(ctx, f.userID, idHome, "たろう2", "")
	if calls.Load() != before {
		t.Fatal("profile called again although already synced")
	}
	// admin_only に替えた：name の無い古いホームの確かめでも、控えた名前で「付けない」に作り直す
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	if got := syncLinkedName(ctx, f.userID, idHome, "", ""); got != "たろう2" || name() != "たろう2" {
		t.Fatalf("mode switched: %q %q", got, name())
	}
	if s := synced(); s == nil || *s != "たろう2" {
		t.Fatalf("profile after mode switch: %v", s)
	}
	if n := scalar[int](t, ctx, "SELECT count(*) FROM auth_aurora_audit WHERE kind = 'name_synced' AND user_id = $1", f.userID); n != 2 {
		t.Fatalf("name_synced events: %d", n)
	}
	// 既定のホームを替えた：次の確かめで @ を付け直す
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", randomNodeID(t))
	if got := syncLinkedName(ctx, f.userID, idHome, "", ""); got != "たろう2@ID鯖" {
		t.Fatalf("default home changed: %q", got)
	}
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idHome)
	if got := syncLinkedName(ctx, f.userID, idHome, "", ""); got != "たろう2" {
		t.Fatalf("default home back: %q", got)
	}

	// 表示のホームでないホーム（2 つ目のホーム）の名前では替えない（控えるだけ）
	second := randomNodeID(t)
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display)
		VALUES ($1, $2, $3, 'よその鯖', 'ok', FALSE)`, second, uuid.New(), f.userID); err != nil {
		t.Fatal(err)
	}
	if got := syncLinkedName(ctx, f.userID, second, "別の名前", ""); got != "" || name() != "たろう2" {
		t.Fatalf("non-display home renamed: %q %q", got, name())
	}
	if s := scalar[string](t, ctx, "SELECT home_display_name FROM auth_aurora_account_homes WHERE home_node_id = $1", second); s != "別の名前" {
		t.Fatalf("non-display home name not kept: %q", s)
	}
	// 管理者・救済した人（provider local）の名前は替えない
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET provider = 'local' WHERE id = $1", f.userID); err != nil {
		t.Fatal(err)
	}
	syncLinkedName(ctx, f.userID, idHome, "たろう3", "")
	if name() != "たろう2" {
		t.Fatalf("rescued account renamed: %q", name())
	}
}

// TestGrantVerifySyncsName（鯖B）：許可の確かめの応答の name で、表示名を合わせる。name の無い古いホームでも落ちない。
func TestGrantVerifySyncsName(t *testing.T) {
	ctx := testDB(t)
	resetAdminNamesCache()
	idHome := randomNodeID(t)
	t.Setenv("AURORA_LOGIN_DEFAULT_HOME", idHome)
	t.Setenv("LOCAL_LOGIN_MODE", "admin_only")
	var fail atomic.Bool
	var calls atomic.Int32
	fakeProfileNames(t, map[string]string{}, &fail, &calls)
	f := newLinked(t, ctx, idHome, "たろう@ID鯖")
	core := newFakeCore(randomNodeID(t), loginPeer{NodeID: idHome, Name: "ID鯖", Online: true, RemoteLogin: true})
	srv := httptest.NewServer(core)
	defer srv.Close()
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, grace: 7 * 24 * time.Hour, cacheOK: time.Minute}
	resetPeersCache()
	g := uuid.New()
	sid, _ := f.addSession(&g)
	// 古いホーム：name が無い（控えも無いので替えない）
	core.set("GET "+idHome+"/grants/"+g.String(), 200, `{"active":true}`)
	if v, err := auroraRefreshVerdict(ctx, sid); err != nil || v.revoke != "" {
		t.Fatalf("old home: %+v %v", v, err)
	}
	if n := scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", f.userID); n != "たろう@ID鯖" {
		t.Fatalf("renamed without a name: %q", n)
	}
	// 新しいホーム：name で合わせる（admin_only・既定のホームなので @ID鯖 を付けない）
	redisClient.Del(ctx, bGrantOKKey(g.String()))
	core.set("GET "+idHome+"/grants/"+g.String(), 200, `{"active":true,"name":"たろう（新）"}`)
	if v, err := auroraRefreshVerdict(ctx, sid); err != nil || v.revoke != "" {
		t.Fatalf("new home: %+v %v", v, err)
	}
	if n := scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", f.userID); n != "たろう（新）" {
		t.Fatalf("name after the check: %q", n)
	}
}

// TestGrantStatusName（鯖A）：許可の確かめの応答に今の表示名。無効な許可には付けない。
func TestGrantStatusName(t *testing.T) {
	ctx := testDB(t)
	b := randomNodeID(t)
	x := newLocalUser(t, ctx, "はなこ")
	gid := uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, $3)`, gid, x, b); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_site_closing"); err != nil {
		t.Fatal(err)
	}
	if st, m := callPeer(peerGrantStatus, b, "gid", gid.String()); st != 200 || m["active"] != true || m["name"] != "はなこ" {
		t.Fatalf("grant: %d %v", st, m)
	}
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET username = 'はなこ2' WHERE id = $1", x); err != nil {
		t.Fatal(err)
	}
	if _, m := callPeer(peerGrantStatus, b, "gid", gid.String()); m["name"] != "はなこ2" {
		t.Fatalf("renamed: %v", m)
	}
	if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_grants SET revoked_at = now() WHERE id = $1", gid); err != nil {
		t.Fatal(err)
	}
	if _, m := callPeer(peerGrantStatus, b, "gid", gid.String()); m["active"] != false || m["name"] != nil {
		t.Fatalf("revoked: %v", m)
	}
}

// TestDisplayNameHandler：ID 鯖だけで表示名を変えられる。「@」・31 文字・見えない文字は断る。
func TestDisplayNameHandler(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	x := newLocalUser(t, ctx, "じろう")
	put := func(name string) *httptest.ResponseRecorder {
		return callH(displayNameHandler, x, map[string]string{"name": name})
	}
	t.Setenv("ID_SERVER", "")
	if w := put("じろう2"); w.Code != http.StatusForbidden {
		t.Fatalf("work server: %d", w.Code)
	}
	t.Setenv("ID_SERVER", "true")
	for _, bad := range []string{"", "a@b", "a＠b", strings.Repeat("あ", 31), "a\u202eb"} {
		if w := put(bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", bad, w.Code, w.Body)
		}
	}
	// 字形を選ぶ印は黙って消して通す。ほかの見えない文字・点字の空白は断る
	if w := put("❤\ufe0fじろう"); w.Code != http.StatusOK || scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", x) != "❤じろう" {
		t.Fatalf("emoji selector: %d %s", w.Code, w.Body)
	}
	for _, bad := range []string{"じ\u034fろう", "\u3164", "\u2800", "\ufe0f"} {
		if w := put(bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s", bad, w.Code, w.Body)
		}
	}
	if w := put(" じろう2 "); w.Code != http.StatusOK {
		t.Fatalf("ok: %d %s", w.Code, w.Body)
	}
	if n := scalar[string](t, ctx, "SELECT username FROM users WHERE id = $1", x); n != "じろう2" {
		t.Fatalf("username: %q", n)
	}
}

// TestAdminIDsHandler：管理者の ID（札。D-2）。止めた管理者・一般の人は出さない。
func TestAdminIDsHandler(t *testing.T) {
	ctx := testDB(t)
	a := newLocalUser(t, ctx, "管理者A")
	plain := newLocalUser(t, ctx, "一般")
	if _, err := dbAuth.Exec(ctx, "UPDATE users SET is_admin = TRUE WHERE id = $1", a); err != nil {
		t.Fatal(err)
	}
	w := callH(adminIDsHandler, uuid.Nil, nil)
	var got struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	has := map[string]bool{}
	for _, id := range got.IDs {
		has[id] = true
	}
	if !has[a.String()] || has[plain.String()] {
		t.Fatalf("ids: %v", got.IDs)
	}
}
