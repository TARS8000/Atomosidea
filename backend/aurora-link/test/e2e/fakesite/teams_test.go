package main

import (
	"encoding/json"
	"regexp"
	"testing"
	"time"
)

var (
	teamTokenRe = regexp.MustCompile(`^[a-z0-9]{24}$`)
	uuidRe      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func teamBySlot(t *testing.T, s *site, slot string) *siteTeam {
	t.Helper()
	for _, tm := range s.teams {
		if tm.Slot == slot {
			return tm
		}
	}
	t.Fatalf("no team slot %q", slot)
	return nil
}

func TestTeamsDeterministic(t *testing.T) {
	a, _ := newSite("site-b", modeNormal)
	b, _ := newSite("site-b", modeNormal)
	c, _ := newSite("site-a", modeNormal)
	if len(a.teams) != 4 {
		t.Fatalf("teams: %d", len(a.teams))
	}
	for i := range a.teams {
		ta, tb, tc := a.teams[i], b.teams[i], c.teams[i]
		if ta.Token != tb.Token || ta.ID != tb.ID || ta.Token == tc.Token || ta.ID == tc.ID {
			t.Fatalf("team %s: tokens/ids must be stable and depend on the name", ta.Slot)
		}
		if !teamTokenRe.MatchString(ta.Token) || !uuidRe.MatchString(ta.ID) || !uuidRe.MatchString(ta.CreatedBy) {
			t.Fatalf("team %s: bad token/id %q %q", ta.Slot, ta.Token, ta.ID)
		}
		for j, p := range ta.Posts {
			if !uuidRe.MatchString(p.ID) || p.ID != tb.Posts[j].ID {
				t.Fatalf("post %s: bad id %q", ta.Slot, p.ID)
			}
		}
	}
}

func TestTeamsAnonymous(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)
	pub, pub2, priv := teamBySlot(t, s, "tpub"), teamBySlot(t, s, "tpub2"), teamBySlot(t, s, "tpriv")

	// 一覧：公開チームだけ、新しい順、member_count と外に出してはいけない項目つき（本物と同じ）
	code, hdr, body := get(t, srv.URL+"/api/teams?aurora=1&q=nothing-matches", "")
	if code != 200 || hdr.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("list: %d %s", code, hdr.Get("Content-Type"))
	}
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0]["token"] != pub.Token || list[1]["token"] != pub2.Token {
		t.Fatalf("list: %s", body)
	}
	for _, k := range []string{"id", "created_by", "auto_approve", "allow_member_invite", "member_count", "is_public", "contact_email"} {
		if _, ok := list[0][k]; !ok {
			t.Fatalf("list item has no %q: %s", k, body)
		}
	}
	if list[0]["member_count"] != float64(3) || list[0]["is_public"] != true || list[0]["id"] != pub.ID {
		t.Fatalf("list item: %v", list[0])
	}
	created, err := time.Parse(time.RFC3339, list[0]["created_at"].(string))
	if err != nil || !created.Equal(pub.CreatedAt) {
		t.Fatalf("created_at: %v %v", list[0]["created_at"], err)
	}

	// 詳細：非公開チームも返す（is_public:false、member_count なし）。無いトークンは 404
	var d map[string]any
	code, _, body = get(t, srv.URL+"/api/teams/"+priv.Token, "")
	if code != 200 || json.Unmarshal(body, &d) != nil || d["is_public"] != false || d["token"] != priv.Token {
		t.Fatalf("private detail: %d %s", code, body)
	}
	if _, ok := d["member_count"]; ok {
		t.Fatalf("private detail must not have member_count: %s", body)
	}
	d = nil
	code, _, body = get(t, srv.URL+"/api/teams/"+pub.Token, "")
	if code != 200 || json.Unmarshal(body, &d) != nil || d["is_public"] != true || d["member_count"] != float64(3) {
		t.Fatalf("public detail: %d %s", code, body)
	}
	if code, _, _ = get(t, srv.URL+"/api/teams/"+teamToken("site-b", "none"), ""); code != 404 {
		t.Fatalf("unknown token: %d", code)
	}
	if code, _, _ = get(t, srv.URL+"/api/teams/mine", ""); code != 401 {
		t.Fatalf("mine: %d", code)
	}

	// 投稿：公開チームは匿名で新しい順（author_id・team_id つき）。非公開チームは匿名なら 401、一般 403、管理者 200
	var posts []map[string]any
	code, _, body = get(t, srv.URL+"/api/teams/"+pub.Token+"/content", "")
	if code != 200 || json.Unmarshal(body, &posts) != nil || len(posts) != 2 {
		t.Fatalf("public content: %d %s", code, body)
	}
	if posts[0]["id"] != pub.Posts[0].ID || posts[0]["title"] != "site-b 二つ目の投稿" ||
		posts[0]["author_id"] != pub.Posts[0].AuthorID || posts[0]["team_id"] != pub.ID || posts[1]["body"] != "本文の一行目。\n二行目。" {
		t.Fatalf("public content: %s", body)
	}
	code, _, body = get(t, srv.URL+"/api/teams/"+pub2.Token+"/content", "")
	if code != 200 || string(body) != "[]" {
		t.Fatalf("empty content: %d %s", code, body)
	}
	for auth, want := range map[string]int{"": 401, userToken: 403, adminToken: 200} {
		if code, _, _ = get(t, srv.URL+"/api/teams/"+priv.Token+"/content", auth); code != want {
			t.Fatalf("private content auth=%q: %d want %d", auth, code, want)
		}
	}
}

// 悪い鯖（site-c）も同じチームを返す（チームの細工は試験の範囲の外。A が C を見るときに壊れないこと）。
func TestTeamsEvilSiteSame(t *testing.T) {
	s, srv := newTestServer(t, "site-c", modeEvil)
	if len(s.teams) != 4 {
		t.Fatalf("teams: %d", len(s.teams))
	}
	if code, _, _ := get(t, srv.URL+"/api/teams", ""); code != 200 {
		t.Fatalf("list: %d", code)
	}
}
