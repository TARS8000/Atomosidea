package main

// 内部 API PUT /internal/users/:userId/username（救済で auth-service が呼ぶ。Docs/AuroraLoginMove.md 7.3）の試験。
// 行を書くところは PROFILE_TEST_PG（使い捨ての PostgreSQL の接続文字列）があるときだけ動く。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func internalRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/internal", internalAuthMiddleware())
	g.PUT("/users/:userId/username", setInternalUsernameHandler)
	g.POST("/users/names", internalUserNamesHandler)
	return r
}

func putUsername(r *gin.Engine, key, id string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/internal/users/"+id+"/username", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Internal-Key", key)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestInternalUsernameRejects(t *testing.T) {
	old := internalApiKey
	internalApiKey = "test-internal-key"
	defer func() { internalApiKey = old }()
	r := internalRouter()
	id := uuid.NewString()

	// 鍵が無い・違う：ほかの内部 API と同じく 403
	if w := putUsername(r, "", id, map[string]string{"username": "taro"}); w.Code != http.StatusForbidden {
		t.Errorf("no key: %d", w.Code)
	}
	if w := putUsername(r, "wrong", id, map[string]string{"username": "taro"}); w.Code != http.StatusForbidden {
		t.Errorf("wrong key: %d", w.Code)
	}
	// 形の違うもの（DB に触る前に断る）
	for name, body := range map[string]any{
		"at":        map[string]string{"username": "taro@A"},
		"fullwidth": map[string]string{"username": "taro＠A"},
		"empty":     map[string]string{"username": ""},
		"spaces":    map[string]string{"username": "   "},
		"too long":  map[string]string{"username": strings.Repeat("a", 256)},
		"no field":  map[string]string{},
	} {
		if w := putUsername(r, "test-internal-key", id, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := putUsername(r, "test-internal-key", "not-a-uuid", map[string]string{"username": "taro"}); w.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d", w.Code)
	}
}

func TestInternalUsernameWrites(t *testing.T) {
	dsn := os.Getenv("PROFILE_TEST_PG")
	if dsn == "" {
		t.Skip("PROFILE_TEST_PG is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema, err := os.ReadFile("../profile-db/init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(schema)); err != nil {
		t.Fatal(err)
	}
	oldDB, oldKey := db, internalApiKey
	db, internalApiKey = pool, "test-internal-key"
	defer func() { db, internalApiKey = oldDB, oldKey }()
	r := internalRouter()

	// 行が無ければ作る
	id := uuid.New()
	if w := putUsername(r, "test-internal-key", id.String(), map[string]string{"username": "たろう"}); w.Code != http.StatusNoContent {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	// あれば書き換える（ほかの列はそのまま）
	if _, err := pool.Exec(ctx, "UPDATE users SET bio = 'bio' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	if w := putUsername(r, "test-internal-key", id.String(), map[string]string{"username": "taro"}); w.Code != http.StatusNoContent {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	var name, bio string
	if err := pool.QueryRow(ctx, "SELECT username, bio FROM users WHERE id = $1", id).Scan(&name, &bio); err != nil || name != "taro" || bio != "bio" {
		t.Fatalf("row: %q %q %v", name, bio, err)
	}

	// 名前を聞く（D-2）：ある人だけ返る
	w := postNames(r, "test-internal-key", map[string]any{"ids": []string{id.String(), uuid.NewString()}})
	var got struct {
		Names map[string]string `json:"names"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil || len(got.Names) != 1 || got.Names[id.String()] != "taro" {
		t.Fatalf("names: %d %s", w.Code, w.Body)
	}
}

func postNames(r *gin.Engine, key string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/internal/users/names", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Internal-Key", key)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// 名前を聞く内部 API（D-2）：鍵が要る。形の違うものは DB に触る前に断る。
func TestInternalUserNamesRejects(t *testing.T) {
	old := internalApiKey
	internalApiKey = "test-internal-key"
	defer func() { internalApiKey = old }()
	r := internalRouter()
	if w := postNames(r, "", map[string]any{"ids": []string{}}); w.Code != http.StatusForbidden {
		t.Errorf("no key: %d", w.Code)
	}
	if w := postNames(r, "test-internal-key", map[string]any{"ids": []string{"x"}}); w.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d", w.Code)
	}
	many := make([]string, 201)
	for i := range many {
		many[i] = uuid.NewString()
	}
	if w := postNames(r, "test-internal-key", map[string]any{"ids": many}); w.Code != http.StatusBadRequest {
		t.Errorf("too many: %d", w.Code)
	}
	if w := postNames(r, "test-internal-key", map[string]any{"ids": []string{}}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"names":{}`) {
		t.Errorf("empty: %d %s", w.Code, w.Body)
	}
}

// 引っ越しの付け替え（Docs/AuroraLoginMove.md 4.8）：linked のときだけ「名前@鯖」（半角の @ がちょうど 1 つ）を認める。
func TestInternalUsernameLinked(t *testing.T) {
	for name, want := range map[string]bool{
		"taro@鯖C":  true,
		"taro@C@D": false,
		"@C":       false,
		"taro@":    false,
		"taro@ ":   false,
		"taro＠C":   false,
		"taro":     false,
		"たろう@鯖 C":  true,
	} {
		if got := internalUsernameOK(name, true); got != want {
			t.Errorf("linked %q: %v want %v", name, got, want)
		}
	}
	for name, want := range map[string]bool{"taro": true, "taro@C": false, "taro＠C": false} {
		if got := internalUsernameOK(name, false); got != want {
			t.Errorf("plain %q: %v want %v", name, got, want)
		}
	}
	old := internalApiKey
	internalApiKey = "test-internal-key"
	defer func() { internalApiKey = old }()
	r := internalRouter()
	// linked でない「@」は断る（DB に触る前）
	if w := putUsername(r, "test-internal-key", uuid.NewString(), map[string]any{"username": "taro@C@D", "linked": true}); w.Code != http.StatusBadRequest {
		t.Errorf("two @: %d", w.Code)
	}
}
