package core

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAuthKey = "auth-key-0123456789abcdef0123456789abcdef"

// 共通ログインの中継：相手からの依頼（export）は auth-service に鍵と相手のノード ID を付けて渡し、auth-service の
// 応答は決まりの形だけを返す。auth-service からの依頼（AuthHandler）は AURORA_AUTH_KEY が要り、edge に渡す。
func TestLoginRelayThroughCore(t *testing.T) {
	var mu sync.Mutex
	var authGot, edgeGot struct{ method, path, key, peer, body string }
	authResp := `{"state":"pending"}`
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		authGot.method, authGot.path, authGot.key, authGot.peer, authGot.body = r.Method, r.URL.Path, r.Header.Get(headerAuthKey), r.Header.Get(headerPeer), string(b)
		resp := authResp
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		fmt.Fprint(w, resp)
	}))
	defer auth.Close()
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		edgeGot.method, edgeGot.path, edgeGot.key, edgeGot.body = r.Method, r.URL.Path, r.Header.Get(headerInternalKey), string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"active":true}`)
	}))
	defer edge.Close()
	key := strings.Repeat("k", 40)
	if _, err := New(Config{InternalKey: key, EdgeURL: edge.URL, AuthURL: auth.URL, AuthKey: key}); err == nil {
		t.Fatal("AURORA_AUTH_KEY equal to AURORA_LINK_KEY must be refused")
	}
	s, err := New(Config{InternalKey: key, EdgeURL: edge.URL, AuthURL: auth.URL, AuthKey: testAuthKey})
	if err != nil {
		t.Fatal(err)
	}
	peer := strings.Repeat("a", 32)
	body := fmt.Sprintf(`{"v":1,"rid":"0f0e0d0c-0b0a-4908-8706-050403020100","code_hash":%q,"exp":%d}`, strings.Repeat("ab", 32), time.Now().Unix()+300)
	req := httptest.NewRequest("POST", "/export/v1/login/requests", strings.NewReader(body))
	req.Header.Set(headerInternalKey, key)
	req.Header.Set(headerPeer, peer)
	rec := httptest.NewRecorder()
	s.ExportHandler().ServeHTTP(rec, req)
	if rec.Code != 201 || rec.Body.String() != `{"state":"pending"}` {
		t.Fatalf("export: %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	if authGot.method != "POST" || authGot.path != "/aurora/v1/peer/login/requests" || authGot.key != testAuthKey || authGot.peer != peer || authGot.body != body {
		t.Fatalf("auth got %+v", authGot)
	}
	authResp = `{"state":"pending","user":"secret"}`
	mu.Unlock()
	req = httptest.NewRequest("POST", "/export/v1/login/requests", strings.NewReader(body))
	req.Header.Set(headerInternalKey, key)
	req.Header.Set(headerPeer, peer)
	rec = httptest.NewRecorder()
	s.ExportHandler().ServeHTTP(rec, req)
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("bad auth response passed: %d %s", rec.Code, rec.Body)
	}

	// auth-service からの依頼は鍵が要る
	h := s.AuthHandler()
	path := "/auth/v1/login/" + peer + "/grants/0f0e0d0c-0b0a-4908-8706-050403020100"
	for _, k := range []string{"", key, testAuthKey + "x"} {
		req := httptest.NewRequest("GET", path, nil)
		if k != "" {
			req.Header.Set(headerAuthKey, k)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("key %q: %d", k, rec.Code)
		}
	}
	req = httptest.NewRequest("GET", path, nil)
	req.Header.Set(headerAuthKey, testAuthKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != `{"active":true}` {
		t.Fatalf("auth relay: %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	if edgeGot.method != "GET" || edgeGot.path != "/internal/v1/login/"+peer+"/grants/0f0e0d0c-0b0a-4908-8706-050403020100" || edgeGot.key != key {
		t.Fatalf("edge got %+v", edgeGot)
	}
	mu.Unlock()
	for _, p := range []string{"/auth/v1/login/" + peer + "/users", "/auth/v1/other", "/auth/v1/login/x/key"} {
		req := httptest.NewRequest("GET", p, nil)
		req.Header.Set(headerAuthKey, testAuthKey)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 404 {
			t.Fatalf("%s: %d", p, rec.Code)
		}
	}
}
