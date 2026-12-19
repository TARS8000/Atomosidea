package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParsePeerPathPublicPeers(t *testing.T) {
	r, ok := ParsePeerPath("public/peers")
	if !ok || r != (Route{Kind: KindPublicPeers}) {
		t.Fatalf("public/peers: %+v %v", r, ok)
	}
	if r.Rest() != "public/peers" || r.Path() != "/aurora/v1/public/peers" || r.Method() != "GET" ||
		r.MaxBytes() != 256<<10 || r.ContentType() != "application/json; charset=utf-8" ||
		r.Kind.String() != "public_peers" || r.Kind.IsApp() {
		t.Fatalf("route properties: %+v %s %d %q %s", r, r.Method(), r.MaxBytes(), r.ContentType(), r.Kind)
	}
	for _, s := range []string{"public", "public/", "public/peers/", "/public/peers", "public//peers", "Public/peers",
		"public/peers?x", "public/peer", "public/peers/x", "public/peers%2f", "public/../public/peers"} {
		if r, ok := ParsePeerPath(s); ok || r != (Route{}) {
			t.Errorf("ParsePeerPath(%q) accepted: %+v", s, r)
		}
	}
}

func TestDecodePublicPeers(t *testing.T) {
	card := "auroracard1.abc.def"
	p, err := DecodePublicPeers([]byte(`{"self":"` + card + `","cards":["a","b"],"other":{"x":[1,2]}}`))
	if err != nil || p.Self != card || strings.Join(p.Cards, ",") != "a,b" {
		t.Fatalf("decode: %+v %v", p, err)
	}
	// cards が無い・null は空
	for _, body := range []string{`{"self":"x"}`, `{"self":"x","cards":null}`, `{"self":"x","cards":[]}`} {
		p, err := DecodePublicPeers([]byte(body))
		if err != nil || p.Cards == nil || len(p.Cards) != 0 {
			t.Errorf("%s: %+v %v", body, p, err)
		}
	}
	// 上限ちょうどは通る
	full := make([]string, MaxPublicCards)
	for i := range full {
		full[i] = strings.Repeat("c", MaxCardLen)
	}
	b, _ := json.Marshal(PublicPeers{Self: strings.Repeat("s", MaxCardLen), Cards: full})
	if p, err := DecodePublicPeers(b); err != nil || len(p.Cards) != MaxPublicCards {
		t.Fatalf("full: %v", err)
	}

	bad := []string{
		``,
		`null`,
		`[]`,
		`"x"`,
		`{}`,
		`{"cards":[]}`,
		`{"self":""}`,
		`{"self":null}`,
		`{"self":1}`,
		`{"self":["x"]}`,
		`{"self":"x","self":"y"}`,
		`{"self":"x","cards":[],"cards":[]}`,
		`{"self":"x","cards":"a"}`,
		`{"self":"x","cards":{}}`,
		`{"self":"x","cards":[1]}`,
		`{"self":"x","cards":[null]}`,
		`{"self":"x","cards":[{}]}`,
		`{"self":"x","cards":[["a"]]}`,
		`{"self":"x","cards":["a",]}`,
		`{"self":"x"} {}`,
		`{"self":"x"}x`,
		`{"self":"x"`,
		`{"self":"` + strings.Repeat("s", MaxCardLen+1) + `"}`,
		`{"self":"x","cards":["` + strings.Repeat("c", MaxCardLen+1) + `"]}`,
		`{"self":"x","cards":[` + strings.TrimSuffix(strings.Repeat(`"a",`, MaxPublicCards+1), ",") + `]}`,
	}
	for _, body := range bad {
		if p, err := DecodePublicPeers([]byte(body)); err == nil {
			t.Errorf("%.80s: accepted %+v", body, p)
		}
	}
	// 大きすぎる本文は読まない
	big := []byte(`{"self":"x","pad":"` + strings.Repeat("p", MaxPublicPeersBytes) + `"}`)
	if _, err := DecodePublicPeers(big); err == nil {
		t.Fatal("oversize body accepted")
	}
}

// 33 件目に入ったところで止まる（後ろにどれだけあっても読み進めない）。
func TestDecodePublicPeersStopsEarly(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"self":"x","cards":[`)
	for i := 0; i < MaxPublicCards+1; i++ {
		sb.WriteString(`"a",`)
	}
	sb.WriteString(`{"broken`)
	_, err := DecodePublicPeers([]byte(sb.String()))
	if err == nil || !strings.Contains(err.Error(), "too many cards") {
		t.Fatalf("want too many cards, got %v", err)
	}
}

func TestHelloSignalPublic(t *testing.T) {
	s, err := DecodeSignal([]byte(`{"type":"heartbeat","node_id":"x","status":"ok","version":"1","time":1}`))
	if err != nil || s.Public {
		t.Fatalf("old signal: %v %+v", err, s)
	}
	s, err = DecodeSignal([]byte(`{"type":"heartbeat","node_id":"` + strings.Repeat("a", 32) + `","status":"ok","version":"1","time":1,"public":true}`))
	if err != nil || !s.Public {
		t.Fatalf("new signal: %v %+v", err, s)
	}
	if err := s.Clean(); err != nil || !s.Public {
		t.Fatalf("clean dropped public: %v %+v", err, s)
	}
	h := Hello{Protocol: ProtocolVersion, NodeID: strings.Repeat("a", 32), Status: StatusOK, Public: true}
	if err := h.Clean(); err != nil || !h.Public {
		t.Fatalf("hello clean: %v %+v", err, h)
	}
	var h2 Hello
	if err := json.Unmarshal([]byte(`{"protocol":1,"node_id":"x","status":"ok","time":1,"public":true}`), &h2); err != nil || !h2.Public {
		t.Fatalf("hello public: %v %+v", err, h2)
	}
	// 公開モードでない心拍・hello は今と同じ中身（omitempty）
	b, _ := json.Marshal(Signal{Type: SignalHeartbeat})
	if strings.Contains(string(b), "public") {
		t.Fatalf("public should be omitted: %s", b)
	}
	b, _ = json.Marshal(Hello{})
	if strings.Contains(string(b), "public") {
		t.Fatalf("public should be omitted: %s", b)
	}
	b, _ = json.Marshal(Signal{Type: SignalHeartbeat, Public: true})
	if !strings.Contains(string(b), `"public":true`) {
		t.Fatalf("public missing: %s", b)
	}
}

func FuzzDecodePublicPeers(f *testing.F) {
	for _, s := range []string{`{"self":"x","cards":["a"]}`, `{"self":"x"}`, `{"cards":null}`, `[]`, `{"self":"x","cards":[1]}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		p, err := DecodePublicPeers(body)
		if err != nil {
			return
		}
		if p.Self == "" || len(p.Self) > MaxCardLen || p.Cards == nil || len(p.Cards) > MaxPublicCards {
			t.Fatalf("bad result %+v", p)
		}
		for _, c := range p.Cards {
			if len(c) > MaxCardLen {
				t.Fatalf("card too long")
			}
		}
	})
}
