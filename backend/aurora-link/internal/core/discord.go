package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

const (
	discordPollInterval = 30 * time.Second
	discordMinGap       = 5 * time.Second
	discordTimeout      = 10 * time.Second
	discordMaxContent   = 1900 // Discord の上限は 2000 文字
	discordMaxPerPoll   = 5
	discordEventsLimit  = 100
	discordSeenMax      = 5000
	discordSeenKeep     = 48 * time.Hour
	discordBackfill     = 60 // 起動の何秒前までの出来事を送るか
	maxEventDetailRunes = 200
	maxWebhookURLBytes  = 512
)

// 知らせる出来事の種類（monitor.Kind の値）。
var discordKinds = map[string]bool{
	"quarantine":     true,
	"self_isolation": true,
	"peer_isolating": true,
	"reported_us":    true,
}

// releaseCodeRe は解除コードの形（XXXXX-XXXXX）。万一 detail に入っていても送らない。
var releaseCodeRe = regexp.MustCompile(`[A-Za-z0-9]{5}-[A-Za-z0-9]{5}`)

// DiscordWebhookAllowed は Discord の Webhook の URL か（https://discord.com/api/webhooks/... か
// https://discordapp.com/api/webhooks/... だけ）。
func DiscordWebhookAllowed(raw string) bool {
	if len(raw) > maxWebhookURLBytes ||
		!(strings.HasPrefix(raw, "https://discord.com/api/webhooks/") || strings.HasPrefix(raw, "https://discordapp.com/api/webhooks/")) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" ||
		(u.Host != "discord.com" && u.Host != "discordapp.com") {
		return false
	}
	return printable(raw)
}

// edgeEvent は edge の出来事（monitor.Event）のうち使う項目。
type edgeEvent struct {
	Time   int64  `json:"time"`
	NodeID string `json:"node_id"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// notifier は edge の出来事を読み、隔離・孤立化を Discord に送る。
type notifier struct {
	webhook  string
	srv      *Server
	log      *slog.Logger
	hc       *http.Client
	interval time.Duration
	minGap   time.Duration
	now      func() time.Time
	sleep    func(context.Context, time.Duration) bool

	start    int64
	seen     map[[32]byte]int64
	lastSent time.Time
}

func newNotifier(webhook string, srv *Server, log *slog.Logger) *notifier {
	tr := siteclient.NewTransport()
	return &notifier{
		webhook:  webhook,
		srv:      srv,
		log:      log,
		hc:       &http.Client{Transport: tr, Timeout: discordTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		interval: discordPollInterval,
		minGap:   discordMinGap,
		now:      time.Now,
		sleep:    sleepCtx,
		seen:     make(map[[32]byte]int64),
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (n *notifier) run(ctx context.Context) {
	n.start = n.now().Unix()
	for {
		n.poll(ctx)
		if !n.sleep(ctx, n.interval) {
			return
		}
	}
}

// poll は 1 回分：出来事を読み、新しいものを送る。
func (n *notifier) poll(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, edgeJSONTimeout)
	defer cancel()
	var resp struct {
		Events []edgeEvent `json:"events"`
	}
	q := url.Values{"limit": {fmt.Sprint(discordEventsLimit)}}
	if err := n.srv.edge.getJSON(pctx, "/internal/v1/events", q, maxEdgeJSONBytes, &resp); err != nil {
		n.log.Warn("discord: cannot read edge events", "err", err.Error())
		return
	}
	// edge は新しい順に返すので、古い順に見ていく
	var fresh []edgeEvent
	for i := len(resp.Events) - 1; i >= 0; i-- {
		ev := resp.Events[i]
		if !discordKinds[ev.Kind] || ev.Time < n.start-discordBackfill {
			continue
		}
		if ev.NodeID != "" && !protocol.NodeIDRe.MatchString(ev.NodeID) {
			continue
		}
		key := eventKey(ev)
		if _, dup := n.seen[key]; dup {
			continue
		}
		n.seen[key] = ev.Time
		fresh = append(fresh, ev)
	}
	n.prune()
	if len(fresh) == 0 {
		return
	}

	names := map[string]string{}
	selfName := ""
	if st, err := n.srv.status.get(pctx); err == nil {
		selfName = st.Name
		for _, p := range st.Peers {
			names[p.NodeID] = p.Name
		}
	}
	for _, msg := range buildMessages(selfName, fresh, names) {
		if !n.wait(ctx) {
			return
		}
		n.send(ctx, msg)
	}
}

func eventKey(ev edgeEvent) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s\x00%s", ev.Time, ev.NodeID, ev.Kind, ev.Detail)))
}

// prune は覚えた出来事を古いものから捨てる（数に上限）。
func (n *notifier) prune() {
	cut := n.now().Add(-discordSeenKeep).Unix()
	for k, t := range n.seen {
		if t < cut {
			delete(n.seen, k)
		}
	}
	for len(n.seen) > discordSeenMax {
		var oldK [32]byte
		oldT := int64(1<<63 - 1)
		for k, t := range n.seen {
			if t < oldT {
				oldK, oldT = k, t
			}
		}
		delete(n.seen, oldK)
	}
}

// wait は前に送ってから minGap 経つまで待つ（1 通 / 5 秒）。
func (n *notifier) wait(ctx context.Context) bool {
	if !n.lastSent.IsZero() {
		if d := n.minGap - n.now().Sub(n.lastSent); d > 0 {
			if !n.sleep(ctx, d) {
				return false
			}
		}
	}
	return true
}

func (n *notifier) send(ctx context.Context, content string) {
	n.lastSent = n.now()
	payload, _ := json.Marshal(map[string]any{
		"content":          content,
		"allowed_mentions": map[string][]string{"parse": {}}, // @everyone などで人を呼ばない
	})
	ctx, cancel := context.WithTimeout(ctx, discordTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhook, bytes.NewReader(payload))
	if err != nil {
		n.log.Warn("discord: bad request")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "aurora-core")
	resp, err := n.hc.Do(req)
	if err != nil {
		// Webhook の URL（秘密）をログに出さない
		n.log.Warn("discord: send failed", "err", stripURLError(err).Error())
		return
	}
	defer resp.Body.Close()
	drain(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		n.log.Warn("discord: send rejected", "status", resp.StatusCode)
	}
}

// formatEvent は出来事 1 件を日本語の 1 行にする（相手から来た文字はコードの中に入れ、リンクにさせない）。
func formatEvent(ev edgeEvent, names map[string]string) string {
	who := ""
	if ev.NodeID != "" {
		who = identity.FormatNodeID(ev.NodeID)
		if name := names[ev.NodeID]; name != "" {
			who = name + "（" + who + "）"
		}
	}
	detail := protocol.SanitizeText(ev.Detail, maxEventDetailRunes, false)
	detail = releaseCodeRe.ReplaceAllString(detail, "*****-*****")
	detail = strings.ReplaceAll(detail, "`", "'")
	at := time.Unix(ev.Time, 0).UTC().Format("2006-01-02 15:04:05 UTC")
	var line string
	switch ev.Kind {
	case "quarantine":
		line = "相手の鯖を隔離しました：" + who
	case "self_isolation":
		line = "この鯖を孤立させました（全部の相手と切断）。解除コードは edge のログで確かめてください"
	case "peer_isolating":
		line = "相手の鯖が孤立化を知らせてきたので隔離しました：" + who
	case "reported_us":
		line = "他の鯖からこの鯖が隔離されたと知らせがありました：" + who
	default:
		line = ev.Kind
	}
	line = protocol.SanitizeText(line, 400, false)
	if detail != "" {
		line += "　理由：`" + detail + "`"
	}
	return "・" + at + "　" + line
}

// buildMessages は送る文をまとめる（1 通 1900 文字まで、1 回に 5 通まで。あふれた分は件数だけ）。
func buildMessages(selfName string, events []edgeEvent, names map[string]string) []string {
	header := "[Aurora-Link]"
	if selfName = protocol.SanitizeText(selfName, protocol.MaxNameRunes, false); selfName != "" {
		header += " " + strings.ReplaceAll(selfName, "`", "'")
	}
	header += "\n"
	var msgs []string
	cur := header
	dropped := 0
	for i, ev := range events {
		line := formatEvent(ev, names) + "\n"
		if len([]rune(cur))+len([]rune(line)) > discordMaxContent {
			if cur != header {
				msgs = append(msgs, strings.TrimRight(cur, "\n"))
			}
			cur = header
			if len(msgs) >= discordMaxPerPoll {
				dropped = len(events) - i
				break
			}
			if len([]rune(header))+len([]rune(line)) > discordMaxContent {
				line = string([]rune(line)[:discordMaxContent-len([]rune(header))-1]) + "\n"
			}
		}
		cur += line
	}
	if dropped == 0 && cur != header {
		msgs = append(msgs, strings.TrimRight(cur, "\n"))
	}
	if dropped > 0 && len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		extra := fmt.Sprintf("\nほか %d 件（管理画面の出来事の記録を見てください）", dropped)
		if len([]rune(last))+len([]rune(extra)) <= 2000 {
			msgs[len(msgs)-1] = last + extra
		}
	}
	return msgs
}
