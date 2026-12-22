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

// 引っ越し（Docs/AuroraLoginMove.md 6.6）の形。
func TestLoginMoveShapes(t *testing.T) {
	mid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	if r, ok := ParseLoginPath("login/moves/" + mid); !ok || r.Kind != LoginMove || r.Rest() != "login/moves/"+mid || !r.Allows("GET") || r.Allows("DELETE") {
		t.Fatalf("moves path: %+v %v", r, ok)
	}
	for _, p := range []string{"login/moves", "login/moves/", "login/moves/x"} {
		if _, ok := ParseLoginPath(p); ok {
			t.Fatalf("%s should fail", p)
		}
	}
	now := time.Unix(1_800_000_000, 0)
	base := fmt.Sprintf(`{"v":1,"rid":%q,"code_hash":%q,"exp":%d`, mid, strings.Repeat("0a", 32), now.Unix()+600)
	for body, ok := range map[string]bool{
		base + `,"purpose":"move","to_sub":"` + mid + `"}`: true,
		base + `,"purpose":"login"}`:                       true,
		base + `,"purpose":"move"}`:                        false, // to_sub が要る
		base + `,"purpose":"move","to_sub":"x"}`:           false,
		base + `,"to_sub":"` + mid + `"}`:                  false, // move でないのに to_sub
		base + `,"purpose":"steal"}`:                       false,
	} {
		req, err := DecodeLoginRequest([]byte(body), now)
		if (err == nil) != ok {
			t.Fatalf("%s: %v", body, err)
		}
		if ok && !req.HasMoveFields() {
			t.Fatalf("%s: HasMoveFields", body)
		}
	}
	req, _ := ParseLoginPath("login/requests/" + mid)
	grant, _ := ParseLoginPath("login/grants/" + mid)
	moves, _ := ParseLoginPath("login/moves/" + mid)
	node := strings.Repeat("a", 32)
	cert := "auroramove1.abc.def"
	for _, c := range []struct {
		r    LoginRoute
		body string
		ok   bool
	}{
		{req, `{"state":"scheduled","mid":"` + mid + `","at":1,"peers":[{"node_id":"` + node + `","name":"B"}]}`, true},
		{req, `{"state":"scheduled","mid":"` + mid + `"}`, false},      // at が無い
		{req, `{"state":"pending","mid":"` + mid + `","at":1}`, false}, // 予約でないのに mid
		{req, `{"state":"scheduled","mid":"x","at":1}`, false},         // mid の形
		{req, `{"state":"approved","assertion":"a","moves":["` + cert + `"]}`, true},
		{req, `{"state":"pending","moves":["` + cert + `"]}`, false}, // 許可でないのに鎖
		{req, `{"state":"approved","assertion":"a","moves":["auroralogin1.a.b"]}`, false},
		{req, `{"state":"approved","assertion":"a","moves":["` + cert + `","` + cert + `","` + cert + `","` + cert + `","` + cert + `"]}`, false},
		{req, `{"state":"approved","assertion":"a","moves":["auroramove1.` + strings.Repeat("a", MaxMoveCertLen) + `.b"]}`, false},
		{req, `{"state":"approved","assertion":"a","moves":["auroramove1.a<b.c"]}`, false},
		{grant, `{"active":false,"reason":"moved","moved_to":"` + node + `"}`, true},
		{grant, `{"active":false,"reason":"moved"}`, false},
		{grant, `{"active":false,"reason":"revoked","moved_to":"` + node + `"}`, false},
		{grant, `{"active":true,"moving":{"to_name":"C","at":5}}`, true},
		{grant, `{"active":false,"reason":"revoked","moving":{"to_name":"C","at":5}}`, false},
		{moves, `{"state":"waiting","at":5}`, true},
		{moves, `{"state":"done","chain":["` + cert + `"]}`, true},
		{moves, `{"state":"done"}`, false},
		{moves, `{"state":"cancelled"}`, true},
		{moves, `{"state":"cancelled","chain":["` + cert + `"]}`, false},
		{moves, `{"state":"waiting","at":5,"x":1}`, false},
	} {
		if _, err := CleanLoginResponse(c.r, "GET", 200, []byte(c.body)); (err == nil) != c.ok {
			t.Fatalf("%s: %v", c.body, err)
		}
	}
	// 古い版の相手へは新しい項目を落とす
	for _, c := range []struct {
		r          LoginRoute
		body, want string
	}{
		{req, `{"state":"approved","assertion":"a","moves":["` + cert + `"]}`, `{"state":"approved","assertion":"a"}`},
		{grant, `{"active":false,"reason":"moved","moved_to":"` + node + `"}`, `{"active":false,"reason":"revoked"}`},
		{grant, `{"active":true,"moving":{"to_name":"C","at":5}}`, `{"active":true}`},
		{grant, `{"active":true}`, `{"active":true}`},
	} {
		clean, err := CleanLoginResponse(c.r, "GET", 200, []byte(c.body))
		if err != nil {
			t.Fatal(err)
		}
		got, err := DowngradeLoginResponse(c.r, "GET", 200, clean)
		if err != nil || string(got) != c.want {
			t.Fatalf("downgrade %s: %s %v", c.body, got, err)
		}
	}
}

// 閉鎖の予告（Docs/AuroraLoginMove.md 6.4）：closing_at は有効な許可にだけ。login_close を名乗らない相手・古い版には落とす。
func TestLoginCloseShapes(t *testing.T) {
	mid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	grant, _ := ParseLoginPath("login/grants/" + mid)
	req, _ := ParseLoginPath("login/requests/" + mid)
	for body, ok := range map[string]bool{
		`{"active":true,"closing_at":1800000000}`:                                 true,
		`{"active":true,"moving":{"to_name":"C","at":5},"closing_at":1800000000}`: true,
		`{"active":false,"reason":"revoked","closing_at":1800000000}`:             false, // 無効な許可には付けない
		`{"active":true,"closing_at":-1}`:                                         false,
		`{"active":true,"closing_at":253402300800}`:                               false, // 上限を超える
		`{"active":true,"closing_at":"2027-02-01"}`:                               false,
	} {
		if _, err := CleanLoginResponse(grant, "GET", 200, []byte(body)); (err == nil) != ok {
			t.Fatalf("%s: %v", body, err)
		}
	}
	// 許可の確かめのほかの応答には closing_at を付けられない
	if _, err := CleanLoginResponse(req, "GET", 200, []byte(`{"state":"pending","closing_at":1}`)); err == nil {
		t.Fatal("closing_at on request accepted")
	}
	for _, c := range []struct {
		body, drop, old string
	}{
		{`{"active":true,"closing_at":1800000000}`, `{"active":true}`, `{"active":true}`},
		{`{"active":true,"moving":{"to_name":"C","at":5},"closing_at":1800000000}`, `{"active":true,"moving":{"to_name":"C","at":5}}`, `{"active":true}`},
		{`{"active":true}`, `{"active":true}`, `{"active":true}`},
	} {
		clean, err := CleanLoginResponse(grant, "GET", 200, []byte(c.body))
		if err != nil {
			t.Fatal(err)
		}
		got, err := DropLoginClose(grant, "GET", 200, clean)
		if err != nil || string(got) != c.drop {
			t.Fatalf("drop %s: %s %v", c.body, got, err)
		}
		got, err = DowngradeLoginResponse(grant, "GET", 200, clean)
		if err != nil || string(got) != c.old {
			t.Fatalf("downgrade %s: %s %v", c.body, got, err)
		}
	}
	// 許可の確かめでない応答・200 でない応答はそのまま
	body := []byte(`{"state":"pending"}`)
	if got, err := DropLoginClose(req, "GET", 200, body); err != nil || string(got) != string(body) {
		t.Fatalf("drop request: %s %v", got, err)
	}
}
