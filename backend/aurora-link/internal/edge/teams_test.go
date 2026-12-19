package edge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

const (
	teamToken  = "abcdefghijklmnopqrstu012"
	teamPostID = "0f0e0d0c-0b0a-4908-8706-050403020100"
)

func (tn *testNode) setTeams(view, share bool) {
	tn.t.Helper()
	if err := tn.st.Update(func(s *store.State) error {
		s.Settings.TeamsViewEnabled = view
		s.Settings.TeamsShareEnabled = share
		return nil
	}); err != nil {
		tn.t.Fatal(err)
	}
}

// setupTeamsEvil は B が相手 M のチームを見る状態（「見る」が全部 ON・M が見せていると知らせてきた）にする。
func setupTeamsEvil(t *testing.T) (*testNode, *evilPeer) {
	b, m := setupEvil(t, 1e9)
	b.setTeams(true, false)
	b.updatePeer(m.id.NodeID, func(p *store.Peer) { p.AllowTeamsView = true })
	b.n.setRemoteTeams(m.id.NodeID, true)
	return b, m
}

func teamJSON(token string) string {
	return `{"token":"` + token + `","name":"チーム","description":"説明","created_at":"2026-01-01T00:00:00Z","member_count":3}`
}

func teamPostsJSON(id string) string {
	return `{"posts":[{"id":"` + id + `","title":"題","body":"本文\n2 行目","author_name":"太郎","created_at":"2026-01-02T00:00:00Z"}]}`
}

// 見せる条件（4.15.1・4.15.3）：満たさなければ 403 not shared で点数にしない（core に届かない）。満たせば一覧・詳細・投稿を
// core の export から取り次ぐ。hello・心拍の teams は相手ごと。core の応答が決まりに合わなければ 404（点数なし）。
func TestTeamsShareCondition(t *testing.T) {
	fn := newFakeNet()
	a := newTestNode(t, fn, nodeOpt{name: "A"})
	b := newTestNode(t, fn, nodeOpt{name: "B", threshold: 1e9})
	c := newTestNode(t, fn, nodeOpt{name: "C"})
	link(a, b)
	link(c, b)
	cert := certOf(t, a.id)
	coreBody := map[string]string{
		// core が余計な項目（created_by など）を付けても相手には渡らない
		"/export/v1/teams":                         `{"teams":[` + strings.Replace(teamJSON(teamToken), `{`, `{"created_by":"secret-user",`, 1) + `]}`,
		"/export/v1/teams/" + teamToken:            teamJSON(teamToken),
		"/export/v1/teams/" + teamToken + "/posts": strings.Replace(teamPostsJSON(teamPostID), `"title"`, `"author_id":"secret-user","title"`, 1),
	}
	var coreMu sync.Mutex
	b.core.set(func(w http.ResponseWriter, r *http.Request) {
		coreMu.Lock()
		body, ok := coreBody[r.URL.Path]
		coreMu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})
	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, body, err := peerRaw(t, fn, a.id.TunnelIP, cert, b, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}
	hello := func() protocol.Hello {
		t.Helper()
		_, body := get("/aurora/v1/hello")
		var h protocol.Hello
		if err := json.Unmarshal(body, &h); err != nil {
			t.Fatalf("hello: %s", body)
		}
		return h
	}
	paths := []string{"/aurora/v1/teams", "/aurora/v1/teams?q=x", "/aurora/v1/teams/" + teamToken, "/aurora/v1/teams/" + teamToken + "/posts"}
	check403 := func(what string) {
		t.Helper()
		for _, p := range paths {
			if resp, body := get(p); resp.StatusCode != 403 || !strings.Contains(string(body), "not shared") {
				t.Fatalf("%s %s: %d %s", what, p, resp.StatusCode, body)
			}
		}
		if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
			t.Fatalf("%s: scored %v", what, ks)
		}
		if b.core.last() != nil {
			t.Fatalf("%s: request reached core", what)
		}
	}
	// 既定は OFF
	check403("default")
	if hello().Teams {
		t.Fatal("hello teams should be false by default")
	}
	// 全体だけ ON（相手ごとは OFF）
	b.setTeams(false, true)
	check403("share without peer flag")
	// 相手ごとだけ ON
	b.setTeams(false, false)
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowTeamsShare = true })
	check403("peer flag without share")
	// アプリの「見せる」が ON でもチームは見せない（独立）
	b.setApps(false, true)
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowAppsShare = true })
	check403("apps share does not open teams")
	if h := hello(); h.Teams || !h.Apps {
		t.Fatalf("hello with apps only: %+v", h)
	}
	// 動画の share_enabled・allow_share は関係しない
	b.setApps(false, false)
	b.setTeams(false, true)
	if err := b.st.Update(func(s *store.State) error { s.Settings.ShareEnabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if h := hello(); !h.Teams || h.Apps {
		t.Fatalf("hello for A: %+v", h)
	}
	// 一覧（q は core に渡す）
	resp, body := get("/aurora/v1/teams?q=%E3%83%81")
	if resp.StatusCode != 200 || !strings.Contains(string(body), teamToken) || strings.Contains(string(body), "secret-user") {
		t.Fatalf("teams: %d %s", resp.StatusCode, body)
	}
	if last := b.core.last(); last == nil || last.URL.Path != "/export/v1/teams" || last.URL.Query().Get("q") != "チ" {
		t.Fatalf("core not asked with q: %v", last)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("content-type %q", ct)
	}
	// 詳細
	resp, body = get("/aurora/v1/teams/" + teamToken)
	var tm protocol.Team
	if resp.StatusCode != 200 || json.Unmarshal(body, &tm) != nil || tm.Token != teamToken || tm.MemberCount != 3 {
		t.Fatalf("detail: %d %s", resp.StatusCode, body)
	}
	if b.core.last().URL.Path != "/export/v1/teams/"+teamToken || b.core.last().URL.RawQuery != "" {
		t.Fatalf("detail path: %v", b.core.last().URL)
	}
	// 投稿
	resp, body = get("/aurora/v1/teams/" + teamToken + "/posts")
	var pl protocol.TeamPostList
	if resp.StatusCode != 200 || json.Unmarshal(body, &pl) != nil || len(pl.Posts) != 1 || pl.Posts[0].Body != "本文\n2 行目" ||
		strings.Contains(string(body), "secret-user") {
		t.Fatalf("posts: %d %s", resp.StatusCode, body)
	}
	// 公開でない（core の 404）は 404
	if resp, _ := get("/aurora/v1/teams/zzzzzzzzzzzzzzzzzzzzzzzz"); resp.StatusCode != 404 {
		t.Fatalf("core 404: %d", resp.StatusCode)
	}
	if resp, _ := get("/aurora/v1/videos"); resp.StatusCode != 403 {
		t.Fatalf("videos should stay off: %d", resp.StatusCode)
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("valid requests scored %v", ks)
	}
	// C には見せていない（相手ごと）
	_, cbody, err := peerRaw(t, fn, c.id.TunnelIP, certOf(t, c.id), b, "GET /aurora/v1/hello HTTP/1.1\r\nHost: x\r\n\r\n")
	if err != nil || strings.Contains(string(cbody), `"teams":true`) {
		t.Fatalf("hello for C: %v %s", err, cbody)
	}
	// 心拍も相手ごと（アプリとは別に付く）
	b.updatePeer(c.id.NodeID, func(p *store.Peer) { p.AllowAppsShare = true })
	b.setApps(false, true)
	b.n.sendHeartbeats(t.Context())
	if !a.n.remoteTeams(b.id.NodeID) || c.n.remoteTeams(b.id.NodeID) {
		t.Fatalf("heartbeat teams: A=%v C=%v", a.n.remoteTeams(b.id.NodeID), c.n.remoteTeams(b.id.NodeID))
	}
	if !a.n.remoteApps(b.id.NodeID) || !c.n.remoteApps(b.id.NodeID) {
		t.Fatal("heartbeat apps should be kept independently")
	}
	// 見せるのをやめたら次の心拍で false
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowTeamsShare = false })
	b.n.sendHeartbeats(t.Context())
	if a.n.remoteTeams(b.id.NodeID) || !a.n.remoteApps(b.id.NodeID) {
		t.Fatal("remote_teams should be false after share is turned off")
	}
	b.updatePeer(a.id.NodeID, func(p *store.Peer) { p.AllowTeamsShare = true })

	// core の応答が決まりに合わなければ 404（相手の点数にしない）
	for name, h := range map[string]string{
		"/aurora/v1/teams":                         `{"teams":[` + teamJSON("BAD") + `]}`,
		"/aurora/v1/teams/" + teamToken:            teamJSON("bbbbbbbbbbbbbbbbbbbbbbbb"), // トークンが違う
		"/aurora/v1/teams/" + teamToken + "/posts": teamPostsJSON("not-a-uuid"),
	} {
		coreMu.Lock()
		coreBody["/export/v1/"+strings.TrimPrefix(name, "/aurora/v1/")] = h
		coreMu.Unlock()
		if resp, body := get(name); resp.StatusCode != 404 {
			t.Fatalf("bad core %s: %d %s", name, resp.StatusCode, body)
		}
	}
	if ks := b.fmon.kinds(a.id.NodeID); len(ks) != 0 {
		t.Fatalf("core errors scored the peer: %v", ks)
	}
	// 形の違うチームのパスは今までどおり点数（見せていても）
	if resp, _ := get("/aurora/v1/teams/" + teamToken + "/members"); resp.StatusCode != 404 {
		t.Fatalf("members: %d", resp.StatusCode)
	}
	if !b.fmon.has(a.id.NodeID, monitor.KindUnknownPath) {
		t.Fatal("members should be unknown_path")
	}
}

// 取り込む側（4.15.3）：「見る」の条件のどれかが false なら 403 teams not shared で相手に送らない。
// hello・心拍の teams で remote_teams が入れ替わる。無効・隔離で false に戻る。状態に出る。
func TestTeamsNotSentWithoutRemoteTeams(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	m.set(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aurora/v1/hello":
			fmt.Fprintf(w, `{"protocol":1,"node_id":%q,"name":"M","version":"1","sharing":false,"status":"ok","time":1,"teams":true}`, mid)
		case "/aurora/v1/teams":
			fmt.Fprint(w, `{"teams":[`+teamJSON(teamToken)+`]}`)
		case "/aurora/v1/teams/" + teamToken:
			fmt.Fprint(w, teamJSON(teamToken))
		default:
			fmt.Fprint(w, teamPostsJSON(teamPostID))
		}
	})
	paths := []string{"teams", "teams/" + teamToken, "teams/" + teamToken + "/posts"}
	check403 := func(what string) {
		t.Helper()
		for _, p := range paths {
			resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/"+p, "", testKey)
			if resp.StatusCode != 403 || !strings.Contains(string(body), "teams not shared") {
				t.Fatalf("%s %s: %d %s", what, p, resp.StatusCode, body)
			}
			if m.hitCount("/aurora/v1/"+p) != 0 {
				t.Fatalf("%s: request sent to the peer", what)
			}
		}
	}
	// 「見る」が OFF（相手ごとも OFF）
	check403("view off")
	// 相手ごとだけ ON
	b.updatePeer(mid, func(p *store.Peer) { p.AllowTeamsView = true })
	b.n.setRemoteTeams(mid, true)
	check403("global view off")
	// 全体だけ ON
	b.setTeams(true, false)
	b.updatePeer(mid, func(p *store.Peer) { p.AllowTeamsView = false })
	check403("peer view off")
	// 相手が見せていると知らせてきていない（アプリの remote_apps では代わりにならない）
	b.updatePeer(mid, func(p *store.Peer) { p.AllowTeamsView = true })
	b.n.setRemoteTeams(mid, false)
	b.n.setRemoteApps(mid, true)
	check403("remote_teams false")
	// hello で知る
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/hello", "", testKey); resp.StatusCode != 200 {
		t.Fatal("hello")
	}
	if !b.n.remoteTeams(mid) || b.n.remoteApps(mid) {
		t.Fatalf("hello teams not recorded: teams=%v apps=%v", b.n.remoteTeams(mid), b.n.remoteApps(mid))
	}
	for _, p := range paths {
		if resp, body := b.call("GET", "/internal/v1/fetch/"+mid+"/"+p, "", testKey); resp.StatusCode != 200 {
			t.Fatalf("after hello %s: %d %s", p, resp.StatusCode, body)
		}
	}
	// q は相手に渡す
	if resp, _ := b.call("GET", "/internal/v1/fetch/"+mid+"/teams?q=abc", "", testKey); resp.StatusCode != 200 {
		t.Fatal("teams with q")
	}
	// 状態に出る
	_, sbody := b.call("GET", "/internal/v1/status", "", testKey)
	var st struct {
		Settings map[string]any `json:"settings"`
		Peers    []map[string]any
	}
	if err := json.Unmarshal(sbody, &st); err != nil || st.Settings["teams_view_enabled"] != true || st.Settings["teams_share_enabled"] != false ||
		st.Peers[0]["allow_teams_view"] != true || st.Peers[0]["allow_teams_share"] != false || st.Peers[0]["remote_teams"] != true {
		t.Fatalf("status: %s", sbody)
	}
	// 心拍に teams が無ければ false（古い版の相手）
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Apps: true})
	if b.n.remoteTeams(mid) || !b.n.remoteApps(mid) {
		t.Fatal("heartbeat without teams should clear remote_teams only")
	}
	b.n.handleSignal(b.peer(mid), protocol.Signal{Type: protocol.SignalHeartbeat, NodeID: mid, Status: "ok", Teams: true})
	if !b.n.remoteTeams(mid) || b.n.remoteApps(mid) {
		t.Fatal("heartbeat teams not recorded")
	}
	// 無効にすると false
	resp, body := b.call("PATCH", "/internal/v1/peers/"+mid, `{"enabled":false}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("patch: %d %s", resp.StatusCode, body)
	}
	if b.n.remoteTeams(mid) {
		t.Fatal("disable should clear remote_teams")
	}
	// 隔離すると false
	b.updatePeer(mid, func(p *store.Peer) { p.Enabled = true })
	b.n.setRemoteTeams(mid, true)
	b.n.quarantine(mid, "test", "test", false)
	if b.n.remoteTeams(mid) {
		t.Fatal("quarantine should clear remote_teams")
	}
}

// 取り込む側の形の違うチームのパスは 400 と core_violation（相手には送らない）。
func TestTeamsFetchBadPathIsCoreViolation(t *testing.T) {
	fn := newFakeNet()
	b := newTestNode(t, fn, nodeOpt{name: "B", tripLimit: map[string]int{TripwireCoreViolation: 100}})
	known, _ := identity.Generate()
	b.addPeer(peerRecord(known, "K"))
	cv := b.trips[TripwireCoreViolation]
	for _, p := range []string{
		"teams/ABCDEFGHIJKLMNOPQRSTU012",        // 大文字
		"teams/abc",                             // 短い
		"teams/" + teamToken + "/members",       // 知らない下位
		"teams/" + teamToken + "/posts/x",       // 深すぎ
		"teams/" + teamToken + "/",              // 末尾の /
		"teams/../" + teamToken,                 // 辿り
		"teams/" + teamToken + "/posts/../../x", // 辿り
	} {
		before := cv.count()
		resp, body := b.call("GET", "/internal/v1/fetch/"+known.NodeID+"/"+p, "", testKey)
		if resp.StatusCode != 400 {
			t.Fatalf("%s: %d %s", p, resp.StatusCode, body)
		}
		if cv.count() != before+1 {
			t.Fatalf("%s: not a core violation", p)
		}
	}
}

// 取り込む側の中身の検査（4.15.3）：決まりに合わない応答は 502 と invalid_response（など）の点数。
func TestTeamsFetchRejectsBadResponses(t *testing.T) {
	b, m := setupTeamsEvil(t)
	mid := m.id.NodeID
	base := "/internal/v1/fetch/" + mid + "/"
	future := `{"token":"` + teamToken + `","name":"n","description":"","created_at":"2999-01-01T00:00:00Z","member_count":1}`
	cases := []struct {
		name, path, body string
		status           int
		kind             monitor.Kind
	}{
		{"list not json", "teams", `{"teams":[`, 502, monitor.KindInvalidResponse},
		{"list not object", "teams", `[]`, 502, monitor.KindInvalidResponse},
		{"list bad token", "teams", `{"teams":[` + teamJSON("BAD") + `]}`, 502, monitor.KindInvalidResponse},
		{"list duplicate", "teams", `{"teams":[` + teamJSON(teamToken) + `,` + teamJSON(teamToken) + `]}`, 502, monitor.KindInvalidResponse},
		{"list number items", "teams", `{"teams":[0,0,0]}`, 502, monitor.KindInvalidResponse},
		{"list bad time", "teams", `{"teams":[` + strings.Replace(teamJSON(teamToken), "2026-01-01T00:00:00Z", "yesterday", 1) + `]}`, 502, monitor.KindInvalidResponse},
		{"detail bad json", "teams/" + teamToken, `{"token":`, 502, monitor.KindInvalidResponse},
		{"detail other token", "teams/" + teamToken, teamJSON("bbbbbbbbbbbbbbbbbbbbbbbb"), 502, monitor.KindInvalidResponse},
		{"detail bad token", "teams/" + teamToken, teamJSON("x"), 502, monitor.KindInvalidResponse},
		{"posts bad id", "teams/" + teamToken + "/posts", teamPostsJSON("NOT-A-UUID"), 502, monitor.KindInvalidResponse},
		{"posts not json", "teams/" + teamToken + "/posts", `nope`, 502, monitor.KindInvalidResponse},
		{"posts duplicate", "teams/" + teamToken + "/posts", `{"posts":[` + strings.TrimSuffix(strings.TrimPrefix(teamPostsJSON(teamPostID), `{"posts":[`), `]}`) + `,` +
			strings.TrimSuffix(strings.TrimPrefix(teamPostsJSON(teamPostID), `{"posts":[`), `]}`) + `]}`, 502, monitor.KindInvalidResponse},
		{"too large", "teams", `{"teams":[],"x":"` + strings.Repeat("a", protocol.MaxJSONBytes) + `"}`, 502, monitor.KindOversizeResp},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m.set(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, c.body) })
			before := len(b.fmon.kinds(mid))
			resp, body := b.call("GET", base+c.path, "", testKey)
			if resp.StatusCode != c.status {
				t.Fatalf("status %d want %d: %s", resp.StatusCode, c.status, body)
			}
			ks := b.fmon.kinds(mid)[before:]
			if len(ks) != 1 || ks[0] != c.kind {
				t.Fatalf("events %v want %s", ks, c.kind)
			}
		})
	}
	// 整えて渡す：未来の日時は詳細では今に直し、一覧からは落とす。知らない項目は落とす
	m.set(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/teams") {
			fmt.Fprint(w, `{"teams":[`+future+`]}`)
			return
		}
		fmt.Fprint(w, strings.Replace(future, `{`, `{"created_by":"u1","is_public":true,`, 1))
	})
	before := len(b.fmon.kinds(mid))
	resp, body := b.call("GET", base+"teams", "", testKey)
	if resp.StatusCode != 200 || string(body) != `{"teams":[]}` {
		t.Fatalf("future list: %d %s", resp.StatusCode, body)
	}
	resp, body = b.call("GET", base+"teams/"+teamToken, "", testKey)
	if resp.StatusCode != 200 || strings.Contains(string(body), "2999") || strings.Contains(string(body), "created_by") || strings.Contains(string(body), "is_public") {
		t.Fatalf("future detail: %d %s", resp.StatusCode, body)
	}
	if ks := b.fmon.kinds(mid)[before:]; len(ks) != 0 {
		t.Fatalf("valid responses scored: %v", ks)
	}
	// 相手の 404・403 はそのまま（点数なし）
	m.set(func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"not shared"}`, 403) })
	if resp, _ := b.call("GET", base+"teams", "", testKey); resp.StatusCode != 403 {
		t.Fatalf("peer 403: %d", resp.StatusCode)
	}
	if ks := b.fmon.kinds(mid)[before:]; len(ks) != 0 {
		t.Fatalf("peer 403 scored: %v", ks)
	}
}

// 内部 API の相手の追加・変更・設定の新しい項目（省けば OFF・変えない）。
func TestTeamsInternalAPIFields(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	if p := b.peer(mid); p.AllowTeamsView || p.AllowTeamsShare {
		t.Fatal("default should be off")
	}
	resp, body := b.call("PATCH", "/internal/v1/peers/"+mid, `{"allow_teams_view":true}`, testKey)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"allow_teams_view":true`) || !strings.Contains(string(body), `"allow_teams_share":false`) {
		t.Fatalf("patch: %d %s", resp.StatusCode, body)
	}
	if p := b.peer(mid); !p.AllowTeamsView || p.AllowTeamsShare || p.AllowAppsView || !p.AllowView {
		t.Fatalf("patch fields: %+v", p)
	}
	if resp, _ := b.call("PATCH", "/internal/v1/peers/"+mid, `{"allow_teams_share":true}`, testKey); resp.StatusCode != 200 {
		t.Fatal("patch share")
	}
	if p := b.peer(mid); !p.AllowTeamsView || !p.AllowTeamsShare {
		t.Fatalf("patch should not reset omitted fields: %+v", p)
	}
	resp, body = b.call("PUT", "/internal/v1/settings", `{"teams_view_enabled":true}`, testKey)
	if resp.StatusCode != 200 {
		t.Fatalf("settings: %d %s", resp.StatusCode, body)
	}
	if s := b.st.Snapshot().Settings; !s.TeamsViewEnabled || s.TeamsShareEnabled || s.AppsViewEnabled {
		t.Fatalf("settings: %+v", s)
	}
	if resp, _ := b.call("PUT", "/internal/v1/settings", `{"teams_share_enabled":true}`, testKey); resp.StatusCode != 200 {
		t.Fatal("settings share")
	}
	if s := b.st.Snapshot().Settings; !s.TeamsViewEnabled || !s.TeamsShareEnabled {
		t.Fatalf("settings: %+v", s)
	}
	resp, _ = b.call("PUT", "/internal/v1/settings", `{"teams_view_enabled":"yes"}`, testKey)
	if resp.StatusCode != 400 {
		t.Fatalf("bad type accepted: %d", resp.StatusCode)
	}
}

// 公開モードを OFF にしたら自動の相手の remote_teams も忘れる（forgetAutoRemoteFlags）。
func TestTeamsForgetAutoRemoteFlags(t *testing.T) {
	b, m := setupEvil(t, 1e9)
	mid := m.id.NodeID
	b.updatePeer(mid, func(p *store.Peer) { p.Origin = store.OriginPublic })
	b.n.setRemoteTeams(mid, true)
	b.n.forgetAutoRemoteFlags(b.st.Snapshot())
	if b.n.remoteTeams(mid) {
		t.Fatal("auto peer remote_teams should be forgotten")
	}
	// 招待の相手は忘れない
	b.updatePeer(mid, func(p *store.Peer) { p.Origin = "" })
	b.n.setRemoteTeams(mid, true)
	b.n.forgetAutoRemoteFlags(b.st.Snapshot())
	if !b.n.remoteTeams(mid) {
		t.Fatal("invite peer remote_teams should be kept")
	}
}
