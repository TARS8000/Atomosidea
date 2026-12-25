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
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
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
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || len(s) > 512 {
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

func warnWatchNetURLOnce(s string) {
	if _, dup := watchNetWarned.LoadOrStore(s, true); !dup {
		log.Printf("WARN: AURORA_WATCH_NET_URLS: ignoring %q (only https URLs without user info)", s)
	}
}

// watchNetClient は確かめに使う HTTP の口（試験で差し替える）。リダイレクトを追わず、クッキーを持たない。
var watchNetClient = &http.Client{
	Timeout: watchNetTimeout,
	Transport: &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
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
