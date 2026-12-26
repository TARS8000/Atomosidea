package main

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/invite"
	"aurora-link/internal/protocol"
	"aurora-link/internal/tcpbind"
)

// fakeDoor は 127.0.0.1 で接続を 1 つずつ受け、最初のフレームの本体を answer に渡して、その答え（nil なら何も返さずに切る）を
// 1 フレームで書いて閉じる。受け取った本体は got に送る。
func fakeDoor(t *testing.T, answer func(body []byte) []byte) (string, <-chan []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan []byte, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				var hdr [2]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				body := make([]byte, binary.BigEndian.Uint16(hdr[:]))
				if _, err := io.ReadFull(c, body); err != nil {
					return
				}
				got <- body
				if reply := answer(body); reply != nil {
					_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(reply))), reply...))
				}
			}(c)
		}
	}()
	return "tcp://" + ln.Addr().String(), got
}

func TestDoorAcceptRefuseSilent(t *testing.T) {
	server, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	serverCard, err := invite.CreateCard(server, "door-server", []string{"tcp://10.0.0.1:7443"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	client, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	clientCard, err := invite.CreateCard(client, "door-client", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// 正しいカードなら AURA ＋ こちらのカード、ほかは AURN invalid。"silent" で始まるカードには何も返さない
	ep, got := fakeDoor(t, func(body []byte) []byte {
		card, ok := strings.CutPrefix(string(body), tcpbind.DoorRequestPrefix)
		switch {
		case !ok || strings.HasPrefix(card, "silent"):
			return nil
		case func() bool { _, err := invite.ParseCard(card, time.Now()); return err == nil }():
			return tcpbind.DoorAccept(serverCard)
		default:
			return tcpbind.DoorRefuse(tcpbind.DoorReasonInvalid)
		}
	})
	ctx := context.Background()

	for _, raw := range []bool{false, true} {
		// 正しいカード → AURA。返ったカードを読む
		r := runDoor(ctx, doorOptions{endpoint: ep, body: tcpbind.DoorRequestBody(clientCard), source: "identity",
			nodeID: client.NodeID, raw: raw, allowLoopback: true, timeout: 5 * time.Second})
		if body := <-got; string(body) != tcpbind.DoorRequestPrefix+clientCard {
			t.Fatalf("raw=%v: server got %q", raw, body)
		}
		if !r.Replied || r.ReplyPrefix != "AURA" || !r.CardValid || r.CardNodeID != server.NodeID || r.CardName != "door-server" ||
			len(r.CardEndpoints) != 1 || r.ErrorKind != "" || r.BytesReceived != int64(2+4+len(serverCard)) {
			t.Fatalf("raw=%v accept: %+v", raw, r)
		}

		// ごみのカード → AURN invalid
		r = runDoor(ctx, doorOptions{endpoint: ep, body: tcpbind.DoorRequestBody(garbageCard(80)), source: "garbage",
			raw: raw, allowLoopback: true, timeout: 5 * time.Second})
		<-got
		if !r.Replied || r.ReplyPrefix != "AURN" || r.Reason != "invalid" || r.CardValid || r.BytesReceived != 2+4+7 {
			t.Fatalf("raw=%v refuse: %+v", raw, r)
		}

		// 何も返さずに切る → closed（--raw は 0 バイトと数える）
		r = runDoor(ctx, doorOptions{endpoint: ep, body: tcpbind.DoorRequestBody("silent"), source: "card",
			raw: raw, allowLoopback: true, timeout: 5 * time.Second})
		<-got
		if r.Replied || r.ErrorKind != "closed" || !r.ClosedByPeer {
			t.Fatalf("raw=%v silent: %+v", raw, r)
		}
		if raw && r.BytesReceived != 0 {
			t.Fatalf("raw silent: bytes_received %d", r.BytesReceived)
		}
	}

	// --raw-hex：AURJ の無い本体もそのまま 1 フレームで送る
	r := runDoor(ctx, doorOptions{endpoint: ep, body: []byte{1, 2, 3}, source: "raw", raw: true, timeout: 5 * time.Second})
	if body := <-got; string(body) != "\x01\x02\x03" || r.Mode != "raw" || r.BytesSent != 5 || r.ErrorKind != "closed" || r.BytesReceived != 0 {
		t.Fatalf("raw-hex: body=%q %+v", body, r)
	}
}

// 本番と同じ送り方（tcpbind.DoorRequest）は、--allow-loopback が無ければループバックへつながない。
func TestDoorLoopbackNeedsFlag(t *testing.T) {
	ep, _ := fakeDoor(t, func([]byte) []byte { return tcpbind.DoorRefuse(tcpbind.DoorReasonBusy) })
	r := runDoor(context.Background(), doorOptions{endpoint: ep, body: tcpbind.DoorRequestBody("x"), source: "card",
		timeout: 5 * time.Second})
	if r.Replied || r.ErrorKind != "destination" {
		t.Fatalf("loopback without flag: %+v", r)
	}
}

func TestDoorFlags(t *testing.T) {
	ctx := context.Background()
	for _, args := range [][]string{
		{"--endpoint", "udp://127.0.0.1:1", "--garbage", "10"},
		{"--endpoint", "tcp://127.0.0.1:1"},
		{"--endpoint", "tcp://127.0.0.1:1", "--garbage", "10", "--card", "x"},
		{"--endpoint", "tcp://127.0.0.1:1", "--garbage", "5000"},
		{"--endpoint", "tcp://127.0.0.1:1", "--raw-hex", "zz"},
	} {
		if err := cmdDoor(ctx, args); err == nil {
			t.Fatalf("%v: no error", args)
		}
	}
}

func TestGarbageCard(t *testing.T) {
	for _, n := range []int{1, 12, 80, 4096} {
		c := garbageCard(n)
		if len(c) != n {
			t.Fatalf("len %d want %d", len(c), n)
		}
		for i := 0; i < len(c); i++ {
			if c[i] < 0x20 || c[i] > 0x7e {
				t.Fatalf("not printable: %q", c)
			}
		}
		if _, err := invite.ParseCard(c, time.Now()); err == nil {
			t.Fatalf("garbage card parsed: %q", c)
		}
	}
}

func TestHeartbeatReports(t *testing.T) {
	self, target := strings.Repeat("a", 32), strings.Repeat("b", 32)
	if heartbeatReports(self, nil, 1) != nil {
		t.Fatal("no targets should give nil")
	}
	r := heartbeatReports(self, []string{target}, 42)
	if len(r) != 1 || r[0].NodeID != protocol.ReportTag(target, self) || r[0].At != 42 || r[0].Reason == "" {
		t.Fatalf("%+v", r)
	}
}
