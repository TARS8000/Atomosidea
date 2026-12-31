package main

// 共通ログイン（Docs/AuroraLogin.md）：設定、aurora-core との中継、鯖どうし用の待ち受け、鯖A（ホーム鯖）の側。
// 鯖B（入る鯖）の側は aurora_b.go、管理者の画面は aurora_admin.go、決まりの純粋な部分は aurora_proto.go。
//
// この鯖が出すログイン（JWT と atm_refresh）は今までどおり auth-service だけが作る。aurora-edge・aurora-core は
// 署名の鍵も DB も持たず、つなぐだけ。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// auroraConfig は共通ログインの設定（環境変数。loadAuroraConfig）。
type auroraConfig struct {
	enabled  bool               // AURORA_LOGIN_ENABLED=true
	signKey  ed25519.PrivateKey // AURORA_LOGIN_SIGNING_KEY（無ければこの鯖はホーム鯖になれない）
	authKey  string             // AURORA_AUTH_KEY（core との中継の鍵）
	coreURL  string             // AURORA_CORE_AUTH_URL（既定 http://aurora-core:8083）
	listen   string             // AURORA_LOGIN_LISTEN（既定 :8090。core からだけ）
	webURL   string             // 相手に知らせるこの鯖の画面（APP_URL）
	codeTTL  time.Duration      // AURORA_LOGIN_CODE_TTL_MINUTES（既定 10）
	asrtTTL  time.Duration      // AURORA_LOGIN_ASSERTION_TTL_SECONDS（既定 120、300 まで）
	reauth   time.Duration      // AURORA_LOGIN_REAUTH_MINUTES（既定 10）
	sessMax  time.Duration      // AURORA_LOGIN_SESSION_MAX_DAYS（既定 30）
	grace    time.Duration      // AURORA_LOGIN_OFFLINE_GRACE_DAYS（既定 7）
	cacheOK  time.Duration      // AURORA_LOGIN_GRANT_CACHE_SECONDS（既定 60）
	newDay   int64              // AURORA_LOGIN_MAX_NEW_PER_DAY（既定 20）
	maxAccts int64              // AURORA_LOGIN_MAX_ACCOUNTS（既定 1000）
	// 回数の上限（Docs/AuroraLogin.md 4.4）
	startIP       int64 // AURORA_LOGIN_START_PER_IP（10 分あたり、既定 10）
	startHome     int64 // AURORA_LOGIN_START_PER_HOME（1 時間あたり、既定 120）
	pendingHome   int64 // AURORA_LOGIN_PENDING_PER_PEER（既定 50）
	pendingAll    int64 // AURORA_LOGIN_PENDING_TOTAL（既定 500）
	codeFailUser  int64 // AURORA_LOGIN_CODE_FAILS_PER_USER（15 分あたり、既定 5）
	codeFailSite  int64 // AURORA_LOGIN_CODE_FAILS_PER_SITE（1 時間あたり、既定 50。ID 鯖では使わない）
	codeFailIP    int64 // AURORA_LOGIN_CODE_FAILS_PER_IP（ID 鯖だけ。1 時間あたり、既定 20）
	codeFailAlert int64 // AURORA_LOGIN_CODE_FAILS_ALERT（ID 鯖だけ。鯖全体の 1 時間あたりの知らせのしきい値、既定 200）
	pollInterval  time.Duration
	peerPollEvery time.Duration
}

var aurora auroraConfig

func envBool(name string) bool { return strings.EqualFold(strings.TrimSpace(os.Getenv(name)), "true") }

func envDur(name string, def, unit time.Duration, max int64) time.Duration {
	if v, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(name)), 10, 64); err == nil && v > 0 {
		if v > max {
			v = max
		}
		return time.Duration(v) * unit
	}
	return def
}

// loadAuroraConfig は共通ログインの設定を読む。オンなのに鍵が足りなければ誤り（起動しない）。
func loadAuroraConfig() error {
	c := auroraConfig{
		enabled:       envBool("AURORA_LOGIN_ENABLED"),
		authKey:       os.Getenv("AURORA_AUTH_KEY"),
		coreURL:       strings.TrimRight(os.Getenv("AURORA_CORE_AUTH_URL"), "/"),
		listen:        os.Getenv("AURORA_LOGIN_LISTEN"),
		webURL:        strings.TrimRight(appURL, "/"),
		codeTTL:       envDur("AURORA_LOGIN_CODE_TTL_MINUTES", 10*time.Minute, time.Minute, 15),
		asrtTTL:       envDur("AURORA_LOGIN_ASSERTION_TTL_SECONDS", 120*time.Second, time.Second, 300),
		reauth:        envDur("AURORA_LOGIN_REAUTH_MINUTES", 10*time.Minute, time.Minute, 24*60),
		sessMax:       envDur("AURORA_LOGIN_SESSION_MAX_DAYS", 30*24*time.Hour, 24*time.Hour, 3650),
		grace:         envDur("AURORA_LOGIN_OFFLINE_GRACE_DAYS", 7*24*time.Hour, 24*time.Hour, 365),
		cacheOK:       envDur("AURORA_LOGIN_GRANT_CACHE_SECONDS", 60*time.Second, time.Second, 600),
		newDay:        envInt("AURORA_LOGIN_MAX_NEW_PER_DAY", 20),
		maxAccts:      envInt("AURORA_LOGIN_MAX_ACCOUNTS", 1000),
		startIP:       envInt("AURORA_LOGIN_START_PER_IP", 10),
		startHome:     envInt("AURORA_LOGIN_START_PER_HOME", 120),
		pendingHome:   envInt("AURORA_LOGIN_PENDING_PER_PEER", 50),
		pendingAll:    envInt("AURORA_LOGIN_PENDING_TOTAL", 500),
		codeFailUser:  envInt("AURORA_LOGIN_CODE_FAILS_PER_USER", 5),
		codeFailSite:  envInt("AURORA_LOGIN_CODE_FAILS_PER_SITE", 50),
		codeFailIP:    envInt("AURORA_LOGIN_CODE_FAILS_PER_IP", 20),
		codeFailAlert: envInt("AURORA_LOGIN_CODE_FAILS_ALERT", 200),
		pollInterval:  time.Second,
		peerPollEvery: 2 * time.Second,
	}
	if c.coreURL == "" {
		c.coreURL = "http://aurora-core:8083"
	}
	if c.listen == "" {
		c.listen = ":8090"
	}
	moveDelay = envDur("AURORA_MOVE_DELAY_HOURS", 72*time.Hour, time.Hour, 720)
	if !c.enabled {
		aurora = c
		return nil
	}
	if len(c.authKey) < 32 || len(c.authKey) > 512 {
		return errors.New("AURORA_LOGIN_ENABLED=true needs AURORA_AUTH_KEY (32-512 characters)")
	}
	if s := os.Getenv("AURORA_LOGIN_SIGNING_KEY"); s != "" {
		k, err := parseSigningSeed(s)
		if err != nil {
			return err
		}
		c.signKey = k
	}
	aurora = c
	return nil
}

// homeCapable はこの鯖がホーム鯖になれる（ほかの鯖へのログインを許可できる）か。
func (c auroraConfig) homeCapable() bool { return c.enabled && c.signKey != nil }

func (c auroraConfig) pub() ed25519.PublicKey {
	if c.signKey == nil {
		return nil
	}
	return c.signKey.Public().(ed25519.PublicKey)
}

// auroraSchemaSQL は共通ログインの表（Docs/AuroraLogin.md 4.1）。users は ALTER できないので user_id で結ぶ。
const auroraSchemaSQL = `
CREATE TABLE IF NOT EXISTS auth_aurora_grants (
    id             UUID PRIMARY KEY,
    user_id        UUID NOT NULL,
    peer_node_id   TEXT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at     TIMESTAMPTZ,
    revoked_reason TEXT,
    UNIQUE (user_id, peer_node_id)
);
CREATE TABLE IF NOT EXISTS auth_aurora_accounts (
    user_id          UUID PRIMARY KEY,
    home_node_id     TEXT NOT NULL,
    home_user_id     UUID NOT NULL,
    home_name        TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_login_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    home_state       TEXT NOT NULL DEFAULT 'ok',
    suspended_reason TEXT NOT NULL DEFAULT '',
    UNIQUE (home_node_id, home_user_id)
);
CREATE TABLE IF NOT EXISTS auth_aurora_sessions (
    session_id       UUID PRIMARY KEY,
    user_id          UUID NOT NULL,
    home_node_id     TEXT NOT NULL,
    grant_id         UUID NOT NULL,
    last_check_ok_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_check_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS auth_aurora_sessions_user_idx ON auth_aurora_sessions (user_id);
CREATE TABLE IF NOT EXISTS auth_aurora_peer_keys (
    node_id         TEXT PRIMARY KEY,
    kid             TEXT NOT NULL,
    pub             BYTEA NOT NULL,
    pinned_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    pending_kid     TEXT,
    pending_pub     BYTEA,
    pending_seen_at TIMESTAMPTZ
);
CREATE TABLE IF NOT EXISTS auth_aurora_audit (
    id           BIGSERIAL PRIMARY KEY,
    at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind         TEXT NOT NULL,
    peer_node_id TEXT NOT NULL DEFAULT '',
    user_id      UUID,
    detail       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS auth_aurora_audit_at_idx ON auth_aurora_audit (at);
CREATE TABLE IF NOT EXISTS auth_aurora_home_blocks (
    node_id    TEXT PRIMARY KEY,
    blocked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- ホーム鯖ごとの「最後に届いた時刻」（救済の条件。Docs/AuroraLoginMove.md 5 章・7.1）
CREATE TABLE IF NOT EXISTS auth_aurora_home_status (
    node_id     TEXT PRIMARY KEY,
    last_ok_at  TIMESTAMPTZ,
    removed_at  TIMESTAMPTZ,
    closing_at  TIMESTAMPTZ,
    moved_count INT NOT NULL DEFAULT 0,
    quarantined_at  TIMESTAMPTZ,
    quarantine_kind TEXT,
    released_at     TIMESTAMPTZ,
    quarantine_since TIMESTAMPTZ
);
-- 自動の隔離（edge が通報・相手の孤立化などで自分で隔離した）の始まりと、解けた時刻（7.1。オーナー決定 2026-12-21）
ALTER TABLE auth_aurora_home_status ADD COLUMN IF NOT EXISTS quarantined_at TIMESTAMPTZ;
ALTER TABLE auth_aurora_home_status ADD COLUMN IF NOT EXISTS quarantine_kind TEXT;
ALTER TABLE auth_aurora_home_status ADD COLUMN IF NOT EXISTS released_at TIMESTAMPTZ;
-- 画面に出す隔離の始まり（edge が隔離した時刻。数え始めには使わない）
ALTER TABLE auth_aurora_home_status ADD COLUMN IF NOT EXISTS quarantine_since TIMESTAMPTZ;
-- 閉じる日（closing_at）を初めて受け取った時刻と、最後に受け取った時刻（救済に閉じる日を使ってよいか。M5 の見直し M-1・S-1）
ALTER TABLE auth_aurora_home_status ADD COLUMN IF NOT EXISTS closing_seen_at TIMESTAMPTZ;
ALTER TABLE auth_aurora_home_status ADD COLUMN IF NOT EXISTS closing_confirmed_at TIMESTAMPTZ;
-- 届いた時刻を記録し始めた時刻（1 行だけ）。記録の無いホーム鯖は、ここから 7 日を数える
CREATE TABLE IF NOT EXISTS auth_aurora_watch (
    id         SMALLINT PRIMARY KEY CHECK (id = 1),
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ,
    resumed_at   TIMESTAMPTZ,
    fail_reason  TEXT
);
-- 見回りが最後に成功した時刻と、止まっていた見回りが戻った時刻（7.1。オーナー決定 2026-12-21）
ALTER TABLE auth_aurora_watch ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ;
ALTER TABLE auth_aurora_watch ADD COLUMN IF NOT EXISTS resumed_at TIMESTAMPTZ;
-- 見回りが失敗している理由（no_net・no_internet・isolated・old_edge・unreachable。成功したら消す）
ALTER TABLE auth_aurora_watch ADD COLUMN IF NOT EXISTS fail_reason TEXT;
-- 最後に成功した見回りが何で見張っていたか（peer：相手との握手／net：相手が 1 つで、インターネットに届いていた。I5 の 2）
ALTER TABLE auth_aurora_watch ADD COLUMN IF NOT EXISTS watch_mode TEXT;
-- 見回りが最後に成功したときの edge のノード ID（self）。edge のデータを失って別のノード ID で起きたら、相手と握手できるまで見張りを止める（PR #56 見直し 2 のあとで 2）
ALTER TABLE auth_aurora_watch ADD COLUMN IF NOT EXISTS edge_self TEXT;
INSERT INTO auth_aurora_watch (id) VALUES (1) ON CONFLICT DO NOTHING;
-- 救済（ふつうのアカウントへの切り替え）の記録。消さない（Docs/AuroraLoginMove.md 7 章）
CREATE TABLE IF NOT EXISTS auth_aurora_rescues (
    user_id         UUID PRIMARY KEY,
    home_node_id    TEXT NOT NULL,
    home_user_id    UUID NOT NULL,
    old_provider_id TEXT NOT NULL,
    old_username    TEXT NOT NULL DEFAULT '',
    login_id        TEXT NOT NULL,
    rescued_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    admin_id        UUID NOT NULL,
    note            TEXT NOT NULL DEFAULT '',
    profile_synced  BOOLEAN NOT NULL DEFAULT FALSE
);
`

// auroraAudit は記録を 1 件書く（コード・証明・Cookie は書かない。失敗してもログだけ）。
func auroraAudit(ctx context.Context, kind, peer string, userID *uuid.UUID, detail string) {
	if dbAuth == nil { // テスト
		return
	}
	if len(detail) > 300 {
		detail = detail[:300]
	}
	if _, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_audit (kind, peer_node_id, user_id, detail) VALUES ($1, $2, $3, $4)",
		kind, peer, userID, strings.ToValidUTF8(detail, "")); err != nil {
		log.Printf("WARN: aurora audit %s: %v", kind, err)
	}
}

// cleanupAurora は古い記録（90 日）を 1 時間ごとに消す。
func cleanupAurora(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_audit WHERE at < now() - interval '90 days'"); err != nil {
			log.Printf("WARN: cleanup aurora audit: %v", err)
		}
		if _, err := dbAuth.Exec(ctx, "DELETE FROM auth_aurora_sessions s WHERE NOT EXISTS (SELECT 1 FROM auth_sessions a WHERE a.id = s.session_id)"); err != nil {
			log.Printf("WARN: cleanup aurora sessions: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- aurora-core との中継（この鯖 → 相手） ----

var auroraHTTP = &http.Client{
	Timeout:       12 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// errCoreUnreachable は core（か edge）に届かない・決まりにない答え。
var errCoreUnreachable = errors.New("aurora-core unreachable")

// auroraCore は core の /auth/v1/login/... を呼び、状態と本文を返す（本文は 256 KiB まで）。
func auroraCore(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, aurora.coreURL+"/auth/v1/login/"+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Aurora-Auth-Key", aurora.authKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := auroraHTTP.Do(req)
	if err != nil {
		return 0, nil, errCoreUnreachable
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return 0, nil, errCoreUnreachable
	}
	return resp.StatusCode, data, nil
}

// coreErrorCode は core・edge・相手の誤りの本文の {"error": "..."} を読む。
func coreErrorCode(data []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &e)
	return e.Error
}

// loginPeer は edge が「ログイン共有をこちらでオン」にしている相手。
type loginPeer struct {
	NodeID        string `json:"node_id"`
	NodeIDDisplay string `json:"node_id_display"`
	Name          string `json:"name"`
	Online        bool   `json:"online"`
	RemoteLogin   bool   `json:"remote_login"`
	// RemoteLoginMove は相手が引っ越しの形を知っているか（Docs/AuroraLoginMove.md 6.6）
	RemoteLoginMove bool `json:"remote_login_move"`
	// RemoteLoginMultiHome は相手がホームを増やす形を知っているか（Docs/AuroraLoginMultiHome.md 7.7。edge は login_move と一緒のときだけ真にする）
	RemoteLoginMultiHome bool `json:"remote_login_multihome"`
	// RemoteLoginRedirect は相手が「ID 鯖のログイン画面へ飛んで戻る」形を知っているか（Docs/AuroraLoginIdServer.md 1.5。edge の login_redirect）
	RemoteLoginRedirect bool `json:"remote_login_redirect"`
}

// heldLoginPeer は、ログイン共有をオンにしているが edge がいま隔離している相手（by は auto か admin）。
type heldLoginPeer struct {
	NodeID string `json:"node_id"`
	By     string `json:"by"`
	Kind   string `json:"kind"`
	Since  int64  `json:"since"`
}

type loginPeers struct {
	Self        string      `json:"self"`
	SelfDisplay string      `json:"self_display"`
	Name        string      `json:"name"`
	Peers       []loginPeer `json:"peers"`
	// Quarantined は隔離中の相手（古い edge は送らない＝nil。そのときは自動か管理者かが分からないので、見回りは失敗にする）
	Quarantined *[]heldLoginPeer `json:"quarantined"`
	// Isolated はこの鯖の edge が孤立中か（そのあいだは相手を見張れない）
	Isolated bool `json:"isolated"`
	// NetOK は、edge がどれかの相手と最近（5 分以内）握手できたか。偽なら、この鯖の回線が切れているかもしれない
	// （そのあいだは相手を見張れない）。古い edge は送らない＝nil
	NetOK *bool `json:"net_ok"`
	// PeerCount は、この鯖の Aurora-Link の相手の数（管理者が「つなぐ」にしている相手。隔離中も数える）。
	// 1 以下（0 はただ 1 つの相手を止めた・消したとき）だけ、net_ok が偽でもインターネットに届いていれば見張れているとみなす（aurora_watch_net.go）。古い edge は送らない＝nil
	PeerCount *int `json:"peer_count"`
}

var peersCache struct {
	sync.Mutex
	at  time.Time
	val loginPeers
}

// auroraLoginPeers は edge のログイン共有の相手の一覧（3 秒覚える）。
func auroraLoginPeers(ctx context.Context) (loginPeers, error) {
	peersCache.Lock()
	if time.Since(peersCache.at) < 3*time.Second {
		v := peersCache.val
		peersCache.Unlock()
		return v, nil
	}
	peersCache.Unlock()
	st, data, err := auroraCore(ctx, http.MethodGet, "peers", nil)
	if err != nil {
		return loginPeers{}, err
	}
	if st != http.StatusOK {
		return loginPeers{}, errCoreUnreachable
	}
	var v loginPeers
	if err := json.Unmarshal(data, &v); err != nil || !nodeIDRe.MatchString(v.Self) {
		return loginPeers{}, errCoreUnreachable
	}
	peersCache.Lock()
	peersCache.at, peersCache.val = time.Now(), v
	peersCache.Unlock()
	return v, nil
}

func (lp loginPeers) find(node string) (loginPeer, bool) {
	for _, p := range lp.Peers {
		if p.NodeID == node {
			return p, true
		}
	}
	return loginPeer{}, false
}

// ---- 鯖どうし用の待ち受け（core からだけ。相手 → この鯖） ----

func startAuroraPeerServer() {
	// 共通ログインがオフでも、core との鍵があれば待ち受ける：相手を外したときの「ログインを終える」（5.1）を
	// 失敗にしないため（オフのあいだ、ほかの口は not_home で断る。peerHandler）
	if !aurora.enabled && (len(aurora.authKey) < 32 || len(aurora.authKey) > 512) {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /aurora/v1/peer/login/key", peerHandler(peerLoginKey))
	mux.HandleFunc("POST /aurora/v1/peer/login/requests", peerHandler(peerCreateRequest))
	mux.HandleFunc("GET /aurora/v1/peer/login/requests/{rid}", peerHandler(peerGetRequest))
	mux.HandleFunc("DELETE /aurora/v1/peer/login/requests/{rid}", peerHandler(peerDeleteRequest))
	mux.HandleFunc("GET /aurora/v1/peer/login/grants/{gid}", peerHandler(peerGrantStatus))
	// 引っ越しの証明の受け取り（Docs/AuroraLoginMove.md 4.6。鯖A の役目）
	mux.HandleFunc("GET /aurora/v1/peer/login/moves/{mid}", peerHandler(peerMoveStatus))
	// ホームの組の相手の状態と証明（Docs/AuroraLoginMultiHome.md 3.6。鯖A・鯖C の役目）
	mux.HandleFunc("GET /aurora/v1/peer/login/homes/{hid}", peerHandler(peerHomeStatus))
	// 相手（ホーム鯖）がつながりを切る前の知らせ・この鯖が相手を外したとき（5.1）。鯖B の役目なので、署名の鍵は要らない
	mux.HandleFunc("DELETE /aurora/v1/peer/login/sessions", peerHandlerAny(peerEndSessions))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
	})
	srv := &http.Server{
		Addr:              aurora.listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	go func() {
		log.Printf("INFO: Aurora-Link login: peer listener on %s (home capable: %v)", aurora.listen, aurora.homeCapable())
		if err := srv.ListenAndServe(); err != nil {
			log.Fatalf("Aurora-Link login peer listener: %v", err)
		}
	}()
}

func peerJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// peerHandler は鍵（X-Aurora-Auth-Key）と相手（X-Aurora-Peer）を確かめてから呼ぶ。
func peerHandler(h func(w http.ResponseWriter, r *http.Request, peer string)) http.HandlerFunc {
	return peerHandlerOpt(h, true)
}

// peerHandlerAny は peerHandler と同じだが、この鯖がホーム鯖になれなくても（署名の鍵が無くても）受ける。
func peerHandlerAny(h func(w http.ResponseWriter, r *http.Request, peer string)) http.HandlerFunc {
	return peerHandlerOpt(h, false)
}

func peerHandlerOpt(h func(w http.ResponseWriter, r *http.Request, peer string), needHome bool) http.HandlerFunc {
	want := sha256.Sum256([]byte(aurora.authKey))
	return func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values("X-Aurora-Auth-Key")
		ok := len(vals) == 1 && len(vals[0]) <= 1024
		if ok {
			got := sha256.Sum256([]byte(vals[0]))
			ok = subtle.ConstantTimeCompare(got[:], want[:]) == 1
		}
		if !ok {
			log.Printf("WARN: aurora peer listener: bad key")
			peerJSON(w, http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		peers := r.Header.Values("X-Aurora-Peer")
		if len(peers) != 1 || !nodeIDRe.MatchString(peers[0]) {
			peerJSON(w, http.StatusBadRequest, gin.H{"error": "bad_peer"})
			return
		}
		if needHome && !aurora.homeCapable() {
			peerJSON(w, http.StatusForbidden, gin.H{"error": "not_home"})
			return
		}
		h(w, r, peers[0])
	}
}

func peerLoginKey(w http.ResponseWriter, _ *http.Request, _ string) {
	pub := aurora.pub()
	resp := gin.H{"kid": kidOf(pub), "pub": base64.StdEncoding.EncodeToString(pub)}
	if u := aurora.webURL; (strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")) && len(u) <= 200 {
		resp["web_origin"] = u
	}
	peerJSON(w, http.StatusOK, resp)
}

// aReq は鯖A が覚える、相手から来た要求。
type aReq struct {
	Peer      string   `json:"peer"`
	RID       string   `json:"rid"`
	CodeHash  string   `json:"code_hash"`
	State     string   `json:"state"` // pending | approved | denied | scheduled（引っ越しの予約）
	Assertion string   `json:"assertion,omitempty"`
	Moves     []string `json:"moves,omitempty"` // approved のとき、この人が受け取った引っ越し証明の鎖（Docs/AuroraLoginMove.md 4.7）
	Homes     []string `json:"homes,omitempty"` // approved のとき、この人の組のホームの証明（Docs/AuroraLoginMultiHome.md 3.6。login_multihome の相手だけ）
	Created   int64    `json:"created"`
	Exp       int64    `json:"exp"`
	// 引っ越しの要求（Docs/AuroraLoginMove.md 4.3）：Purpose は "move"、ToSub は引っ越し先（鯖C）の users.id
	Purpose string `json:"purpose,omitempty"`
	ToSub   string `json:"to_sub,omitempty"`
	// 予約したあと（scheduled）：引っ越しの ID・決まる時刻・本人が許可していた鯖
	Mid   string          `json:"mid,omitempty"`
	Hid   string          `json:"hid,omitempty"` // ホームを増やす予約のときは mid の代わりに組の ID（Docs/AuroraLoginMultiHome.md 3.6）
	At    int64           `json:"at,omitempty"`
	Peers []movePeerEntry `json:"peers,omitempty"`
}

// isMove は引っ越しの要求か。
func (v aReq) isMove() bool { return v.Purpose == "move" }

// isAddHome はホームを増やす要求か（Docs/AuroraLoginMultiHome.md 3.3）。
func (v aReq) isAddHome() bool { return v.Purpose == "add_home" }

func aReqKey(peer, rid string) string { return "aurora_login_a:req:" + peer + ":" + rid }
func aCodeKey(hash string) string     { return "aurora_login_a:code:" + hash }
func aPendingKey(peer string) string  { return "aurora_login_a:pending:" + peer }
func aPendingAllKey() string          { return "aurora_login_a:pending_all" }
func aCodeFailKey(user string) string { return "aurora_code_fail:" + user }
func aCodeFailSiteKey() string        { return "aurora_code_fail:all" }

// countPending は期限の過ぎた要求を除いてから、待ちの数を返す。
func countPending(ctx context.Context, key string, now time.Time) (int64, error) {
	if err := redisClient.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(now.Unix(), 10)).Err(); err != nil {
		return 0, err
	}
	return redisClient.ZCard(ctx, key).Result()
}

func peerCreateRequest(w http.ResponseWriter, r *http.Request, peer string) {
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		peerJSON(w, http.StatusBadRequest, gin.H{"error": "bad_request"})
		return
	}
	var req struct {
		V        int    `json:"v"`
		RID      string `json:"rid"`
		CodeHash string `json:"code_hash"`
		Exp      int64  `json:"exp"`
		Purpose  string `json:"purpose"`
		ToSub    string `json:"to_sub"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	now := time.Now()
	if dec.Decode(&req) != nil || req.V != 1 || !uuidRe.MatchString(req.RID) || len(req.CodeHash) != 64 ||
		req.Exp <= now.Unix() || req.Exp > now.Add(15*time.Minute).Unix() {
		peerJSON(w, http.StatusBadRequest, gin.H{"error": "bad_request"})
		return
	}
	// 引っ越しの要求（Docs/AuroraLoginMove.md 4.3）・ホームを増やす要求（Docs/AuroraLoginMultiHome.md 3.3）：to_sub はそのときだけ・必ず。
	// add_home は login_multihome を名乗った相手からしか来ない（edge が 403 にする）
	switch req.Purpose {
	case "", "login":
		req.Purpose = ""
		if req.ToSub != "" {
			peerJSON(w, http.StatusBadRequest, gin.H{"error": "bad_request"})
			return
		}
	case "move", "add_home":
		if !uuidRe.MatchString(req.ToSub) {
			peerJSON(w, http.StatusBadRequest, gin.H{"error": "bad_request"})
			return
		}
	default:
		peerJSON(w, http.StatusBadRequest, gin.H{"error": "bad_request"})
		return
	}
	// 期限はこちらの設定より長くしない
	if lim := now.Add(aurora.codeTTL).Unix(); req.Exp > lim {
		req.Exp = lim
	}
	for _, l := range []struct {
		key string
		max int64
	}{{aPendingKey(peer), aurora.pendingHome}, {aPendingAllKey(), aurora.pendingAll}} {
		n, err := countPending(ctx, l.key, now)
		if err != nil {
			peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		if n >= l.max {
			auroraAudit(ctx, "request_limited", peer, nil, "too many pending requests")
			peerJSON(w, http.StatusTooManyRequests, gin.H{"error": "too_many"})
			return
		}
	}
	ttl := time.Until(time.Unix(req.Exp, 0)) + time.Minute
	codeVal, _ := json.Marshal(map[string]any{"peer": peer, "rid": req.RID})
	ok, err := redisClient.SetNX(ctx, aCodeKey(req.CodeHash), codeVal, ttl).Result()
	if err != nil {
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	if !ok {
		peerJSON(w, http.StatusConflict, gin.H{"error": "code_conflict"})
		return
	}
	v, _ := json.Marshal(aReq{Peer: peer, RID: req.RID, CodeHash: req.CodeHash, State: "pending", Created: now.Unix(), Exp: req.Exp,
		Purpose: req.Purpose, ToSub: req.ToSub})
	if ok, err := redisClient.SetNX(ctx, aReqKey(peer, req.RID), v, ttl).Result(); err != nil || !ok {
		redisClient.Del(ctx, aCodeKey(req.CodeHash))
		peerJSON(w, http.StatusConflict, gin.H{"error": "duplicate"})
		return
	}
	member := &redis.Z{Score: float64(req.Exp), Member: peer + ":" + req.RID}
	redisClient.ZAdd(ctx, aPendingKey(peer), member)
	redisClient.Expire(ctx, aPendingKey(peer), aurora.codeTTL+time.Hour)
	redisClient.ZAdd(ctx, aPendingAllKey(), member)
	redisClient.Expire(ctx, aPendingAllKey(), aurora.codeTTL+time.Hour)
	auroraAudit(ctx, "request_received", peer, nil, "")
	peerJSON(w, http.StatusCreated, gin.H{"state": "pending"})
}

func loadAReq(ctx context.Context, peer, rid string) (aReq, bool, error) {
	data, err := redisClient.Get(ctx, aReqKey(peer, rid)).Bytes()
	if errors.Is(err, redis.Nil) {
		return aReq{}, false, nil
	}
	if err != nil {
		return aReq{}, false, err
	}
	var v aReq
	if json.Unmarshal(data, &v) != nil || v.Peer != peer || v.RID != rid {
		return aReq{}, false, nil
	}
	return v, true, nil
}

func dropAReq(ctx context.Context, v aReq) {
	redisClient.Del(ctx, aCodeKey(v.CodeHash))
	member := v.Peer + ":" + v.RID
	redisClient.ZRem(ctx, aPendingKey(v.Peer), member)
	redisClient.ZRem(ctx, aPendingAllKey(), member)
}

// peerGetRequest は要求の結果を返す。許可済みなら証明を渡して要求を消す（渡すのは 1 回だけ）。
func peerGetRequest(w http.ResponseWriter, r *http.Request, peer string) {
	ctx := r.Context()
	rid := r.PathValue("rid")
	if !uuidRe.MatchString(rid) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	v, ok, err := loadAReq(ctx, peer, rid)
	if err != nil {
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	if !ok {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	switch v.State {
	case "approved":
		// DEL が 1 を返したものだけが渡す（同時に 2 回読まれても 1 回しか渡さない）
		n, err := redisClient.Del(ctx, aReqKey(peer, rid)).Result()
		if err != nil || n != 1 {
			peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		dropAReq(ctx, v)
		resp := gin.H{"state": "approved", "assertion": v.Assertion}
		if len(v.Moves) > 0 {
			// 引っ越し証明の鎖（edge は、login_move を名乗らない相手には落として渡す。6.6）
			resp["moves"] = v.Moves
		}
		if len(v.Homes) > 0 {
			// ホームの証明（edge は、login_multihome を名乗らない相手には落として渡す。Docs/AuroraLoginMultiHome.md 7.7）
			resp["homes"] = v.Homes
		}
		peerJSON(w, http.StatusOK, resp)
	case "scheduled":
		// 引っ越しの予約（秘密ではないので、鯖C が受け取りそこねても期限まで何度でも返す。4.6）
		dropAReq(ctx, v)
		peers := v.Peers
		if peers == nil {
			peers = []movePeerEntry{}
		}
		resp := gin.H{"state": "scheduled", "at": v.At, "peers": peers}
		if v.Hid != "" {
			resp["hid"] = v.Hid // ホームを増やす予約（Docs/AuroraLoginMultiHome.md 3.6）
		} else {
			resp["mid"] = v.Mid
		}
		peerJSON(w, http.StatusOK, resp)
	case "denied":
		redisClient.Del(ctx, aReqKey(peer, rid))
		dropAReq(ctx, v)
		peerJSON(w, http.StatusOK, gin.H{"state": "denied"})
	default:
		peerJSON(w, http.StatusOK, gin.H{"state": "pending"})
	}
}

func peerDeleteRequest(w http.ResponseWriter, r *http.Request, peer string) {
	ctx := r.Context()
	rid := r.PathValue("rid")
	v, ok, err := loadAReq(ctx, peer, rid)
	if err != nil {
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	if !ok {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	redisClient.Del(ctx, aReqKey(peer, rid))
	dropAReq(ctx, v)
	peerJSON(w, http.StatusNoContent, nil)
}

// peerGrantStatus は許可がまだ有効か（鯖B が更新のたびに聞く。Docs/AuroraLogin.md 5 章）。
// その許可を宛てた相手からでなければ 404（ほかの鯖の許可は、ある事も分からない）。
func peerGrantStatus(w http.ResponseWriter, r *http.Request, peer string) {
	ctx := r.Context()
	gid, err := uuid.Parse(r.PathValue("gid"))
	if err != nil || !uuidRe.MatchString(r.PathValue("gid")) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	var (
		revoked       *time.Time
		revokedReason *string
		lastUsed      time.Time
		isAdmin       *bool
		status        *string
		userID        uuid.UUID
		username      *string
	)
	err = dbAuth.QueryRow(ctx, `SELECT g.revoked_at, g.revoked_reason, g.last_used_at, u.is_admin, u.status, g.user_id, u.username
		  FROM auth_aurora_grants g LEFT JOIN users u ON u.id = g.user_id
		 WHERE g.id = $1 AND g.peer_node_id = $2`, gid, peer).Scan(&revoked, &revokedReason, &lastUsed, &isAdmin, &status, &userID, &username)
	if errors.Is(err, pgx.ErrNoRows) {
		peerJSON(w, http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	reason := ""
	movedTo, moving := grantMoveInfo(ctx, userID, revokedReason)
	if revoked != nil && revokedReason != nil && *revokedReason == "left" {
		// 本人がこの鯖をホームから外した（Docs/AuroraLoginMultiHome.md 5.1・付録 A.4。edge は、login_multihome を名乗らない相手には revoked にして渡す）
		resp := gin.H{"active": false, "reason": "left"}
		if hid := grantLeftHid(ctx, userID); hid != "" {
			resp["hid"] = hid
		}
		peerJSON(w, http.StatusOK, resp)
		return
	}
	switch {
	case revoked != nil && movedTo != "":
		// 引っ越した（Docs/AuroraLoginMove.md 4.6。edge は、login_move を名乗らない相手には revoked にして渡す）
		peerJSON(w, http.StatusOK, gin.H{"active": false, "reason": "moved", "moved_to": movedTo})
		return
	case revoked != nil:
		reason = "revoked"
	case isAdmin == nil || status == nil:
		reason = "gone"
	default:
		reason = homeEligible(*isAdmin, *status)
	}
	if reason != "" {
		peerJSON(w, http.StatusOK, gin.H{"active": false, "reason": reason})
		return
	}
	if time.Since(lastUsed) > 10*time.Minute {
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_grants SET last_used_at = now() WHERE id = $1", gid)
	}
	resp := gin.H{"active": true}
	// 今の表示名（Docs/AuroraLoginIdServer.md 1.6。鯖B が名前を合わせる。edge は、login_name を名乗らない相手には落として渡す）
	if n := grantName(username); n != "" {
		resp["name"] = n
	}
	if moving != nil {
		// 予約中の引っ越しの知らせ（4.5 の鯖B の帯）
		resp["moving"] = moving
	} else if adding := grantHomeInfo(ctx, userID); adding != nil {
		// 増やす予約の知らせ（Docs/AuroraLoginMultiHome.md 3.6。edge は、login_multihome を名乗らない相手には落として渡す）
		resp["adding_home"] = adding
	}
	at, err := grantClosingAt(ctx)
	if err != nil {
		// 読めなければ答えない（closing_at の無い答えを、鯖B に「取り下げ」と読ませない。見直し M-1）
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	if at > 0 {
		// 閉鎖の予告（Docs/AuroraLoginMove.md 6.4 の 3。edge は、login_close を名乗らない相手には落として渡す）
		resp["closing_at"] = at
	}
	peerJSON(w, http.StatusOK, resp)
}

// ---- 鯖A の利用者向け（ほかの鯖へのログインを許可する） ----

// codeLockedOut はこの人と、この鯖全体（ID 鯖では接続元 IP ごと）のコードの間違いが上限に届いているか。
// ipHash は接続元 IP のハッシュ。
func codeLockedOut(ctx context.Context, userID uuid.UUID, ipHash string) (bool, error) {
	type limit struct {
		key string
		max int64
	}
	limits := []limit{{aCodeFailKey(userID.String()), aurora.codeFailUser}}
	if idServer() {
		// ID 鯖は全員のホームなので、鯖全体の数で全員を止めない（1 人がアカウントを作って全部の作品鯖へのログインを止められないように。
		// Docs/AuroraLoginIdServer.md 1.7）。代わりに接続元 IP ごとに止める
		limits = append(limits, limit{aCodeFailIPKey(ipHash), aurora.codeFailIP})
	} else {
		limits = append(limits, limit{aCodeFailSiteKey(), aurora.codeFailSite})
	}
	for _, l := range limits {
		n, err := redisClient.Get(ctx, l.key).Int64()
		if err != nil && !errors.Is(err, redis.Nil) {
			return false, err
		}
		if n >= l.max {
			return true, nil
		}
	}
	return false, nil
}

func recordCodeFailure(ctx context.Context, userID uuid.UUID, ipHash string) {
	if _, err := incrWithTTL(ctx, aCodeFailKey(userID.String()), 15*time.Minute); err != nil {
		log.Printf("WARN: aurora code failure count: %v", err)
	}
	n, err := incrWithTTL(ctx, aCodeFailSiteKey(), time.Hour)
	if idServer() {
		if _, err := incrWithTTL(ctx, aCodeFailIPKey(ipHash), time.Hour); err != nil {
			log.Printf("WARN: aurora code failure count (ip): %v", err)
		}
		// 鯖全体の数は止めずに知らせる（記録は管理画面の「ほかの鯖へのログインの記録」に出る）
		if err == nil && n == aurora.codeFailAlert {
			log.Printf("WARN: Aurora-Link login: %d wrong codes on this ID server within an hour (not pausing everyone; per-user and per-IP limits apply)", n)
			auroraAudit(ctx, "code_fail_alert", "", nil, fmt.Sprintf("%d wrong codes within an hour", n))
		}
		return
	}
	if err == nil && n == aurora.codeFailSite {
		log.Printf("WARN: Aurora-Link login: too many wrong codes on this site; code entry is paused for up to an hour")
		auroraAudit(ctx, "code_lockout_site", "", nil, "")
	}
}

// approveTarget はコードで引いた要求と、その相手の情報。
type approveTarget struct {
	req  aReq
	peer loginPeer
	self loginPeers
	// ret は飛んで戻る形（continueHandler）のとき、証明に入れる戻りの値のハッシュ（returnHash）。コードの形では空
	ret string
}

// lookupApprove はコードから要求を引く（間違いは数える）。ok=false ならレスポンスを書き終えている。
// mustChangeText は、仮パスワードのままの人に見せる断り。
const mustChangeText = "仮のパスワードのままです。パスワードを変えてから、もう一度お試しください。"

func lookupApprove(c *gin.Context, userID uuid.UUID, rawCode string) (approveTarget, bool) {
	ctx := c.Request.Context()
	var t approveTarget
	if !aurora.homeCapable() {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖では、ほかの鯖へのログインの許可は使えません。"})
		return t, false
	}
	var isAdmin bool
	var status string
	if err := dbAuth.QueryRow(ctx, "SELECT COALESCE(is_admin, FALSE), status FROM users WHERE id = $1", userID).Scan(&isAdmin, &status); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return t, false
	}
	switch homeEligible(isAdmin, status) {
	case "admin":
		c.JSON(http.StatusForbidden, gin.H{"error": "管理者のアカウントは、ほかの鯖へのログインに使えません。", "admin": true})
		return t, false
	case "disabled":
		c.JSON(http.StatusForbidden, gin.H{"error": "このアカウントは使えません。"})
		return t, false
	}
	if !userIsHomeAccount(ctx, userID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "ほかの鯖のアカウントで入っているときは、許可できません。"})
		return t, false
	}
	// 仮パスワードのままの人は、パスワードを変えるまで許可できない（画面は設定へ移すが、サーバーでも断る）
	if mustChangePassword(ctx, userID) {
		c.JSON(http.StatusForbidden, gin.H{"error": mustChangeText, "must_change_password": true})
		return t, false
	}
	// 引っ越したあとは、ほかの鯖へのログインも、もう一度の引っ越しも許可できない（Docs/AuroraLoginMove.md 4.6）
	if st, err := loadMoveOut(ctx, dbAuth, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return t, false
	} else if st.MovedTo != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": movedAwayText(st), "moved": true})
		return t, false
	}
	ipHash := fmt.Sprintf("%x", hashSecret(clientIP(c)))
	locked, err := codeLockedOut(ctx, userID, ipHash)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
		return t, false
	}
	if locked {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "コードの間違いが続いたため、しばらく入れられません。15 分ほどしてからお試しください。"})
		return t, false
	}
	// 今の鍵の入ったバックアップが無ければ許可しない（Docs/AuroraLoginMove.md 3.7。コードを数える前に断る）
	self, err := auroraLoginPeers(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Aurora-Link に届きません。しばらくしてからお試しください。"})
		return t, false
	}
	if !requireCurrentBackup(c, self.Self) {
		return t, false
	}
	code, ok := normalizeLoginCode(rawCode)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "コードは 8 文字です（例：KDPF-7QXM）。"})
		return t, false
	}
	notFound := func() {
		recordCodeFailure(ctx, userID, ipHash)
		auroraAudit(ctx, "code_failed", "", &userID, "")
		c.JSON(http.StatusNotFound, gin.H{"error": "そのコードの要求は見つかりません。期限（10 分）が切れたか、コードが違います。"})
	}
	data, err := redisClient.Get(ctx, aCodeKey(loginCodeHash(code))).Bytes()
	if errors.Is(err, redis.Nil) {
		notFound()
		return t, false
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
		return t, false
	}
	var ref struct {
		Peer string `json:"peer"`
		RID  string `json:"rid"`
	}
	if json.Unmarshal(data, &ref) != nil {
		notFound()
		return t, false
	}
	req, found, err := loadAReq(ctx, ref.Peer, ref.RID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
		return t, false
	}
	if !found || time.Now().Unix() >= req.Exp {
		notFound()
		return t, false
	}
	if req.State != "pending" {
		c.JSON(http.StatusConflict, gin.H{"error": "このコードの要求は、もう決まっています。"})
		return t, false
	}
	p, ok := self.find(req.Peer)
	if !ok {
		// こちらがログイン共有をオフにした・つながりを外した
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とのログイン共有は、いまは使えません。"})
		return t, false
	}
	t.req, t.peer, t.self = req, p, self
	return t, true
}

// userIsHomeAccount はこの人がこの鯖のアカウント（ほかの鯖のアカウントでない）か。
func userIsHomeAccount(ctx context.Context, userID uuid.UUID) bool {
	var provider string
	if err := dbAuth.QueryRow(ctx, "SELECT provider FROM users WHERE id = $1", userID).Scan(&provider); err != nil {
		return false
	}
	return provider != "aurora"
}

// needsReauth はこのセッションのログインから aurora.reauth を過ぎているか。
func needsReauth(c *gin.Context, userID uuid.UUID) bool {
	sid, ok := currentSessionID(c)
	if !ok {
		return true
	}
	var createdAt time.Time
	if err := dbAuth.QueryRow(c.Request.Context(), "SELECT created_at FROM auth_sessions WHERE id = $1 AND user_id = $2", sid, userID).Scan(&createdAt); err != nil {
		return true
	}
	return time.Since(createdAt) > aurora.reauth
}

// approveLookupHandler: POST /api/auth/aurora/approve/lookup {code} → どの鯖の要求か
func approveLookupHandler(c *gin.Context) {
	var req struct {
		Code string `json:"code"`
	}
	_ = c.ShouldBindJSON(&req)
	userID := c.MustGet("userUUID").(uuid.UUID)
	t, ok := lookupApprove(c, userID, req.Code)
	if !ok {
		return
	}
	if t.req.isAddHome() {
		addHomeLookupView(c, userID, t)
		return
	}
	if t.req.isMove() {
		// 引っ越しの確かめ（Docs/AuroraLoginMove.md 4.5）：予約できるか・今許可している鯖（引っ越しが決まると、そこへのログインは切れる）
		st, err := loadMoveOut(c.Request.Context(), dbAuth, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
			return
		}
		msg := moveOutProblem(st)
		if msg == "" {
			// 閉じる日までに決まらない予約は受けない（6.4 の 4）
			cl, err := loadSiteClosing(c.Request.Context(), dbAuth)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
				return
			}
			msg = moveClosingProblem(cl, time.Now())
		}
		if msg != "" {
			c.JSON(http.StatusForbidden, gin.H{"error": msg})
			return
		}
		grants := []gin.H{}
		for _, p := range userGrantPeers(c.Request.Context(), userID, t.self) {
			grants = append(grants, gin.H{"node_id_display": formatNodeID(p.NodeID), "name": p.Name, "same_as_destination": p.NodeID == t.req.Peer})
		}
		c.JSON(http.StatusOK, gin.H{
			"purpose":         "move",
			"node_id":         t.peer.NodeID,
			"node_id_display": t.peer.NodeIDDisplay,
			"name":            t.peer.Name,
			"requested_at":    t.req.Created,
			"already_granted": false,
			"reauth_required": true, // 引っ越しは必ず確かめ直す
			"grants":          grants,
			"delay_hours":     int(moveDelay / time.Hour),
			"confirm_word":    moveConfirmWord,
		})
		return
	}
	// 組に入っている人が古い版の鯖B を許可するとき（Docs/AuroraLoginMultiHome.md 3.6・11 章の 10）
	block, warn, partner := oldPeerCheck(c.Request.Context(), userID, t.peer)
	if block {
		c.JSON(http.StatusForbidden, gin.H{"error": oldPeerBlockText(partner), "old_version": true})
		return
	}
	var granted bool
	_ = dbAuth.QueryRow(c.Request.Context(), "SELECT EXISTS (SELECT 1 FROM auth_aurora_grants WHERE user_id = $1 AND peer_node_id = $2 AND revoked_at IS NULL)",
		userID, t.req.Peer).Scan(&granted)
	resp := gin.H{
		"node_id":         t.peer.NodeID,
		"node_id_display": t.peer.NodeIDDisplay,
		"name":            t.peer.Name,
		"requested_at":    t.req.Created,
		"already_granted": granted,
		"reauth_required": needsReauth(c, userID),
	}
	if warn {
		resp["old_version"] = gin.H{"partner_name": partner}
	}
	c.JSON(http.StatusOK, resp)
}

// approveHandler: POST /api/auth/aurora/approve {code, decision, password?, mfa_code?}
func approveHandler(c *gin.Context) {
	var req struct {
		Code     string `json:"code"`
		Decision string `json:"decision"`
		Password string `json:"password"`
		MFACode  string `json:"mfa_code"`
		Confirm  string `json:"confirm"` // 引っ越しのときの打ち込みの確かめ（「引っ越す」）
	}
	if err := c.ShouldBindJSON(&req); err != nil || (req.Decision != "allow" && req.Decision != "deny") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "許可か拒否を選んでください。"})
		return
	}
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	t, ok := lookupApprove(c, userID, req.Code)
	if !ok {
		return
	}
	if req.Decision == "deny" {
		t.req.State = "denied"
		if err := saveAReq(ctx, t.req); err != nil {
			saveAReqFailed(c, err)
			return
		}
		redisClient.Del(ctx, aCodeKey(t.req.CodeHash))
		auroraAudit(ctx, "denied", t.req.Peer, &userID, t.req.Purpose)
		c.JSON(http.StatusOK, gin.H{"state": "denied"})
		return
	}
	if t.req.isMove() {
		approveMove(c, userID, t, req.Password, req.MFACode, req.Confirm)
		return
	}
	if t.req.isAddHome() {
		approveAddHome(c, userID, t, req.Password, req.MFACode, req.Confirm)
		return
	}
	if block, _, partner := oldPeerCheck(ctx, userID, t.peer); block {
		c.JSON(http.StatusForbidden, gin.H{"error": oldPeerBlockText(partner), "old_version": true})
		return
	}
	if needsReauth(c, userID) && !reauthenticate(c, userID, req.Password, req.MFACode) {
		return
	}
	var displayName string
	var isAdmin bool
	var status string
	if err := dbAuth.QueryRow(ctx, "SELECT COALESCE(username, ''), COALESCE(is_admin, FALSE), status FROM users WHERE id = $1", userID).
		Scan(&displayName, &isAdmin, &status); err != nil || homeEligible(isAdmin, status) != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "このアカウントでは許可できません。"})
		return
	}
	gid, err := grantAndApprove(ctx, userID, displayName, t)
	if err != nil {
		if errors.Is(err, errAReqDecided) {
			saveAReqFailed(c, err)
			return
		}
		log.Printf("ERROR: aurora approve: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	redisClient.Del(ctx, aCodeKey(t.req.CodeHash))
	auroraAudit(ctx, "approved", t.req.Peer, &userID, "grant "+gid.String())
	c.JSON(http.StatusOK, gin.H{"state": "approved", "name": t.peer.Name})
}

// grantAndApprove は許可の行を書き（取り消したものは ID を替えて出し直す）、証明に署名して、要求を「許可した」にする。
// 許可の行は、要求を書けたときだけ残す：取り消し・2 回目の決定と競り合って要求が待ちでなくなっていたら（errAReqDecided）、
// 許可の行は書かない（トランザクションを戻す）。
func grantAndApprove(ctx context.Context, userID uuid.UUID, displayName string, t approveTarget) (uuid.UUID, error) {
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // コミット後の Rollback は何もしない
	var gid uuid.UUID
	err = tx.QueryRow(ctx, `INSERT INTO auth_aurora_grants (id, user_id, peer_node_id) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, peer_node_id) DO UPDATE SET
		  id = CASE WHEN auth_aurora_grants.revoked_at IS NULL THEN auth_aurora_grants.id ELSE EXCLUDED.id END,
		  created_at = CASE WHEN auth_aurora_grants.revoked_at IS NULL THEN auth_aurora_grants.created_at ELSE now() END,
		  revoked_at = NULL, revoked_reason = NULL, last_used_at = now()
		RETURNING id`, uuid.New(), userID, t.req.Peer).Scan(&gid)
	if err != nil {
		return uuid.Nil, fmt.Errorf("grant: %w", err)
	}
	now := time.Now()
	tok, err := signAssertion(aurora.signKey, auroraAssertion{
		Iss: t.self.Self, Aud: t.req.Peer, Kid: kidOf(aurora.pub()), Rid: t.req.RID, Gid: gid.String(),
		Sub: userID.String(), Name: cleanDisplayText(displayName, displayUserNameRunes),
		Iat: now.Unix(), Exp: now.Add(aurora.asrtTTL).Unix(), Jti: uuid.NewString(), Ret: t.ret,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("sign: %w", err)
	}
	req := t.req
	req.State, req.Assertion = "approved", tok
	// この人が引っ越してきた人なら、受け取った証明の鎖を添える（鯖B が付け替える。Docs/AuroraLoginMove.md 4.7）
	req.Moves = userMoveChain(ctx, userID)
	// 組に入っている人なら、ホームの証明を添える（login_multihome を名乗る鯖B だけ。Docs/AuroraLoginMultiHome.md 3.6）
	if t.peer.RemoteLoginMultiHome && t.peer.RemoteLoginMove {
		req.Homes = userHomeCerts(ctx, userID)
	}
	if err := saveAReq(ctx, req); err != nil {
		return uuid.Nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		// 証明は書いたが許可の行が無い：要求を消して渡さない（渡しても許可の確かめで 404 になり、すぐ切れる）
		redisClient.Del(ctx, aReqKey(req.Peer, req.RID))
		return uuid.Nil, fmt.Errorf("commit: %w", err)
	}
	return gid, nil
}

// errAReqDecided は、書こうとした要求が、もう待ちでない（決まった・消えた）こと。
var errAReqDecided = errors.New("aurora: request no longer pending")

// saveAReqScript は、要求がまだ待ち（pending）のときだけ書き直す。取り消し（DELETE）や、
// 同時に押された 2 回目の許可・拒否と競り合っても、先に決まったほうだけが残るようにする。
var saveAReqScript = redisScript(`local cur = redis.call('GET', KEYS[1])
if not cur then return 0 end
local ok, v = pcall(cjson.decode, cur)
if not ok or type(v) ~= 'table' or v.state ~= 'pending' then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 1`)

// saveAReq は待ちの要求を書き直す（期限はそのまま）。もう待ちでなければ errAReqDecided。
func saveAReq(ctx context.Context, v aReq) error {
	data, _ := json.Marshal(v)
	ttl := time.Until(time.Unix(v.Exp, 0)) + time.Minute
	if ttl <= 0 {
		return errAReqDecided
	}
	n, err := saveAReqScript.Run(ctx, redisClient, []string{aReqKey(v.Peer, v.RID)}, data, ttl.Milliseconds()).Int64()
	if err != nil {
		return err
	}
	if n == 0 {
		return errAReqDecided
	}
	return nil
}

// saveAReqFailed は saveAReq の失敗を画面に返す。
func saveAReqFailed(c *gin.Context, err error) {
	if errors.Is(err, errAReqDecided) {
		c.JSON(http.StatusConflict, gin.H{"error": "このコードの要求は、もう決まっています。"})
		return
	}
	log.Printf("ERROR: aurora save request: %v", err)
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。"})
}

// listGrantsHandler: GET /api/auth/aurora/grants → 許可した鯖の一覧（取り消したものは出さない）
func listGrantsHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	rows, err := dbAuth.Query(ctx, `SELECT id, peer_node_id, created_at, last_used_at FROM auth_aurora_grants
		WHERE user_id = $1 AND revoked_at IS NULL ORDER BY last_used_at DESC LIMIT 100`, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "読み込めませんでした。"})
		return
	}
	defer rows.Close()
	names := map[string]loginPeer{}
	if aurora.enabled {
		if lp, err := auroraLoginPeers(ctx); err == nil {
			for _, p := range lp.Peers {
				names[p.NodeID] = p
			}
		}
	}
	out := []gin.H{}
	for rows.Next() {
		var id uuid.UUID
		var node string
		var created, used time.Time
		if err := rows.Scan(&id, &node, &created, &used); err != nil {
			break
		}
		p := names[node]
		out = append(out, gin.H{"id": id.String(), "node_id": node, "node_id_display": formatNodeID(node), "name": p.Name,
			"created_at": created.Unix(), "last_used_at": used.Unix()})
	}
	c.JSON(http.StatusOK, gin.H{"enabled": aurora.homeCapable(), "grants": out})
}

// revokeGrantHandler: DELETE /api/auth/aurora/grants/:id
func revokeGrantHandler(c *gin.Context) {
	ctx := c.Request.Context()
	userID := c.MustGet("userUUID").(uuid.UUID)
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	var peer string
	err = dbAuth.QueryRow(ctx, `UPDATE auth_aurora_grants SET revoked_at = now(), revoked_reason = 'user'
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING peer_node_id`, id, userID).Scan(&peer)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "取り消せませんでした。"})
		return
	}
	auroraAudit(ctx, "grant_revoked", peer, &userID, "by user")
	c.Status(http.StatusNoContent)
}

// revokeAuroraGrants はこの人の許可を全部取り消す（パスワードの変更・仮パスワード・二段階認証を有効にしたとき。
// 今「ほかの端末をログアウトさせる」場面で、ほかの鯖のログインも次の確かめで切れる）。
func revokeAuroraGrants(ctx context.Context, userID uuid.UUID, reason string) {
	// パスワードなどを保存したあとに呼ばれるので、リクエストが切れても最後まで動かす。許可を終えられなくても、
	// 予約の取り消しはする（見直し S-2）
	ctx = context.WithoutCancel(ctx)
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_grants SET revoked_at = now(), revoked_reason = $2
		WHERE user_id = $1 AND revoked_at IS NULL`, userID, reason)
	if err != nil {
		log.Printf("WARN: revoke aurora grants: %v", err)
	} else if tag.RowsAffected() > 0 {
		auroraAudit(ctx, "grant_revoked", "", &userID, reason)
	}
	// 予約中の引っ越しも取り消す（Docs/AuroraLoginMove.md 4.5。アカウントを盗まれたときのため）
	cancelMoves(ctx, "user_id = $1", cancelReasonOf(reason), userID)
	// ホームを増やす要求・予約も取り消す（Docs/AuroraLoginMultiHome.md 3.6）
	cancelHomeLinks(ctx, "user_id = $1", cancelReasonOf(reason), userID)
}

// formatNodeID はノード ID を画面の形（4 文字ずつ）にする。
func formatNodeID(id string) string {
	var parts []string
	for i := 0; i+4 <= len(id); i += 4 {
		parts = append(parts, id[i:i+4])
	}
	if len(parts) == 0 {
		return id
	}
	return strings.Join(parts, "-")
}

// auroraConfigInfo は GET /api/auth/config に足す項目。
func auroraConfigInfo() gin.H {
	return gin.H{"enabled": aurora.enabled, "home": aurora.homeCapable()}
}
