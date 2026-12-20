package main

// バックアップの記録（backup.go。Docs/AuroraLoginMove.md 3.6・3.7）の試験。
// TestBackupRequiredForApprove は AURORA_TEST_PG・AURORA_TEST_REDIS があるときだけ動く。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestComputeBackupState(t *testing.T) {
	t.Setenv("BACKUP_WARN_DAYS", "2")
	t.Setenv("BACKUP_ALERT_DAYS", "7")
	t.Setenv("BACKUP_CHECK_DAYS", "90")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	yes, no := true, false
	row := func(daysAgo int, node, kid string) *backupRow {
		return &backupRow{At: now.Add(-time.Duration(daysAgo)*24*time.Hour - time.Hour), NodeID: node, Kid: kid, Scope: "keys"}
	}
	codes := func(st backupState) string {
		var s []string
		for _, n := range st.Notices {
			s = append(s, n.Code+":"+n.Level)
		}
		return strings.Join(s, ",")
	}
	cases := []struct {
		name      string
		last      *backupRow
		check     *backupRow
		currentOK *bool
		home      bool
		want      string
		warn      string
		blocks    bool
	}{
		{"none home", nil, nil, nil, true, "none:alert", "alert", true},
		{"none not home", nil, nil, nil, false, "none:alert", "alert", false},
		{"fresh and checked", row(0, "n", "k"), row(10, "n", "k"), &yes, true, "", "", false},
		{"key changed", row(0, "old", "k"), row(10, "old", "k"), &no, true, "key_changed:alert", "alert", true},
		{"older backup has current keys", row(0, "other", "k"), row(10, "n", "k"), &yes, true, "", "", false},
		{"2 days old is warn", row(2, "n", "k"), row(10, "n", "k"), &yes, true, "old:warn", "warn", false},
		{"7 days old is alert but does not block", row(7, "n", "k"), row(10, "n", "k"), &yes, true, "old:alert", "alert", false},
		{"never checked", row(0, "n", "k"), nil, &yes, true, "no_check:warn", "warn", false},
		{"check too old", row(0, "n", "k"), row(91, "n", "k"), &yes, true, "no_check:warn", "warn", false},
		{"core unreachable", row(0, "n", "k"), row(1, "n", "k"), nil, true, "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := computeBackupState(c.last, c.check, c.currentOK, "n", "k", c.home, now)
			if got := codes(st); got != c.want {
				t.Errorf("notices = %q, want %q", got, c.want)
			}
			if st.Warn != c.warn {
				t.Errorf("warn = %q, want %q", st.Warn, c.warn)
			}
			if st.BlocksApprove != c.blocks {
				t.Errorf("blocks = %v, want %v", st.BlocksApprove, c.blocks)
			}
		})
	}
	// 鍵の比べ：最後のバックアップの鍵と今の鍵
	st := computeBackupState(row(0, "old", "k"), nil, &no, "n", "k", true, now)
	if st.LastNodeIDOK == nil || *st.LastNodeIDOK || st.LastKidOK == nil || !*st.LastKidOK {
		t.Errorf("last_node_id_ok=%v last_kid_ok=%v", st.LastNodeIDOK, st.LastKidOK)
	}
	// 鍵が分からない（Aurora-Link を使っていない）なら null
	st = computeBackupState(row(0, "", ""), nil, nil, "", "", false, now)
	if st.LastNodeIDOK != nil || st.LastKidOK != nil {
		t.Error("node/kid ok should be null when the current keys are unknown")
	}
}

// fakeCorePeers は core の GET /auth/v1/login/peers の代わり（自分のノード ID だけ返す）。
func fakeCorePeers(self string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/login/peers") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"self": self, "peers": []any{}})
	})
}

// TestBackupRequiredForApprove：今の鍵の入ったバックアップが無ければ、ほかの鯖へのログインを許可できない（3.7）。
// 古いだけなら止めない。管理者の API は状態を返す。
func TestBackupRequiredForApprove(t *testing.T) {
	ctx := testDB(t)
	gin.SetMode(gin.TestMode)
	const self = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	srv := httptest.NewServer(fakeCorePeers(self))
	defer srv.Close()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	aurora = auroraConfig{enabled: true, authKey: strings.Repeat("s", 40), coreURL: srv.URL, signKey: priv,
		codeFailUser: 5, codeFailSite: 50}
	peersCache.Lock()
	peersCache.at = time.Time{}
	peersCache.Unlock()
	kid := kidOf(aurora.pub())
	if _, err := dbAuth.Exec(ctx, "DELETE FROM site_backups"); err != nil {
		t.Fatal(err)
	}

	userID, adminID := uuid.New(), uuid.New()
	if _, err := dbAuth.Exec(ctx, `INSERT INTO users (id, username, email, provider) VALUES ($1, 'taro', $2, 'local'), ($3, 'admin', $4, 'local')`,
		userID, userID.String()+"@x", adminID, adminID.String()+"@x"); err != nil {
		t.Fatal(err)
	}
	if _, err := dbAuth.Exec(ctx, `UPDATE users SET is_admin = TRUE WHERE id = $1`, adminID); err != nil {
		t.Fatal(err)
	}

	call := func(h gin.HandlerFunc, who uuid.UUID, method string, body any) *httptest.ResponseRecorder {
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, "/", bytes.NewReader(b))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("userUUID", who)
		h(c)
		return w
	}
	lookup := func() *httptest.ResponseRecorder {
		return call(approveLookupHandler, userID, http.MethodPost, map[string]string{"code": "KDPF-7QXM"})
	}
	errCode := func(w *httptest.ResponseRecorder) string {
		var v struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return v.Code
	}
	addRow := func(kind, node, k string, ago time.Duration) {
		if _, err := dbAuth.Exec(ctx, `INSERT INTO site_backups (at, kind, node_id, login_kid) VALUES ($1, $2, $3, $4)`,
			time.Now().Add(-ago), kind, node, k); err != nil {
			t.Fatal(err)
		}
	}
	state := func() backupState {
		w := call(adminBackupHandler, adminID, http.MethodGet, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("admin backup: %d %s", w.Code, w.Body)
		}
		var st backupState
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// 1 行も無い：403 backup_required。コードの間違いとしては数えない
	w := lookup()
	if w.Code != http.StatusForbidden || errCode(w) != "backup_required" {
		t.Fatalf("no backup: %d %s", w.Code, w.Body)
	}
	if n, _ := redisClient.Get(ctx, aCodeFailKey(userID.String())).Int(); n != 0 {
		t.Errorf("code failures counted while backup is missing: %d", n)
	}
	if st := state(); st.Warn != "alert" || !st.BlocksApprove || st.LastAt != nil || st.NodeID != self || st.Kid != kid {
		t.Errorf("state with no backup = %+v", st)
	}
	// 一般ユーザーは管理者の API を使えない
	if w := call(adminBackupHandler, userID, http.MethodGet, nil); w.Code != http.StatusForbidden {
		t.Errorf("admin backup by a normal user: %d", w.Code)
	}

	// 別の鍵・別のノード ID のバックアップと、確かめただけ（check）の行では通らない
	addRow("backup", self, "0000000000000000", 0)
	addRow("backup", "cccccccccccccccccccccccccccccccc", kid, 0)
	addRow("check", self, kid, 0)
	if w := lookup(); w.Code != http.StatusForbidden || errCode(w) != "backup_required" {
		t.Fatalf("other keys only: %d %s", w.Code, w.Body)
	}
	if st := state(); st.CurrentOK == nil || *st.CurrentOK || !st.BlocksApprove {
		t.Errorf("state with other keys = %+v", st)
	}

	// 今の鍵の入ったバックアップ（30 日前で古い）があれば、確かめを通ってコードを引きに行く（ここでは要求が無いので 404）
	addRow("backup", self, kid, 30*24*time.Hour)
	if w := lookup(); w.Code != http.StatusNotFound {
		t.Fatalf("with an old current backup: %d %s", w.Code, w.Body)
	}
	st := state()
	if st.CurrentOK == nil || !*st.CurrentOK || st.BlocksApprove {
		t.Errorf("state with a current backup = %+v", st)
	}
	// 最後のバックアップ（いちばん新しい行）は別の鍵なので、知らせは「鍵が違う」でなく、最後の行の比べで分かる
	if st.LastNodeIDOK == nil || st.LastKidOK == nil {
		t.Errorf("last ok flags missing: %+v", st)
	}
	if st.LastCheckAt == nil {
		t.Error("last_check_at missing")
	}
}
