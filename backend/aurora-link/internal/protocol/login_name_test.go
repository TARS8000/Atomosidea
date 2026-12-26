package protocol

import (
	"strings"
	"testing"
)

// 許可の確かめの name（ホームでの今の表示名。Docs/AuroraLoginIdServer.md 1.6）：有効な許可にだけ付く。
// login_name を名乗らない相手（古い版）には落とす。ほかの古い版向けの落とし方（引っ越し・閉鎖・ホームを増やす）と混ざっても残る。
func TestLoginNameShapes(t *testing.T) {
	gid := "0f0e0d0c-0b0a-4908-8706-050403020100"
	grant, _ := ParseLoginPath("login/grants/" + gid)
	req, _ := ParseLoginPath("login/requests/" + gid)
	for body, ok := range map[string]bool{
		`{"active":true,"name":"たろう"}`:                                  true,
		`{"active":true,"name":"taro","closing_at":1800000000}`:         true,
		`{"active":false,"reason":"revoked","name":"taro"}`:             false, // 無効な許可には付けない
		`{"active":true,"name":"a\u0007b"}`:                             false, // 制御文字
		`{"active":true,"name":"` + strings.Repeat("あ", 67) + `"}`:      false, // 200 バイトを超える
		`{"active":true,"name":` + `1` + `}`:                            false,
		`{"active":true,"name":"` + strings.Repeat("a", 200) + `"}`:     true,
		`{"active":true,"moving":{"to_name":"C","at":5},"name":"taro"}`: true,
	} {
		if _, err := CleanLoginResponse(grant, "GET", 200, []byte(body)); (err == nil) != ok {
			t.Fatalf("%s: %v", body, err)
		}
	}
	// 許可の確かめでない応答には付けられない
	if _, err := CleanLoginResponse(req, "GET", 200, []byte(`{"state":"pending","name":"x"}`)); err == nil {
		t.Fatal("name on request accepted")
	}
	for _, c := range []struct {
		body, drop, oldMove, oldClose string
	}{
		{`{"active":true,"name":"taro"}`, `{"active":true}`, `{"active":true,"name":"taro"}`, `{"active":true,"name":"taro"}`},
		{`{"active":true,"closing_at":1800000000,"name":"taro"}`, `{"active":true,"closing_at":1800000000}`, `{"active":true,"name":"taro"}`, `{"active":true,"name":"taro"}`},
		{`{"active":true}`, `{"active":true}`, `{"active":true}`, `{"active":true}`},
	} {
		clean, err := CleanLoginResponse(grant, "GET", 200, []byte(c.body))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := DropLoginName(grant, "GET", 200, clean); err != nil || string(got) != c.drop {
			t.Fatalf("drop %s: %s %v", c.body, got, err)
		}
		// login_name を名乗るが login_move を名乗らない相手は無い（版の順）が、落とし方どうしは互いの項目を消さない
		if got, err := DowngradeLoginResponse(grant, "GET", 200, clean); err != nil || string(got) != c.oldMove {
			t.Fatalf("downgrade %s: %s %v", c.body, got, err)
		}
		if got, err := DropLoginClose(grant, "GET", 200, clean); err != nil || string(got) != c.oldClose {
			t.Fatalf("drop close %s: %s %v", c.body, got, err)
		}
		if got, err := DropLoginMultiHome(grant, "GET", 200, clean); err != nil || strings.Contains(c.body, "name") != strings.Contains(string(got), `"name":"taro"`) {
			t.Fatalf("drop multihome %s: %s %v", c.body, got, err)
		}
	}
	// 許可の確かめでない応答・200 でない応答はそのまま
	body := []byte(`{"state":"pending"}`)
	if got, err := DropLoginName(req, "GET", 200, body); err != nil || string(got) != string(body) {
		t.Fatalf("drop request: %s %v", got, err)
	}
}

// hello・心拍の login_name。古い版（送らない）は false。
func TestSignalLoginName(t *testing.T) {
	base := `{"type":"heartbeat","node_id":"` + strings.Repeat("a", 32) + `","status":"ok","version":"v","time":1,"login_move":true`
	s, err := DecodeSignal([]byte(base + `,"login_name":true}`))
	if err != nil || !s.LoginName {
		t.Fatalf("signal: %+v %v", s, err)
	}
	s, err = DecodeSignal([]byte(base + `}`))
	if err != nil || s.LoginName {
		t.Fatalf("old signal: %+v %v", s, err)
	}
}
