package main

// 共通ログインの、鯖B（入る鯖）の側：ホーム鯖を選んで要求を送り、許可を待ってログインを出す。
// ログインのあとの確かめ（更新のたび）もここ（auroraRefreshVerdict）。

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const auroraLoginCookie = "atm_aurora_login"
const auroraLoginCookiePath = "/api/auth/aurora"

// bReq は鯖B が覚える待ちの要求（aurora_login_b:<rid>）。
type bReq struct {
	Home       string `json:"home"`
	HomeName   string `json:"home_name"`
	CookieHash string `json:"cookie_hash"` // Cookie の乱数の SHA-256（16 進）
	Exp        int64  `json:"exp"`
	State      string `json:"state"` // pending | denied
	// Mode は "redirect"（ID 鯖のログイン画面へ飛んで戻る形。Docs/AuroraLoginIdServer.md 1.5）か空（コードを打つ形）。
	// redirect の要求は poll ではログインを出さず、ブラウザーが戻りの値を持って finish に来たときだけ出す
	Mode string `json:"mode,omitempty"`
	// ReturnTo はログインのあとに開くこの鯖のページ（パスだけ。cleanReturnPath を通したもの）
	ReturnTo string `json:"return_to,omitempty"`
}

// bModeRedirect は飛んで戻る形の印。
const bModeRedirect = "redirect"

// auroraReturnPath は ID 鯖から戻ってくるこの鯖のページ（戻りの値はフラグメントの #r= で来る。ID 鯖は相手の web_origin ＋ これにだけ戻す）。
const auroraReturnPath = "/aurora/login-return"

// auroraContinuePath は ID 鯖の、飛んできた人を受けるページ（行きの値はフラグメントの #h= で運ぶ。nginx の記録・Referer に残らない）。
const auroraContinuePath = "/aurora/continue"

// cleanReturnPath はログインのあとに開くページを、この鯖の中のパスだけに絞る（どこへでも飛ばせる穴にしない）。違えば "/"。
func cleanReturnPath(s string) string {
	if s == "" || len(s) > 512 || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") {
		return "/"
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") {
		return "/"
	}
	// ログインの画面・戻りのページそのものには戻さない（もう一度飛んでしまう）
	if u.Path == "/login" || u.Path == auroraReturnPath || strings.HasPrefix(u.Path, "/login/") {
		return "/"
	}
	out := u.EscapedPath()
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

func bReqKey(rid string) string      { return "aurora_login_b:" + rid }
func bPollKey(rid string) string     { return "aurora_login_b_poll:" + rid }
func bPollRLKey(rid string) string   { return "aurora_login_b_poll_rl:" + rid }
func bPendingKey(home string) string { return "aurora_login_b_pending:" + home }
func bJTIKey(jti string) string      { return "aurora_login_jti:" + jti }
func bGrantOKKey(gid string) string  { return "aurora_grant_ok:" + gid }

func setAuroraLoginCookie(c *gin.Context, value string, maxAge time.Duration) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: auroraLoginCookie, Value: value, Path: auroraLoginCookiePath, MaxAge: int(maxAge.Seconds()),
		HttpOnly: true, Secure: cookieSecure, SameSite: http.SameSiteStrictMode,
	})
}

func clearAuroraLoginCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: auroraLoginCookie, Value: "", Path: auroraLoginCookiePath, MaxAge: -1,
		HttpOnly: true, Secure: cookieSecure, SameSite: http.SameSiteStrictMode,
	})
}

// homeBlocked は鯖B の管理者がそのホーム鯖からのログインをまとめて止めているか。
func homeBlocked(ctx context.Context, home string) (bool, error) {
	var blocked bool
	err := dbAuth.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_home_blocks WHERE node_id = $1)", home).Scan(&blocked)
	return blocked, err
}

// availableHomes は今このブラウザーが選べるホーム鯖（両方オン・鍵が変わっていない・止めていない）。
func availableHomes(ctx context.Context) (loginPeers, []loginPeer, error) {
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return lp, nil, err
	}
	bad := map[string]bool{}
	rows, err := dbAuth.Query(ctx, `SELECT node_id FROM auth_aurora_peer_keys WHERE pending_kid IS NOT NULL
		UNION SELECT node_id FROM auth_aurora_home_blocks`)
	if err != nil {
		return lp, nil, err
	}
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			bad[n] = true
		}
	}
	rows.Close()
	out := []loginPeer{}
	for _, p := range lp.Peers {
		if p.RemoteLogin && !bad[p.NodeID] {
			out = append(out, p)
		}
	}
	return lp, out, nil
}

// homesHandler: GET /api/auth/aurora/homes
func homesHandler(c *gin.Context) {
	if !aurora.enabled {
		c.JSON(http.StatusOK, gin.H{"enabled": false, "homes": []any{}})
		return
	}
	_, homes, err := availableHomes(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"enabled": true, "homes": []any{}, "unavailable": true})
		return
	}
	// 既定のホーム（ID 鯖）をいちばん上にし、印を付ける（画面が最初から選び、大きく出す。Docs/AuroraLoginIdServer.md 1.5）
	out := make([]gin.H, 0, len(homes))
	for _, p := range homes {
		h := gin.H{"node_id": p.NodeID, "node_id_display": p.NodeIDDisplay, "name": p.Name, "online": p.Online, "default": isDefaultHome(p.NodeID)}
		if isDefaultHome(p.NodeID) {
			out = append([]gin.H{h}, out...)
		} else {
			out = append(out, h)
		}
	}
	c.JSON(http.StatusOK, gin.H{"enabled": true, "homes": out})
}

// fetchHomeKey は鯖A のログインの鍵を聞き、控えと比べる（初めてなら控える）。
// 戻り値：控えた鍵（使える鍵）、画面のオリジン、鍵が変わっていたら changed=true。
func fetchHomeKey(ctx context.Context, home string) (pub ed25519.PublicKey, kid, webOrigin string, changed bool, err error) {
	st, data, err := auroraCore(ctx, http.MethodGet, home+"/key", nil)
	if err != nil {
		return nil, "", "", false, err
	}
	if st != http.StatusOK {
		return nil, "", "", false, fmt.Errorf("key: status %d %s", st, coreErrorCode(data))
	}
	var resp struct {
		Kid       string `json:"kid"`
		Pub       string `json:"pub"`
		WebOrigin string `json:"web_origin"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return nil, "", "", false, errCoreUnreachable
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Pub)
	if err != nil || len(raw) != ed25519.PublicKeySize || kidOf(raw) != resp.Kid {
		return nil, "", "", false, errors.New("key: malformed")
	}
	webOrigin = cleanOrigin(resp.WebOrigin)

	var pinnedKid string
	var pinnedPub []byte
	err = dbAuth.QueryRow(ctx, "SELECT kid, pub FROM auth_aurora_peer_keys WHERE node_id = $1", home).Scan(&pinnedKid, &pinnedPub)
	if errors.Is(err, pgx.ErrNoRows) {
		tag, err := dbAuth.Exec(ctx, "INSERT INTO auth_aurora_peer_keys (node_id, kid, pub) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", home, resp.Kid, raw)
		if err != nil {
			return nil, "", "", false, err
		}
		if tag.RowsAffected() == 1 {
			auroraAudit(ctx, "key_pinned", home, nil, "kid "+resp.Kid)
			return raw, resp.Kid, webOrigin, false, nil
		}
		// 同時に控えられた。控えを読み直す
		if err := dbAuth.QueryRow(ctx, "SELECT kid, pub FROM auth_aurora_peer_keys WHERE node_id = $1", home).Scan(&pinnedKid, &pinnedPub); err != nil {
			return nil, "", "", false, err
		}
	} else if err != nil {
		return nil, "", "", false, err
	}
	if pinnedKid == resp.Kid && subtle.ConstantTimeCompare(pinnedPub, raw) == 1 {
		return pinnedPub, pinnedKid, webOrigin, false, nil
	}
	tag, _ := dbAuth.Exec(ctx, `UPDATE auth_aurora_peer_keys SET pending_kid = $2, pending_pub = $3, pending_seen_at = now()
		WHERE node_id = $1 AND (pending_kid IS DISTINCT FROM $2)`, home, resp.Kid, raw)
	if tag.RowsAffected() > 0 {
		log.Printf("WARN: Aurora-Link login: the login key of %s changed; an admin must accept it", home)
		auroraAudit(ctx, "key_changed", home, nil, "pinned "+pinnedKid+" new "+resp.Kid)
	}
	return nil, "", "", true, nil
}

// cleanOrigin は http(s)://host[:port] の形だけを通す。
func cleanOrigin(s string) string {
	if len(s) > 200 {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// startHandler: POST /api/auth/aurora/start {home}
func startHandler(c *gin.Context) {
	ctx := c.Request.Context()
	if !aurora.enabled {
		c.JSON(http.StatusNotFound, gin.H{"error": "この鯖では、ほかの鯖のアカウントでのログインは使えません。"})
		return
	}
	var req struct {
		Home string `json:"home"`
		// Redirect は「ID 鯖のログイン画面へ飛んで戻る」形を望む（既定のホームで、相手が login_redirect を名乗ったときだけ使う。
		// 使えなければコードの形で答える。Docs/AuroraLoginIdServer.md 1.5）
		Redirect bool   `json:"redirect"`
		ReturnTo string `json:"return_to"`
		// Prompt は "login"（ログアウトの直後。ID 鯖で黙って入らずログイン画面を出す）か "register"（登録の画面から）
		Prompt string `json:"prompt"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !nodeIDRe.MatchString(req.Home) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ホーム鯖を選んでください。"})
		return
	}
	busy := func() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
	}
	// 同じブラウザーで始め直した（ログインの画面を開き直した・「もう一度」）：前の要求を消して、待ちの枠を空ける
	if rid, v, ok := loadBReq(c); ok {
		dropBReq(ctx, rid, v)
		cancelAtHome(ctx, v.Home, rid)
	}
	// 回数の上限：接続元ごと・ホーム鯖ごと・待ちの数
	now := time.Now()
	if msg, err := startAllowed(ctx, fmt.Sprintf("%x", hashSecret(clientIP(c))), req.Home, now); err != nil {
		busy()
		return
	} else if msg != "" {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": msg})
		return
	}

	lp, homes, err := availableHomes(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Aurora-Link に届きません。"})
		return
	}
	var home loginPeer
	found := false
	for _, p := range homes {
		if p.NodeID == req.Home {
			home, found = p, true
		}
	}
	if !found {
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とは、いまログインを共有していません。"})
		return
	}
	_, _, webOrigin, changed, err := fetchHomeKey(ctx, req.Home)
	if changed {
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖のログインの鍵が変わったため、この鯖の管理者が確かめるまで使えません。"})
		return
	}
	if err != nil {
		auroraAudit(ctx, "request_failed", req.Home, nil, "key: "+err.Error())
		c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
		return
	}

	rid := uuid.NewString()
	secret, err := randomURLToken(32)
	if err != nil {
		busy()
		return
	}
	exp := now.Add(aurora.codeTTL)
	// 飛んで戻る形にするか：既定のホーム（ID 鯖）で、相手がその形を名乗り、相手の画面の URL が分かるときだけ（ほかはコードの形）
	redirect := req.Redirect && isDefaultHome(req.Home) && home.RemoteLoginRedirect && webOrigin != ""
	var code string
	for attempt := 0; ; attempt++ {
		var hash string
		if redirect {
			code, err = randomURLToken(32)
			hash = redirectHandleHash(code)
		} else {
			code, err = newLoginCode()
			hash = loginCodeHash(code)
		}
		if err != nil {
			busy()
			return
		}
		st, data, err := auroraCore(ctx, http.MethodPost, req.Home+"/requests", map[string]any{
			"v": 1, "rid": rid, "code_hash": hash, "exp": exp.Unix(),
		})
		if err != nil {
			auroraAudit(ctx, "request_failed", req.Home, nil, "unreachable")
			c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
			return
		}
		if st == http.StatusCreated {
			break
		}
		if st == http.StatusConflict && attempt < 2 {
			continue
		}
		e := coreErrorCode(data)
		auroraAudit(ctx, "request_failed", req.Home, nil, fmt.Sprintf("status %d %s", st, e))
		switch {
		case st == http.StatusTooManyRequests:
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "その鯖が混み合っています。しばらくしてからお試しください。"})
		case st == http.StatusForbidden:
			c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とは、いまログインを共有していません。"})
		default:
			c.JSON(http.StatusBadGateway, gin.H{"error": "その鯖に届きません。しばらくしてからお試しください。"})
		}
		return
	}
	breq := bReq{Home: req.Home, HomeName: home.Name, CookieHash: fmt.Sprintf("%x", hashSecret(secret)), Exp: exp.Unix(), State: "pending"}
	if redirect {
		breq.Mode, breq.ReturnTo = bModeRedirect, cleanReturnPath(req.ReturnTo)
	}
	v, _ := json.Marshal(breq)
	if err := redisClient.Set(ctx, bReqKey(rid), v, aurora.codeTTL).Err(); err != nil {
		busy()
		return
	}
	redisClient.ZAdd(ctx, bPendingKey(req.Home), &redis.Z{Score: float64(exp.Unix()), Member: rid})
	redisClient.Expire(ctx, bPendingKey(req.Home), aurora.codeTTL+time.Hour)
	auroraAudit(ctx, "request_started", req.Home, nil, "")
	setAuroraLoginCookie(c, rid+"."+secret, aurora.codeTTL)
	if redirect {
		// 行きの値はフラグメントで運ぶ（ID 鯖の nginx の記録・Referer に残らない。ID 鯖の画面が読んで本文で送る）
		frag := "#h=" + code
		switch req.Prompt {
		case "login", "register":
			frag += "&p=" + req.Prompt
		}
		c.JSON(http.StatusOK, gin.H{"mode": bModeRedirect, "url": webOrigin + auroraContinuePath + frag, "expires_in": int(aurora.codeTTL.Seconds()),
			"home_name": home.Name})
		return
	}
	resp := gin.H{"mode": "code", "code": formatLoginCode(code), "expires_in": int(aurora.codeTTL.Seconds()), "home_name": home.Name,
		"home_node_id_display": home.NodeIDDisplay, "self_name": lp.Name}
	if webOrigin != "" {
		resp["home_url"] = webOrigin
	}
	c.JSON(http.StatusOK, resp)
}

// startAllowed は start の回数の上限（Docs/AuroraLogin.md 4.4）。超えていたら利用者に見せる文を返す。
func startAllowed(ctx context.Context, ipHash, home string, now time.Time) (string, error) {
	n, err := incrWithTTL(ctx, "aurora_start_rate:"+ipHash, 10*time.Minute)
	if err != nil {
		return "", err
	}
	if n > aurora.startIP {
		return "続けて試しすぎです。10 分ほどしてからお試しください。", nil
	}
	// 既定のホーム（ID 鯖）は全員のホームなので、ホームごとの 1 時間の上限は掛けない（Docs/AuroraLoginIdServer.md 1.7）。
	// IP ごとの上限（上）と待ちの数（下）は残す
	if !isDefaultHome(home) {
		n, err = incrWithTTL(ctx, "aurora_start_rate:"+home, time.Hour)
		if err != nil {
			return "", err
		}
		if n > aurora.startHome {
			return "その鯖からのログインが混み合っています。しばらくしてからお試しください。", nil
		}
	}
	pending, err := countPending(ctx, bPendingKey(home), now)
	if err != nil {
		return "", err
	}
	if pending >= aurora.pendingHome {
		return "その鯖からのログインが混み合っています。しばらくしてからお試しください。", nil
	}
	return "", nil
}

// claimAssertionJTI は証明の jti を覚える。もう使われていたら false（証明は 1 回だけ使える）。
func claimAssertionJTI(ctx context.Context, jti string, exp time.Time) (bool, error) {
	ttl := time.Until(exp) + 5*time.Minute
	if ttl < 5*time.Minute {
		ttl = 5 * time.Minute
	}
	return redisClient.SetNX(ctx, bJTIKey(jti), 1, ttl).Result()
}

// loadBReq は Cookie から待ちの要求を引く（Cookie の乱数を確かめる）。
func loadBReq(c *gin.Context) (string, bReq, bool) {
	rid, v, ok, _ := loadBReqChecked(c)
	return rid, v, ok
}

// loadBReqChecked は loadBReq と同じだが、Redis に届かないとき err を返す（無いのとは分ける。finish が 503 にする）。
func loadBReqChecked(c *gin.Context) (string, bReq, bool, error) {
	raw, err := c.Cookie(auroraLoginCookie)
	if err != nil || len(raw) > 200 {
		return "", bReq{}, false, nil
	}
	rid, secret, ok := strings.Cut(raw, ".")
	if !ok || !uuidRe.MatchString(rid) || secret == "" {
		return "", bReq{}, false, nil
	}
	data, err := redisClient.Get(c.Request.Context(), bReqKey(rid)).Bytes()
	if errors.Is(err, redis.Nil) {
		return "", bReq{}, false, nil
	}
	if err != nil {
		return "", bReq{}, false, err
	}
	var v bReq
	if json.Unmarshal(data, &v) != nil {
		return "", bReq{}, false, nil
	}
	if subtle.ConstantTimeCompare([]byte(v.CookieHash), []byte(fmt.Sprintf("%x", hashSecret(secret)))) != 1 {
		return "", bReq{}, false, nil
	}
	return rid, v, true, nil
}

// cancelAtHome はホーム鯖に要求の取り消しを伝える（届かなくても要求は期限で消える）。
func cancelAtHome(parent context.Context, home, rid string) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if _, _, err := auroraCore(ctx, http.MethodDelete, home+"/requests/"+rid, nil); err != nil {
		log.Printf("INFO: aurora cancel: home unreachable (the request expires by itself)")
	}
}

func dropBReq(ctx context.Context, rid string, v bReq) {
	redisClient.Del(ctx, bReqKey(rid), bPollKey(rid))
	redisClient.ZRem(ctx, bPendingKey(v.Home), rid)
}

// pollHandler: POST /api/auth/aurora/poll（Cookie）
func pollHandler(c *gin.Context) {
	ctx := c.Request.Context()
	gone := func() {
		clearAuroraLoginCookie(c)
		c.JSON(http.StatusGone, gin.H{"error": "ログインの要求の期限が切れました。もう一度はじめからお試しください。"})
	}
	if !aurora.enabled {
		gone()
		return
	}
	rid, v, ok := loadBReq(c)
	if !ok {
		gone()
		return
	}
	pending := func() { c.JSON(http.StatusOK, gin.H{"state": "pending"}) }
	if v.Mode == bModeRedirect {
		// 飛んで戻る形の要求は、戻りの値を持ったブラウザー（finish）でだけ終える。ここで鯖A に聞くと証明を受け取ってしまう
		c.JSON(http.StatusConflict, gin.H{"error": "この要求は ID 鯖から戻ったときに終わります。"})
		return
	}
	if v.State == "denied" {
		c.JSON(http.StatusOK, gin.H{"state": "denied"})
		return
	}
	// このブラウザーからは 1 秒に 1 回、鯖A へは 2 秒に 1 回
	if ok, err := redisClient.SetNX(ctx, bPollRLKey(rid), 1, aurora.pollInterval).Result(); err != nil || !ok {
		c.JSON(http.StatusTooManyRequests, gin.H{"state": "pending"})
		return
	}
	if ok, err := redisClient.SetNX(ctx, bPollKey(rid), 1, aurora.peerPollEvery).Result(); err != nil || !ok {
		pending()
		return
	}
	st, data, err := auroraCore(ctx, http.MethodGet, v.Home+"/requests/"+rid, nil)
	if err != nil || st == http.StatusServiceUnavailable || st == http.StatusBadGateway {
		pending() // 届かない。期限まで待つ
		return
	}
	if st == http.StatusNotFound || st == http.StatusGone {
		dropBReq(ctx, rid, v)
		gone()
		return
	}
	if st == http.StatusForbidden {
		dropBReq(ctx, rid, v)
		clearAuroraLoginCookie(c)
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とは、いまログインを共有していません。"})
		return
	}
	if st != http.StatusOK {
		pending()
		return
	}
	var resp struct {
		State     string   `json:"state"`
		Assertion string   `json:"assertion"`
		Moves     []string `json:"moves"` // 引っ越し証明の鎖（Docs/AuroraLoginMove.md 4.4）
		Homes     []string `json:"homes"` // ホームの証明（Docs/AuroraLoginMultiHome.md 4.2）
	}
	if json.Unmarshal(data, &resp) != nil {
		pending()
		return
	}
	switch resp.State {
	case "denied":
		v.State = "denied"
		b, _ := json.Marshal(v)
		redisClient.Set(ctx, bReqKey(rid), b, time.Until(time.Unix(v.Exp, 0)))
		redisClient.ZRem(ctx, bPendingKey(v.Home), rid)
		auroraAudit(ctx, "request_denied", v.Home, nil, "")
		c.JSON(http.StatusOK, gin.H{"state": "denied"})
		return
	case "approved":
	default:
		pending()
		return
	}
	completeAuroraLogin(c, rid, v, resp.Assertion, resp.Moves, resp.Homes, "")
}

// completeAuroraLogin は鯖A から受け取った証明でログインを出す（poll と finish の続き）。ret は飛んで戻る形のとき、
// ブラウザーが運んできた戻りの値のハッシュ（証明の ret と合わなければ断る）。成功なら 200 {state: done, token}。
func completeAuroraLogin(c *gin.Context, rid string, v bReq, assertion string, moves, homes []string, ret string) {
	ctx := c.Request.Context()
	// 証明は 1 回しか来ない。ここから先で失敗したら、この要求は終わり
	dropBReq(ctx, rid, v)
	clearAuroraLoginCookie(c)
	fail := func(status int, msg string) { c.JSON(status, gin.H{"error": msg}) }
	a, err := acceptAssertion(ctx, v, rid, assertion, ret)
	if err != nil {
		var ae *assertionRefusal
		if errors.As(err, &ae) {
			fail(ae.status, ae.msg)
			return
		}
		log.Printf("ERROR: aurora assertion: %v", err)
		fail(http.StatusInternalServerError, "ログインの処理に失敗しました。")
		return
	}
	// 引っ越し証明の鎖が添えられていれば確かめる（通らなければ記録して、ふつうのログインを続ける。4.4）
	chain := checkMoveChain(ctx, v.Home, a, moves)
	u, err := findOrCreateAuroraAccountHomes(ctx, v, a, chain, homes)
	if err != nil {
		var ae *assertionRefusal
		if errors.As(err, &ae) {
			fail(ae.status, ae.msg)
			return
		}
		log.Printf("ERROR: aurora account: %v", err)
		fail(http.StatusInternalServerError, "ログインの処理に失敗しました。")
		return
	}
	token, _, err := issueTokens(c, u)
	if errors.Is(err, errAuroraAccountSwitched) {
		auroraAudit(ctx, "login_refused", v.Home, &u.ID, "account rescued")
		fail(http.StatusForbidden, "このアカウントは、この鯖のふつうのアカウントに切り替えました。ユーザー名とパスワードで入ってください。")
		return
	}
	if errors.Is(err, errAuroraHomeRemoved) {
		auroraAudit(ctx, "login_refused", v.Home, &u.ID, "home removed while logging in")
		fail(http.StatusForbidden, removedHomeMsg)
		return
	}
	if err != nil {
		log.Printf("ERROR: aurora issue session for %s: %v", u.ID, err)
		fail(http.StatusInternalServerError, "ログインの処理に失敗しました。")
		return
	}
	auroraAudit(ctx, "login", v.Home, &u.ID, v.Mode)
	out := gin.H{"state": "done", "token": token, "must_change_password": false}
	if v.Mode == bModeRedirect {
		out["return_to"] = v.ReturnTo
	}
	c.JSON(http.StatusOK, out)
}

// finishHandler: POST /api/auth/aurora/finish {r}（Cookie）。ID 鯖から戻ってきたブラウザーが、戻りの値を持って来る
// （Docs/AuroraLoginIdServer.md 1.5）。要求を始めたブラウザー（Cookie）で、ID 鯖が渡した戻りの値（証明の ret と合う）を
// 持っているときだけログインを出す。Cookie だけ（要求を始めた人）でも、戻りの値だけ（ID 鯖で許可した人）でも入れない。
func finishHandler(c *gin.Context) {
	ctx := c.Request.Context()
	gone := func() {
		clearAuroraLoginCookie(c)
		c.JSON(http.StatusGone, gin.H{"error": "ログインの期限が切れました。もう一度ログインしてください。"})
	}
	var req struct {
		R string `json:"r"`
	}
	if !aurora.enabled {
		gone()
		return
	}
	if err := c.ShouldBindJSON(&req); err != nil || !handleRe.MatchString(req.R) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ログインの続きの値が正しくありません。もう一度ログインしてください。"})
		return
	}
	busy := func() {
		// Redis に届かない：期限切れとは言わず、Cookie も消さない（直れば続けられる）
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。少し待ってから、もう一度お試しください。"})
	}
	rid, v, ok, err := loadBReqChecked(c)
	if err != nil {
		busy()
		return
	}
	if !ok || v.Mode != bModeRedirect {
		gone()
		return
	}
	// このブラウザーからは 1 秒に 1 回
	if ok, err := redisClient.SetNX(ctx, bPollRLKey(rid), 1, aurora.pollInterval).Result(); err != nil {
		busy()
		return
	} else if !ok {
		c.JSON(http.StatusTooManyRequests, gin.H{"state": "pending"})
		return
	}
	st, data, err := auroraCore(ctx, http.MethodGet, v.Home+"/requests/"+rid, nil)
	if err != nil || st == http.StatusServiceUnavailable || st == http.StatusBadGateway {
		c.JSON(http.StatusBadGateway, gin.H{"error": "ID 鯖に届きません。少し待ってから、もう一度お試しください。"})
		return
	}
	if st == http.StatusNotFound || st == http.StatusGone {
		dropBReq(ctx, rid, v)
		gone()
		return
	}
	if st == http.StatusForbidden {
		dropBReq(ctx, rid, v)
		clearAuroraLoginCookie(c)
		c.JSON(http.StatusForbidden, gin.H{"error": "その鯖とは、いまログインを共有していません。"})
		return
	}
	var resp struct {
		State     string   `json:"state"`
		Assertion string   `json:"assertion"`
		Moves     []string `json:"moves"`
		Homes     []string `json:"homes"`
	}
	if st != http.StatusOK || json.Unmarshal(data, &resp) != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "ID 鯖に届きません。少し待ってから、もう一度お試しください。"})
		return
	}
	switch resp.State {
	case "approved":
	case "denied":
		dropBReq(ctx, rid, v)
		clearAuroraLoginCookie(c)
		c.JSON(http.StatusForbidden, gin.H{"error": "ログインは許可されませんでした。"})
		return
	default:
		// まだ許可が書かれていない（ふつうは無い）。画面は少し待って聞き直す
		c.JSON(http.StatusOK, gin.H{"state": "pending"})
		return
	}
	completeAuroraLogin(c, rid, v, resp.Assertion, resp.Moves, resp.Homes, returnHash(req.R))
}

// assertionRefusal は利用者に見せる断り。
type assertionRefusal struct {
	status int
	msg    string
}

func (e *assertionRefusal) Error() string { return e.msg }

// acceptAssertion は証明を控えた鍵で確かめ、1 回だけ使えるように jti を覚える。
func acceptAssertion(ctx context.Context, v bReq, rid, tok, ret string) (auroraAssertion, error) {
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		return auroraAssertion{}, &assertionRefusal{http.StatusBadGateway, "Aurora-Link に届きません。"}
	}
	var kid string
	var pub []byte
	if err := dbAuth.QueryRow(ctx, "SELECT kid, pub FROM auth_aurora_peer_keys WHERE node_id = $1", v.Home).Scan(&kid, &pub); err != nil {
		return auroraAssertion{}, err
	}
	a, err := verifyAssertion(tok, pub, assertionExpect{Iss: v.Home, Aud: lp.Self, Rid: rid, Kid: kid, Ret: ret}, time.Now())
	if err != nil {
		reason := err.Error()
		kind := "assertion_rejected"
		if errors.Is(err, errAssertionAdmin) {
			kind = "assertion_admin"
		}
		log.Printf("WARN: Aurora-Link login: rejected assertion from %s: %s", v.Home, reason)
		auroraAudit(ctx, kind, v.Home, nil, reason)
		if errors.Is(err, errAssertionReturn) {
			return a, &assertionRefusal{http.StatusForbidden, "ログインを始めたのと同じブラウザーで、もう一度ログインしてください。"}
		}
		if errors.Is(err, errAssertionKid) {
			// 鍵が変わった。次の start で控えと比べて管理者に知らせる
			return a, &assertionRefusal{http.StatusForbidden, "その鯖のログインの鍵が変わったため、この鯖の管理者が確かめるまで使えません。"}
		}
		return a, &assertionRefusal{http.StatusForbidden, "その鯖からの証明を確かめられませんでした。"}
	}
	ok, err := claimAssertionJTI(ctx, a.Jti, time.Unix(a.Exp, 0))
	if err != nil {
		return a, err
	}
	if !ok {
		auroraAudit(ctx, "assertion_rejected", v.Home, nil, "jti reused")
		return a, &assertionRefusal{http.StatusForbidden, "その証明はもう使われています。"}
	}
	markHomeReached(ctx, v.Home) // 鯖A が署名した証明が届いた（救済の条件。Docs/AuroraLoginMove.md 7.1）
	return a, nil
}

// findOrCreateAuroraAccount はひもづいたアカウントを探すか作る（is_admin は必ず FALSE）。
// ログインの証明の (iss, sub) を L として、ホームの表（auth_aurora_account_homes）で引く（Docs/AuroraLoginMultiHome.md 4.2）。
// chain（確かめた引っ越し証明の鎖）があれば、先に引っ越し元のアカウントの付け替えを試す（表 M。Docs/AuroraLoginMove.md 4.8）。
func findOrCreateAuroraAccount(ctx context.Context, v bReq, a auroraAssertion, chain *moveChainResult) (sessionUser, error) {
	return findOrCreateAuroraAccountHomes(ctx, v, a, chain, nil)
}

// findOrCreateAuroraAccountHomes は findOrCreateAuroraAccount に、添えられたホームの証明（homes）を足したもの（4.2・H4）。
// ホームの証明は、引っ越しの付け替え（表 M）のあとに読む（4.2.6）。
func findOrCreateAuroraAccountHomes(ctx context.Context, v bReq, a auroraAssertion, chain *moveChainResult, homes []string) (sessionUser, error) {
	homeUser, _ := uuid.Parse(a.Sub)
	// まとめて止めているか：今のホーム鯖（鯖C）。T0・M-0
	if blocked, err := homeBlocked(ctx, v.Home); err != nil {
		return sessionUser{}, err
	} else if blocked {
		return sessionUser{}, &assertionRefusal{http.StatusForbidden, "この鯖では、その鯖からのログインを止めています。"}
	}
	// M-4：L の行がもうある人（前に引っ越しを終えた人。鯖C は毎回古い鎖を添える）は、鎖を使わずに T1 へ。
	// M-0b：L の行が無く、鯖B にある元の行のホームから後ろの証明に止めた鯖があれば（checkMoveChain が Blocked にする）、
	// 付け替えず、新しいアカウントも作らない（元のホームでも途中の鯖でも、鎖が通らなくても。オーナーの決定 2026-12-21）
	if chain != nil && (chain.Blocked || chain.blockErr != nil) {
		var exists bool
		if err := dbAuth.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2)",
			v.Home, homeUser).Scan(&exists); err != nil {
			return sessionUser{}, err
		}
		switch {
		case exists:
			chain = nil // 付け替えは起きない。鎖は使わない
		case chain.blockErr != nil:
			return sessionUser{}, chain.blockErr
		default:
			auroraAudit(ctx, "login_refused", v.Home, nil, "blocked server in the move chain")
			recordMoveBlock(ctx, v, a, homeUser, chain.block)
			return sessionUser{}, &assertionRefusal{http.StatusForbidden, chain.blockedMsg}
		}
	}
	if chain != nil && !chain.Pending {
		if u, handled, err := relinkFromChain(ctx, v, a, chain); handled || err != nil {
			return u, err
		}
	}
	var set *homeCertSet
	if len(homes) > 0 {
		lp, err := auroraLoginPeers(ctx)
		if err != nil {
			return sessionUser{}, &assertionRefusal{http.StatusBadGateway, "Aurora-Link に届きません。"}
		}
		if set, err = readHomeCerts(ctx, lp.Self, v.Home, homeUser, homes, time.Now()); err != nil {
			return sessionUser{}, err
		}
	}
	// 同時に同じ人の初めてのログインが来たとき（行が先に入った）は、読み直して 1 回だけやり直す（4.2.5）
	for attempt := 0; ; attempt++ {
		u, retry, err := findOrCreateOnce(ctx, v, a, chain, homeUser, set)
		if isRetryable(err) {
			retry, err = true, nil
		}
		if retry && attempt == 0 {
			continue
		}
		if retry {
			return sessionUser{}, &assertionRefusal{http.StatusConflict, "アカウントが同時に変わりました。もう一度お試しください。"}
		}
		if err == nil && u.ID != uuid.Nil {
			// 表示のホームを替えた行から入った：表示名を「名前@このホーム」に替える（Docs/AuroraLoginMultiHome.md 4.5）
			if name := applyDisplayRename(ctx, u.ID, v.Home, homeUser, a.Name, v.HomeName); name != "" {
				u.Username = name
			}
			// 表示名を合わせる（Docs/AuroraLoginIdServer.md 1.6。ホームで変えた名前・付ける／付けないの作り直し）
			if name := syncLinkedName(ctx, u.ID, v.Home, a.Name, v.HomeName); name != "" {
				u.Username = name
			}
		}
		return u, err
	}
}

// accountRefusal はアカウント全体の状態から、ログインを断る文と記録（T1-1。入れるなら status 0）。
func accountRefusal(provider sql.NullString, accountState, status string) (int, string, string) {
	switch {
	case !provider.Valid:
		// users の行が無い（救済したあと本人が消した、など）
		return http.StatusForbidden, "このアカウントは、この鯖では消されています。", "account deleted"
	case accountState == "superseded":
		// 同じ人のもう 1 つのアカウントを選んだ（Docs/AuroraLoginMove.md 4.9 の 4）
		return http.StatusForbidden, supersededMsg, "account superseded"
	case accountState == "rescued" || provider.String != "aurora":
		// 救済したアカウント（Docs/AuroraLoginMove.md 7.5）：鯖A が戻っても、鯖A の証明では入れない
		return http.StatusForbidden, "このアカウントは、この鯖のふつうのアカウントに切り替えました。ユーザー名とパスワードで入ってください。", "account rescued"
	case status == "deleted_data":
		return http.StatusForbidden, "このアカウントは、この鯖では消されています。", "account deleted"
	case !isLoginAllowedStatus(status):
		return http.StatusForbidden, "このアカウントは、この鯖では止められています。", "account suspended"
	}
	return 0, "", ""
}

// findOrCreateOnce は T0〜T2 を 1 回通す。retry=true は、作ろうとしたら同時のほかのログインが先に行を入れた（読み直す）。
func findOrCreateOnce(ctx context.Context, v bReq, a auroraAssertion, chain *moveChainResult, homeUser uuid.UUID, set *homeCertSet) (sessionUser, bool, error) {
	gid, _ := uuid.Parse(a.Gid)
	var (
		userID       uuid.UUID
		username     sql.NullString
		status       sql.NullString
		provider     sql.NullString
		accountState string
		rowState     string
		linkedAt     *time.Time
	)
	// T1：L の行（ホームの表）があれば、users の行が無くても・ふつうのアカウントに切り替えてあっても、新しく作らない
	err := dbAuth.QueryRow(ctx, `SELECT h.user_id, h.state, COALESCE(a.home_state, 'ok'), u.username, u.status, u.provider, u.created_at
		FROM auth_aurora_account_homes h LEFT JOIN auth_aurora_accounts a ON a.user_id = h.user_id LEFT JOIN users u ON u.id = h.user_id
		WHERE h.home_node_id = $1 AND h.home_user_id = $2`, v.Home, homeUser).Scan(&userID, &rowState, &accountState, &username, &status, &provider, &linkedAt)
	if err == nil {
		// T1-1：止まったアカウント
		if st, msg, why := accountRefusal(provider, accountState, status.String); st != 0 {
			auroraAudit(ctx, "login_refused", v.Home, &userID, why)
			return sessionUser{}, false, &assertionRefusal{st, msg}
		}
		// T1-2：管理者が外したホームからは入れない（何も当てはめない）
		if rowState == "cut" {
			auroraAudit(ctx, "login_refused", v.Home, &userID, "home cut")
			return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, homeRowRefusal("cut", true)}
		}
		// T1-3：添えられた証明を X に当てはめてから（left が戻る・ok が外れることがある）、L の行を読み直す
		if !set.empty() {
			if err := applyHomeCertsTo(ctx, userID, v.Home, homeUser, set); err != nil {
				return sessionUser{}, false, err
			}
			if err := dbAuth.QueryRow(ctx, "SELECT state FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2 AND user_id = $3",
				v.Home, homeUser, userID).Scan(&rowState); err != nil {
				return sessionUser{}, false, err
			}
		}
		// 外したホームからは入れない（新しいアカウントも作らない）
		if rowState != "ok" {
			var anyOK bool
			if err := dbAuth.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM auth_aurora_account_homes WHERE user_id = $1 AND state = 'ok')", userID).Scan(&anyOK); err != nil {
				return sessionUser{}, false, err
			}
			auroraAudit(ctx, "login_refused", v.Home, &userID, "home "+rowState)
			return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, homeRowRefusal(rowState, anyOK)}
		}
		// そのホームから入れたので、ホームの答え（無い・止めた・引っ越した）を消す。moved は A → C → A のように同じ鯖へ戻ってきたとき
		_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_account_homes SET last_login_at = now(), home_note = '' WHERE home_node_id = $1 AND home_user_id = $2`, v.Home, homeUser)
		_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_accounts SET last_login_at = now() WHERE user_id = $1`, userID)
		retryRelinkProfile(ctx, userID)
		offerChoice(ctx, userID, v, homeUser, chain)
		var created time.Time
		if linkedAt != nil {
			created = *linkedAt
		}
		return sessionUser{ID: userID, Username: username.String, CreatedAt: created, Home: v.Home, HomeSub: homeUser, GrantID: gid}, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return sessionUser{}, false, err
	}

	// T0：付け替えて別の鯖へ移ったアカウントの、引っ越し元の古い sub の証明（鯖A を控えから戻した・鯖A の管理者が悪い）：
	// 付け替えたあとは鯖A の言うことは効かない（6.1）。新しいアカウントも作らない（行が無いときだけ見る。戻る引っ越しで閉じた記録は見ない）。
	// 鯖の名前は付け替えの記録の to_name を先に使う（ホームが 2 つのとき、表示のホームの名前は引っ越し先と違う。PR #44 見直し L-6）
	var movedName string
	err = dbAuth.QueryRow(ctx, `SELECT COALESCE(NULLIF(r.to_name, ''), (SELECT h.home_name FROM auth_aurora_account_homes h WHERE h.user_id = r.user_id ORDER BY h.display DESC LIMIT 1), '')
		FROM auth_aurora_relinks r WHERE r.from_node_id = $1 AND r.from_user_id = $2 AND r.undone_at IS NULL AND r.returned_at IS NULL
		ORDER BY r.at DESC LIMIT 1`, v.Home, homeUser).Scan(&movedName)
	if err == nil {
		if movedName == "" {
			movedName = "ほかの鯖"
		}
		auroraAudit(ctx, "login_refused", v.Home, nil, "account moved away (relinked)")
		return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, "このアカウントは「" + movedName + "」へ引っ越しました。引っ越し先の鯖から入ってください。"}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return sessionUser{}, false, err
	}
	// 選ぶ画面で選ばなかったアカウントの、元のホームの証明（行は auth_aurora_supersedes に移してある）：新しく作らず 403（見直し M-1）。
	// 付け替え（relinkFromChain）のあとで見るので、A → C → A のように戻ってきた人は、選んだほうに付け替わる
	var supID uuid.UUID
	err = dbAuth.QueryRow(ctx, `SELECT user_id FROM auth_aurora_supersedes WHERE undone_at IS NULL AND (
		  (home_node_id = $1 AND home_user_id = $2)
		  OR (homes IS NOT NULL AND homes @> jsonb_build_array(jsonb_build_object('node', $1::text, 'sub', $2::text))))
		ORDER BY id DESC LIMIT 1`, v.Home, homeUser).Scan(&supID)
	if err == nil {
		auroraAudit(ctx, "login_refused", v.Home, &supID, "account superseded")
		return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, supersededMsg}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return sessionUser{}, false, err
	}
	if chain != nil && chain.Pending {
		// 鍵の違いで引っ越し証明を確かめられず、引っ越し元のアカウントがこの鯖にある：作らずに待たせる（見直し S-3）
		auroraAudit(ctx, "login_refused", v.Home, nil, "move certificate waits for the admin to confirm a key")
		return sessionUser{}, false, &assertionRefusal{http.StatusConflict, "この鯖の管理者が、引っ越し元の鯖のログインの鍵を確かめるまでお待ちください。"}
	}

	// T2-2〜T2-8：決める対（もう片方の行が鯖B にある、いちばん古い対）があれば、そのアカウントに L を足す
	if !set.empty() {
		u, handled, err := decideByPair(ctx, v, a, homeUser, set)
		if handled || err != nil {
			if err == nil {
				offerChoice(ctx, u.ID, v, homeUser, chain)
			}
			return u, false, err
		}
	}

	// T2-1：新しく作る。数の上限（アカウントで数える。ホームの行では数えない）。
	// 全体の数には、既定のホーム（ID 鯖）の人（そのホームの行が ok のアカウント）を数えない（ID 鯖の人が増えても、
	// ほかのホームの新しい人を断らないように。オーナーの決定。Docs/AuroraLoginIdServer.md 1.7）
	var createdAt time.Time
	var total int64
	if err := dbAuth.QueryRow(ctx, `SELECT count(*) FROM auth_aurora_accounts a WHERE a.home_state <> 'rescued'
		AND ($1 = '' OR NOT EXISTS (SELECT 1 FROM auth_aurora_account_homes h WHERE h.user_id = a.user_id AND h.home_node_id = $1 AND h.state = 'ok'))`,
		auroraDefaultHome()).Scan(&total); err != nil {
		return sessionUser{}, false, err
	}
	dayKey := "aurora_new_acct:" + v.Home + ":" + time.Now().UTC().Format("2006-01-02")
	today, err := redisClient.Get(ctx, dayKey).Int64()
	if err != nil && !errors.Is(err, redis.Nil) {
		return sessionUser{}, false, err
	}
	// 既定のホーム（ID 鯖）の人には数の上限を掛けない（荒らしの登録は ID 鯖の登録の上限で止める。Docs/AuroraLoginIdServer.md 1.7）
	if !isDefaultHome(v.Home) && (total >= aurora.maxAccts || today >= aurora.newDay) {
		auroraAudit(ctx, "new_account_limit", v.Home, nil, fmt.Sprintf("total %d today %d", total, today))
		return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, "この鯖では今、新しいアカウントを作れません。"}
	}
	providerID, err := auroraProviderID(v.Home, a.Sub)
	if err != nil {
		return sessionUser{}, false, err
	}
	name := linkedName(ctx, a.Name, v.Home, v.HomeName)
	newID, err := uuid.NewV7()
	if err != nil {
		return sessionUser{}, false, err
	}
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return sessionUser{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	homeName := cleanDisplayText(v.HomeName, 64)
	// 先にホームの行を入れる（同じ人の同時の初めてのログインは、ここで片方だけが通る。入らなければ読み直す。4.2.5）
	tag, err := tx.Exec(ctx, `INSERT INTO auth_aurora_account_homes (home_node_id, home_user_id, user_id, home_name, state, display, added_by, last_login_at)
		VALUES ($1, $2, $3, $4, 'ok', TRUE, 'first', now()) ON CONFLICT DO NOTHING`, v.Home, homeUser, newID, homeName)
	if err != nil {
		return sessionUser{}, false, err
	}
	if tag.RowsAffected() != 1 {
		return sessionUser{}, true, nil
	}
	err = tx.QueryRow(ctx, `INSERT INTO users (id, username, email, provider, provider_id, is_admin, status)
		VALUES ($1, $2, $3, 'aurora', $3, FALSE, 'active') ON CONFLICT DO NOTHING RETURNING created_at`,
		newID, name, providerID).Scan(&createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// provider_id の行はあるのにひもづきが無い（消したアカウント）
		return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, "このアカウントは、この鯖では使えません。"}
	}
	if err != nil {
		return sessionUser{}, false, err
	}
	// アカウントの行（状態だけに使う。ホームの列は最初のホームのまま凍らせる。4.1）
	if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_accounts (user_id, home_node_id, home_user_id, home_name) VALUES ($1, $2, $3, $4)`,
		newID, v.Home, homeUser, homeName); err != nil {
		return sessionUser{}, false, err
	}
	// 添えられた証明を Y に当てはめる。L 自身の外す証明で L が left になったら、Y を作らない（入口 0 のアカウントを残さない。6 回目 S-2）
	var applied homeApply
	if !set.empty() {
		lp, _ := auroraLoginPeers(ctx)
		if applied, err = applyHomeCerts(ctx, tx, newID, v.Home, homeUser, set, lp); err != nil {
			return sessionUser{}, false, err
		}
		var lState string
		if err := tx.QueryRow(ctx, "SELECT state FROM auth_aurora_account_homes WHERE home_node_id = $1 AND home_user_id = $2", v.Home, homeUser).Scan(&lState); err != nil {
			return sessionUser{}, false, err
		}
		if lState != "ok" {
			_ = tx.Rollback(ctx)
			auroraAudit(ctx, "login_refused", v.Home, nil, "home left (own leave certificate)")
			return sessionUser{}, false, &assertionRefusal{http.StatusForbidden, removedHomeMsg}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return sessionUser{}, false, err
	}
	finishHomeApply(ctx, newID, applied)
	if _, err := incrWithTTL(ctx, dayKey, 25*time.Hour); err != nil {
		log.Printf("WARN: aurora new account count: %v", err)
	}
	if err := createProfile(ctx, newID.String(), name); err != nil {
		log.Printf("ERROR: Failed to create profile for aurora account %s: %v", newID, err)
	}
	auroraAudit(ctx, "account_created", v.Home, &newID, "")
	offerChoice(ctx, newID, v, homeUser, chain)
	return sessionUser{ID: newID, Username: name, CreatedAt: createdAt, Home: v.Home, HomeSub: homeUser, GrantID: gid}, false, nil
}

// cancelHandler: POST /api/auth/aurora/cancel（Cookie）
func cancelHandler(c *gin.Context) {
	ctx := c.Request.Context()
	if aurora.enabled {
		if rid, v, ok := loadBReq(c); ok {
			dropBReq(ctx, rid, v)
			cancelAtHome(ctx, v.Home, rid)
		}
	}
	clearAuroraLoginCookie(c)
	c.Status(http.StatusNoContent)
}

// ---- ログインのあと：更新のたびに許可がまだ有効か鯖A に聞く（Docs/AuroraLogin.md 5 章） ----

// auroraVerdict は更新の前の確かめの結果。
type auroraVerdict struct {
	aurora  bool   // このセッションは共通ログインのもの
	home    string // ホーム鯖
	revoke  string // 空でなければ切る（理由）
	movedTo string // ホーム鯖が「引っ越した」と答えたときの引っ越し先（Docs/AuroraLoginMove.md 4.6）
	leftHid string // ホーム鯖が「外した」と答えたときの組（Docs/AuroraLoginMultiHome.md 付録 A.4）
}

// auroraRefreshVerdict はセッションが共通ログインのものなら、鯖A に許可を聞く（60 秒覚える）。
// 届かなければ、最後に確かめられてから aurora.grace を過ぎるまでは続ける。
func auroraRefreshVerdict(ctx context.Context, sid uuid.UUID) (auroraVerdict, error) {
	var (
		home    string
		gid     uuid.UUID
		lastOK  time.Time
		v       auroraVerdict
		userID  uuid.UUID
		blocked bool
	)
	err := dbAuth.QueryRow(ctx, `SELECT s.home_node_id, s.grant_id, s.last_check_ok_at, s.user_id,
		EXISTS (SELECT 1 FROM auth_aurora_home_blocks b WHERE b.node_id = s.home_node_id)
		FROM auth_aurora_sessions s WHERE s.session_id = $1`, sid).Scan(&home, &gid, &lastOK, &userID, &blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	v.aurora, v.home = true, home
	if blocked {
		v.revoke = "home blocked here"
		return v, nil
	}
	if !aurora.enabled {
		v.revoke = "login sharing disabled here"
		return v, nil
	}
	if n, _ := redisClient.Exists(ctx, bGrantOKKey(gid.String())).Result(); n > 0 {
		return v, nil
	}
	st, data, err := auroraCore(ctx, http.MethodGet, home+"/grants/"+gid.String(), nil)
	reachable := err == nil
	if reachable {
		code := coreErrorCode(data)
		switch {
		case st == http.StatusOK:
			var r struct {
				Active  bool   `json:"active"`
				Reason  string `json:"reason"`
				Hid     string `json:"hid"`
				MovedTo string `json:"moved_to"`
				Moving  *struct {
					ToName string `json:"to_name"`
					At     int64  `json:"at"`
				} `json:"moving"`
				ClosingAt int64 `json:"closing_at"`
				// ホームでの今の表示名（Docs/AuroraLoginIdServer.md 1.6。login_name を名乗る新しい版のホームだけ）
				Name string `json:"name"`
				// ホームを増やす予約の知らせ（Docs/AuroraLoginMultiHome.md 3.7 の鯖B の帯）
				AddingHome *struct {
					ToName string `json:"to_name"`
					At     int64  `json:"at"`
				} `json:"adding_home"`
			}
			if json.Unmarshal(data, &r) != nil {
				reachable = false
				break
			}
			markHomeReached(ctx, home) // 鯖A が答えた（有効でも無効でも、動いている）
			if !r.Active {
				v.revoke, v.movedTo = "home: "+r.Reason, r.MovedTo
				if r.Reason == "left" {
					v.leftHid = r.Hid
				}
				return v, nil
			}
			// 有効：そのホームの答え（消えた・止めた・引っ越した）を消す（付録 A.4）
			_, _ = dbAuth.Exec(ctx, `UPDATE auth_aurora_account_homes SET home_note = '' WHERE user_id = $1 AND home_node_id = $2 AND state = 'ok' AND home_note <> ''`,
				userID, home)
			// 予約中の引っ越しの知らせ（Docs/AuroraLoginMove.md 4.5 の鯖B の帯）
			if r.Moving != nil {
				recordHomeMoving(ctx, userID, r.Moving.ToName, r.Moving.At)
			} else {
				recordHomeMoving(ctx, userID, "", 0)
			}
			if r.AddingHome != nil {
				recordHomeAdding(ctx, userID, home, homeNameOf(ctx, home), r.AddingHome.ToName, r.AddingHome.At)
			} else {
				recordHomeAdding(ctx, userID, home, "", "", 0)
			}
			// ホーム鯖の閉鎖の予告（6.4 の 3。無ければ取り下げ）
			recordHomeClosing(ctx, home, r.ClosingAt)
			// 表示名を合わせる（Docs/AuroraLoginIdServer.md 1.6。name の無い古いホームでも、控えた名前で付ける／付けないを作り直す）
			syncLinkedName(ctx, userID, home, r.Name, "")
			redisClient.Set(ctx, bGrantOKKey(gid.String()), 1, aurora.cacheOK)
			_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_sessions SET last_check_ok_at = now(), last_check_at = now() WHERE grant_id = $1", gid)
			return v, nil
		case st == http.StatusNotFound && code == "unknown_peer":
			// こちらの edge が「その相手はもういない」（この鯖の管理者が相手を消した）。鯖A の答えではないので、
			// このセッションだけを消し、アカウントの状態（home_state）は変えない（5 章）
			v.revoke = "peer removed here"
			return v, nil
		case st == http.StatusNotFound:
			v.revoke = "grant not found (" + code + ")"
			return v, nil
		case st == http.StatusForbidden:
			v.revoke = "not shared (" + code + ")"
			return v, nil
		case st == http.StatusServiceUnavailable && code == "isolated":
			v.revoke = "isolated"
			return v, nil
		default:
			reachable = false
		}
	}
	_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_sessions SET last_check_at = now() WHERE session_id = $1", sid)
	if time.Since(lastOK) > aurora.grace {
		v.revoke = "home unreachable for too long"
	}
	return v, nil
}

// endAuroraUser は鯖A が許可を無効にしたとき、そのアカウントのセッションを全部消す。
func endAuroraUser(ctx context.Context, sid uuid.UUID, v auroraVerdict) {
	var userID, gid uuid.UUID
	if err := dbAuth.QueryRow(ctx, "SELECT user_id, grant_id FROM auth_aurora_sessions WHERE session_id = $1", sid).Scan(&userID, &gid); err != nil {
		return
	}
	switch {
	case strings.HasPrefix(v.revoke, "home:") || strings.HasPrefix(v.revoke, "grant not found"):
		// その許可が無効になった。同じ許可で入ったセッションだけを切る。
		// 取り消してから出し直すと許可の ID が替わるので、古い許可が「無い」と言われても、
		// 出し直したあとの新しいログイン（別の grant_id）は切らない
		if _, err := revokeSessions(ctx, "id IN (SELECT session_id FROM auth_aurora_sessions WHERE grant_id = $1)", gid); err != nil {
			log.Printf("WARN: aurora revoke sessions: %v", err)
		}
		// ホーム鯖でアカウントが無くなった・止められたときだけ、アカウントの状態に残す（許可ひとつの取り消しでは変えない）
		if state, ok := map[string]string{"home: gone": "gone", "home: disabled": "revoked", "home: admin": "revoked", "home: moved": "moved"}[v.revoke]; ok {
			// moved は付け替え待ち（本人は引っ越し先から入ると付け替わる。Docs/AuroraLoginMove.md 4.6）。
			// そのホームの行の home_note に書く（行の状態は ok のまま。ほかのホームの行は変えない。Docs/AuroraLoginMultiHome.md 4.2.1・5.4）
			if _, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_account_homes SET home_note = $3 WHERE user_id = $1 AND home_node_id = $2`,
				userID, v.home, state); err != nil {
				log.Printf("WARN: aurora home note: %v", err)
			}
			if state == "moved" {
				recordHomeMoved(ctx, userID, v.movedTo)
			}
			if state == "gone" {
				// 表示のホームでアカウントが消えたら、残ったホームに替える（4.5。止められただけでは替えない）
				noteGoneDisplay(ctx, userID)
			}
		}
		if v.revoke == "home: left" {
			// 本人がそのホームで外した（付録 A.4）：行を left にし、そのホームから入ったセッションを消す
			applyGrantLeft(ctx, userID, v.home, v.leftHid)
		}
	default:
		if _, err := revokeSessions(ctx, "id = $1", sid); err != nil {
			log.Printf("WARN: aurora revoke session: %v", err)
		}
	}
	_, _ = dbAuth.Exec(ctx, "DELETE FROM auth_aurora_sessions s WHERE NOT EXISTS (SELECT 1 FROM auth_sessions a WHERE a.id = s.session_id)")
	auroraAudit(ctx, "session_revoked", v.home, &userID, v.revoke)
}

// peerEndSessions: DELETE /aurora/v1/peer/login/sessions（Docs/AuroraLogin.md 5.1）。
// 送り手（X-Aurora-Peer。edge が mTLS で確かめた相手、またはこの鯖の edge が相手を外したときに入れたその相手）を
// ホーム鯖にするアカウントのセッションだけを消す。アカウントと作品は残す。ほかのホーム鯖の人には触れない。
func peerEndSessions(w http.ResponseWriter, r *http.Request, peer string) {
	n, err := endHomeSessions(r.Context(), peer)
	if err != nil {
		log.Printf("ERROR: aurora end sessions of home %s: %v", peer, err)
		peerJSON(w, http.StatusServiceUnavailable, gin.H{"error": "busy"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
	if n > 0 {
		log.Printf("INFO: aurora: ended %d session(s) of home %s", n, peer)
	}
}

// endHomeSessions は home を家にする人のセッションを消し（アクセストークンもブロックリストへ）、記録に残す。消した数を返す。
func endHomeSessions(ctx context.Context, home string) (int, error) {
	n, err := revokeSessions(ctx, "id IN (SELECT session_id FROM auth_aurora_sessions WHERE home_node_id = $1)", home)
	if err != nil {
		return n, err
	}
	_, _ = dbAuth.Exec(ctx, `DELETE FROM auth_aurora_sessions s WHERE s.home_node_id = $1
		AND NOT EXISTS (SELECT 1 FROM auth_sessions a WHERE a.id = s.session_id)`, home)
	auroraAudit(ctx, "home_ended_sessions", home, nil, fmt.Sprintf("%d sessions", n))
	return n, nil
}
