package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// CLI（cmd/aurora-edge の isolate / release / status / healthcheck）から使う関数。

// WriteIsolateRequest は dataDir/isolate.request を書く（一時ファイル → rename、0600）。edge が 2 秒以内に読む。
func WriteIsolateRequest(dataDir, reason string) error {
	reason = protocol.SanitizeText(reason, protocol.MaxReasonRunes, false)
	b, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		return err
	}
	return identity.WriteFileAtomic(filepath.Join(dataDir, IsolateRequestFile), b, 0o600)
}

// WriteReleaseRequest は dataDir/release.request を書く。
func WriteReleaseRequest(dataDir string) error {
	return identity.WriteFileAtomic(filepath.Join(dataDir, ReleaseRequestFile), []byte("{}\n"), 0o600)
}

// HealthcheckURL は内部 API の待ち受け（例 ":8080"）から healthz の URL を作る（ワイルドカードなら 127.0.0.1）。
func HealthcheckURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("edge: bad listen address %q", listen)
	}
	if p, err := parsePort(port); err != nil || p == 0 {
		return "", fmt.Errorf("edge: bad listen port %q", port)
	}
	h := "127.0.0.1"
	if a, err := netip.ParseAddr(host); err == nil && !a.IsUnspecified() {
		h = a.String()
	}
	return "http://" + net.JoinHostPort(h, port) + internalPrefix + "healthz", nil
}

// CLIStatus は `aurora-edge status --json` の中身（state.json と release-code.txt から。秘密鍵は入れない）。
// 解除コードはログと同じく、コンテナに docker exec できる人（ホストの管理者）にだけ見える。
type CLIStatus struct {
	NodeID        string          `json:"node_id,omitempty"`
	NodeIDDisplay string          `json:"node_id_display,omitempty"`
	TunnelIP      string          `json:"tunnel_ip,omitempty"`
	Name          string          `json:"name"`
	Settings      store.Settings  `json:"settings"`
	Isolation     CLIIsolation    `json:"isolation"`
	Peers         []CLIStatusPeer `json:"peers"`
	// PublicBlocked は自動公開モードのブロックの一覧（4.14.6）
	PublicBlocked []CLIBlocked `json:"public_blocked"`
}

// CLIBlocked はブロックの一覧の 1 件。
type CLIBlocked struct {
	NodeID string `json:"node_id"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// CLIIsolation は自分の孤立。ReleaseCode は release-code.txt が保存したハッシュと合うときだけ入る。
type CLIIsolation struct {
	Isolated    bool   `json:"isolated"`
	Reason      string `json:"reason"`
	Source      string `json:"source"`
	Since       int64  `json:"since"`
	ReleaseCode string `json:"release_code,omitempty"`
}

// CLIStatusPeer は相手 1 件（保存した状態だけ。オンラインかどうかは内部 API の status で見る）。
type CLIStatusPeer struct {
	NodeID           string   `json:"node_id"`
	NodeIDDisplay    string   `json:"node_id_display"`
	Name             string   `json:"name"`
	Endpoints        []string `json:"endpoints"`
	Enabled          bool     `json:"enabled"`
	AllowView        bool     `json:"allow_view"`
	AllowShare       bool     `json:"allow_share"`
	AllowAppsView    bool     `json:"allow_apps_view"`
	AllowAppsShare   bool     `json:"allow_apps_share"`
	AllowTeamsView   bool     `json:"allow_teams_view"`
	AllowTeamsShare  bool     `json:"allow_teams_share"`
	Quarantined      bool     `json:"quarantined"`
	QuarantineReason string   `json:"quarantine_reason"`
	QuarantinedAt    int64    `json:"quarantined_at"`
	// Origin は "invite"（招待で足した）か "public"（自動公開モードで自動で足した）。IntroducedBy は紹介元
	Origin       string `json:"origin"`
	IntroducedBy string `json:"introduced_by"`
}

// ReadCLIStatus は dataDir の state.json・identity.json・release-code.txt を読む（書き込まない）。
func ReadCLIStatus(dataDir string) (CLIStatus, error) {
	raw, err := readSmallFile(filepath.Join(dataDir, store.FileName), 4<<20)
	if err != nil {
		return CLIStatus{}, fmt.Errorf("edge: read state: %w", err)
	}
	var st store.State
	if err := json.Unmarshal(raw, &st); err != nil {
		return CLIStatus{}, errors.New("edge: state.json is not valid JSON")
	}
	clean := func(s string, n int) string { return protocol.SanitizeText(s, n, false) }
	out := CLIStatus{
		Name:     clean(st.Settings.NodeName, protocol.MaxNameRunes),
		Settings: st.Settings,
		Isolation: CLIIsolation{
			Isolated: st.Isolation.Isolated,
			Reason:   clean(st.Isolation.Reason, protocol.MaxReasonRunes),
			Source:   clean(st.Isolation.Source, 64),
			Since:    st.Isolation.Since,
		},
		Peers:         []CLIStatusPeer{},
		PublicBlocked: []CLIBlocked{},
	}
	out.Settings.NodeName = out.Name
	for _, b := range st.PublicBlocked {
		out.PublicBlocked = append(out.PublicBlocked, CLIBlocked{
			NodeID: clean(b.NodeID, 32), Reason: clean(b.Reason, protocol.MaxReasonRunes), At: b.At,
		})
	}
	out.Settings.AlertPolicy = clean(st.Settings.AlertPolicy, 8)
	// identity.json があるときだけ読む（無ければ作らない）
	if _, err := os.Lstat(filepath.Join(dataDir, identity.FileName)); err == nil {
		if id, _, err := identity.LoadOrCreate(dataDir); err == nil {
			out.NodeID = id.NodeID
			out.NodeIDDisplay = identity.FormatNodeID(id.NodeID)
			out.TunnelIP = id.TunnelIP.String()
		}
	}
	if st.Isolation.Isolated {
		if code, err := readReleaseCode(dataDir); err == nil && hashReleaseCode(code) == st.Isolation.ReleaseCodeHash {
			out.Isolation.ReleaseCode = code
		}
	}
	for _, p := range st.Peers {
		id := clean(p.NodeID, 32)
		disp := id
		if protocol.NodeIDRe.MatchString(id) {
			disp = identity.FormatNodeID(id)
		}
		origin := originInvite
		if p.IsPublic() {
			origin = store.OriginPublic
		}
		eps := make([]string, 0, len(p.Endpoints))
		for _, ep := range p.Endpoints {
			eps = append(eps, clean(ep, 300))
		}
		out.Peers = append(out.Peers, CLIStatusPeer{
			NodeID:           id,
			NodeIDDisplay:    disp,
			Name:             clean(p.Name, protocol.MaxNameRunes),
			Endpoints:        eps,
			Enabled:          p.Enabled,
			AllowView:        p.AllowView,
			AllowShare:       p.AllowShare,
			AllowAppsView:    p.AllowAppsView,
			AllowAppsShare:   p.AllowAppsShare,
			AllowTeamsView:   p.AllowTeamsView,
			AllowTeamsShare:  p.AllowTeamsShare,
			Quarantined:      p.Quarantined,
			QuarantineReason: clean(p.QuarantineReason, protocol.MaxReasonRunes),
			QuarantinedAt:    p.QuarantinedAt,
			Origin:           origin,
			IntroducedBy:     clean(p.IntroducedBy, 32),
		})
	}
	return out, nil
}

// StatusSummary は dataDir の state.json と release-code.txt から人が読む要約を作る（秘密鍵は出さない）。
func StatusSummary(dataDir string) (string, error) {
	st, err := ReadCLIStatus(dataDir)
	if err != nil {
		return "", err
	}
	onOff := func(b bool) string {
		if b {
			return "ON"
		}
		return "OFF"
	}
	ts := func(sec int64) string {
		if sec <= 0 {
			return "-"
		}
		return time.Unix(sec, 0).UTC().Format(time.RFC3339)
	}
	var b strings.Builder
	fmt.Fprintln(&b, "Aurora-Link edge")
	if st.NodeID != "" {
		fmt.Fprintf(&b, "  ノード ID       : %s\n", st.NodeIDDisplay)
		fmt.Fprintf(&b, "  トンネルのアドレス: %s\n", st.TunnelIP)
	}
	fmt.Fprintf(&b, "  名前            : %s\n", st.Name)
	fmt.Fprintf(&b, "  全体            : %s\n", onOff(st.Settings.Enabled))
	fmt.Fprintf(&b, "  公開するもの    : 動画 %s・音楽 %s・ゲーム %s・静的サイト %s・チーム %s\n", onOff(st.Settings.ShareEnabled),
		onOff(st.Settings.MusicShared()), onOff(st.Settings.AppsShareEnabled), onOff(st.Settings.SitesShared()), onOff(st.Settings.TeamsShareEnabled))
	fmt.Fprintf(&b, "  見る            : アプリ %s・チーム %s\n", onOff(st.Settings.AppsViewEnabled), onOff(st.Settings.TeamsViewEnabled))
	fmt.Fprintf(&b, "  自動公開モード  : %s（ブロック %d 件）\n", onOff(st.Settings.PublicMode), len(st.PublicBlocked))
	fmt.Fprintf(&b, "  知らせの方針    : %s（しきい値 %d）、隔離の点数 %.0f\n",
		st.Settings.AlertPolicy, st.Settings.AlertThreshold, st.Settings.QuarantineThreshold)
	if st.Isolation.Isolated {
		fmt.Fprintln(&b, "  孤立            : はい（すべてのトンネルを切っています）")
		fmt.Fprintf(&b, "    理由          : %s\n", st.Isolation.Reason)
		fmt.Fprintf(&b, "    きっかけ      : %s\n", st.Isolation.Source)
		fmt.Fprintf(&b, "    いつから      : %s\n", ts(st.Isolation.Since))
		if st.Isolation.ReleaseCode != "" {
			fmt.Fprintf(&b, "    解除コード    : %s\n", st.Isolation.ReleaseCode)
		} else {
			fmt.Fprintln(&b, "    解除コード    : （見つからないか合いません。`aurora-edge release` で解除できます）")
		}
	} else {
		fmt.Fprintln(&b, "  孤立            : いいえ")
	}
	fmt.Fprintf(&b, "  相手            : %d 件\n", len(st.Peers))
	for _, p := range st.Peers {
		state := "有効"
		if !p.Enabled {
			state = "無効"
		}
		if p.Quarantined {
			state = "隔離中（" + p.QuarantineReason + "、" + ts(p.QuarantinedAt) + "）"
		}
		kind := "招待"
		if p.Origin == store.OriginPublic {
			kind = "自動"
			if p.IntroducedBy != "" {
				kind += "・紹介元 " + p.IntroducedBy
			}
		}
		fmt.Fprintf(&b, "    - %s [%s] %s（%s）  見る:%s 見せる:%s アプリを見る:%s アプリを見せる:%s チームを見る:%s チームを見せる:%s\n",
			p.Name, p.NodeIDDisplay, state, kind, onOff(p.AllowView), onOff(p.AllowShare), onOff(p.AllowAppsView), onOff(p.AllowAppsShare),
			onOff(p.AllowTeamsView), onOff(p.AllowTeamsShare))
		if len(p.Endpoints) > 0 {
			fmt.Fprintf(&b, "      接続先: %s\n", strings.Join(p.Endpoints, ", "))
		}
	}
	return b.String(), nil
}
