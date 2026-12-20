package siteclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"aurora-link/internal/protocol"
)

// ---- ほかの鯖に見せる印（aurora_share。4.17）：一覧の項目に印が無い・false なら落とし、詳細は ErrNotFound ----

func TestAuroraShareFilter(t *testing.T) {
	ctx := context.Background()
	share := func(v any) string {
		if v == nil {
			return ""
		}
		return fmt.Sprintf(`,"aurora_share":%v`, v)
	}
	// 印：true・false・無い（無い版の API は出さない）
	marks := []any{true, false, nil}
	video := func(i int, m any) string {
		return fmt.Sprintf(`{"id":"vvvvvvvvv%d","title":"t","status":"public","team_id":"","created_at":"2026-12-01T10:00:00Z"%s}`, i, share(m))
	}
	game := func(i int, m any) string {
		return fmt.Sprintf(`{"id":"gggggggg0%d","title":"t","status":"public","team_id":"","native_width":1,"native_height":1,"created_at":"2026-12-01T10:00:00Z"%s}`, i, share(m))
	}
	team := func(i int, m any) string {
		return fmt.Sprintf(`{"token":"%s","name":"n","is_public":true,"created_at":"2026-12-01T10:00:00Z"%s}`, teamToken(i), share(m))
	}
	music := func(i int, m any) string {
		return fmt.Sprintf(`{"id":"mmmmmmmmm%d","title":"t","status":"public","team_id":"","created_at":"2026-12-01T10:00:00Z"%s}`, i, share(m))
	}
	list := func(f func(int, any) string) string {
		var out []string
		for i, m := range marks {
			out = append(out, f(i, m))
		}
		return "[" + strings.Join(out, ",") + "]"
	}
	_, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.URL.Query().Get("aurora") != "1" && (p == "/api/videos" || p == "/api/games" || p == "/api/teams" || p == "/api/music") {
			t.Errorf("list without aurora=1: %s?%s", p, r.URL.RawQuery)
		}
		var i int
		switch {
		case p == "/api/videos":
			writeJSON(w, list(video))
		case p == "/api/games":
			writeJSON(w, list(game))
		case p == "/api/teams":
			writeJSON(w, list(team))
		case p == "/api/music":
			writeJSON(w, list(music))
		case scan(p, "/api/videos/vvvvvvvvv%d", &i):
			writeJSON(w, video(i, marks[i]))
		case scan(p, "/api/games/gggggggg0%d", &i):
			writeJSON(w, game(i, marks[i]))
		case scan(p, "/api/music/mmmmmmmmm%d", &i):
			writeJSON(w, music(i, marks[i]))
		case strings.HasPrefix(p, "/api/teams/"):
			for i := range marks {
				if p == "/api/teams/"+teamToken(i) {
					writeJSON(w, team(i, marks[i]))
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	vs, err := c.ListPublic(ctx, "")
	if err != nil || len(vs) != 1 || vs[0].ID != "vvvvvvvvv0" {
		t.Fatalf("videos: %v %+v", err, vs)
	}
	as, err := c.ListApps(ctx, protocol.AppGame, "")
	if err != nil || len(as) != 1 || as[0].ID != "gggggggg00" {
		t.Fatalf("games: %v %+v", err, as)
	}
	ts, err := c.ListTeams(ctx, "")
	if err != nil || len(ts) != 1 || ts[0].Token != teamToken(0) {
		t.Fatalf("teams: %v %+v", err, ts)
	}
	ms, err := c.ListMusic(ctx, "")
	if err != nil || len(ms) != 1 || ms[0].ID != "mmmmmmmmm0" {
		t.Fatalf("music: %v %+v", err, ms)
	}
	if _, err := c.PublicVideo(ctx, "vvvvvvvvv0"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PublicApp(ctx, protocol.AppGame, "gggggggg00"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PublicTeam(ctx, teamToken(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PublicMusic(ctx, "mmmmmmmmm0"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 3; i++ {
		if _, err := c.PublicVideo(ctx, fmt.Sprintf("vvvvvvvvv%d", i)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("video %d: %v", i, err)
		}
		if _, err := c.PublicApp(ctx, protocol.AppGame, fmt.Sprintf("gggggggg0%d", i)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("game %d: %v", i, err)
		}
		if _, err := c.PublicTeam(ctx, teamToken(i)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("team %d: %v", i, err)
		}
		if _, err := c.PublicMusic(ctx, fmt.Sprintf("mmmmmmmmm%d", i)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("music %d: %v", i, err)
		}
	}
}

func scan(p, format string, i *int) bool {
	n, err := fmt.Sscanf(p, format, i)
	return err == nil && n == 1 && p == fmt.Sprintf(format, *i)
}

// ---- 音楽（4.16.4） ----

func musicJSON(id, status, team string, share bool, cover string) string {
	return fmt.Sprintf(`{"id":%q,"title":"曲‮名","artist":"歌手\n名","description":"説明\n2 行目","uploader_id":"secret","team_id":%q,`+
		`"status":%q,"processing_details":"internal","playlist_path":"/api/music/%s/stream/playlist.m3u8","cover_path":%q,`+
		`"duration_seconds":215.4,"cover_scanning":false,"created_at":"2026-12-01T10:00:00.5+09:00","aurora_share":%t}`,
		id, team, status, id, cover, share)
}

func TestListMusic(t *testing.T) {
	fs, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/music" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, "["+strings.Join([]string{
			musicJSON("aaaaaaaaa1", "public", "", true, "/api/music/aaaaaaaaa1/cover/0123456789abcdef.jpg"),
			musicJSON("aaaaaaaaa2", "processing", "", true, ""),
			musicJSON("aaaaaaaaa3", "public", "team", true, ""),
			musicJSON("aaaaaaaaa4", "public", "", false, ""),
			musicJSON("BADBADBAD5", "public", "", true, ""),
			musicJSON("aaaaaaaaa6", "public", "", true, "/api/music/aaaaaaaaa1/cover/0123456789abcdef.jpg"), // 別の曲のジャケット
			musicJSON("aaaaaaaaa7", "public", "", true, "/api/music/aaaaaaaaa7/cover/../../x"),
			`{"id":5}`,
			musicJSON("aaaaaaaaa1", "public", "", true, ""), // 重複
		}, ",")+"]")
	})
	ms, err := c.ListMusic(context.Background(), "猫")
	if err != nil || len(ms) != 3 {
		t.Fatalf("%v %+v", err, ms)
	}
	m := ms[0]
	if m.ID != "aaaaaaaaa1" || m.Title != "曲名" || m.Artist != "歌手 名" || m.Description != "説明\n2 行目" || !m.HasCover ||
		m.DurationSeconds != 215.4 || m.CreatedAt != "2026-12-01T01:00:00Z" {
		t.Fatalf("first: %+v", m)
	}
	if ms[1].ID != "aaaaaaaaa6" || ms[1].HasCover || ms[2].ID != "aaaaaaaaa7" || ms[2].HasCover {
		t.Fatalf("cover paths: %+v", ms[1:])
	}
	if q := fs.requests()[0].Query; q != "aurora=1&q=%E7%8C%AB" {
		t.Fatalf("query %q", q)
	}
	if _, err := c.ListMusic(context.Background(), strings.Repeat("x", protocol.MaxQueryRunes+1)); err == nil {
		t.Fatal("long query accepted")
	}
}

func TestPublicMusicAndFiles(t *testing.T) {
	fs, c := newSite(t, func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/api/music/aaaaaaaaa1":
			writeJSON(w, musicJSON("aaaaaaaaa1", "public", "", true, "/api/music/aaaaaaaaa1/cover/c.jpg"))
		case p == "/api/music/aaaaaaaaa2":
			writeJSON(w, musicJSON("aaaaaaaaa2", "public", "t", true, ""))
		case p == "/api/music/aaaaaaaaa3":
			writeJSON(w, musicJSON("aaaaaaaaa1", "public", "", true, "")) // 違う ID
		case p == "/api/music/aaaaaaaaa4":
			http.Error(w, "x", http.StatusForbidden)
		case p == "/api/music/aaaaaaaaa5":
			http.Error(w, "x", http.StatusInternalServerError)
		case strings.HasPrefix(p, "/api/music/aaaaaaaaa1/"):
			io.WriteString(w, "body:"+p)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	m, err := c.PublicMusic(ctx, "aaaaaaaaa1")
	if err != nil || !m.HasCover() {
		t.Fatalf("%+v %v", m, err)
	}
	for _, id := range []string{"aaaaaaaaa2", "aaaaaaaaa3", "aaaaaaaaa4", "aaaaaaaaa9", "AAAAAAAAA1", "../x"} {
		if _, err := c.PublicMusic(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	var se *StatusError
	if _, err := c.PublicMusic(ctx, "aaaaaaaaa5"); !errors.As(err, &se) || se.Code != 500 {
		t.Fatalf("500: %v", err)
	}
	for _, p := range []string{"playlist.m3u8", "128k/playlist.m3u8", "64k/segment000.ts"} {
		body, _, err := c.OpenMusicHLS(ctx, "aaaaaaaaa1", p)
		if err != nil {
			t.Fatal(p, err)
		}
		b, _ := io.ReadAll(body)
		body.Close()
		if string(b) != "body:/api/music/aaaaaaaaa1/stream/"+p {
			t.Fatalf("%s: %q", p, b)
		}
	}
	before := len(fs.requests())
	for _, p := range []string{"360p/playlist.m3u8", "../x", "64k/segment1.ts", "64k/../../x.ts", "x"} {
		if _, _, err := c.OpenMusicHLS(ctx, "aaaaaaaaa1", p); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", p, err)
		}
	}
	for _, cp := range []string{"/api/music/aaaaaaaaa2/cover/c.jpg", "/api/music/aaaaaaaaa1/cover/..", "/videos/thumbnails/x", "/api/music/aaaaaaaaa1/cover/a/b"} {
		if _, _, err := c.OpenMusicCover(ctx, "aaaaaaaaa1", cp); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", cp, err)
		}
	}
	if n := len(fs.requests()); n != before {
		t.Fatalf("bad paths reached the site: %d", n-before)
	}
	body, _, err := c.OpenMusicCover(ctx, "aaaaaaaaa1", "/api/music/aaaaaaaaa1/cover/c.jpg")
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
}
