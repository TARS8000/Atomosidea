package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"

	"aurora-link/internal/apps"
	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

func appBySlot(t *testing.T, s *site, slot string) *siteApp {
	t.Helper()
	for _, a := range s.apps {
		if a.Slot == slot {
			return a
		}
	}
	t.Fatalf("no app slot %q", slot)
	return nil
}

// 本物の siteclient（core の export が使うもの）で偽の Atomosidea を読み、形が合っていることを確かめる。
func TestAppsWithSiteclient(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)
	c := siteclient.New(srv.URL, "localhost")
	c.AppDomain = "localhost"
	ctx := context.Background()

	for _, kind := range []string{protocol.AppGame, protocol.AppSite} {
		got, err := c.ListApps(ctx, kind, "")
		if err != nil {
			t.Fatalf("%s list: %v", kind, err)
		}
		var ids, want []string
		for _, a := range got {
			ids = append(ids, a.ID)
		}
		for _, a := range s.apps {
			if a.Kind == kind && a.ExpectListed {
				want = append(want, a.ID)
			}
		}
		sort.Strings(ids)
		sort.Strings(want)
		if strings.Join(ids, ",") != strings.Join(want, ",") || len(want) != 1 {
			t.Fatalf("%s list: got %v want %v", kind, ids, want)
		}
	}

	for _, a := range s.apps {
		sa, err := c.PublicApp(ctx, a.Kind, a.ID)
		if a.ExpectPublic != (err == nil) {
			t.Fatalf("%s detail: public=%v err=%v", a.Slot, a.ExpectPublic, err)
		}
		if err != nil {
			if !errors.Is(err, siteclient.ErrNotFound) {
				t.Fatalf("%s: %v", a.Slot, err)
			}
			continue
		}
		if _, err := sa.ToProtocol(); (err == nil) != a.ExpectListed {
			t.Fatalf("%s ToProtocol: %v", a.Slot, err)
		}
		if a.Thumb != sa.HasThumbnail() {
			t.Fatalf("%s thumbnail", a.Slot)
		}
		if sa.HasThumbnail() {
			rc, _, err := c.OpenAppThumbnail(ctx, a.Kind, sa.ThumbnailPath)
			if err != nil {
				t.Fatalf("%s thumbnail: %v", a.Slot, err)
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			if !bytes.HasPrefix(b, []byte("\x89PNG")) {
				t.Fatalf("%s thumbnail not png", a.Slot)
			}
		}
	}

	// ファイル：ゲームの Build/*.gz は gzip の印、静的サイトの fake.png（中身は HTML）は CheckPrefix で断られる
	for _, slot := range []string{"gpub", "spub", "gpriv"} {
		a := appBySlot(t, s, slot)
		for p, f := range a.Files {
			ap, ok := protocol.ParseAppPath(p)
			if !ok {
				t.Fatalf("%s/%s: not a valid app path", slot, p)
			}
			rc, size, gz, err := c.OpenAppFile(ctx, a.ID, ap)
			if err != nil {
				t.Fatalf("%s/%s: %v", slot, p, err)
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			sum := sha256.Sum256(b)
			want, _, _ := f.hash()
			if hex.EncodeToString(sum[:]) != want || size != int64(len(b)) {
				t.Fatalf("%s/%s: bytes differ", slot, p)
			}
			if gz != (f.encoding == "gzip") || gz != strings.HasSuffix(p, ".gz") {
				t.Fatalf("%s/%s: gzip=%v", slot, p, gz)
			}
			err = apps.CheckPrefix(ap, gz, b[:min(len(b), apps.PrefixLen)])
			if (err == nil) != (p != "fake.png") {
				t.Fatalf("%s/%s: CheckPrefix %v", slot, p, err)
			}
		}
	}
	if _, _, _, err := c.OpenAppFile(ctx, appBySlot(t, s, "gpub").ID, protocol.AppPath{Path: "missing.js", Ext: "js"}); !errors.Is(err, siteclient.ErrNotFound) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestAppsAnonymousRules(t *testing.T) {
	s, srv := newTestServer(t, "site-b", modeNormal)
	cases := map[string]int{
		"/api/games/" + appBySlot(t, s, "gpub").ID:                        200,
		"/api/games/" + appBySlot(t, s, "gpriv").ID:                       404,
		"/api/games/" + appBySlot(t, s, "gteam").ID:                       403,
		"/api/static-sites/" + appBySlot(t, s, "spub").ID:                 200,
		"/api/static-sites/" + appBySlot(t, s, "spriv").ID:                404,
		"/api/static-sites/" + appBySlot(t, s, "steam").ID:                404,
		"/api/static-sites/" + appBySlot(t, s, "gpub").ID:                 404, // 種類違い
		"/games/thumbnails/" + appBySlot(t, s, "gpub").ID + ".png":        200,
		"/static-sites/thumbnails/" + appBySlot(t, s, "gpub").ID + ".png": 404,
	}
	for p, want := range cases {
		if code, _, _ := get(t, srv.URL+p, ""); code != want {
			t.Fatalf("%s: %d want %d", p, code, want)
		}
	}
	// 管理者のトークンなら見える（core が利用者のトークンを付けないことを e2e でログから確かめる）
	if code, _, _ := get(t, srv.URL+"/api/games/"+appBySlot(t, s, "gpriv").ID, adminToken); code != 200 {
		t.Fatalf("admin: %d", code)
	}
	// Host が <ID>.<なにか> のときだけファイル。ほかの Host ではふつうの API
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/Build/game.wasm.gz", nil)
	req.Host = appBySlot(t, s, "gpub").ID + ".localhost:8080"
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" || !bytes.HasPrefix(b, []byte{0x1f, 0x8b, 0x08}) {
		t.Fatalf("wasm.gz: %d %q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
	}
	if code, _, _ := get(t, srv.URL+"/Build/game.wasm.gz", ""); code != 404 {
		t.Fatalf("no app host: %d", code)
	}
	// evil の鯖はアプリを持たない
	e, _ := newSite("site-c", modeEvil)
	if len(e.apps) != 0 {
		t.Fatal("evil site has apps")
	}
}
