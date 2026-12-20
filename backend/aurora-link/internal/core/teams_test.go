package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unsafe"

	"aurora-link/internal/protocol"
)

// ---- 試験の道具（チーム。4.15） ----

const (
	teamTok  = "abcdefghijklmnopqrstu012"
	teamTok2 = "abcdefghijklmnopqrstu013"
	postID   = "0f0e0d0c-0b0a-4908-8706-050403020100"
)

type ttp struct {
	id, name                                       string
	enabled, view, quar, online, teamsView, remote bool
}

func teamsStatusJSON(enabled, isolated, teamsView bool, peers ...ttp) string {
	type p struct {
		NodeID         string `json:"node_id"`
		Name           string `json:"name"`
		Enabled        bool   `json:"enabled"`
		AllowView      bool   `json:"allow_view"`
		Quarantined    bool   `json:"quarantined"`
		Online         bool   `json:"online"`
		AllowTeamsView bool   `json:"allow_teams_view"`
		AllowTeamShare bool   `json:"allow_teams_share"`
		RemoteTeams    bool   `json:"remote_teams"`
	}
	ps := []p{}
	for _, x := range peers {
		ps = append(ps, p{x.id, x.name, x.enabled, x.view, x.quar, x.online, x.teamsView, true, x.remote})
	}
	b, _ := json.Marshal(map[string]any{
		"node_id": strings.Repeat("z", 32),
		"name":    "この鯖",
		"settings": map[string]any{"enabled": enabled, "share_enabled": true, "apps_view_enabled": false,
			"teams_view_enabled": teamsView, "teams_share_enabled": true},
		"isolation": map[string]any{"isolated": isolated},
		"peers":     ps,
	})
	return string(b)
}

// teamPeer は「チームを見る」条件を満たす相手。
func teamPeer(id string) ttp {
	return ttp{id: id, name: "peer-" + id[:1], enabled: true, online: true, teamsView: true, remote: true}
}

func teamListJSON(prefix string, n int, base time.Time) string {
	var ts []protocol.Team
	for i := 0; i < n; i++ {
		ts = append(ts, protocol.Team{Token: fmt.Sprintf("%s%020d", prefix, i), Name: fmt.Sprintf("%s-%d", prefix, i),
			CreatedAt: base.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339), MemberCount: i})
	}
	b, _ := json.Marshal(protocol.TeamList{Teams: ts})
	return string(b)
}

// ---- 利用者向け（4.15.5） ----

func TestUserTeamsEndpoints(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	st := teamsStatusJSON(true, false, true,
		teamPeer(nodeB),
		teamPeer(nodeC), // 見せるのをやめたばかり（403）
		ttp{id: nodeD, name: "videos only", enabled: true, view: true, online: true},
		ttp{id: nodeE, name: "teams offline", enabled: true, teamsView: true, remote: true},
		teamPeer(nodeF), // 誤り
	)
	h := newHarness(t, edgeMux(st, func(w http.ResponseWriter, r *http.Request, node, rest string) {
		switch {
		case node == nodeC:
			writeJ(w, 403, `{"error":"teams not shared"}`)
		case node == nodeF:
			writeJ(w, 502, `{"error":"bad"}`)
		case rest == "teams":
			writeJ(w, 200, teamListJSON("bbbb", 3, base))
		case rest == "teams/"+teamTok:
			writeJ(w, 200, `{"token":"`+teamTok+`","name":"<x>","description":"d","created_at":"2026-01-01T00:00:00Z","member_count":3,"id":"secret-uuid"}`)
		case rest == "teams/"+teamTok2:
			writeJ(w, 200, `{"token":"`+teamTok+`","name":"x","created_at":"2026-01-01T00:00:00Z"}`) // トークンが違う
		case rest == "teams/"+teamTok+"/posts":
			writeJ(w, 200, `{"posts":[{"id":"`+postID+`","title":"t","body":"b\nc","author_name":"a","author_id":"secret-author","created_at":"2026-01-01T00:00:00Z"}]}`)
		case rest == "teams/"+teamTok2+"/posts":
			writeJ(w, 200, `{"posts":[{"id":"not-a-uuid","title":"t","created_at":"2026-01-01T00:00:00Z"}]}`)
		default:
			writeJ(w, 404, `{"error":"not_found"}`)
		}
	}), nil)

	// status
	w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
	if !strings.Contains(w.Body.String(), `"teams":{"enabled":true,"peers_online":3}`) {
		t.Fatalf("status: %s", w.Body)
	}
	// peers：動画だけ・チームだけの相手も出る
	w = serve(h.pub, "GET", "/api/aurora/peers", "", nil)
	peers := decode[struct{ Peers []publicPeer }](t, w).Peers
	got := map[string]publicPeer{}
	for _, p := range peers {
		got[p.NodeID] = p
	}
	if len(peers) != 5 || !got[nodeB].Teams || got[nodeB].Videos || got[nodeB].Apps || !got[nodeD].Videos || got[nodeD].Teams ||
		!got[nodeE].Teams || got[nodeE].Online {
		t.Fatalf("peers: %s", w.Body)
	}
	// 集めた一覧：403 は黙って飛ばす、ほかの誤りは errors、オフラインの相手には聞かない
	w = serve(h.pub, "GET", "/api/aurora/teams", "", nil)
	var agg struct {
		Teams []struct {
			Token       string `json:"token"`
			NodeID      string `json:"node_id"`
			NodeName    string `json:"node_name"`
			MemberCount int    `json:"member_count"`
		} `json:"teams"`
		Errors []peerError `json:"errors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &agg); err != nil || w.Code != 200 {
		t.Fatalf("teams: %d %s", w.Code, w.Body)
	}
	if len(agg.Teams) != 3 || len(agg.Errors) != 1 || agg.Errors[0].NodeID != nodeF || agg.Teams[0].NodeID != nodeB ||
		agg.Teams[0].NodeName != "peer-b" || agg.Teams[1].MemberCount != 1 {
		t.Fatalf("teams: %s", w.Body)
	}
	if h.edge.count("/internal/v1/fetch/"+nodeE) != 0 || h.edge.count("/internal/v1/fetch/"+nodeD) != 0 {
		t.Fatal("asked an offline or videos-only peer")
	}
	// ?q= は edge に渡る
	serve(h.pub, "GET", "/api/aurora/teams?q=abc", "", nil)
	found := false
	for _, c := range h.edge.list() {
		if c.Path == "/internal/v1/fetch/"+nodeB+"/teams" && c.Query == "q=abc" {
			found = true
		}
	}
	if !found {
		t.Fatal("q not forwarded")
	}
	// 相手 1 つの一覧
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams?q=x", "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"node_name":"peer-b"`) || len(decode[struct{ Teams []nodeTeam }](t, w).Teams) != 3 {
		t.Fatalf("peer teams: %d %s", w.Code, w.Body)
	}
	if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeC+"/teams", "", nil); w.Code != 403 {
		t.Fatalf("peer forbidden: %d", w.Code)
	}
	// 詳細：出さない項目は落とし、文字は整える
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams/"+teamTok, "", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "<x>") ||
		!strings.Contains(w.Body.String(), `"member_count":3`) || !strings.Contains(w.Body.String(), `"node_id":"`+nodeB+`"`) {
		t.Fatalf("detail: %d %s", w.Code, w.Body)
	}
	if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams/"+teamTok2, "", nil); w.Code != 502 {
		t.Fatalf("token mismatch: %d", w.Code)
	}
	// 投稿
	w = serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams/"+teamTok+"/posts", "", nil)
	pl := decode[protocol.TeamPostList](t, w)
	if w.Code != 200 || len(pl.Posts) != 1 || pl.Posts[0].Body != "b\nc" || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("posts: %d %s", w.Code, w.Body)
	}
	if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams/"+teamTok2+"/posts", "", nil); w.Code != 502 {
		t.Fatalf("bad posts: %d", w.Code)
	}
	if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams/"+strings.Repeat("z", 24)+"/posts", "", nil); w.Code != 404 {
		t.Fatalf("missing posts: %d", w.Code)
	}
	// 見てはいけない相手・形の違うパスは edge に送らずに 404
	n := h.edge.count("/internal/v1/fetch/")
	for _, p := range []string{
		"/api/aurora/peers/" + nodeD + "/teams",
		"/api/aurora/peers/" + nodeD + "/teams/" + teamTok,
		"/api/aurora/peers/" + nodeD + "/teams/" + teamTok + "/posts",
		"/api/aurora/peers/" + nodeG + "/teams",
		"/api/aurora/peers/" + nodeB + "/teams/ABCDEFGHIJKLMNOPQRSTU012",
		"/api/aurora/peers/" + nodeB + "/teams/short",
		"/api/aurora/peers/" + nodeB + "/teams/" + teamTok + "/members",
		"/api/aurora/peers/" + nodeB + "/teams/" + teamTok + "/posts/" + postID,
	} {
		if w := serve(h.pub, "GET", p, "", nil); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if h.edge.count("/internal/v1/fetch/") != n {
		t.Fatal("request reached edge")
	}
}

// 「見る」条件（4.15.1）のどれかが欠ければ、一覧は空・詳細は 404 で edge に送らない。
func TestUserTeamsConditions(t *testing.T) {
	cases := []struct {
		name     string
		status   string
		viewable bool
		enabled  bool
	}{
		{"viewable", teamsStatusJSON(true, false, true, teamPeer(nodeB)), true, true},
		{"teams view off", teamsStatusJSON(true, false, false, teamPeer(nodeB)), false, false},
		{"link disabled", teamsStatusJSON(false, false, true, teamPeer(nodeB)), false, false},
		{"isolated", teamsStatusJSON(true, true, true, teamPeer(nodeB)), false, false},
		{"peer teams view off", teamsStatusJSON(true, false, true, ttp{id: nodeB, enabled: true, online: true, remote: true}), false, true},
		{"peer not sharing", teamsStatusJSON(true, false, true, ttp{id: nodeB, enabled: true, online: true, teamsView: true}), false, true},
		{"peer quarantined", teamsStatusJSON(true, false, true, ttp{id: nodeB, enabled: true, online: true, quar: true, teamsView: true, remote: true}), false, true},
		{"peer disabled", teamsStatusJSON(true, false, true, ttp{id: nodeB, online: true, teamsView: true, remote: true}), false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, edgeMux(c.status, func(w http.ResponseWriter, r *http.Request, node, rest string) {
				switch rest {
				case "teams":
					writeJ(w, 200, teamListJSON("bbbb", 1, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
				case "teams/" + teamTok:
					writeJ(w, 200, `{"token":"`+teamTok+`","name":"x","created_at":"2026-01-01T00:00:00Z"}`)
				default:
					writeJ(w, 200, `{"posts":[]}`)
				}
			}), nil)
			w := serve(h.pub, "GET", "/api/aurora/status", "", nil)
			if want := fmt.Sprintf(`"teams":{"enabled":%t,`, c.enabled); !strings.Contains(w.Body.String(), want) {
				t.Fatalf("status: %s", w.Body)
			}
			w = serve(h.pub, "GET", "/api/aurora/teams", "", nil)
			if c.viewable != strings.Contains(w.Body.String(), `"node_id":"`+nodeB+`"`) {
				t.Fatalf("aggregate: %s", w.Body)
			}
			if !c.enabled && w.Body.String() != `{"teams":[],"errors":[]}` {
				t.Fatalf("disabled aggregate: %s", w.Body)
			}
			want := 404
			if c.viewable {
				want = 200
			}
			for _, p := range []string{"/teams", "/teams/" + teamTok, "/teams/" + teamTok + "/posts"} {
				if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+p, "", nil); w.Code != want {
					t.Errorf("%s: %d want %d", p, w.Code, want)
				}
			}
			if !c.viewable && h.edge.count("/internal/v1/fetch/") != 0 {
				t.Fatal("request reached edge")
			}
		})
	}
}

// edge が active:false と答えた相手（公開モードを OFF にした自動の相手）のチームは見せない。
func TestTeamsInactivePeerHidden(t *testing.T) {
	b, _ := json.Marshal(map[string]any{
		"node_id":   strings.Repeat("z", 32),
		"settings":  map[string]any{"enabled": true, "teams_view_enabled": true},
		"isolation": map[string]any{"isolated": false},
		"peers": []any{map[string]any{"node_id": nodeB, "enabled": true, "online": true, "active": false,
			"allow_teams_view": true, "remote_teams": true}},
	})
	h := newHarness(t, edgeMux(string(b), nil), nil)
	if w := serve(h.pub, "GET", "/api/aurora/peers/"+nodeB+"/teams", "", nil); w.Code != 404 {
		t.Fatalf("inactive: %d", w.Code)
	}
	if w := serve(h.pub, "GET", "/api/aurora/peers", "", nil); strings.Contains(w.Body.String(), nodeB) {
		t.Fatalf("peers: %s", w.Body)
	}
}

// 集めた一覧の listFlights のキーは種類ごと（チームと動画の ?q= なしの一覧を取り違えない）。
func TestTeamsListCacheKeySeparate(t *testing.T) {
	st := teamsStatusJSON(true, false, true, ttp{id: nodeB, name: "b", enabled: true, view: true, online: true, teamsView: true, remote: true})
	h := newHarness(t, edgeMux(st, func(w http.ResponseWriter, r *http.Request, node, rest string) {
		switch rest {
		case "teams":
			writeJ(w, 200, teamListJSON("bbbb", 2, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
		case "videos":
			writeJ(w, 200, videoListJSON("vid", 1, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Hour))
		}
	}), nil)
	for i := 0; i < 2; i++ {
		if w := serve(h.pub, "GET", "/api/aurora/videos", "", nil); !strings.Contains(w.Body.String(), `"videos":[{`) {
			t.Fatalf("videos: %s", w.Body)
		}
		w := serve(h.pub, "GET", "/api/aurora/teams", "", nil)
		if len(decode[struct{ Teams []nodeTeam }](t, w).Teams) != 2 {
			t.Fatalf("teams: %s", w.Body)
		}
	}
	if n := h.edge.count("/internal/v1/fetch/" + nodeB + "/teams"); n != 1 {
		t.Fatalf("teams list should be cached: %d", n)
	}
}

// ---- export（4.15.4） ----

func siteTeam(token string, public bool, name string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "11111111-2222-4333-8444-555555555555", "token": token, "name": name, "description": "説明",
		"is_public": public, "auto_approve": true, "allow_member_invite": true, "created_by": "creator-uuid",
		"created_at": "2026-12-01T10:00:00+09:00", "member_count": 4, "aurora_share": true,
	})
	return string(b)
}

const privTok = "privateteamtoken00000000"

func fakeTeamSite() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/teams":
			writeJ(w, 200, "["+siteTeam(teamTok, true, "Alpha")+","+siteTeam(teamTok2, true, "beta")+","+siteTeam(privTok, false, "alpha hidden")+"]")
		case "/api/teams/" + teamTok:
			writeJ(w, 200, siteTeam(teamTok, true, "Alpha"))
		case "/api/teams/" + privTok:
			// 匿名の詳細は非公開チームも返す
			writeJ(w, 200, siteTeam(privTok, false, "hidden"))
		case "/api/teams/" + teamTok + "/content", "/api/teams/" + privTok + "/content":
			writeJ(w, 200, `[{"id":"`+postID+`","team_id":"team-uuid","author_id":"author-uuid","author_name":"名前","title":"題","body":"本文","created_at":"2026-12-01T10:00:00Z"}]`)
		default:
			writeJ(w, 404, `{"error":"team not found"}`)
		}
	}
}

func TestExportTeams(t *testing.T) {
	h := newHarness(t, nil, fakeTeamSite())
	hdr := exportHdr()
	// 一覧：公開だけ、出さない項目は落とす、q は名前・説明に大文字小文字を区別せず
	w := serve(h.exp, "GET", "/export/v1/teams", "", hdr)
	l := decode[protocol.TeamList](t, w)
	if w.Code != 200 || len(l.Teams) != 2 || l.Teams[0].Token != teamTok || l.Teams[0].MemberCount != 4 ||
		l.Teams[0].CreatedAt != "2026-12-01T01:00:00Z" {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	for _, leak := range []string{"creator-uuid", "11111111", "auto_approve", "allow_member_invite", "is_public", "hidden", `"id"`} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("leaked %q: %s", leak, w.Body)
		}
	}
	w = serve(h.exp, "GET", "/export/v1/teams?q=ALPHA", "", hdr)
	if l := decode[protocol.TeamList](t, w); len(l.Teams) != 1 || l.Teams[0].Token != teamTok {
		t.Fatalf("q: %s", w.Body)
	}
	for _, c := range h.site.list() {
		if c.Path == "/api/teams" && c.Query != "aurora=1" {
			t.Fatalf("q sent to site: %q", c.Query)
		}
	}
	// 詳細：公開だけ
	w = serve(h.exp, "GET", "/export/v1/teams/"+teamTok, "", hdr)
	if w.Code != 200 || strings.Contains(w.Body.String(), "creator-uuid") || !strings.Contains(w.Body.String(), `"member_count":4`) {
		t.Fatalf("detail: %d %s", w.Code, w.Body)
	}
	for _, tok := range []string{privTok, strings.Repeat("z", 24)} {
		if w := serve(h.exp, "GET", "/export/v1/teams/"+tok, "", hdr); w.Code != 404 {
			t.Fatalf("%s: %d", tok, w.Code)
		}
	}
	// 投稿：先に公開を確かめる（非公開なら投稿の API に聞かない）
	w = serve(h.exp, "GET", "/export/v1/teams/"+teamTok+"/posts", "", hdr)
	pl := decode[protocol.TeamPostList](t, w)
	if w.Code != 200 || len(pl.Posts) != 1 || pl.Posts[0].AuthorName != "名前" {
		t.Fatalf("posts: %d %s", w.Code, w.Body)
	}
	for _, leak := range []string{"team-uuid", "author-uuid", "team_id", "author_id"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("leaked %q: %s", leak, w.Body)
		}
	}
	if w := serve(h.exp, "GET", "/export/v1/teams/"+privTok+"/posts", "", hdr); w.Code != 404 {
		t.Fatalf("private posts: %d", w.Code)
	}
	if h.site.count("/api/teams/"+privTok+"/content") != 0 {
		t.Fatal("private team content asked")
	}
	// 公開は publicCache で覚える（キーは t:<token>）
	if e, ok := h.s.public.get("t:" + teamTok); !ok || !e.public {
		t.Fatal("public cache")
	}
	if e, ok := h.s.public.get("t:" + privTok); !ok || e.public {
		t.Fatal("negative cache")
	}
	detail := func() int { return h.site.count("/api/teams/"+teamTok) - h.site.count("/api/teams/"+teamTok+"/") }
	before := detail()
	for i := 0; i < 3; i++ {
		serve(h.exp, "GET", "/export/v1/teams/"+teamTok+"/posts", "", hdr)
	}
	if detail() != before {
		t.Fatal("posts should use the cached public check")
	}
	// 形の違うパス
	for _, p := range []string{"/export/v1/teams/" + teamTok + "/members", "/export/v1/teams/UPPERCASEUPPERCASEUPPERC", "/export/v1/teams/" + teamTok + "/posts/" + postID} {
		if w := serve(h.exp, "GET", p, "", hdr); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

func TestExportTeamsSiteErrors(t *testing.T) {
	h := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) })
	if w := serve(h.exp, "GET", "/export/v1/teams", "", exportHdr()); w.Code != 503 {
		t.Fatalf("busy: %d", w.Code)
	}
	h2 := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	if w := serve(h2.exp, "GET", "/export/v1/teams/"+teamTok, "", exportHdr()); w.Code != 502 {
		t.Fatalf("down: %d", w.Code)
	}
}

// 長い本文・説明の一覧も 1 MiB に収めて返す（後ろから落とす）。
func TestExportTeamPostsFitMaxJSON(t *testing.T) {
	long := strings.Repeat("語", protocol.MaxTeamPostBodyRunes)
	h := newHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/teams/" + teamTok:
			writeJ(w, 200, siteTeam(teamTok, true, "a"))
		case "/api/teams/" + teamTok + "/content":
			var items []string
			for i := 0; i < 50; i++ {
				items = append(items, fmt.Sprintf(`{"id":"0f0e0d0c-0b0a-4908-8706-%012d","title":"t","body":%q,"created_at":"2026-12-01T10:00:00Z"}`, i, long))
			}
			writeJ(w, 200, "["+strings.Join(items, ",")+"]")
		}
	})
	w := serve(h.exp, "GET", "/export/v1/teams/"+teamTok+"/posts", "", exportHdr())
	if w.Code != 200 || w.Body.Len() > protocol.MaxJSONBytes {
		t.Fatalf("posts: %d %d", w.Code, w.Body.Len())
	}
	l, err := protocol.DecodeTeamPostList(w.Body.Bytes())
	if err != nil || len(l.Posts) == 0 || len(l.Posts) == 50 {
		t.Fatalf("decoded %v %d", err, len(l.Posts))
	}
}

// ---- メモリの上限（limits.go） ----

func TestTeamsListBudget(t *testing.T) {
	if listFlightReserve < teamListReserve {
		t.Fatal("listFlightReserve must cover the team list")
	}
	ts := make([]protocol.Team, protocol.MaxTeamListItems, 2*protocol.MaxTeamListItems)
	for i := range ts {
		ts[i] = protocol.Team{Token: teamTok, Name: strings.Repeat("語", protocol.MaxTeamNameRunes),
			Description: strings.Repeat("😀", protocol.MaxDescRunes), CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	if n := teamsBytes(ts); n > teamListReserve {
		t.Fatalf("largest team list %d > %d", n, teamListReserve)
	}
	if sz := unsafe.Sizeof(protocol.Team{}); sz > teamHeaderBytes {
		t.Fatalf("protocol.Team %d > teamHeaderBytes", sz)
	}
	// 集めた一覧の 1 件は動画の見積もり（aggItemMaxJSON・aggItemBytes）に収まる
	worst := nodeTeam{protocol.Team{Token: teamTok, Name: strings.Repeat("<", protocol.MaxTeamNameRunes),
		Description: strings.Repeat("<", protocol.MaxDescRunes), CreatedAt: time.Now().UTC().Format(time.RFC3339),
		MemberCount: protocol.MaxTeamMemberCount}, nodeB, strings.Repeat("<", protocol.MaxNameRunes)}
	if b, _ := json.Marshal(worst); len(b) > aggItemMaxJSON {
		t.Fatalf("largest team item %d > %d", len(b), aggItemMaxJSON)
	}
	if sz := unsafe.Sizeof(aggTeamItem{}); sz > aggItemBytes {
		t.Fatalf("aggTeamItem %d > %d", sz, aggItemBytes)
	}
}
