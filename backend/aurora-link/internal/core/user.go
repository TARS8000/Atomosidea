package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/protocol"
	"aurora-link/internal/siteclient"
)

const (
	// aggregateConcurrency は集めた一覧 1 つで同時に問い合わせる相手の数（JSON の枠 userJSONBudget の 1 件 1 MiB で
	// 数えた 8 より小さく、1 つの一覧で枠を埋めない）。
	aggregateConcurrency = 6
	aggregatePeerTimeout = 8 * time.Second
	aggregateTimeout     = 20 * time.Second
	aggregateMaxPeers    = 32
	aggregateMaxVideos   = 200
)

// PublicHandler は :8080 の handler（/api/aurora/... だけ。ほかは 404）。
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/aurora/healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/aurora/status", s.handleStatus)
	mux.HandleFunc("GET /api/aurora/peers", s.handlePeers)
	mux.HandleFunc("GET /api/aurora/videos", s.handleAllVideos)
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos", s.handlePeerVideos)
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos/{id}", s.handlePeerVideo)
	mux.HandleFunc("GET /api/aurora/media-auth", s.handleMediaAuth)
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos/{id}/thumbnail", func(w http.ResponseWriter, r *http.Request) {
		s.handleMedia(w, r, false)
	})
	mux.HandleFunc("GET /api/aurora/peers/{node}/videos/{id}/hls/{path...}", func(w http.ResponseWriter, r *http.Request) {
		s.handleMedia(w, r, true)
	})
	// ゲーム・静的サイト（Docs/AuroraLink.md 4.13.7）
	for _, kind := range []string{protocol.AppGame, protocol.AppSite} {
		plural := protocol.AppPlural(kind)
		mux.HandleFunc("GET /api/aurora/"+plural, func(w http.ResponseWriter, r *http.Request) { s.handleAllApps(w, r, kind) })
		mux.HandleFunc("GET /api/aurora/peers/{node}/"+plural, func(w http.ResponseWriter, r *http.Request) { s.handlePeerApps(w, r, kind) })
		mux.HandleFunc("GET /api/aurora/peers/{node}/"+plural+"/{id}", func(w http.ResponseWriter, r *http.Request) { s.handlePeerApp(w, r, kind) })
		mux.HandleFunc("GET /api/aurora/peers/{node}/"+plural+"/{id}/thumbnail", func(w http.ResponseWriter, r *http.Request) {
			s.handleAppThumbnail(w, r, kind)
		})
	}
	// チーム（Docs/AuroraLink.md 4.15.5）
	mux.HandleFunc("GET /api/aurora/teams", s.handleAllTeams)
	mux.HandleFunc("GET /api/aurora/peers/{node}/teams", s.handlePeerTeams)
	mux.HandleFunc("GET /api/aurora/peers/{node}/teams/{token}", s.handlePeerTeam)
	mux.HandleFunc("GET /api/aurora/peers/{node}/teams/{token}/posts", s.handlePeerTeamPosts)
	// 音楽（Docs/AuroraLink.md 4.16.5）
	mux.HandleFunc("GET /api/aurora/music", s.handleAllMusic)
	mux.HandleFunc("GET /api/aurora/peers/{node}/music", s.handlePeerMusicList)
	mux.HandleFunc("GET /api/aurora/peers/{node}/music/{id}", s.handlePeerMusic)
	mux.HandleFunc("GET /api/aurora/peers/{node}/music/{id}/cover", func(w http.ResponseWriter, r *http.Request) {
		s.handleMusicMedia(w, r, false)
	})
	mux.HandleFunc("GET /api/aurora/peers/{node}/music/{id}/hls/{path...}", func(w http.ResponseWriter, r *http.Request) {
		s.handleMusicMedia(w, r, true)
	})
	// {path...} があると ServeMux は末尾の / の無い形をリダイレクトするので、404 にしておく
	mux.HandleFunc("/api/aurora/peers/{node}/videos/{id}/hls", notFound)
	mux.HandleFunc("/api/aurora/peers/{node}/music/{id}/hls", notFound)
	s.registerAdmin(mux)
	mux.HandleFunc("/", notFound)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !strings.HasPrefix(r.URL.Path, "/api/aurora/") || !cleanRequestPath(r) {
			notFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeRawJSON(w, http.StatusOK, []byte(`{"ok":true}`))
}

// GET /api/aurora/status
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.status.get(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, struct {
			Available bool          `json:"available"`
			Enabled   bool          `json:"enabled"`
			Apps      appsStatusJS  `json:"apps"`
			Teams     teamsStatusJS `json:"teams"`
			Music     teamsStatusJS `json:"music"`
		}{Apps: appsStatusJS{Configured: s.apps != nil}})
		return
	}
	online, appsOnline, teamsOnline, musicOnline := 0, 0, 0, 0
	for _, p := range st.Peers {
		if p.Online && p.viewable() {
			online++
		}
		if p.Online && s.appsViewable(st, p) {
			appsOnline++
		}
		if p.Online && teamsViewable(st, p) {
			teamsOnline++
		}
		if p.Online && musicViewable(st, p) {
			musicOnline++
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Available   bool          `json:"available"`
		Enabled     bool          `json:"enabled"`
		Isolated    bool          `json:"isolated"`
		Name        string        `json:"name"`
		PeersOnline int           `json:"peers_online"`
		Apps        appsStatusJS  `json:"apps"`
		Teams       teamsStatusJS `json:"teams"`
		// Music は音楽（teams と同じ形。PeersOnline は曲を聴ける＝相手が音楽を知っていて見せている鯖の数）
		Music teamsStatusJS `json:"music"`
	}{true, st.Settings.Enabled, st.Isolation.Isolated, st.Name, online,
		appsStatusJS{Configured: s.apps != nil, Enabled: s.appsEnabled(st), PeersOnline: appsOnline},
		teamsStatusJS{Enabled: teamsEnabled(st), PeersOnline: teamsOnline},
		teamsStatusJS{Enabled: musicEnabled(st), PeersOnline: musicOnline}})
}

// teamsStatusJS は GET /api/aurora/status の teams（4.15.5）。
type teamsStatusJS struct {
	Enabled     bool `json:"enabled"`
	PeersOnline int  `json:"peers_online"`
}

// appsStatusJS は GET /api/aurora/status の apps（4.13.7）。
type appsStatusJS struct {
	Configured  bool `json:"configured"`
	Enabled     bool `json:"enabled"`
	PeersOnline int  `json:"peers_online"`
}

type publicPeer struct {
	NodeID        string `json:"node_id"`
	NodeIDDisplay string `json:"node_id_display"`
	Name          string `json:"name"`
	Online        bool   `json:"online"`
	// Videos はこの相手の動画を見てよいか、Apps はゲーム・静的サイトを見てよいか（4.13.1）、Teams はチームを
	// 見てよいか（4.15.1）、Music は音楽を見てよいか（4.16.1）。オンラインかは問わない
	Videos bool `json:"videos"`
	Apps   bool `json:"apps"`
	Teams  bool `json:"teams"`
	Music  bool `json:"music"`
}

// GET /api/aurora/peers
func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	peers := make([]publicPeer, 0, len(st.Peers))
	for _, p := range st.Peers {
		videos, apps, teams := p.viewable(), s.appsViewable(st, p), teamsViewable(st, p)
		if !videos && !apps && !teams {
			continue
		}
		peers = append(peers, publicPeer{p.NodeID, identity.FormatNodeID(p.NodeID), p.Name,
			p.Online && st.Settings.Enabled && !st.Isolation.Isolated, videos, apps, teams, musicViewable(st, p)})
	}
	writeJSON(w, http.StatusOK, map[string][]publicPeer{"peers": peers})
}

// nodeVideo は相手の動画に、どの鯖のものかを足したもの。
type nodeVideo struct {
	protocol.Video
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

type peerError struct {
	NodeID string `json:"node_id"`
	Error  string `json:"error"`
}

// queryParam は ?q= を整える（長すぎれば ok=false）。
func queryParam(r *http.Request) (string, bool) {
	return protocol.CleanQuery(r.URL.Query().Get("q"))
}

// fetchList は相手の一覧を edge から読み、確かめる。誤りは利用者に見せる短い理由。
// 返す release は丸ごと読む枠（jsonBuf）を返す関数で、一覧を使い終わったら（応答を書いたら）呼ぶ（誤りのときは nil）。
func (s *Server) fetchList(ctx context.Context, node, q string) ([]protocol.Video, func(), int, string) {
	route := protocol.Route{Kind: protocol.KindVideoList}
	var list protocol.VideoList
	release, err := s.fetchJSON(ctx, node, route, q, func(data []byte) error {
		// 要素を 1 つずつ読む（件数が上限を超えたらその場で誤り。edge が確かめた後でも、core は数を信じない）
		l, err := protocol.DecodeVideoList(data)
		if err != nil {
			return err
		}
		list = l
		return nil
	})
	if err != nil {
		code, msg := mapEdgeError(err)
		return nil, nil, code, msg
	}
	if err := list.Clean(); err != nil {
		release()
		return nil, nil, http.StatusBadGateway, "bad_response"
	}
	return list.Videos, release, http.StatusOK, ""
}

// errBadJSON は edge の取り次いだ JSON が読めない・形が違う（利用者には 502 bad_response）。
var errBadJSON = errors.New("bad json")

// decodeJSONValue は本文を dst に読む（後ろに余計なものがあれば誤り）。
func decodeJSONValue(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return errBadJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return errBadJSON
	}
	return nil
}

// fetchJSON は edge の取り次ぎで JSON を読み、decode に渡す（200 以外は *edgeHTTPError、枠が空かなければ errBusy）。
// 丸ごと読む枠（jsonBuf）は edge の応答のヘッダーが届いてから取る（相手の遅さで枠を埋めさせない）。返す release は
// その枠を返す関数で、decode が作ったものを使い終わるまで（利用者への応答を書き終えるまで）持つ（誤りのときは返し済みで nil）。
// 読んだ本文と、読んで作ったものの大きさは枠の大きさ（本文のバイト数）の数倍まで（limits.go）。
func (s *Server) fetchJSON(ctx context.Context, node string, route protocol.Route, q string, decode func([]byte) error) (func(), error) {
	resp, err := s.edge.fetch(ctx, node, route, q)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, newEdgeHTTPError(resp)
	}
	max := route.MaxBytes()
	if resp.ContentLength > max {
		return nil, siteclient.ErrTooLarge
	}
	release, ok := s.jsonBuf.acquire(ctx, bufSize(resp.ContentLength, max), s.bufWait)
	if !ok {
		return nil, errBusy
	}
	data, err := siteclient.ReadCappedLen(resp.Body, max, resp.ContentLength)
	if err != nil {
		release()
		return nil, err
	}
	if err := decode(data); err != nil {
		release()
		return nil, errBadJSON
	}
	return release, nil
}

// peerName は相手の名前（分からなければ空）。
func (s *Server) peerName(ctx context.Context, node string) string {
	st, err := s.status.get(ctx)
	if err != nil {
		return ""
	}
	p, _ := st.peer(node)
	return p.Name
}

// GET /api/aurora/videos?q=
//
// メモリの上限（limits.go）：同時に動くのは aggregateSlots 本まで（空かなければ bufWait 待って 503 busy）。相手ごとの
// 一覧は listFlights の枠（listBudget）から取り、この依頼が応答を書き終えるまで持つ。枠が取れない相手は errors に busy。
func (s *Server) handleAllVideos(w http.ResponseWriter, r *http.Request) {
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	st, err := s.status.get(r.Context())
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	errs := []peerError{}
	if !st.Settings.Enabled || st.Isolation.Isolated {
		writeAggregate(w, nil, errs)
		return
	}
	release, ok := s.aggSlots.acquire(r.Context(), s.bufWait)
	if !ok {
		// core が混んでいる（相手のせいではないので、相手の点数にはしない）
		writeBusy(w)
		return
	}
	defer release()
	var targets []edgePeer
	for _, p := range st.Peers {
		if p.Online && p.viewable() {
			if len(targets) >= aggregateMaxPeers {
				errs = append(errs, peerError{p.NodeID, "skipped"})
				continue
			}
			targets = append(targets, p)
		}
	}

	results := s.gatherLists(r.Context(), "", targets, q)
	// 一覧は応答を書き終えるまで持つ（nodeVideo は一覧の文字列を分け合う）。defer は後に書いたものから動くので、
	// これは上の release（同時の数の枠）より先に動く
	defer s.releaseResults(results)

	per := make([][]aggItem, 0, len(targets))
	for i, p := range targets {
		if results[i].err != "" || results[i].list == nil {
			msg := results[i].err
			if msg == "" {
				msg = "busy" // 起きないはず（一覧も誤りも無い）
			}
			errs = append(errs, peerError{p.NodeID, msg})
			continue
		}
		vs := results[i].list.videos
		list := make([]aggItem, 0, len(vs))
		for _, v := range vs {
			t, _ := time.Parse(time.RFC3339, v.CreatedAt)
			list = append(list, aggItem{nodeVideo{v, p.NodeID, p.Name}, t})
		}
		per = append(per, list)
	}
	writeAggregate(w, fairMerge(per, aggregateMaxVideos), errs)
}

// listResult は集めた一覧の相手 1 つの結果。
type listResult struct {
	list *listData // 持っている一覧（応答を書き終えたら releaseResults で返す）
	err  string
}

// gatherLists は相手ごとの一覧を、同時に aggregateConcurrency 本ずつ、全体で aggregateTimeout まで集める
// （kind は "" ＝動画、protocol.AppGame・protocol.AppSite、listKindTeam）。
func (s *Server) gatherLists(parent context.Context, kind string, targets []edgePeer, q string) []listResult {
	results := make([]listResult, len(targets))
	ctx, cancel := context.WithTimeout(parent, aggregateTimeout)
	defer cancel()
	sem := make(chan struct{}, aggregateConcurrency)
	var wg sync.WaitGroup
	for i, p := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 帰った（か時間切れの）依頼のために、相手への問い合わせを新しく始めない
			// （下の select は両方が用意できていればどちらかを選ぶので、先に見る）
			if ctx.Err() != nil {
				results[i].err = "timeout"
				return
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i].err = "timeout"
				return
			}
			defer func() { <-sem }()
			d, msg := s.sharedListOf(ctx, kind, p.NodeID, q)
			results[i] = listResult{list: d, err: msg}
		}()
	}
	wg.Wait()
	return results
}

// releaseResults は gatherLists の一覧を返す。
func (s *Server) releaseResults(results []listResult) {
	for i := range results {
		if results[i].list != nil {
			s.lists.release(results[i].list)
		}
	}
}

// writeAggregate は集めた一覧の応答 {"videos":[...],"errors":[...]} を書く。1 件ずつ JSON にして続けて書く
// （全体を 1 度に json.Marshal すると、伸ばしていく途中の配列と仕上げの写しで、応答の 3 倍近くを一度に使う）。
// 1 件は aggItemMaxJSON まで（limits.go）。
func writeAggregate(w http.ResponseWriter, items []aggItem, errs []peerError) {
	writeAggregateOf(w, "videos", items, func(it *aggItem) any { return &it.v }, errs)
}

// writeAggregateOf は writeAggregate の一覧の名前（field）と 1 件の値（val）を選べるもの。
func writeAggregateOf[T any](w http.ResponseWriter, field string, items []T, val func(*T) any, errs []peerError) {
	parts := make([][]byte, 0, len(items))
	head := `{"` + field + `":[`
	n := len(head) + len(`],"errors":}`)
	for i := range items {
		b, err := json.Marshal(val(&items[i]))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal")
			return
		}
		parts = append(parts, b)
		n += len(b)
	}
	if len(parts) > 1 {
		n += len(parts) - 1 // ,
	}
	tail, err := json.Marshal(errs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal")
		return
	}
	n += len(tail)
	setJSONHeaders(w.Header(), n)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, head)
	for i, b := range parts {
		if i > 0 {
			_, _ = io.WriteString(w, ",")
		}
		_, _ = w.Write(b)
	}
	_, _ = io.WriteString(w, `],"errors":`)
	_, _ = w.Write(tail)
	_, _ = io.WriteString(w, `}`)
}

// aggItem は集めた一覧の 1 件（並べるための時刻付き）。
type aggItem struct {
	v nodeVideo
	t time.Time
}

// newerItem は新しい順（同じ時刻ならノード ID・動画 ID の順）で a が先か。
func newerItem(a, b aggItem) bool {
	if !a.t.Equal(b.t) {
		return a.t.After(b.t)
	}
	if a.v.NodeID != b.v.NodeID {
		return a.v.NodeID < b.v.NodeID
	}
	return a.v.ID < b.v.ID
}

// fairMerge は相手ごとの一覧から、相手ごとに順番に（それぞれの新しい順で）1 件ずつ取って max 件まで選び、
// 選んだものを新しい順に並べる。created_at は相手が書くので、全部をまとめて新しい順に切ると、今の時刻を書いた
// 相手がほかの相手の動画を一覧から押し出せる。順番に取れば、どの相手も少なくとも max/相手の数（切り捨て）件は
// 載り、使われなかった分はほかの相手に回る。最後の回で全部は入らないときは、その回の中で新しいものから入れる。
func fairMerge(per [][]aggItem, max int) []aggItem { return fairMergeBy(per, max, newerItem) }

// fairMergeBy は fairMerge の並べ方（newer）を選べるもの。
func fairMergeBy[T any](per [][]T, max int, newerItem func(a, b T) bool) []T {
	total := 0
	for _, l := range per {
		sort.SliceStable(l, func(a, b int) bool { return newerItem(l[a], l[b]) })
		total += len(l)
	}
	out := make([]T, 0, min(total, max))
	for round := 0; len(out) < max; round++ {
		var cand []T
		for _, l := range per {
			if round < len(l) {
				cand = append(cand, l[round])
			}
		}
		if len(cand) == 0 {
			break
		}
		if room := max - len(out); len(cand) > room {
			sort.SliceStable(cand, func(a, b int) bool { return newerItem(cand[a], cand[b]) })
			cand = cand[:room]
		}
		out = append(out, cand...)
	}
	sort.SliceStable(out, func(a, b int) bool { return newerItem(out[a], out[b]) })
	return out
}

// listData は Clean した相手の一覧 1 つ。持っているもの（覚えている cache と、応答を書き終えていない依頼）の数を
// refs で数え、1 つ以上あるあいだ、大きさ（size）を 1 回だけ listBudget に数える。0 になったら枠を返す。
// 中身は書き換えない（分け合う）。
type listData struct {
	videos []protocol.Video
	apps   []protocol.App   // ゲーム・静的サイトの一覧のとき（videos は nil）
	teams  []protocol.Team  // チームの一覧のとき（videos は nil）
	music  []protocol.Music // 曲の一覧のとき（videos は nil）
	size   int64
	refs   int // listFlights.mu で守る
}

// listFlight は集めた一覧の、相手 1 つ・?q= 1 つへの問い合わせ中のもの。
type listFlight struct {
	done      chan struct{}
	list      *listData // 終わったときに待っていた利用者の分の refs を付けて渡す（誤りなら nil）
	msg       string
	waiters   int                // 結果を待っている利用者の数（listFlights.mu で守る）
	cancel    context.CancelFunc // 待つ利用者がいなくなったら止める
	abandoned bool               // 待つ利用者がいなくなって止めた（結果は覚えない）
}

// listEntry は覚えている ?q= なしの一覧（相手 1 つ）。誤りを覚えるときは list が nil。
type listEntry struct {
	list    *listData // cache の分の refs を 1 つ持つ
	msg     string
	expires time.Time
}

// listFlights は集めた一覧のための、相手ごとの一覧の問い合わせと結果（メモリの上限は limits.go の listBudget）。
//   - 同じ（相手・?q=）の問い合わせ中のものがあれば、新しく問い合わせずにその結果を待つ（?q= を問わない）。
//   - 結果を覚えるのは ?q= なしの一覧だけ（相手ごとに 1 つ）。?q= は利用者が好きに選べるので、?q= ごとには覚えない。
//   - used は「問い合わせ中の 1 本ごとの listFlightReserve」と「持っているもの（cache・依頼）がいる一覧の大きさ
//     （1 つの一覧は何人が持っていても 1 回）」の合計で、budget を超えない。一覧は持っているものがいるあいだだけ
//     メモリにあるので、core が集めた一覧のために持つ一覧のメモリは budget まで。
//   - 足りなければ覚えた結果を捨てる（cache の分の refs を返す。依頼がまだ持っていれば、その依頼が返すまで数える）。
//     それでも足りなければ、その相手は busy（まとめずに読むことはしない）。
type listFlights struct {
	mu      sync.Mutex
	budget  int64
	used    int64                  // 問い合わせ中の分（listFlightReserve ずつ）＋持っているものがいる一覧の大きさ
	flights map[string]*listFlight // 問い合わせ中（キーは 相手 + "\x00" + ?q=）
	cache   map[string]*listEntry  // 覚えている ?q= なしの一覧（キーは相手）
	now     func() time.Time
}

func newListFlights(budget int64, now func() time.Time) *listFlights {
	return &listFlights{budget: budget, flights: map[string]*listFlight{}, cache: map[string]*listEntry{}, now: now}
}

func (f *listFlight) finished() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// videosBytes は Clean した一覧が持つメモリの見積もり（配列は cap の分、文字列は中身の分、ほかに listEntryOverhead）。
func videosBytes(vs []protocol.Video) int64 {
	n := int64(listEntryOverhead) + int64(cap(vs))*videoHeaderBytes
	for i := range vs {
		n += int64(len(vs[i].ID) + len(vs[i].Title) + len(vs[i].Description) + len(vs[i].CreatedAt))
	}
	return n
}

// release は sharedList が渡した一覧を返す（応答を書き終えてから呼ぶ）。
func (c *listFlights) release(d *listData) {
	c.mu.Lock()
	c.releaseLocked(d)
	c.mu.Unlock()
}

// releaseLocked は d を持つものを 1 つ減らす（いなくなったら大きさを枠に返す）。
func (c *listFlights) releaseLocked(d *listData) {
	d.refs--
	if d.refs == 0 {
		c.used -= d.size
	}
}

// dropLocked は覚えた結果を捨てる。
func (c *listFlights) dropLocked(node string, e *listEntry) {
	delete(c.cache, node)
	if e.list != nil {
		c.releaseLocked(e.list)
	}
}

// reserveLocked は n バイトを listBudget から取る。足りなければ覚えた結果を、期限の切れたもの、次に期限の近いものから
// 捨てる（問い合わせ中の分と、依頼が持っている一覧は捨てられない）。それでも足りなければ false。
func (c *listFlights) reserveLocked(n int64) bool {
	if n > c.budget {
		return false
	}
	if c.used+n > c.budget {
		now := c.now()
		for k, e := range c.cache {
			if !now.Before(e.expires) {
				c.dropLocked(k, e)
			}
		}
	}
	for c.used+n > c.budget {
		var oldK string
		var oldE *listEntry
		for k, e := range c.cache {
			if oldE == nil || e.expires.Before(oldE.expires) {
				oldK, oldE = k, e
			}
		}
		if oldE == nil {
			return false
		}
		c.dropLocked(oldK, oldE)
	}
	c.used += n
	return true
}

// storeLocked は ?q= なしの一覧（か誤り）を覚える。d は待っていた利用者が持っている（refs > 0）ので、枠は増えない。
func (c *listFlights) storeLocked(node string, d *listData, msg string) {
	if old := c.cache[node]; old != nil {
		c.dropLocked(node, old)
	}
	ttl := listCacheTTL
	if d == nil {
		ttl = listErrorTTL
	} else {
		d.refs++
	}
	c.cache[node] = &listEntry{list: d, msg: msg, expires: c.now().Add(ttl)}
}

// sharedList は集めた一覧のための、相手 1 つの一覧（誤りは短い理由）。?q= なしで覚えている結果があればそれを、
// 同じ（相手・?q=）の問い合わせ中のものがあればその結果を返す。問い合わせそのものは最初の利用者の依頼から切り離して
// aggregatePeerTimeout まで行う（最初の利用者が帰っても、待っているほかの利用者は巻き込まれない）が、待つ利用者が
// 全員帰ったら止める。帰った（ctx の終わった）利用者のためには問い合わせを始めない。枠（listBudget）が取れなければ busy。
// 一覧を返したら、呼んだ側は応答を書き終えてから c.release で返すこと（誤りのときは nil）。
func (s *Server) sharedList(ctx context.Context, node, q string) (*listData, string) {
	return s.sharedListOf(ctx, "", node, q)
}

// sharedListOf は sharedList の種類付き（kind は ""＝動画、protocol.AppGame・protocol.AppSite、listKindTeam）。問い合わせと
// 覚える結果のキーに種類を入れる（動画は前と同じ キー 相手 + "\x00" + ?q=・相手。アプリ・チームは先頭に 種類 + "\x00"）。
func (s *Server) sharedListOf(ctx context.Context, kind, node, q string) (*listData, string) {
	if err := ctx.Err(); err != nil {
		_, msg := mapEdgeError(err)
		return nil, msg
	}
	c := s.lists
	cacheKey := node
	if kind != "" {
		cacheKey = kind + "\x00" + node
	}
	key := cacheKey + "\x00" + q
	c.mu.Lock()
	if q == "" {
		if e := c.cache[cacheKey]; e != nil {
			if c.now().Before(e.expires) {
				if e.list != nil {
					e.list.refs++ // cache が持っているので、枠は増えない
				}
				c.mu.Unlock()
				return e.list, e.msg
			}
			c.dropLocked(cacheKey, e)
		}
	}
	f := c.flights[key]
	if f == nil {
		if !c.reserveLocked(listFlightReserve) {
			// 枠が埋まっている：この相手は読まない（core が混んでいる。相手の点数にはしない）
			c.mu.Unlock()
			return nil, "busy"
		}
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), aggregatePeerTimeout)
		f = &listFlight{done: make(chan struct{}), cancel: cancel}
		c.flights[key] = f
		go s.runListFlight(fctx, f, key, cacheKey, kind, node, q)
	}
	f.waiters++
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.list, f.msg
	case <-ctx.Done():
	}
	c.mu.Lock()
	if f.finished() {
		// 帰るのと同時に終わった：この利用者の分の refs も付いているので、受け取る（呼んだ側が返す）
		c.mu.Unlock()
		return f.list, f.msg
	}
	f.waiters--
	if f.waiters == 0 {
		// 待つ利用者がいなくなった：止めて、次の利用者はこれに加わらない（新しく問い合わせる）
		f.abandoned = true
		f.cancel()
		if c.flights[key] == f {
			delete(c.flights, key)
		}
	}
	c.mu.Unlock()
	_, msg := mapEdgeError(ctx.Err())
	return nil, msg
}

// runListFlight は問い合わせ 1 本を行い、待っている利用者に返す（?q= なしなら覚える）。始める前に取った
// listFlightReserve は、終わったら一覧の実際の大きさ（待っている利用者がいれば）に替える。
func (s *Server) runListFlight(ctx context.Context, f *listFlight, key, cacheKey, kind, node, q string) {
	var (
		vs      []protocol.Video
		as      []protocol.App
		ts      []protocol.Team
		ms      []protocol.Music
		release func()
		msg     string
	)
	switch kind {
	case "":
		vs, release, _, msg = s.fetchList(ctx, node, q)
	case listKindTeam:
		ts, release, _, msg = s.fetchTeamList(ctx, node, q)
	case listKindMusic:
		ms, release, _, msg = s.fetchMusicList(ctx, node, q)
	default:
		as, release, _, msg = s.fetchAppList(ctx, kind, node, q)
	}
	if release != nil {
		release() // 読んだ本文の枠（jsonBuf）。読んだ一覧は listFlightReserve が数えている
	}
	f.cancel()
	c := s.lists
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used -= listFlightReserve
	if c.flights[key] == f {
		delete(c.flights, key)
	}
	var d *listData
	if msg == "" && f.waiters > 0 {
		switch kind {
		case "":
			d = &listData{videos: vs, size: videosBytes(vs), refs: f.waiters}
		case listKindTeam:
			d = &listData{teams: ts, size: teamsBytes(ts), refs: f.waiters}
		case listKindMusic:
			d = &listData{music: ms, size: musicBytes(ms), refs: f.waiters}
		default:
			d = &listData{apps: as, size: appsBytes(as), refs: f.waiters}
		}
		// size は listFlightReserve を超えない（Clean した一覧の最大。listflights_test の TestListBudgetConstants で確かめる）ので、今返した分で足りる。
		// 超えるときも枠を超えて持たない
		if !c.reserveLocked(d.size) {
			d, msg = nil, "busy"
		}
	}
	f.list, f.msg = d, msg
	close(f.done)
	if q == "" && !f.abandoned && msg != "busy" {
		c.storeLocked(cacheKey, d, msg)
	}
}

// pathNode は {node} を確かめる。
func pathNode(r *http.Request) (string, bool) {
	node := r.PathValue("node")
	return node, protocol.NodeIDRe.MatchString(node)
}

// GET /api/aurora/peers/{node}/videos?q=
func (s *Server) handlePeerVideos(w http.ResponseWriter, r *http.Request) {
	node, ok := pathNode(r)
	if !ok {
		notFound(w, r)
		return
	}
	q, ok := queryParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "query_too_long")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	vs, release, code, msg := s.fetchList(ctx, node, q)
	if msg != "" {
		writeError(w, code, msg)
		return
	}
	defer release() // 読んだ一覧は、応答を書き終えるまで JSON の枠で数える
	name := s.peerName(ctx, node)
	out := make([]nodeVideo, 0, len(vs))
	for _, v := range vs {
		out = append(out, nodeVideo{v, node, name})
	}
	writeJSON(w, http.StatusOK, map[string][]nodeVideo{"videos": out})
}

// GET /api/aurora/peers/{node}/videos/{id}
func (s *Server) handlePeerVideo(w http.ResponseWriter, r *http.Request) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.VideoIDRe.MatchString(id) {
		notFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), edgeJSONTimeout)
	defer cancel()
	var v protocol.Video
	release, err := s.fetchJSON(ctx, node, protocol.Route{Kind: protocol.KindVideoDetail, VideoID: id}, "",
		func(data []byte) error { return decodeJSONValue(data, &v) })
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer release()
	if err := v.Clean(); err != nil || v.ID != id {
		writeError(w, http.StatusBadGateway, "bad_response")
		return
	}
	writeJSON(w, http.StatusOK, nodeVideo{v, node, s.peerName(ctx, node)})
}

// mediaRoute は thumbnail・hls のパスを protocol の決まりで読む。
func mediaRoute(r *http.Request, isHLS bool) (string, protocol.Route, bool) {
	node, ok := pathNode(r)
	id := r.PathValue("id")
	if !ok || !protocol.VideoIDRe.MatchString(id) {
		return "", protocol.Route{}, false
	}
	rest := "videos/" + id + "/thumbnail"
	if isHLS {
		p := r.PathValue("path")
		if !protocol.HLSPathRe.MatchString(p) {
			return "", protocol.Route{}, false
		}
		rest = "videos/" + id + "/hls/" + p
	}
	route, ok := protocol.ParsePeerPath(rest)
	if !ok || (route.Kind != protocol.KindThumbnail && route.Kind != protocol.KindPlaylist && route.Kind != protocol.KindSegment) {
		return "", protocol.Route{}, false
	}
	return node, route, true
}

func mediaTimeout(route protocol.Route) time.Duration {
	if route.Kind == protocol.KindSegment || route.Kind == protocol.KindMusicSegment {
		return 120 * time.Second
	}
	return 30 * time.Second
}

// mediaURIRe は nginx が X-Original-URI で渡す配信の URI（相手のノード ID を取り出す）。
// アプリ（ゲーム・静的サイト）のサムネイルも受ける（4.13.7。m[4] が games・sites）。
// 曲のジャケット・HLS も受ける（4.16.5。m[5] が music）。
var mediaURIRe = regexp.MustCompile(`^/api/aurora/peers/([a-z2-7]{32})/(videos/[a-z0-9]{10}/(hls/|thumbnail$)|(games|sites)/[a-z0-9]{10}/thumbnail$|(music)/[a-z0-9]{10}/(hls/|cover$))`)

// GET /api/aurora/media-auth（nginx の auth_request だけが使う。外からは nginx が 404）
//
// nginx は相手の動画（再生リスト・TS・サムネイル）をキャッシュから返す前に、毎回ここに聞く。
// 204 なら返してよい、403 なら返さない（キャッシュにあっても）。Aurora-Link が無効・孤立中、相手が無効・
// 「見る」が切れている・隔離中・edge がやりとりしない相手（active が偽。公開モードを OFF にした自動の相手）、
// 相手が登録されていない、edge の状態が読めない、は全部 403
// （隔離・孤立化・公開モードを OFF にしたあとにキャッシュの中身を出し続けない）。
func (s *Server) handleMediaAuth(w http.ResponseWriter, r *http.Request) {
	deny := func() { writeError(w, http.StatusForbidden, "forbidden") }
	vals := r.Header.Values("X-Original-URI")
	if len(vals) != 1 || len(vals[0]) > 512 {
		deny()
		return
	}
	m := mediaURIRe.FindStringSubmatch(vals[0])
	if m == nil {
		deny()
		return
	}
	st, err := s.status.get(r.Context())
	if err != nil || !st.Settings.Enabled || st.Isolation.Isolated {
		deny()
		return
	}
	p, ok := st.peer(m[1])
	if !ok {
		deny()
		return
	}
	if m[4] != "" {
		// アプリのサムネイルは「アプリを見る」条件（4.13.1）
		if !s.appsViewable(st, p) {
			deny()
			return
		}
	} else if m[5] != "" {
		// 曲は動画の「見る」条件 ∧ 相手が音楽を見せている（4.16.1）
		if !musicViewable(st, p) {
			deny()
			return
		}
	} else if !p.viewable() {
		deny()
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/aurora/peers/{node}/videos/{id}/thumbnail と .../hls/{path...}
//
// 丸ごと読むのは再生リスト（256 KiB まで）だけで、同時に読むバイト数に上限がある（plBuf。JSON の jsonBuf とは別）。サムネイル（5 MiB まで）と
// TS は先頭を確かめてから流す（丸ごと読むと、相手の大きな画像を匿名の依頼で重ねさせて core を OOM で落とせる）。
func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request, isHLS bool) {
	node, route, ok := mediaRoute(r, isHLS)
	if !ok {
		notFound(w, r)
		return
	}
	s.serveMedia(w, r, node, route)
}

// serveMedia は相手の配信（動画のサムネイル・HLS、曲のジャケット・HLS）を edge から読み、確かめて流す。
func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request, node string, route protocol.Route) {
	ctx, cancel := context.WithTimeout(r.Context(), mediaTimeout(route))
	defer cancel()
	resp, err := s.edge.fetch(ctx, node, route, "")
	if err != nil {
		code, msg := mapEdgeError(err)
		writeError(w, code, msg)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		he := newEdgeHTTPError(resp)
		code, msg := mapEdgeStatus(he.Code, he.Busy)
		writeError(w, code, msg)
		return
	}
	max := route.MaxBytes()
	if resp.ContentLength > max {
		writeError(w, http.StatusBadGateway, "too_large")
		return
	}

	switch route.Kind {
	case protocol.KindThumbnail, protocol.KindMusicCover:
		// edge の言う種類が許す画像で、中身もその種類のときだけ返す
		ct := allowedImageType(resp.Header.Get("Content-Type"))
		if ct == "" {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		prefix, ok := readMediaPrefix(resp.Body, imageSniffLen)
		if !ok || len(prefix) == 0 {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		sniffed, ok := sniffImage(prefix)
		if !ok || sniffed != ct {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		setMediaHeaders(w.Header(), ct, resp.ContentLength)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		streamBody(w, prefix, markupGuard(prefix, resp.Body), max, resp.ContentLength)

	case protocol.KindPlaylist, protocol.KindMusicPlaylist:
		// 丸ごと読む枠（JSON とは別の plBuf）は、ヘッダーが届いてから大きさの分だけ取る
		release, ok := s.plBuf.acquire(ctx, bufSize(resp.ContentLength, max), s.bufWait)
		if !ok {
			writeBusy(w)
			return
		}
		defer release()
		data, err := siteclient.ReadCappedLen(resp.Body, max, resp.ContentLength)
		if err != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		validate := validatePlaylist
		if route.Kind == protocol.KindMusicPlaylist {
			validate = validateMusicPlaylist
		}
		pl, err := validate(data, route.HLSPath)
		if err != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		setMediaHeaders(w.Header(), route.ContentType(), int64(len(pl)))
		if route.HLSPath == "playlist.m3u8" {
			w.Header().Set("Cache-Control", masterPlaylistCacheControl)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pl)

	case protocol.KindSegment, protocol.KindMusicSegment:
		prefix, ok := readMediaPrefix(resp.Body, tsPrefixLen)
		if !ok || checkTSPrefix(prefix) != nil {
			writeError(w, http.StatusBadGateway, "bad_response")
			return
		}
		setMediaHeaders(w.Header(), route.ContentType(), resp.ContentLength)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		streamBody(w, prefix, resp.Body, max, resp.ContentLength)
	}
}

// readMediaPrefix は先頭を n バイトまで読む（短い本文はそのまま。通信の誤りは ok=false）。
func readMediaPrefix(body io.Reader, n int) ([]byte, bool) {
	prefix := make([]byte, n)
	got, err := io.ReadFull(body, prefix)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, false
	}
	return prefix[:got], true
}

// writeBusy は 503 busy（Retry-After 付き。nginx は覚えない）。
func writeBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2")
	writeError(w, http.StatusServiceUnavailable, "busy")
}

// streamBody は先頭と残りを流す。上限を超えた・途中で切れた・長さが合わないときは接続を切る
// （途中まで送ったものを正しいものとして受け取らせない）。
func streamBody(w http.ResponseWriter, prefix []byte, rest io.Reader, max, want int64) {
	if _, err := w.Write(prefix); err != nil {
		panic(http.ErrAbortHandler)
	}
	r := &siteclient.CapReader{R: rest, N: max - int64(len(prefix))}
	n, err := io.Copy(w, r)
	if err != nil || (want >= 0 && n+int64(len(prefix)) != want) {
		panic(http.ErrAbortHandler)
	}
}
