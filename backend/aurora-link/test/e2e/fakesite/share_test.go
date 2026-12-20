package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"

	"aurora-link/internal/hls"
	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

func toggle(t *testing.T, url, kind, slot string, on bool) {
	t.Helper()
	v := "0"
	if on {
		v = "1"
	}
	code, _, body := get(t, url+"/_test/aurora-share?kind="+kind+"&slot="+slot+"&on="+v, "")
	if code != 200 {
		t.Fatalf("toggle %s/%s: %d %s", kind, slot, code, body)
	}
}

func videoBySlot(t *testing.T, s *site, slot string) *video {
	t.Helper()
	for _, v := range s.videos {
		if v.Slot == slot {
			return v
		}
	}
	t.Fatalf("no video slot %q", slot)
	return nil
}

func musicBySlot(t *testing.T, s *site, slot string) *siteMusic {
	t.Helper()
	for _, m := range s.music {
		if m.Slot == slot {
			return m
		}
	}
	t.Fatalf("no music slot %q", slot)
	return nil
}

// 一覧の ?aurora=1・詳細の aurora_share・試験の入口での付け外しが、本物の siteclient から見て契約どおりか。
func TestAuroraShareFlags(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)
	c := siteclient.New(srv.URL, "localhost")
	c.AppDomain = "localhost"
	ctx := context.Background()
	pub1, noshare := videoBySlot(t, s, "pub1"), videoBySlot(t, s, "noshare")

	// 印なしの動画：素の一覧には出る（aurora_share:false）、?aurora=1 では出ない。詳細は 200 で aurora_share:false
	var plain []siteVideo
	_, _, body := get(t, srv.URL+"/api/videos", "")
	if err := json.Unmarshal(body, &plain); err != nil || len(plain) != 4 {
		t.Fatalf("plain list: %v %s", err, body)
	}
	for _, v := range plain {
		if v.AuroraShare != (v.ID != noshare.Meta.ID) {
			t.Fatalf("plain list aurora_share: %+v", v)
		}
	}
	code, _, body := get(t, srv.URL+"/api/videos/"+noshare.Meta.ID, "")
	if code != 200 || !strings.Contains(string(body), `"aurora_share":false`) {
		t.Fatalf("noshare detail: %d %s", code, body)
	}
	if _, err := c.PublicVideo(ctx, noshare.Meta.ID); !errors.Is(err, siteclient.ErrNotFound) {
		t.Fatalf("noshare via siteclient: %v", err)
	}
	listIDs := func() map[string]bool {
		got, err := c.ListPublic(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, v := range got {
			m[v.ID] = true
		}
		return m
	}
	if ids := listIDs(); !ids[pub1.Meta.ID] || ids[noshare.Meta.ID] || len(ids) != 3 {
		t.Fatalf("siteclient list: %v", ids)
	}

	// 付け外し：pub1 を外すと一覧・詳細から消え、noshare を付けると出る。戻すと元どおり
	toggle(t, srv.URL, "video", "pub1", false)
	toggle(t, srv.URL, "video", "noshare", true)
	if ids := listIDs(); ids[pub1.Meta.ID] || !ids[noshare.Meta.ID] {
		t.Fatalf("after toggle: %v", ids)
	}
	if _, err := c.PublicVideo(ctx, pub1.Meta.ID); !errors.Is(err, siteclient.ErrNotFound) {
		t.Fatalf("pub1 off: %v", err)
	}
	toggle(t, srv.URL, "video", "pub1", true)
	toggle(t, srv.URL, "video", "noshare", false)
	if _, err := c.PublicVideo(ctx, pub1.Meta.ID); err != nil {
		t.Fatalf("pub1 on: %v", err)
	}

	// ゲーム・サイト：印なしは一覧に出ず詳細も ErrNotFound。付けると出る
	for _, k := range []struct{ kind, slot string }{{appGame, "gnoshare"}, {appSite, "snoshare"}} {
		a := appBySlot(t, s, k.slot)
		if _, err := c.PublicApp(ctx, a.Kind, a.ID); !errors.Is(err, siteclient.ErrNotFound) {
			t.Fatalf("%s: %v", k.slot, err)
		}
		toggle(t, srv.URL, k.kind, k.slot, true)
		if _, err := c.PublicApp(ctx, a.Kind, a.ID); err != nil {
			t.Fatalf("%s on: %v", k.slot, err)
		}
		got, err := c.ListApps(ctx, a.Kind, "")
		if err != nil || !strings.Contains(func() string {
			var ids []string
			for _, x := range got {
				ids = append(ids, x.ID)
			}
			return strings.Join(ids, ",")
		}(), a.ID) {
			t.Fatalf("%s list: %v %v", k.slot, got, err)
		}
		toggle(t, srv.URL, k.kind, k.slot, false)
	}

	// チーム：印なしの公開チームは一覧に出ず、詳細も ErrNotFound
	tn := teamBySlot(t, s, "tnoshare")
	if _, err := c.PublicTeam(ctx, tn.Token); !errors.Is(err, siteclient.ErrNotFound) {
		t.Fatalf("tnoshare: %v", err)
	}
	teams, err := c.ListTeams(ctx, "")
	if err != nil || len(teams) != 2 {
		t.Fatalf("teams: %v %v", teams, err)
	}
	toggle(t, srv.URL, "team", "tpub", false)
	if _, err := c.PublicTeam(ctx, teamBySlot(t, s, "tpub").Token); !errors.Is(err, siteclient.ErrNotFound) {
		t.Fatalf("tpub off: %v", err)
	}
	toggle(t, srv.URL, "team", "tpub", true)

	// 知らない枠は 404、値の形違いは 400
	if code, _, _ := get(t, srv.URL+"/_test/aurora-share?kind=video&slot=none&on=1", ""); code != 404 {
		t.Fatalf("unknown slot: %d", code)
	}
	if code, _, _ := get(t, srv.URL+"/_test/aurora-share?kind=video&slot=pub1&on=yes", ""); code != 400 {
		t.Fatalf("bad on: %d", code)
	}
}

// 曲：本物の siteclient で一覧・詳細・HLS・ジャケットが読め、hls の確かめを通る。
func TestMusicWithSiteclient(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)
	c := siteclient.New(srv.URL, "localhost")
	ctx := context.Background()

	got, err := c.ListMusic(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var ids, want []string
	for _, m := range got {
		ids = append(ids, m.ID)
	}
	for _, m := range s.music {
		if m.anonymous() && m.AuroraShare {
			want = append(want, m.ID)
		}
	}
	if strings.Join(ids, ",") != strings.Join(want, ",") || len(want) != 2 {
		t.Fatalf("list: got %v want %v", ids, want)
	}
	if got[0].Title != "site-b 公開の曲" || !got[0].HasCover || got[1].HasCover || got[0].DurationSeconds != musicDuration {
		t.Fatalf("list items: %+v", got)
	}
	if q, err := c.ListMusic(ctx, "sunset"); err != nil || len(q) != 1 || q[0].ID != musicBySlot(t, s, "mpub2").ID {
		t.Fatalf("q by artist: %v %v", q, err)
	}

	for _, m := range s.music {
		sm, err := c.PublicMusic(ctx, m.ID)
		if (err == nil) != (m.anonymous() && m.AuroraShare) {
			t.Fatalf("%s detail: %v", m.Slot, err)
		}
		if err != nil {
			continue
		}
		paths := make([]string, 0, len(m.Files))
		for p := range m.Files {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			rc, _, err := c.OpenMusicHLS(ctx, m.ID, p)
			if err != nil {
				t.Fatalf("%s %s: %v", m.Slot, p, err)
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			sum := sha256.Sum256(b)
			if w, _, _ := m.Files[p].hash(); hex.EncodeToString(sum[:]) != w {
				t.Fatalf("%s %s: bytes differ", m.Slot, p)
			}
			if strings.HasSuffix(p, ".m3u8") {
				if _, err := hls.ValidatePlaylist(b, hls.MusicKindForPath(p)); err != nil {
					t.Fatalf("%s %s: %v", m.Slot, p, err)
				}
			}
		}
		if sm.HasCover() {
			rc, _, err := c.OpenMusicCover(ctx, m.ID, sm.CoverPath)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			if len(b) < 3 || b[0] != 0xff || b[1] != 0xd8 {
				t.Fatalf("%s cover is not jpeg", m.Slot)
			}
		}
	}

	// 印を外すと一覧・詳細から消える
	toggle(t, srv.URL, "music", "mpub", false)
	if _, err := c.PublicMusic(ctx, musicBySlot(t, s, "mpub").ID); !errors.Is(err, siteclient.ErrNotFound) {
		t.Fatalf("mpub off: %v", err)
	}
	if l, _ := c.ListMusic(ctx, ""); len(l) != 1 {
		t.Fatalf("list after off: %v", l)
	}
	// 曲の ID は music-api の形、HLS のパスは protocol の形
	for _, m := range s.music {
		if !protocol.MusicIDRe.MatchString(m.ID) {
			t.Fatalf("music id %q", m.ID)
		}
		for p := range m.Files {
			if !protocol.MusicHLSPathRe.MatchString(p) {
				t.Fatalf("music path %q", p)
			}
		}
	}
	// evil の鯖は曲を持たない
	if e, _ := newSite("site-c", modeEvil); len(e.music) != 0 {
		t.Fatal("evil site has music")
	}
}
