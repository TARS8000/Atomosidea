package main

// ほかの鯖（Aurora-Link）に見せる印（aurora_share。Docs/AuroraLink.md 4.17）。本物と同じく：
//   - 一覧・詳細の項目すべてに "aurora_share": true|false を付ける
//   - 一覧に ?aurora=1 が付くと、今までの公開の条件に加えて aurora_share が true のものだけ
//   - 詳細は印が無くても今までどおり 200（aurora_share:false）。外に出さないのは core の役目
//
// 試験から印を付け外しするため、試験だけの入口を持つ（本物には無い。ループバックからだけ受ける）：
//
//	GET /_test/aurora-share?kind=video|game|site|team|music&slot=<枠>&on=0|1
//	    → {"kind","slot","id","aurora_share"}（知らない枠は 404）
//
// 試験は `docker compose exec site-b /fakesite fetch http://127.0.0.1:8080/_test/aurora-share?...` で呼ぶ。

import (
	"net"
	"net/http"
	"sync"
)

// shareState は印の今の値（起動時は manifest と同じ。試験の入口で変わる）。
type shareState struct {
	mu  sync.RWMutex
	off map[string]bool // "<kind>:<ID か token>" → 印が無い
}

func shareKey(kind, id string) string { return kind + ":" + id }

func (s *shareState) shared(kind, id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.off[shareKey(kind, id)]
}

func (s *shareState) set(kind, id string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.off == nil {
		s.off = map[string]bool{}
	}
	if on {
		delete(s.off, shareKey(kind, id))
	} else {
		s.off[shareKey(kind, id)] = true
	}
}

// wantsShared は一覧の ?aurora= が印の付いたものだけを求めているか（本物の aurorashare.WantsOnlyShared と同じ："1" か "true"）。
func wantsShared(r *http.Request) bool {
	v := r.URL.Query().Get("aurora")
	return v == "1" || v == "true"
}

// slotID は枠の ID（チームは token）。無ければ ""。
func (s *site) slotID(kind, slot string) string {
	switch kind {
	case "video":
		for _, v := range s.videos {
			if v.Slot == slot {
				return v.Meta.ID
			}
		}
	case appGame, appSite:
		for _, a := range s.apps {
			if a.Kind == kind && a.Slot == slot {
				return a.ID
			}
		}
	case "team":
		for _, t := range s.teams {
			if t.Slot == slot {
				return t.Token
			}
		}
	case "music":
		for _, m := range s.music {
			if m.Slot == slot {
				return m.ID
			}
		}
	}
	return ""
}

func isLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *site) handleShareToggle(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "loopback only"})
		return
	}
	q := r.URL.Query()
	kind, slot := q.Get("kind"), q.Get("slot")
	on := q.Get("on")
	if on != "0" && on != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "on must be 0 or 1"})
		return
	}
	id := s.slotID(kind, slot)
	if id == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown slot"})
		return
	}
	s.share.set(kind, id, on == "1")
	writeJSON(w, http.StatusOK, map[string]any{"kind": kind, "slot": slot, "id": id, "aurora_share": on == "1"})
}
