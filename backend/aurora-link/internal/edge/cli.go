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

// StatusSummary は dataDir の state.json と release-code.txt から人が読む要約を作る（秘密鍵は出さない）。
func StatusSummary(dataDir string) (string, error) {
	raw, err := readSmallFile(filepath.Join(dataDir, store.FileName), 4<<20)
	if err != nil {
		return "", fmt.Errorf("edge: read state: %w", err)
	}
	var st store.State
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", errors.New("edge: state.json is not valid JSON")
	}
	clean := func(s string, n int) string { return protocol.SanitizeText(s, n, false) }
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
	if _, err := os.Lstat(filepath.Join(dataDir, identity.FileName)); err == nil {
		if id, _, err := identity.LoadOrCreate(dataDir); err == nil {
			fmt.Fprintf(&b, "  ノード ID       : %s\n", identity.FormatNodeID(id.NodeID))
			fmt.Fprintf(&b, "  トンネルのアドレス: %s\n", id.TunnelIP)
		}
	}
	fmt.Fprintf(&b, "  名前            : %s\n", clean(st.Settings.NodeName, protocol.MaxNameRunes))
	fmt.Fprintf(&b, "  全体            : %s\n", onOff(st.Settings.Enabled))
	fmt.Fprintf(&b, "  共有            : %s\n", onOff(st.Settings.ShareEnabled))
	fmt.Fprintf(&b, "  知らせの方針    : %s（しきい値 %d）、隔離の点数 %.0f\n",
		clean(st.Settings.AlertPolicy, 8), st.Settings.AlertThreshold, st.Settings.QuarantineThreshold)
	if st.Isolation.Isolated {
		fmt.Fprintln(&b, "  孤立            : はい（すべてのトンネルを切っています）")
		fmt.Fprintf(&b, "    理由          : %s\n", clean(st.Isolation.Reason, protocol.MaxReasonRunes))
		fmt.Fprintf(&b, "    きっかけ      : %s\n", clean(st.Isolation.Source, 64))
		fmt.Fprintf(&b, "    いつから      : %s\n", ts(st.Isolation.Since))
		code, err := readReleaseCode(dataDir)
		switch {
		case err == nil && hashReleaseCode(code) == st.Isolation.ReleaseCodeHash:
			fmt.Fprintf(&b, "    解除コード    : %s\n", code)
		default:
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
			state = "隔離中（" + clean(p.QuarantineReason, protocol.MaxReasonRunes) + "、" + ts(p.QuarantinedAt) + "）"
		}
		id := clean(p.NodeID, 32)
		if protocol.NodeIDRe.MatchString(id) {
			id = identity.FormatNodeID(id)
		}
		fmt.Fprintf(&b, "    - %s [%s] %s  見る:%s 見せる:%s\n",
			clean(p.Name, protocol.MaxNameRunes), id, state, onOff(p.AllowView), onOff(p.AllowShare))
		if len(p.Endpoints) > 0 {
			eps := make([]string, 0, len(p.Endpoints))
			for _, ep := range p.Endpoints {
				eps = append(eps, clean(ep, 300))
			}
			fmt.Fprintf(&b, "      接続先: %s\n", strings.Join(eps, ", "))
		}
	}
	return b.String(), nil
}
