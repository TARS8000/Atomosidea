package main

// 見張りの「インターネットに届いている」（Docs/AuroraLoginMove.md 7.1。オーナー決定 2026-12-25、I5 の 2）。
//
// 見張り（watchAuroraHomes）は、edge がどれかの相手と最近握手できている（net_ok）ときだけ「見張れている」とする。
// Aurora-Link の相手が 1 つ（ID 鯖だけ）だと、その相手が落ちた途端にどの相手とも握手できなくなり、見張りが止まって
// 救済できなかった。相手が 1 つだけのときに限り、インターネットに届いていれば「見張れている」とみなす。
// 相手が 2 つ以上なら今の決まりのまま（どれかの相手と握手できていなければ見張れていない）。
//
// 確かめ方：よく知られた複数の HTTPS の先（AURORA_WATCH_NET_URLS）に、数分に 1 回だけ問い合わせ、どれか 1 つでも
// 証明書の確かめが通って HTTP の答えが返れば「届いている」。どれにも届かなければ届いていない（安全側）。
// 問い合わせには利用者の情報を載せない（決まった URL へのクッキー無しの GET だけ。User-Agent も決まった値）。
// 届く先がうそを返しても（届いていないのに答えたふり）、見張れていたことになって救済が早く開くだけで、救済には今までどおり
// 管理者の操作と 7 日が要る。ほかの判断には使わない。

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// watchNetInterval は、インターネットの確かめを続けて行う最短の間隔。
const watchNetInterval = 3 * time.Minute

// watchNetTimeout は 1 回の確かめ（全部の先へ同時に）の待ち時間の上限。
const watchNetTimeout = 10 * time.Second

// defaultWatchNetURLs は既定の届く先（OS やブラウザが接続の確かめに使う、よく知られた先。運営者の違うもの）。
var defaultWatchNetURLs = []string{
	"https://connectivitycheck.gstatic.com/generate_204",
	"https://captive.apple.com/hotspot-detect.html",
	"https://detectportal.firefox.com/success.txt",
	"https://cloudflare.com/cdn-cgi/trace",
}

// watchNetRuleText は、救済を断る文に添える決まり（インターネットで見張るのが使えるときだけ。画面の rescueHoldText と同じ）。
const watchNetRuleText = "Aurora-Link の相手が鯖A だけ（または鯖A を止めた・消して相手が無い）のときは、鯖A が落ちていても、" +
	"この鯖がインターネットに届いていれば見張れている扱いになります（相手が 2 つ以上なら、どれかの相手と握手できていることが要ります）。"

// watchNetEnabled は、インターネットで見張るのが使えるか（AURORA_WATCH_NET_URLS が off でなく、使える先が 1 つ以上ある）。
func watchNetEnabled() bool { return len(watchNetURLs()) > 0 }

// watchNetURLs は AURORA_WATCH_NET_URLS（カンマ区切りの https の URL）。空なら既定。off ならインターネットでは見張らない
// （相手が 1 つのときも今までどおり）。形の違うものは捨て、1 つも残らなければ off と同じ。
func watchNetURLs() []string {
	v := strings.TrimSpace(os.Getenv("AURORA_WATCH_NET_URLS"))
	if v == "" {
		return defaultWatchNetURLs
	}
	if strings.EqualFold(v, "off") {
		return nil
	}
	out := []string{}
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery ||
			len(s) > 512 || !publicWatchHost(u.Hostname()) {
			warnWatchNetURLOnce(s)
			continue
		}
		out = append(out, s)
		if len(out) == 8 {
			break
		}
	}
	return out
}

var watchNetWarned sync.Map

// watchNetAllowLocal は中の先も受け付ける（試験の httptest の先のためだけ。本番では変えない）。
var watchNetAllowLocal = false

func warnWatchNetURLOnce(s string) {
	if _, dup := watchNetWarned.LoadOrStore(s, true); !dup {
		log.Printf("WARN: AURORA_WATCH_NET_URLS: ignoring %q (only https URLs of outside hosts, without user info or query)", s)
	}
}

// publicWatchHost は、外の先らしい名前か。中の鯖・自分の鯖（ループバック・私用の IP・CGNAT（Tailscale の 100.x）・点の無い名前・
// localhost・.local など）を書くと、回線が切れても「届いている」になってしまうので断る（PR #56 見直し）。
// 名前を引いた先の IP は、つなぐときに watchNetDialControl で確かめる（PR #56 見直し 2 のあとで 1）。
func publicWatchHost(h string) bool {
	if watchNetAllowLocal {
		return true
	}
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if h == "" {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return publicWatchIP(ip)
	}
	if !strings.Contains(h, ".") || h == "localhost" {
		return false
	}
	// 最後の区切りが数字だけ（127.1・0x7f.1 のような短い形の IP。数字だけの TLD は無い）
	last := h[strings.LastIndex(h, ".")+1:]
	if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") {
		return false
	}
	for _, suf := range []string{".localhost", ".local", ".localdomain", ".internal", ".lan", ".home", ".corp", ".arpa", ".ts.net"} {
		if strings.HasSuffix(h, suf) {
			return false
		}
	}
	return true
}

// watchNetBlockedNets は、確かめの先に使わない IP の範囲（net.IP の Is… で分からないもの）。
var watchNetBlockedNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"0.0.0.0/8",      // 「この網」
		"100.64.0.0/10",  // CGNAT（Tailscale の 100.x も）
		"192.0.0.0/24",   // IETF の決まりごと用
		"198.18.0.0/15",  // 性能試験用
		"240.0.0.0/4",    // 予約（255.255.255.255 も）
		"64:ff9b::/96",   // NAT64（中に IPv4 を埋める。127.0.0.1 も書ける）
		"64:ff9b:1::/48", // 手元の NAT64
		"2001:db8::/32",  // 文書用
	} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}()

// publicWatchIP は、確かめの先として使ってよい IP か（ループバック・私用・リンクローカル・CGNAT・NAT64 などは断る）。
func publicWatchIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, n := range watchNetBlockedNets {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

// watchNetDialControl は、つなぐ直前に、名前を引いた先の IP が外のものかを確かめる（localtest.me・127.0.0.1.nip.io のように、
// 公開の名前を引くとループバックになる先や、スプリット DNS で中の鯖へ向く先を断る）。
// プロキシを通すとき（HTTPS_PROXY など）はつなぐ先がプロキシになるので確かめない（プロキシは管理者が決めた中の鯖でもよい）。
func watchNetDialControl(_, address string, _ syscall.RawConn) error {
	if watchNetAllowLocal || watchNetProxyConfigured() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !publicWatchIP(ip) {
		return fmt.Errorf("watch net: refusing to connect to %s (not a public address)", host)
	}
	return nil
}

func watchNetProxyConfigured() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// watchNetClient は確かめに使う HTTP の口（試験で差し替える）。リダイレクトを追わず（3xx も「届いた」）、クッキーを持たない。
// auth-service に HTTPS_PROXY などがあればプロキシを通る（compose では渡していない）。TLS は端から端まで確かめるので「届いた」の判断は
// 変わらないが、問い合わせの先がプロキシに見える。
var watchNetClient = &http.Client{
	Timeout: watchNetTimeout,
	Transport: &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second, Control: watchNetDialControl}).DialContext,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  5 * time.Second,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 16 << 10,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// watchNet は確かめの結果（鯖全体で 1 つ）。
var watchNet struct {
	sync.Mutex
	lastTry time.Time
	lastOK  time.Time
	now     func() time.Time // 試験で差し替える
}

func watchNetNow() time.Time {
	if watchNet.now != nil {
		return watchNet.now()
	}
	return time.Now()
}

// internetReachable は、インターネットに届いているか（最後に届いたのが watchGap 以内か）。
// 前の確かめから watchNetInterval たっていれば、もう一度確かめる（それより短い間隔では外へ問い合わせない）。
func internetReachable(ctx context.Context) bool {
	urls := watchNetURLs()
	if len(urls) == 0 {
		return false
	}
	watchNet.Lock()
	now := watchNetNow()
	due := watchNet.lastTry.IsZero() || now.Sub(watchNet.lastTry) >= watchNetInterval || now.Before(watchNet.lastTry)
	if due {
		watchNet.lastTry = now
	}
	watchNet.Unlock()
	if due && probeInternet(ctx, urls) {
		watchNet.Lock()
		watchNet.lastOK = watchNetNow()
		watchNet.Unlock()
	}
	watchNet.Lock()
	defer watchNet.Unlock()
	now = watchNetNow()
	return !watchNet.lastOK.IsZero() && now.Sub(watchNet.lastOK) <= watchGap && !watchNet.lastOK.After(now.Add(time.Minute))
}

// probeInternet は urls へ同時に GET し、どれか 1 つでも HTTP の答え（状態の番号は問わない）が返れば真。
// 証明書の確かめが通らないもの・つながらないものは数えない。本文は読まない（少しだけ読んで捨てる）。
func probeInternet(ctx context.Context, urls []string) bool {
	ctx, cancel := context.WithTimeout(ctx, watchNetTimeout)
	defer cancel()
	res := make(chan bool, len(urls))
	for _, u := range urls {
		go func(u string) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				res <- false
				return
			}
			req.Header.Set("User-Agent", "Atomosidea-watch/1")
			resp, err := watchNetClient.Do(req)
			if err != nil {
				res <- false
				return
			}
			_, _ = io.CopyN(io.Discard, resp.Body, 4096)
			_ = resp.Body.Close()
			res <- true
		}(u)
	}
	for range urls {
		if <-res {
			return true
		}
	}
	return false
}

// resetWatchNet は確かめの結果を消す（試験用）。
func resetWatchNet() {
	watchNet.Lock()
	watchNet.lastTry, watchNet.lastOK = time.Time{}, time.Time{}
	watchNet.Unlock()
}
