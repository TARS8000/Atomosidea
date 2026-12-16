package core

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"aurora-link/internal/protocol"
)

// appsOriginRe は AURORA_APPS_ORIGIN の形（Docs/AuroraLink.md 4.13.1。nginx の起動スクリプトと同じもの）。
var appsOriginRe = regexp.MustCompile(`^https?://\{label\}\.([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(:[0-9]{1,5})?$`)

// mainOriginRe は AURORA_MAIN_ORIGIN の形（http(s)://host[:port]。パスなし。末尾の / は 1 つだけ許して落とす）。
var mainOriginRe = regexp.MustCompile(`^(https?)://([a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?|\[[0-9a-f:.]{2,45}\])(:[0-9]{1,5})?/?$`)

// appsOrigin は AURORA_APPS_ORIGIN を読んだもの。
type appsOrigin struct {
	scheme string // "http" | "https"
	suffix string // "<suffix>"（小文字の DNS 名）
	port   string // ":<port>"（既定のポートなら空）
	// hostTail はブラウザーが送る Host のラベルの後ろ（"." + suffix + port）
	hostTail string
	// mainOrigin は AURORA_MAIN_ORIGIN（CSP の frame-ancestors。末尾の / なし）
	mainOrigin string
}

// validPort は "1"〜"65535"（先頭の 0 は不可）か。
func validPort(p string) bool {
	if p == "" || p[0] == '0' || len(p) > 5 {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// splitPort は "host:port" を分ける（ポートが無ければ port は空）。IPv6 の [..] はそのまま。
func splitPort(hp string) (host, port string) {
	i := strings.LastIndexByte(hp, ':')
	if i < 0 || strings.HasSuffix(hp, "]") {
		return hp, ""
	}
	return hp[:i], hp[i+1:]
}

// publicWildcardDNS は名前の中に書いた IP を引く公開の DNS（だれでも好きな IP の名前を作れる。nginx の起動スクリプトと同じ一覧）。
// 配信先のドメインがこれらの下だと、1-2-3-4.<suffix> のような名前が攻撃者の IP を指せる（Docs/AuroraLink.md 4.13.1・§5）。
var publicWildcardDNS = []string{"nip.io", "sslip.io", "xip.io", "traefik.me", "backname.io", "localtls.com", "1u.ms", "rbndr.us"}

// dashedIPv4LabelRe は 1-2-3-4 の形のラベル（ダッシュで書いた IPv4。同じ仕組みのほかの DNS）。
var dashedIPv4LabelRe = regexp.MustCompile(`^[0-9]{1,3}(-[0-9]{1,3}){3}$`)

// isPublicWildcardDNS は suffix が名前の中の IP を引く公開の DNS の下に見えるか。
func isPublicWildcardDNS(suffix string) bool {
	for _, d := range publicWildcardDNS {
		if suffix == d || strings.HasSuffix(suffix, "."+d) {
			return true
		}
	}
	for _, l := range strings.Split(suffix, ".") {
		if dashedIPv4LabelRe.MatchString(l) {
			return true
		}
	}
	return false
}

// dnsRelated は a と b が同じか、どちらかがもう一方の下（".<もう一方>" で終わる）か。
func dnsRelated(a, b string) bool {
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// parseAppsOrigin は AURORA_APPS_ORIGIN・AURORA_MAIN_ORIGIN・AURORA_STATIC_SITE_DOMAIN を確かめる（4.13.1・4.13.8）。
// origin が空なら機能は無い（nil, nil）。形が違う・ドメインの関係を満たさなければ誤り（core は起動しない）。
// 名前の中の IP を引く公開の DNS（nip.io など）は allowPublicDNS（AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true）のときだけ。
func parseAppsOrigin(origin, mainOrigin, staticDomain string, allowPublicDNS bool) (*appsOrigin, error) {
	if origin == "" {
		return nil, nil
	}
	if len(origin) > 300 || !appsOriginRe.MatchString(origin) {
		return nil, errors.New("core: AURORA_APPS_ORIGIN must look like http(s)://{label}.<domain>[:port]")
	}
	scheme, rest, _ := strings.Cut(origin, "://")
	hostPort := strings.TrimPrefix(rest, "{label}.")
	suffix, port := splitPort(hostPort)
	if len(suffix) > 200 {
		return nil, errors.New("core: AURORA_APPS_ORIGIN: domain is longer than 200 characters")
	}
	last := suffix[strings.LastIndexByte(suffix, '.')+1:]
	if strings.IndexFunc(last, func(r rune) bool { return r >= 'a' && r <= 'z' }) < 0 {
		return nil, errors.New("core: AURORA_APPS_ORIGIN: the last label of the domain must contain a letter")
	}
	if !allowPublicDNS && isPublicWildcardDNS(suffix) {
		return nil, errors.New("core: AURORA_APPS_ORIGIN: the domain is a public wildcard-IP DNS name such as nip.io / sslip.io " +
			"(anyone can point a name under it at any IP); use a domain you control, or set AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true")
	}
	if port != "" {
		if !validPort(port) {
			return nil, errors.New("core: AURORA_APPS_ORIGIN: bad port")
		}
		// 既定のポートはブラウザーが Host に書かない
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			port = ""
		}
	}
	m := mainOriginRe.FindStringSubmatch(strings.ToLower(mainOrigin))
	if m == nil || len(mainOrigin) > 300 {
		return nil, errors.New("core: AURORA_MAIN_ORIGIN must look like http(s)://host[:port] when AURORA_APPS_ORIGIN is set")
	}
	mainHost := m[2]
	if m[4] != "" && !validPort(m[4][1:]) {
		return nil, errors.New("core: AURORA_MAIN_ORIGIN: bad port")
	}
	staticDomain = strings.ToLower(staticDomain)
	if staticDomain == "" || !validDomainName(staticDomain) {
		return nil, errors.New("core: AURORA_STATIC_SITE_DOMAIN must be a host name without a port")
	}
	if dnsRelated(suffix, strings.Trim(mainHost, "[]")) {
		return nil, errors.New("core: AURORA_APPS_ORIGIN must not be the same domain as AURORA_MAIN_ORIGIN or under / above it")
	}
	if dnsRelated(suffix, staticDomain) {
		return nil, errors.New("core: AURORA_APPS_ORIGIN must not be the same domain as AURORA_STATIC_SITE_DOMAIN or under / above it")
	}
	o := &appsOrigin{scheme: scheme, suffix: suffix}
	if port != "" {
		o.port = ":" + port
	}
	o.hostTail = "." + o.suffix + o.port
	o.mainOrigin = strings.TrimSuffix(strings.ToLower(mainOrigin), "/")
	return o, nil
}

// validDomainName は AURORA_STATIC_SITE_DOMAIN の形（小文字の英数字・"-"・"."、253 文字まで。ポートなし）。
func validDomainName(s string) bool {
	if len(s) > 253 || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '.') {
			return false
		}
	}
	return true
}

// host はアプリのラベルのホスト（ブラウザーが送る Host。"<ラベル>.<suffix>[:<port>]"）。
func (o *appsOrigin) host(label string) string { return label + o.hostTail }

// url はアプリのファイルの URL（"<scheme>://<ラベル>.<suffix>[:<port>]/<entry>"）。形が違えば空。
func (o *appsOrigin) url(app, id, node, entry string) string {
	label := protocol.AppLabel(app, id, node)
	if label == "" || !protocol.ValidAppEntry(entry) {
		return ""
	}
	return o.scheme + "://" + o.host(label) + "/" + entry
}

// parseHost は Host がこのオリジンのアプリのホストとバイトまで同じなら、ラベルを読む。
func (o *appsOrigin) parseHost(host string) (app, id, node string, ok bool) {
	if len(host) > 300 || !strings.HasSuffix(host, o.hostTail) {
		return "", "", "", false
	}
	return protocol.ParseAppLabel(host[:len(host)-len(o.hostTail)])
}

// csp は :8082 の応答の Content-Security-Policy（frame-ancestors は AURORA_MAIN_ORIGIN だけ）。
func (o *appsOrigin) csp() string {
	if o == nil {
		return appsCSPBase + "frame-ancestors 'none'"
	}
	return appsCSPBase + "frame-ancestors " + o.mainOrigin
}
