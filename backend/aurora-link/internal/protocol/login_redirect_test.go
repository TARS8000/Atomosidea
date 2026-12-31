package protocol

import (
	"strings"
	"testing"
)

// hello・心拍の login_redirect（Docs/AuroraLoginIdServer.md 1.5）。古い版（送らない）は false。
func TestSignalLoginRedirect(t *testing.T) {
	base := `{"type":"heartbeat","node_id":"` + strings.Repeat("a", 32) + `","status":"ok","version":"v","time":1,"login_move":true`
	s, err := DecodeSignal([]byte(base + `,"login_redirect":true}`))
	if err != nil || !s.LoginRedirect {
		t.Fatalf("signal: %+v %v", s, err)
	}
	s, err = DecodeSignal([]byte(base + `}`))
	if err != nil || s.LoginRedirect {
		t.Fatalf("old signal: %+v %v", s, err)
	}
}
