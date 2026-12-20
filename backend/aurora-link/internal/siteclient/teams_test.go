package siteclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aurora-link/internal/protocol"
)

func teamToken(i int) string { return fmt.Sprintf("tok%021d", i) }

// siteTeamJSON は team-service の応答の形（出さない項目も入れる）。
func siteTeamJSON(i int, public bool, name, desc string) string {
	return fmt.Sprintf(`{"id":"11111111-2222-4333-8444-%012d","token":%q,"name":%q,"description":%q,"is_public":%t,`+
		`"auto_approve":true,"allow_member_invite":true,"created_by":"creator-uuid","created_at":"2026-01-01T00:00:00Z","member_count":%d,"aurora_share":true}`,
		i, teamToken(i), name, desc, public, i)
}

func sitePostJSON(i int) string {
	return fmt.Sprintf(`{"id":"0f0e0d0c-0b0a-4908-8706-%012d","team_id":"team-uuid","author_id":"author-uuid","author_name":"名前",`+
		`"title":"t%d","body":"本文\n2 行目","created_at":"2026-01-01T00:00:00Z"}`, i, i)
}

func teamServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("credentials sent: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "localhost")
}

func TestListTeamsFilters(t *testing.T) {
	var gotQuery string
	c := teamServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/teams" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		io.WriteString(w, "["+strings.Join([]string{
			siteTeamJSON(1, true, "Alpha Team", "first"),
			siteTeamJSON(2, false, "Alpha Private", "secret"), // 非公開（一覧にも出さない）
			siteTeamJSON(3, true, "beta", "the ALPHA crew"),
			`{"token":5}`,                       // 型の違う項目は落とす
			siteTeamJSON(1, true, "dup", "dup"), // 重複
			strings.Replace(siteTeamJSON(4, true, "bad", ""), teamToken(4), "BAD", 1), // トークンの形
		}, ",")+"]")
	})
	ts, err := c.ListTeams(context.Background(), "")
	if err != nil || len(ts) != 2 || ts[0].Token != teamToken(1) || ts[1].Token != teamToken(3) || ts[0].MemberCount != 1 {
		t.Fatalf("list: %v %+v", err, ts)
	}
	if gotQuery != "aurora=1" {
		t.Fatalf("query forwarded: %q", gotQuery)
	}
	// q は名前・説明に大文字小文字を区別せず
	ts, err = c.ListTeams(context.Background(), "aLpHa")
	if err != nil || len(ts) != 2 {
		t.Fatalf("q: %v %+v", err, ts)
	}
	ts, err = c.ListTeams(context.Background(), "crew")
	if err != nil || len(ts) != 1 || ts[0].Token != teamToken(3) {
		t.Fatalf("q desc: %v %+v", err, ts)
	}
	if ts, err := c.ListTeams(context.Background(), "secret"); err != nil || len(ts) != 0 {
		t.Fatalf("private leaked: %+v", ts)
	}
	if _, err := c.ListTeams(context.Background(), strings.Repeat("a", 1000)); err == nil {
		t.Fatal("long q accepted")
	}
}

func TestListTeamsStopsAt100AndNoLeak(t *testing.T) {
	c := teamServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "[")
		for i := 0; i < 3000; i++ {
			if i > 0 {
				io.WriteString(w, ",")
			}
			if _, err := io.WriteString(w, siteTeamJSON(i, i%4 != 0, fmt.Sprintf("n%d", i), "")); err != nil {
				return
			}
		}
		io.WriteString(w, "]")
	})
	ts, err := c.ListTeams(context.Background(), "")
	if err != nil || len(ts) != protocol.MaxTeamListItems {
		t.Fatalf("%v %d", err, len(ts))
	}
	l := protocol.TeamList{Teams: ts}
	b, _, _ := protocol.MarshalTeamList(l, protocol.MaxJSONBytes)
	for _, leak := range []string{"creator-uuid", "auto_approve", "allow_member_invite", "is_public", "11111111-", `"id"`} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("leaked %q", leak)
		}
	}
}

func TestListTeamsShapes(t *testing.T) {
	body := ""
	c := teamServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
	body = "null"
	if ts, err := c.ListTeams(context.Background(), ""); err != nil || len(ts) != 0 {
		t.Fatalf("null: %v %d", err, len(ts))
	}
	for _, bad := range []string{`{}`, `[`, `[1,2`, `"x"`} {
		body = bad
		if _, err := c.ListTeams(context.Background(), ""); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// member_count の無い（古い）team-service は 0
	body = `[{"token":"` + teamToken(1) + `","name":"x","is_public":true,"aurora_share":true,"created_at":"2026-01-01T00:00:00Z"}]`
	if ts, err := c.ListTeams(context.Background(), ""); err != nil || len(ts) != 1 || ts[0].MemberCount != 0 || ts[0].Description != "" {
		t.Fatalf("no count: %v %+v", err, ts)
	}
}

func TestPublicTeam(t *testing.T) {
	c := teamServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/teams/" + teamToken(1):
			io.WriteString(w, siteTeamJSON(1, true, "pub", "d"))
		case "/api/teams/" + teamToken(2):
			// 匿名の詳細は非公開チームも返す
			io.WriteString(w, siteTeamJSON(2, false, "pri", "d"))
		case "/api/teams/" + teamToken(3):
			io.WriteString(w, siteTeamJSON(4, true, "other", "d")) // トークンが違う
		case "/api/teams/" + teamToken(5):
			w.WriteHeader(500)
		default:
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"team not found"}`)
		}
	})
	st, err := c.PublicTeam(context.Background(), teamToken(1))
	if err != nil || st.Token != teamToken(1) {
		t.Fatalf("public: %v %+v", err, st)
	}
	pt, err := st.ToProtocol()
	if err != nil || pt.Name != "pub" || pt.MemberCount != 1 {
		t.Fatalf("protocol: %v %+v", err, pt)
	}
	for _, tok := range []string{teamToken(2), teamToken(3), teamToken(9), "BAD", "../api/auth/me"} {
		if _, err := c.PublicTeam(context.Background(), tok); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", tok, err)
		}
	}
	var se *StatusError
	if _, err := c.PublicTeam(context.Background(), teamToken(5)); !errors.As(err, &se) || se.Code != 500 {
		t.Fatalf("500: %v", err)
	}
}

func TestTeamPosts(t *testing.T) {
	c := teamServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/teams/" + teamToken(1) + "/content":
			io.WriteString(w, "[")
			for i := 0; i < 500; i++ {
				if i > 0 {
					io.WriteString(w, ",")
				}
				if i == 1 {
					io.WriteString(w, `{"id":"not-a-uuid","title":"x","created_at":"2026-01-01T00:00:00Z"},`)
				}
				if _, err := io.WriteString(w, sitePostJSON(i)); err != nil {
					return
				}
			}
			io.WriteString(w, "]")
		case "/api/teams/" + teamToken(2) + "/content":
			w.WriteHeader(401)
		case "/api/teams/" + teamToken(3) + "/content":
			w.WriteHeader(403)
		default:
			w.WriteHeader(404)
		}
	})
	ps, err := c.TeamPosts(context.Background(), teamToken(1))
	if err != nil || len(ps) != protocol.MaxTeamPostItems || ps[0].Title != "t0" || ps[0].Body != "本文\n2 行目" || ps[0].AuthorName != "名前" {
		t.Fatalf("posts: %v %d %+v", err, len(ps), ps)
	}
	b, _, _ := protocol.MarshalTeamPostList(protocol.TeamPostList{Posts: ps}, protocol.MaxJSONBytes)
	for _, leak := range []string{"team-uuid", "author-uuid", "team_id", "author_id", "not-a-uuid"} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("leaked %q", leak)
		}
	}
	for _, tok := range []string{teamToken(2), teamToken(3), teamToken(4), "BAD"} {
		if _, err := c.TeamPosts(context.Background(), tok); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", tok, err)
		}
	}
}
