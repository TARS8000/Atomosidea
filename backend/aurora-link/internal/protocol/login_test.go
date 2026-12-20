package protocol

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseLoginPath(t *testing.T) {
	rid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	ok := map[string]LoginRoute{
		"login/key":             {Kind: LoginKey},
		"login/requests":        {Kind: LoginRequests},
		"login/requests/" + rid: {Kind: LoginRequest, ID: rid},
		"login/grants/" + rid:   {Kind: LoginGrant, ID: rid},
		"login/sessions":        {Kind: LoginSessions},
	}
	for p, want := range ok {
		got, ok := ParseLoginPath(p)
		if !ok || got != want || got.Rest() != p {
			t.Fatalf("%s: %+v %v", p, got, ok)
		}
	}
	for _, p := range []string{"login/", "login/keys", "login/requests/", "login/requests/" + strings.ToUpper(rid),
		"login/requests/" + rid + "/x", "login/grants/../key", "login/key?x", "login/requests/%30", "videos"} {
		if _, ok := ParseLoginPath(p); ok {
			t.Fatalf("%s should fail", p)
		}
	}
	r, _ := ParseLoginPath("login/requests/" + rid)
	if !r.Allows("GET") || !r.Allows("DELETE") || r.Allows("POST") {
		t.Fatal("request methods")
	}
	r, _ = ParseLoginPath("login/sessions")
	if !r.Allows("DELETE") || r.Allows("GET") || r.Allows("POST") || r.AllowHeader() != "DELETE" {
		t.Fatal("sessions methods")
	}
	if _, ok := ParseLoginPath("login/sessions/x"); ok {
		t.Fatal("login/sessions/x should fail")
	}
}

func TestDecodeLoginRequest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := func(exp int64) string {
		return fmt.Sprintf(`{"v":1,"rid":"0f0e0d0c-0b0a-4908-8706-050403020100","code_hash":%q,"exp":%d}`, strings.Repeat("0a", 32), exp)
	}
	if _, err := DecodeLoginRequest([]byte(good(now.Unix()+600)), now); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{
		good(now.Unix()), // 期限切れ
		good(now.Add(MaxLoginRequestTTL).Unix() + 1), // 先すぎる
		strings.Replace(good(now.Unix()+60), `"v":1`, `"v":2`, 1),
		strings.Replace(good(now.Unix()+60), `"v":1`, `"v":1,"username":"taro"`, 1), // 知らない項目（ユーザー名は送らない）
		good(now.Unix()+60) + "{}",
		`{"v":1}`,
	} {
		if _, err := DecodeLoginRequest([]byte(b), now); err == nil {
			t.Fatalf("should fail: %s", b)
		}
	}
}

func TestCleanLoginResponse(t *testing.T) {
	key, _ := ParseLoginPath("login/key")
	req, _ := ParseLoginPath("login/requests/0f0e0d0c-0b0a-4908-8706-050403020100")
	grant, _ := ParseLoginPath("login/grants/0f0e0d0c-0b0a-4908-8706-050403020100")
	pub := strings.Repeat("A", 43) + "="
	cases := []struct {
		r      LoginRoute
		method string
		status int
		body   string
		ok     bool
	}{
		{key, "GET", 200, `{"kid":"0123456789abcdef","pub":"` + pub + `"}`, true},
		{key, "GET", 200, `{"kid":"0123456789ABCDEF","pub":"` + pub + `"}`, false},
		{req, "GET", 200, `{"state":"approved","assertion":"auroralogin1.a.b"}`, true},
		{req, "GET", 200, `{"state":"approved"}`, false},
		{req, "GET", 200, `{"state":"weird"}`, false},
		{grant, "GET", 200, `{"active":true}`, true},
		{grant, "GET", 200, `{"active":true,"reason":"revoked"}`, false},
		{grant, "GET", 200, `{"active":false,"reason":"<script>"}`, false},
		{grant, "GET", 404, `{"error":"not_found"}`, true},
		{grant, "GET", 404, `{"error":"Not Found <b>"}`, false},
		{req, "DELETE", 204, ``, true},
		{req, "DELETE", 204, `x`, false},
	}
	for _, c := range cases {
		_, err := CleanLoginResponse(c.r, c.method, c.status, []byte(c.body))
		if (err == nil) != c.ok {
			t.Fatalf("%v %s %d %s: err=%v", c.r.Kind, c.method, c.status, c.body, err)
		}
	}
}
