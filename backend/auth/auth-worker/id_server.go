package main

// ID 鯖（作品を置かない、ログイン専用の鯖。Docs/AuroraLoginIdServer.md 1.3・1.4・1.7。段階 I2）。
//
// - ID_SERVER=true なら、app-db・profile-service・team-service・MinIO に触らない（つながず、呼ばない）。
//   アカウントを消したときの作品の後始末も無い（作品鯖にあるその人の作品は、作品鯖の「許可の確かめで gone」の扱いに任せる）。
// - GET /api/auth/config の site_role が "id"。画面は作品の画面・メニューを出さない。
// - コードの間違いの上限（1.7）：鯖全体の数で全員を止めない。本人ごと（15 分 5 回）に加えて、接続元 IP ごと（1 時間 20 回）で止め、
//   鯖全体が 1 時間 AURORA_LOGIN_CODE_FAILS_ALERT 回（既定 200）を超えたら WARN と記録（管理画面の記録に出る）。
// - GOOGLE_CREATE_ACCOUNTS=false：知らない Google の人を作らない（移し終わるまで。4.3 の 2）。既定は true（今の動き）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// idServer は ID 鯖として動いているか（ID_SERVER=true）。
func idServer() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ID_SERVER")), "true")
}

// siteRole は画面に渡す鯖の役（"id" か "work"）。
func siteRole() string {
	if idServer() {
		return "id"
	}
	return "work"
}

// googleCreateAccounts は、知らない Google の人を新しく作るか（GOOGLE_CREATE_ACCOUNTS。既定 true）。
func googleCreateAccounts() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("GOOGLE_CREATE_ACCOUNTS")), "false")
}

// aCodeFailIPKey は接続元 IP ごとのコードの間違いの数（ID 鯖だけ使う）。ipHash は IP のハッシュ。
func aCodeFailIPKey(ipHash string) string { return "aurora_code_fail_ip:" + ipHash }

// siteURLCache は作品鯖の画面の URL（相手の login/key の web_origin）を覚える（10 分。200 で空でないときだけ）。
var siteURLCache struct {
	sync.Mutex
	m map[string]siteURLEntry
}

type siteURLEntry struct {
	url string
	at  time.Time
}

const siteURLTTL = 10 * time.Minute

// peerWebOrigin は相手の画面の URL を聞く（覚えていればそれを返す。聞けなければ空）。鍵は控えない（控えるのは作品鯖の側）。
func peerWebOrigin(ctx context.Context, node string) string {
	siteURLCache.Lock()
	if e, ok := siteURLCache.m[node]; ok && time.Since(e.at) < siteURLTTL {
		siteURLCache.Unlock()
		return e.url
	}
	siteURLCache.Unlock()
	st, data, err := auroraCore(ctx, http.MethodGet, node+"/key", nil)
	if err != nil || st != http.StatusOK {
		// 聞けなかった（届かない・429・403・404 など）ときは覚えない（次に聞き直す。空を覚えると、そのあいだ全員が戻れない）
		return ""
	}
	var resp struct {
		WebOrigin string `json:"web_origin"`
	}
	u := ""
	if json.Unmarshal(data, &resp) == nil {
		u = cleanOrigin(resp.WebOrigin)
	}
	if u == "" {
		return ""
	}
	siteURLCache.Lock()
	if siteURLCache.m == nil {
		siteURLCache.m = map[string]siteURLEntry{}
	}
	siteURLCache.m[node] = siteURLEntry{url: u, at: time.Now()}
	siteURLCache.Unlock()
	return u
}

// idSitesHandler: GET /api/auth/aurora/sites（ID 鯖だけ。ログインした人）
// ID 鯖のトップの「作品鯖の一覧」（Docs/AuroraLoginIdServer.md 1.4）。ログイン共有がオンの相手と、開くリンク（相手の画面の URL）。
func idSitesHandler(c *gin.Context) {
	if !idServer() || !aurora.enabled {
		c.JSON(http.StatusOK, gin.H{"enabled": false, "sites": []any{}})
		return
	}
	ctx := c.Request.Context()
	_, peers, err := availableHomes(ctx)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"enabled": true, "sites": []any{}, "unavailable": true})
		return
	}
	if len(peers) > 50 {
		peers = peers[:50]
	}
	urls := make([]string, len(peers))
	fctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, p := range peers {
		if !p.Online {
			continue
		}
		wg.Add(1)
		go func(i int, node string) {
			defer wg.Done()
			urls[i] = peerWebOrigin(fctx, node)
		}(i, p.NodeID)
	}
	wg.Wait()
	out := make([]gin.H, 0, len(peers))
	for i, p := range peers {
		u, local := urls[i], false
		if localOrigin(u) {
			// 手元の網の中でしか開けない鯖（NAT の後ろの PC など。Docs/AuroraLoginIdServer.md 1.4）の URL は、
			// ほかの人には自分の PC・家の網を指すことになるので出さない
			u, local = "", true
		}
		out = append(out, gin.H{"node_id": p.NodeID, "node_id_display": p.NodeIDDisplay, "name": p.Name, "online": p.Online, "url": u, "local": local})
	}
	c.JSON(http.StatusOK, gin.H{"enabled": true, "sites": out})
}

// localOrigin は、作品鯖の画面の URL（cleanOrigin を通したもの）が、その鯖の手元の網の中でしか開けない形か：
// ループバック・プライベート（RFC 1918・ULA）・リンクローカル・CGNAT（100.64.0.0/10。Tailscale の 100.x もここ）の IP、
// 数字だけの名前（127.1・10.1 のような略した IPv4。解決器しだいでその IP になる）、
// 名前の中の IP を引く公開の DNS（nip.io・sslip.io）で上の IP を指すもの、
// localhost・点のない名前・.localhost・.local・.localdomain・.lan・.home・.home.arpa・.internal・.intranet・.corp・.box（fritz.box）・
// .test・.invalid。
// *.ts.net は隠さない（Funnel で外に出している鯖が多い。Funnel なしの名前は tailnet の外からは引けないので、出しても
// 開けないだけ。Docs/AuroraLoginIdServer.md 1.8）。
func localOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return localIP(ip)
	}
	if !strings.Contains(host, ".") || strings.Trim(host, "0123456789.") == "" {
		return true
	}
	for _, suf := range []string{".localhost", ".local", ".localdomain", ".lan", ".home", ".home.arpa", ".internal", ".intranet",
		".corp", ".box", ".test", ".invalid"} {
		if strings.HasSuffix(host, suf) {
			return true
		}
	}
	for _, suf := range []string{".nip.io", ".sslip.io"} {
		if rest, ok := strings.CutSuffix(host, suf); ok && wildcardDNSLocal(rest) {
			return true
		}
	}
	return false
}

func localIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() ||
		netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

// wildcardDNSLocal は nip.io・sslip.io の名前の前の部分（例 "app.192-168-1-5"・"192.168.1.5"・"app-10-0-0-2"）が
// 手元の IP を指すか。最後の 4 つの区切り（点）か、最後の区切りの後ろの 4 つ（"-"）を IPv4 として読む。
func wildcardDNSLocal(rest string) bool {
	labels := strings.Split(rest, ".")
	if len(labels) >= 4 {
		if ip, err := netip.ParseAddr(strings.Join(labels[len(labels)-4:], ".")); err == nil && localIP(ip) {
			return true
		}
	}
	last := strings.Split(labels[len(labels)-1], "-")
	if len(last) >= 4 {
		if ip, err := netip.ParseAddr(strings.Join(last[len(last)-4:], ".")); err == nil && localIP(ip) {
			return true
		}
	}
	return false
}
