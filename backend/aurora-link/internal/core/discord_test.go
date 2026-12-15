package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiscordWebhookAllowed(t *testing.T) {
	ok := []string{
		"https://discord.com/api/webhooks/123/abc-DEF_ghi",
		"https://discordapp.com/api/webhooks/123/abc",
	}
	ng := []string{
		"",
		"http://discord.com/api/webhooks/123/abc",
		"https://discord.com.evil.example/api/webhooks/1/a",
		"https://evil.example/https://discord.com/api/webhooks/1/a",
		"https://discord.com/api/webhook/1/a",
		"https://discord.com@evil.example/api/webhooks/1/a",
		"https://canary.discord.com/api/webhooks/1/a",
		"https://discord.com/api/webhooks/1/a#frag",
		"https://discord.com/api/webhooks/1/a b",
		"https://discord.com/api/webhooks/" + strings.Repeat("a", 600),
	}
	for _, u := range ok {
		if !DiscordWebhookAllowed(u) {
			t.Fatalf("%s should be allowed", u)
		}
	}
	for _, u := range ng {
		if DiscordWebhookAllowed(u) {
			t.Fatalf("%s should be rejected", u)
		}
	}
	s, err := New(Config{InternalKey: testKey, DiscordWebhook: "https://evil.example/hook", Logger: discardLogger()})
	if err != nil || s.notifier != nil {
		t.Fatalf("non-discord url must disable the notifier: %v", err)
	}
	s, err = New(Config{InternalKey: testKey, DiscordWebhook: ok[0], Logger: discardLogger()})
	if err != nil || s.notifier == nil {
		t.Fatalf("discord url must enable the notifier: %v", err)
	}
}

// captureRT は Discord への送信を捕まえる（ネットには出ない）。
type captureRT struct {
	mu     sync.Mutex
	bodies []string
	urls   []string
	code   int
}

func (c *captureRT) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.bodies = append(c.bodies, string(b))
	c.urls = append(c.urls, r.URL.String())
	code := c.code
	c.mu.Unlock()
	if code == 0 {
		code = 204
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
}

func (c *captureRT) sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies...)
}

type eventsEdge struct {
	mu     sync.Mutex
	events []edgeEvent
}

func (e *eventsEdge) set(evs ...edgeEvent) {
	e.mu.Lock()
	e.events = evs
	e.mu.Unlock()
}

func (e *eventsEdge) handler(st string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Aurora-Key") != testKey {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/internal/v1/events":
			e.mu.Lock()
			b, _ := json.Marshal(map[string]any{"events": e.events})
			e.mu.Unlock()
			writeJ(w, 200, string(b))
		case "/internal/v1/status":
			writeJ(w, 200, st)
		default:
			w.WriteHeader(404)
		}
	}
}

func TestDiscordNotifier(t *testing.T) {
	ee := &eventsEdge{}
	h := newHarness(t, ee.handler(statusJSON(true, false, tp{nodeA, "Alpha", true, true, false, true})), nil)
	const hook = "https://discord.com/api/webhooks/123/very-secret-token"
	n := newNotifier(hook, h.s, h.s.log)
	rt := &captureRT{}
	n.hc.Transport = rt
	n.now = h.clock.Now
	var slept []time.Duration
	n.sleep = func(_ context.Context, d time.Duration) bool {
		slept = append(slept, d)
		h.clock.Advance(d)
		return true
	}
	now := h.clock.Now().Unix()
	n.start = now

	// 出来事は新しい順
	ee.set(
		edgeEvent{now - 1, nodeB, "reported_us", "@everyone `x` http://evil.example"},
		edgeEvent{now - 2, "", "self_isolation", "admin: 解除コード ABCDE-12345"},
		edgeEvent{now - 3, nodeA, "info", "ignored"},
		edgeEvent{now - 4, nodeA, "quarantine", "score 120 >= 100"},
		edgeEvent{now - 5, "BADNODE", "quarantine", "bad node id"},
		edgeEvent{now - 3600, nodeA, "quarantine", "too old"},
	)
	n.poll(context.Background())
	sent := rt.sent()
	if len(sent) != 1 {
		t.Fatalf("want 1 message, got %d: %v", len(sent), sent)
	}
	var msg struct {
		Content         string              `json:"content"`
		AllowedMentions map[string][]string `json:"allowed_mentions"`
	}
	if err := json.Unmarshal([]byte(sent[0]), &msg); err != nil {
		t.Fatal(err)
	}
	c := msg.Content
	for _, want := range []string{"[Aurora-Link] この鯖", "相手の鯖を隔離しました：Alpha（", "この鯖を孤立させました", "他の鯖からこの鯖が隔離されたと知らせがありました", "score 120"} {
		if !strings.Contains(c, want) {
			t.Fatalf("message lacks %q:\n%s", want, c)
		}
	}
	for _, bad := range []string{"ABCDE-12345", "ignored", "too old", "bad node id", "`x`", testKey, "very-secret-token"} {
		if strings.Contains(c, bad) {
			t.Fatalf("message must not contain %q:\n%s", bad, c)
		}
	}
	if msg.AllowedMentions == nil || len(msg.AllowedMentions["parse"]) != 0 {
		t.Fatalf("mentions must be disabled: %s", sent[0])
	}
	if strings.Index(c, "相手の鯖を隔離") > strings.Index(c, "孤立させました") {
		t.Fatalf("events should be in chronological order:\n%s", c)
	}

	// 同じ出来事は二度送らない
	n.poll(context.Background())
	if len(rt.sent()) != 1 {
		t.Fatalf("duplicate events were sent again: %d", len(rt.sent()))
	}

	// 新しい出来事は 5 秒空けて送る
	ee.set(edgeEvent{now + 1, nodeA, "peer_isolating", "相手が孤立化：infected"},
		edgeEvent{now - 1, nodeB, "reported_us", "@everyone `x` http://evil.example"})
	slept = nil
	n.poll(context.Background())
	if len(rt.sent()) != 2 {
		t.Fatalf("new event not sent: %d", len(rt.sent()))
	}
	if !strings.Contains(rt.sent()[1], "相手の鯖が孤立化を知らせてきたので隔離しました") || strings.Contains(rt.sent()[1], "知らせがありました") {
		t.Fatalf("second message: %s", rt.sent()[1])
	}
	if len(slept) != 1 || slept[0] <= 0 || slept[0] > discordMinGap {
		t.Fatalf("rate limit not applied: %v", slept)
	}

	// 送れなくてもログに URL を出さない
	rt.mu.Lock()
	rt.code = 500
	rt.mu.Unlock()
	ee.set(edgeEvent{now + 10, nodeA, "quarantine", "again"})
	n.poll(context.Background())
	if strings.Contains(h.logs.String(), "very-secret-token") || strings.Contains(h.logs.String(), "webhooks") {
		t.Fatalf("webhook url leaked into logs: %s", h.logs.String())
	}
}

func TestDiscordSendErrorHidesURL(t *testing.T) {
	ee := &eventsEdge{}
	h := newHarness(t, ee.handler(statusJSON(true, false)), nil)
	n := newNotifier("https://discord.com/api/webhooks/1/very-secret-token", h.s, h.s.log)
	n.hc.Transport = errRT{}
	n.sleep = func(context.Context, time.Duration) bool { return true }
	n.now = h.clock.Now
	n.start = h.clock.Now().Unix()
	ee.set(edgeEvent{n.start, nodeA, "quarantine", "x"})
	n.poll(context.Background())
	logs := h.logs.String()
	if !strings.Contains(logs, "discord: send failed") || strings.Contains(logs, "very-secret-token") {
		t.Fatalf("logs: %s", logs)
	}
}

type errRT struct{}

func (errRT) RoundTrip(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("dial failed") }

func TestBuildMessagesLimits(t *testing.T) {
	var evs []edgeEvent
	for i := 0; i < 200; i++ {
		evs = append(evs, edgeEvent{int64(i), nodeA, "quarantine", strings.Repeat("長", 200)})
	}
	msgs := buildMessages("鯖", evs, map[string]string{nodeA: "Alpha"})
	if len(msgs) != discordMaxPerPoll {
		t.Fatalf("want %d messages, got %d", discordMaxPerPoll, len(msgs))
	}
	for _, m := range msgs {
		if l := len([]rune(m)); l > 2000 {
			t.Fatalf("message too long: %d", l)
		}
	}
	if !strings.Contains(msgs[len(msgs)-1], "ほか") {
		t.Fatal("dropped events should be summarized")
	}
}

func TestNotifierRunStops(t *testing.T) {
	ee := &eventsEdge{}
	h := newHarness(t, ee.handler(statusJSON(true, false)), nil)
	n := newNotifier("https://discord.com/api/webhooks/1/x", h.s, h.s.log)
	n.hc.Transport = &captureRT{}
	n.interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		n.run(ctx)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("notifier did not stop")
	}
	if h.edge.count("/internal/v1/events") < 2 {
		t.Fatal("notifier should poll repeatedly")
	}
}
