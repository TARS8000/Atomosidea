package protocol

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ホームを増やす（Docs/AuroraLoginMultiHome.md 3.3・3.4・3.6・5.1・7.7）の形。
func TestLoginMultiHomePathAndRequest(t *testing.T) {
	hid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	r, ok := ParseLoginPath("login/homes/" + hid)
	if !ok || r.Kind != LoginHome || r.ID != hid || r.Rest() != "login/homes/"+hid || r.Kind.String() != "login_home" {
		t.Fatalf("homes path: %+v %v", r, ok)
	}
	if !r.Allows("GET") || r.Allows("POST") || r.Allows("DELETE") || r.AllowHeader() != "GET" {
		t.Fatal("homes methods")
	}
	for _, p := range []string{"login/homes", "login/homes/", "login/homes/x", "login/homes/" + strings.ToUpper(hid), "login/homes/" + hid + "/x"} {
		if _, ok := ParseLoginPath(p); ok {
			t.Fatalf("%s should fail", p)
		}
	}
	now := time.Unix(1_800_000_000, 0)
	base := fmt.Sprintf(`{"v":1,"rid":%q,"code_hash":%q,"exp":%d`, hid, strings.Repeat("0a", 32), now.Unix()+600)
	for body, ok := range map[string]bool{
		base + `,"purpose":"add_home","to_sub":"` + hid + `"}`: true,
		base + `,"purpose":"add_home"}`:                        false, // to_sub が要る
		base + `,"purpose":"add_home","to_sub":"x"}`:           false,
		base + `,"purpose":"addhome","to_sub":"` + hid + `"}`:  false,
	} {
		req, err := DecodeLoginRequest([]byte(body), now)
		if (err == nil) != ok {
			t.Fatalf("%s: %v", body, err)
		}
		if ok && (!req.IsAddHome() || req.IsMove() || !req.HasMoveFields()) {
			t.Fatalf("%s: %+v", body, req)
		}
	}
	mv, _ := DecodeLoginRequest([]byte(base+`,"purpose":"move","to_sub":"`+hid+`"}`), now)
	if mv.IsAddHome() {
		t.Fatal("move is not add_home")
	}
}

func homeCert(n int) string { return HomeCertPrefix + strings.Repeat("a", n) + ".sig" }

func TestLoginMultiHomeShapes(t *testing.T) {
	hid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	req, _ := ParseLoginPath("login/requests/" + hid)
	grant, _ := ParseLoginPath("login/grants/" + hid)
	homes, _ := ParseLoginPath("login/homes/" + hid)
	node := strings.Repeat("a", 32)
	c1 := homeCert(10)
	long := homeCert(MaxHomeCertLen - len(HomeCertPrefix) - 4) // ちょうど 1024
	if len(long) != MaxHomeCertLen {
		t.Fatalf("long cert len %d", len(long))
	}
	five := `["` + strings.Join([]string{c1, c1, c1, c1, c1}, `","`) + `"]`
	six := `["` + strings.Join([]string{c1, c1, c1, c1, c1, c1}, `","`) + `"]`
	for _, c := range []struct {
		r    LoginRoute
		body string
		ok   bool
	}{
		// ログインの応答の homes（許可のときだけ、5 つまで、1 つ 1 KiB まで、頭は aurorahome1.）
		{req, `{"state":"approved","assertion":"a","homes":["` + c1 + `"]}`, true},
		{req, `{"state":"approved","assertion":"a","homes":` + five + `}`, true},
		{req, `{"state":"approved","assertion":"a","homes":` + six + `}`, false},
		{req, `{"state":"approved","assertion":"a","homes":["` + long + `"]}`, true},
		{req, `{"state":"approved","assertion":"a","homes":["` + long + `x"]}`, false},
		{req, `{"state":"approved","assertion":"a","homes":["auroramove1.a.b"]}`, false}, // 引っ越し証明は通らない
		{req, `{"state":"approved","assertion":"a","homes":["aurorahome1.a<b.c"]}`, false},
		{req, `{"state":"pending","homes":["` + c1 + `"]}`, false},
		{req, `{"state":"denied","homes":["` + c1 + `"]}`, false},
		// 鎖とホームの証明が一緒に来る（引っ越しを受けたアカウントが組に入っている）
		{req, `{"state":"approved","assertion":"a","moves":["auroramove1.a.b"],"homes":["` + c1 + `"]}`, true},
		// 増やす予約（hid）。mid とはどちらか 1 つ
		{req, `{"state":"scheduled","hid":"` + hid + `","at":1,"peers":[{"node_id":"` + node + `","name":"B"}]}`, true},
		{req, `{"state":"scheduled","hid":"` + hid + `","mid":"` + hid + `","at":1}`, false},
		{req, `{"state":"scheduled","hid":"x","at":1}`, false},
		{req, `{"state":"scheduled","hid":"` + hid + `"}`, false},
		{req, `{"state":"pending","hid":"` + hid + `"}`, false},
		{req, `{"state":"approved","assertion":"a","hid":"` + hid + `"}`, false},
		{req, `{"state":"scheduled","hid":"x","mid":"` + hid + `","at":1}`, false},
		// 予約でないのに mid と hid が両方（PR #45 見直し M-2）
		{req, `{"state":"pending","mid":"` + hid + `","hid":"` + hid + `"}`, false},
		{req, `{"state":"approved","assertion":"a","mid":"` + hid + `","hid":"` + hid + `"}`, false},
		{req, `{"state":"pending","mid":"x","hid":"x"}`, false},
		// 許可の確かめの left・adding_home
		{grant, `{"active":false,"reason":"left"}`, true},
		{grant, `{"active":true,"reason":"left"}`, false},
		{grant, `{"active":true,"adding_home":{"to_name":"C","at":5}}`, true},
		// 引っ越しの予約と増やす予約は同時に持てない（7.5。PR #45 見直し L-4）
		{grant, `{"active":true,"moving":{"to_name":"D","at":5},"adding_home":{"to_name":"C","at":5}}`, false},
		// left の組の hid（付録 A.4。無くてもよい。PR #45 見直し M-1）
		{grant, `{"active":false,"reason":"left","hid":"` + hid + `"}`, true},
		{grant, `{"active":false,"reason":"left","hid":"x"}`, false},
		{grant, `{"active":false,"reason":"revoked","hid":"` + hid + `"}`, false},
		{grant, `{"active":true,"hid":"` + hid + `"}`, false},
		{grant, `{"active":false,"reason":"revoked","adding_home":{"to_name":"C","at":5}}`, false},
		{grant, `{"active":true,"adding_home":{"to_name":"C","at":0}}`, false},
		{grant, `{"active":true,"adding_home":{"to_name":"` + strings.Repeat("x", 201) + `","at":5}}`, false},
		// GET login/homes/{hid}
		{homes, `{"state":"waiting","at":5}`, true},
		{homes, `{"state":"waiting"}`, false},
		{homes, `{"state":"waiting","at":5,"cert":"` + c1 + `"}`, false}, // 待ちのあいだは証明を作らない
		{homes, `{"state":"done","cert":"` + c1 + `"}`, true},
		{homes, `{"state":"done"}`, false},
		{homes, `{"state":"done","at":5,"cert":"` + c1 + `"}`, false},
		{homes, `{"state":"done","cert":"auroramove1.a.b"}`, false},
		{homes, `{"state":"done","cert":"` + c1 + `","peers":[{"node_id":"` + node + `","name":"B"}]}`, true},
		{homes, `{"state":"done","cert":"` + c1 + `","peers":[{"node_id":"x","name":"B"}]}`, false},
		{homes, `{"state":"done","cert":"` + c1 + `","account":"gone"}`, true},
		{homes, `{"state":"done","cert":"` + c1 + `","account":"stolen"}`, false},
		{homes, `{"state":"done","cert":"` + c1 + `","left_cert":"` + c1 + `"}`, false},
		{homes, `{"state":"left","cert":"` + c1 + `","left_cert":"` + c1 + `"}`, true},
		{homes, `{"state":"left","left_cert":"` + c1 + `"}`, true},
		{homes, `{"state":"left","cert":"` + c1 + `"}`, false}, // 外す証明が要る
		{homes, `{"state":"cancelled"}`, true},
		{homes, `{"state":"cancelled","cert":"` + c1 + `"}`, false},
		{homes, `{"state":"ended","cert":"` + c1 + `"}`, true},
		{homes, `{"state":"ended"}`, true},
		{homes, `{"state":"ended","cert":"` + c1 + `","left_cert":"` + c1 + `"}`, true}, // 答えた鯖の行が peer_left（聞いてきた鯖の外す証明）
		{homes, `{"state":"ended","left_cert":"bad"}`, false},
		{homes, `{"state":"cancelled","left_cert":"` + c1 + `"}`, false},
		{homes, `{"state":"failed","left_cert":"` + c1 + `"}`, false},
		{homes, `{"state":"ended","peer_left":true}`, false},
		{homes, `{"state":"failed"}`, true},
		{homes, `{"state":"requested"}`, false},
		{homes, `{"state":"waiting","at":-1}`, false},
		{homes, `{"state":"done","cert":"` + c1 + `","x":1}`, false},
	} {
		if _, err := CleanLoginResponse(c.r, "GET", 200, []byte(c.body)); (err == nil) != c.ok {
			t.Fatalf("%s: %v", c.body, err)
		}
	}
	// 引っ越しの鎖（4 つ）・ホームの証明（5 つ）・ログインの証明が一緒でも上限に収まる
	mc := MoveCertPrefix + strings.Repeat("m", MaxMoveCertLen-len(MoveCertPrefix)-4) + ".sig"
	hc := []string{long, long, long, long, long}
	big := `{"state":"approved","assertion":"` + strings.Repeat("a", MaxAssertionLen) + `","moves":["` + strings.Join([]string{mc, mc, mc, mc}, `","`) +
		`"],"homes":["` + strings.Join(hc, `","`) + `"]}`
	if _, err := CleanLoginResponse(req, "GET", 200, []byte(big)); err != nil || len(big) > MaxLoginRespBytes {
		t.Fatalf("largest response (%d bytes): %v", len(big), err)
	}
}

// login_multihome を名乗らない相手へは、ホームの証明・増やす予約の知らせを落とし、left を revoked にする（7.7）。
func TestDropLoginMultiHome(t *testing.T) {
	hid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	req, _ := ParseLoginPath("login/requests/" + hid)
	grant, _ := ParseLoginPath("login/grants/" + hid)
	homes, _ := ParseLoginPath("login/homes/" + hid)
	c1 := homeCert(10)
	mv := "auroramove1.a.b"
	for _, c := range []struct {
		r               LoginRoute
		body, drop, old string
	}{
		{req, `{"state":"approved","assertion":"a","homes":["` + c1 + `"]}`, `{"state":"approved","assertion":"a"}`, `{"state":"approved","assertion":"a"}`},
		{req, `{"state":"approved","assertion":"a","moves":["` + mv + `"],"homes":["` + c1 + `"]}`,
			`{"state":"approved","assertion":"a","moves":["` + mv + `"]}`, `{"state":"approved","assertion":"a"}`},
		{req, `{"state":"pending"}`, `{"state":"pending"}`, `{"state":"pending"}`},
		{grant, `{"active":false,"reason":"left"}`, `{"active":false,"reason":"revoked"}`, `{"active":false,"reason":"revoked"}`},
		{grant, `{"active":true,"adding_home":{"to_name":"C","at":5}}`, `{"active":true}`, `{"active":true}`},
		{grant, `{"active":false,"reason":"left","hid":"` + hid + `"}`, `{"active":false,"reason":"revoked"}`, `{"active":false,"reason":"revoked"}`},
		{grant, `{"active":true,"moving":{"to_name":"D","at":5},"closing_at":1800000000}`,
			`{"active":true,"moving":{"to_name":"D","at":5},"closing_at":1800000000}`, `{"active":true}`},
		{grant, `{"active":false,"reason":"moved","moved_to":"` + strings.Repeat("a", 32) + `"}`,
			`{"active":false,"reason":"moved","moved_to":"` + strings.Repeat("a", 32) + `"}`, `{"active":false,"reason":"revoked"}`},
		{homes, `{"state":"done","cert":"` + c1 + `"}`, `{"state":"done","cert":"` + c1 + `"}`, `{"state":"done","cert":"` + c1 + `"}`},
	} {
		clean, err := CleanLoginResponse(c.r, "GET", 200, []byte(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		got, err := DropLoginMultiHome(c.r, "GET", 200, clean)
		if err != nil || string(got) != c.drop {
			t.Fatalf("drop %s: %s %v", c.body, got, err)
		}
		// login_move も名乗らない相手：さらに引っ越しの項目を落とす
		got, err = DowngradeLoginResponse(c.r, "GET", 200, got)
		if err != nil || string(got) != c.old {
			t.Fatalf("old %s: %s %v", c.body, got, err)
		}
	}
	// 増やす予約は名乗らない相手には返さない（増やす要求を出せるのは名乗った相手だけ）
	clean, _ := CleanLoginResponse(req, "GET", 200, []byte(`{"state":"scheduled","hid":"`+hid+`","at":1}`))
	if _, err := DropLoginMultiHome(req, "GET", 200, clean); err == nil {
		t.Fatal("add_home schedule returned to an old peer")
	}
	// 引っ越しの予約はそのまま
	clean, _ = CleanLoginResponse(req, "GET", 200, []byte(`{"state":"scheduled","mid":"`+hid+`","at":1}`))
	if got, err := DropLoginMultiHome(req, "GET", 200, clean); err != nil || string(got) != string(clean) {
		t.Fatalf("move schedule: %s %v", got, err)
	}
	// ホームの証明を落としても 8 KiB を超える応答は返さない（その版の上限）
	mc := MoveCertPrefix + strings.Repeat("m", MaxMoveCertLen-len(MoveCertPrefix)-4) + ".sig"
	big := `{"state":"approved","assertion":"` + strings.Repeat("a", MaxAssertionLen) + `","moves":["` + strings.Join([]string{mc, mc, mc, mc}, `","`) + `"]}`
	clean, err := CleanLoginResponse(req, "GET", 200, []byte(big))
	if err != nil || len(clean) <= MaxLoginRespBytesV2 {
		t.Fatalf("big: %d %v", len(clean), err)
	}
	if _, err := DropLoginMultiHome(req, "GET", 200, clean); err == nil {
		t.Fatal("too large for a peer without login_multihome")
	}
	// 200 番台でない応答・204 はそのまま
	for _, st := range []int{204, 403} {
		var b []byte
		if st == 403 {
			b = []byte(`{"error":"x"}`)
		}
		if got, err := DropLoginMultiHome(req, "GET", st, b); err != nil || string(got) != string(b) {
			t.Fatalf("%d: %s %v", st, got, err)
		}
	}
}

// hello・心拍の login_multihome。
func TestSignalLoginMultiHome(t *testing.T) {
	s, err := DecodeSignal([]byte(`{"type":"heartbeat","node_id":"` + strings.Repeat("a", 32) + `","status":"ok","version":"v","time":1,"login_move":true,"login_multihome":true}`))
	if err != nil || !s.LoginMultiHome || !s.LoginMove {
		t.Fatalf("signal: %+v %v", s, err)
	}
}

// 相手から読む上限は、相手の名乗りで分ける（PR #45 見直し L-2）。
func TestLoginRespLimit(t *testing.T) {
	for _, c := range []struct {
		move, multi bool
		want        int
	}{{true, true, 16 << 10}, {true, false, 8 << 10}, {false, false, 4 << 10}, {false, true, 4 << 10}} {
		if got := LoginRespLimit(c.move, c.multi); got != c.want {
			t.Fatalf("%v %v: %d", c.move, c.multi, got)
		}
	}
}
