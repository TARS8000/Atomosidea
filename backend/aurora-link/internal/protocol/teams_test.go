package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const testTeamToken = "abcdefghijklmnopqrstu012"

func TestParsePeerPathTeams(t *testing.T) {
	valid := []struct {
		rest string
		want Route
	}{
		{"teams", Route{Kind: KindTeamList}},
		{"teams/" + testTeamToken, Route{Kind: KindTeamDetail, TeamToken: testTeamToken}},
		{"teams/" + testTeamToken + "/posts", Route{Kind: KindTeamPosts, TeamToken: testTeamToken}},
	}
	for _, c := range valid {
		got, ok := ParsePeerPath(c.rest)
		if !ok || got != c.want {
			t.Errorf("ParsePeerPath(%q) = %+v, %v; want %+v", c.rest, got, ok, c.want)
		}
		if got.Rest() != c.rest {
			t.Errorf("Rest() = %q, want %q", got.Rest(), c.rest)
		}
		if !got.Kind.IsTeam() || got.Kind.IsApp() {
			t.Errorf("%q: IsTeam/IsApp wrong", c.rest)
		}
		if got.MaxBytes() != MaxJSONBytes || !strings.HasPrefix(got.ContentType(), "application/json") {
			t.Errorf("%q: MaxBytes/ContentType wrong", c.rest)
		}
		if got.Method() != "GET" {
			t.Errorf("%q: method %s", c.rest, got.Method())
		}
	}
	invalid := []string{
		"teams/", "teams//posts", "teams/" + strings.ToUpper(testTeamToken), "teams/" + testTeamToken[:23],
		"teams/" + testTeamToken + "x", "teams/" + testTeamToken + "/", "teams/" + testTeamToken + "/posts/",
		"teams/" + testTeamToken + "/members", "teams/" + testTeamToken + "/content", "teams/" + testTeamToken + "/posts/x",
		"teams/../videos", "teams/%2e%2e", "teams?x", "team", "teams/" + testTeamToken + "/posts?x",
	}
	for _, rest := range invalid {
		if r, ok := ParsePeerPath(rest); ok {
			t.Errorf("ParsePeerPath(%q) accepted: %+v", rest, r)
		}
	}
	for k, s := range map[Kind]string{KindTeamList: "team_list", KindTeamDetail: "team_detail", KindTeamPosts: "team_posts"} {
		if k.String() != s {
			t.Errorf("%d.String() = %q, want %q", k, k.String(), s)
		}
	}
}

func TestTeamClean(t *testing.T) {
	tm := Team{Token: testTeamToken, Name: " \u202e名前\x00 ", Description: "a\nb", CreatedAt: "2026-12-01T00:00:00.5+09:00", MemberCount: 3}
	if err := tm.Clean(); err != nil {
		t.Fatal(err)
	}
	if tm.Name != "名前" || tm.Description != "a\nb" || tm.CreatedAt != "2026-11-30T15:00:00Z" || tm.MemberCount != 3 {
		t.Errorf("cleaned = %+v", tm)
	}
	for _, mc := range []int{-1, MaxTeamMemberCount + 1} {
		tm := Team{Token: testTeamToken, CreatedAt: "2026-12-01T00:00:00Z", MemberCount: mc}
		if err := tm.Clean(); err != nil || tm.MemberCount != 0 || tm.Name != "(無題)" {
			t.Errorf("member_count %d: %+v %v", mc, tm, err)
		}
	}
	for _, bad := range []Team{
		{Token: "short", CreatedAt: "2026-12-01T00:00:00Z"},
		{Token: testTeamToken, CreatedAt: "yesterday"},
	} {
		if err := bad.Clean(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	long := Team{Token: testTeamToken, Name: strings.Repeat("あ", 300), CreatedAt: "2026-12-01T00:00:00Z"}
	if err := long.Clean(); err != nil || len([]rune(long.Name)) > MaxTeamNameRunes {
		t.Errorf("long name: %d runes, %v", len([]rune(long.Name)), err)
	}
}

func TestTeamListClean(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	old := nowFunc
	nowFunc = func() time.Time { return now }
	defer func() { nowFunc = old }()

	other := "zzzzzzzzzzzzzzzzzzzzzzzz"
	l := TeamList{Teams: []Team{
		{Token: testTeamToken, Name: "a", CreatedAt: "2026-12-01T00:00:00Z"},
		{Token: other, Name: "future", CreatedAt: "2027-01-01T00:00:00Z"},
	}}
	if err := l.Clean(); err != nil {
		t.Fatal(err)
	}
	if len(l.Teams) != 1 || l.Teams[0].Token != testTeamToken {
		t.Errorf("future item not dropped: %+v", l.Teams)
	}
	dup := TeamList{Teams: []Team{{Token: other, CreatedAt: "2026-12-01T00:00:00Z"}, {Token: other, CreatedAt: "2026-12-01T00:00:00Z"}}}
	if err := dup.Clean(); err == nil {
		t.Error("duplicate accepted")
	}
	bad := TeamList{Teams: []Team{{Token: other, CreatedAt: "2026-12-01T00:00:00Z"}, {Token: "x", CreatedAt: "2026-12-01T00:00:00Z"}}}
	if err := bad.Clean(); err == nil {
		t.Error("list with a bad item accepted")
	}
	empty := TeamList{}
	if err := empty.Clean(); err != nil || empty.Teams == nil {
		t.Errorf("empty: %+v %v", empty, err)
	}
	b, _ := json.Marshal(empty)
	if string(b) != `{"teams":[]}` {
		t.Errorf("empty json %s", b)
	}
}

func TestTeamPostClean(t *testing.T) {
	id := "0f0e0d0c-0b0a-4908-8706-050403020100"
	p := TeamPost{ID: id, Title: "", Body: strings.Repeat("b", MaxTeamPostBodyRunes+10), AuthorName: strings.Repeat("n", 100), CreatedAt: "2026-12-01T00:00:00Z"}
	if err := p.Clean(); err != nil {
		t.Fatal(err)
	}
	if p.Title != "(無題)" || len([]rune(p.Body)) > MaxTeamPostBodyRunes || len([]rune(p.AuthorName)) > MaxNameRunes {
		t.Errorf("cleaned = title %q body %d author %d", p.Title, len([]rune(p.Body)), len([]rune(p.AuthorName)))
	}
	for _, bad := range []string{"", "x", strings.ToUpper(id), "0f0e0d0c0b0a490887060504030201000000"} {
		p := TeamPost{ID: bad, CreatedAt: "2026-12-01T00:00:00Z"}
		if err := p.Clean(); err == nil {
			t.Errorf("accepted id %q", bad)
		}
	}
	tooMany := TeamPostList{Posts: make([]TeamPost, MaxTeamPostItems+1)}
	if err := tooMany.Clean(); err == nil {
		t.Error("too many posts accepted")
	}
}

func TestDecodeTeamLists(t *testing.T) {
	l, err := DecodeTeamList([]byte(`{"x":1,"teams":[{"token":"` + testTeamToken + `","name":"n","created_at":"2026-12-01T00:00:00Z","member_count":2,"created_by":"u"}]}`))
	if err != nil || len(l.Teams) != 1 || l.Teams[0].MemberCount != 2 {
		t.Fatalf("decode: %+v %v", l, err)
	}
	for _, bad := range []string{
		`[]`, `{"teams":[1]}`, `{"teams":[],"teams":[]}`, `{"teams":{}}`, `{"teams":[]} x`,
		`{"teams":[` + strings.Repeat(`{},`, MaxTeamListItems) + `{}]}`,
	} {
		if _, err := DecodeTeamList([]byte(bad)); err == nil {
			t.Errorf("DecodeTeamList(%.40q) accepted", bad)
		}
	}
	if l, err := DecodeTeamList([]byte(`{}`)); err != nil || l.Teams == nil {
		t.Errorf("missing key: %+v %v", l, err)
	}
	pl, err := DecodeTeamPostList([]byte(`{"posts":[{"id":"x","author_id":"secret"}]}`))
	if err != nil || len(pl.Posts) != 1 {
		t.Fatalf("decode posts: %+v %v", pl, err)
	}
	if _, err := DecodeTeamPostList([]byte(`{"posts":[` + strings.Repeat(`{},`, MaxTeamPostItems) + `{}]}`)); err == nil {
		t.Error("too many posts decoded")
	}
}

func TestMarshalTeamListsFit(t *testing.T) {
	var l TeamPostList
	for i := 0; i < MaxTeamPostItems; i++ {
		l.Posts = append(l.Posts, TeamPost{ID: "0f0e0d0c-0b0a-4908-8706-050403020100", Body: strings.Repeat("<", MaxTeamPostBodyRunes), CreatedAt: "2026-12-01T00:00:00Z"})
	}
	b, dropped, err := MarshalTeamPostList(l, MaxJSONBytes)
	if err != nil || len(b) > MaxJSONBytes || dropped == 0 {
		t.Fatalf("len %d dropped %d err %v", len(b), dropped, err)
	}
	if _, err := DecodeTeamPostList(b); err != nil {
		t.Errorf("marshalled list does not decode: %v", err)
	}
	tb, dropped, err := MarshalTeamList(TeamList{Teams: []Team{}}, MaxJSONBytes)
	if err != nil || dropped != 0 || string(tb) != `{"teams":[]}` {
		t.Errorf("empty: %s %d %v", tb, dropped, err)
	}
}

func TestHelloSignalTeams(t *testing.T) {
	s, err := DecodeSignal([]byte(`{"type":"heartbeat","node_id":"x","status":"ok","version":"v","time":1,"teams":true}`))
	if err != nil || !s.Teams {
		t.Errorf("signal teams: %+v %v", s, err)
	}
	s, err = DecodeSignal([]byte(`{"type":"heartbeat","node_id":"x","status":"ok","version":"v","time":1}`))
	if err != nil || s.Teams {
		t.Errorf("old signal: %+v %v", s, err)
	}
	b, _ := json.Marshal(Hello{Protocol: 1})
	if strings.Contains(string(b), "teams") {
		t.Errorf("teams not omitted: %s", b)
	}
}
