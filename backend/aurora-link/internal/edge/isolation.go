package edge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"aurora-link/internal/identity"
	"aurora-link/internal/monitor"
	"aurora-link/internal/protocol"
	"aurora-link/internal/store"
)

// 自分の孤立の決まり（Docs/AuroraLink.md §4.6）。
const (
	releaseAlphabet    = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32 文字（見分けにくい I O 0 1 を除く）
	releaseCodeLen     = 10
	releaseMaxFails    = 5
	releaseLockout     = 10 * time.Minute
	maxRequestFileSize = 4 << 10
)

var (
	errNotIsolated = errors.New("edge: not isolated")
	errLocked      = errors.New("edge: release locked")
	errWrongCode   = errors.New("edge: wrong release code")
)

// newReleaseCode は解除コード（XXXXX-XXXXX）を作る。
func newReleaseCode() string {
	var b [releaseCodeLen]byte
	_, _ = rand.Read(b[:]) // crypto/rand は失敗しない（失敗すればプロセスが止まる）
	out := make([]byte, 0, releaseCodeLen+1)
	for i, c := range b {
		if i == releaseCodeLen/2 {
			out = append(out, '-')
		}
		out = append(out, releaseAlphabet[c&31])
	}
	return string(out)
}

// normalizeReleaseCode は入力を正規の形（大文字、5 文字ごとに "-"）にする。形が違えば ok=false。
func normalizeReleaseCode(s string) (string, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.NewReplacer("-", "", " ", "").Replace(s)
	if len(s) != releaseCodeLen {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune(releaseAlphabet, rune(s[i])) {
			return "", false
		}
	}
	return s[:releaseCodeLen/2] + "-" + s[releaseCodeLen/2:], true
}

// hashReleaseCode は解除コードの SHA-256（16 進）。
func hashReleaseCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// selfIsolate は自分を孤立させる：コードを作って状態を保存 → 有効な相手全員に isolating を送る（各 3 秒）
// → WireGuard の相手を全部外してポートを閉じる → 解除コードをログと release-code.txt に出す。
// すでに孤立中なら何もしない。保存に失敗しても切る（閉じる側に倒す）。
func (n *Node) selfIsolate(reason, source string) {
	n.isoMu.Lock()
	defer n.isoMu.Unlock()
	reason = protocol.SanitizeText(reason, protocol.MaxReasonRunes, false)
	if reason == "" {
		reason = "（理由なし）"
	}
	source = protocol.SanitizeText(source, 64, false)
	before := n.st.Snapshot()
	if n.isIsolated(before) {
		return
	}
	code := newReleaseCode()
	hash := hashReleaseCode(code)
	now := n.now()

	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	err := n.st.Update(func(s *store.State) error {
		s.Isolation = store.Isolation{Isolated: true, Reason: reason, Source: source, Since: now.Unix(), ReleaseCodeHash: hash}
		return nil
	})
	if err != nil {
		n.log.Error("could not save isolation; isolating in memory", "err", err)
		n.mu.Lock()
		n.isoHashMem = hash
		n.mu.Unlock()
		n.forceIsolated.Store(true)
	}
	n.mon.Log("", monitor.KindIsolation, source+"："+reason)

	// トンネルが開いているうちに知らせる
	if before.Settings.Enabled && n.tun.IsUp() {
		n.broadcastIsolating(before, source)
	}
	if err := n.applyLocked(true); err != nil {
		n.log.Error("tunnel down failed during isolation; retrying", "err", err)
		_ = n.tun.SetPeers(nil)
		_ = n.tun.Down()
	}
	n.dropAllClients()
	// 共通ログイン（Docs/AuroraLogin.md 5.1）：この鯖にいる、ほかの鯖の人のログインをその場で切る
	// （相手の側は、孤立化の知らせを受けてこちらを隔離するときに、この鯖の人のログインを切る）
	if before.Settings.Enabled {
		n.goAsync(func(ctx context.Context) { n.endAllLogins(ctx, before, "孤立化", false, true) })
	}

	n.mu.Lock()
	n.relFails = 0
	n.relLocked = time.Time{}
	n.mu.Unlock()
	if err := identity.WriteFileAtomic(filepath.Join(n.cfg.DataDir, ReleaseCodeFile), []byte(code+"\n"), 0o600); err != nil {
		n.log.Error("could not write release code file", "err", err)
	}
	// 解除コードはログに出す決まり（docker logs で見られるように）。これ以外の秘密は出さない。
	n.log.Warn("SELF-ISOLATED: all tunnels are closed", "reason", reason, "source", source, "release_code", code)
}

// releaseIsolation は孤立を解き、トンネルを開けて有効な相手を戻す。保存に失敗したら孤立のまま。
func (n *Node) releaseIsolation(source string) error {
	n.isoMu.Lock()
	defer n.isoMu.Unlock()
	snap := n.st.Snapshot()
	if !n.isIsolated(snap) {
		return errNotIsolated
	}
	if snap.Isolation.Isolated {
		if err := n.st.Update(func(s *store.State) error {
			s.Isolation = store.Isolation{}
			return nil
		}); err != nil {
			return err
		}
	}
	n.forceIsolated.Store(false)
	n.mu.Lock()
	n.isoHashMem = ""
	n.relFails = 0
	n.relLocked = time.Time{}
	n.mu.Unlock()
	if err := os.Remove(filepath.Join(n.cfg.DataDir, ReleaseCodeFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		n.log.Warn("could not remove release code file", "err", err)
	}
	// 発火したトリップワイヤーの数を消す（解除してすぐ 1 回の誤りで再び孤立しないように）
	for _, t := range n.trips {
		if r, ok := t.(interface{ Reset() }); ok {
			r.Reset()
		}
	}
	n.mon.Log("", monitor.KindIsolationRelease, protocol.SanitizeText(source, 64, false))
	n.log.Warn("self-isolation released", "source", source)
	if err := n.applyNow(true); err != nil {
		n.log.Error("tunnel apply after release failed", "err", err)
		n.kick()
	}
	return nil
}

// releaseWithCode は解除コードで孤立を解く（定数時間で比べる。5 回間違えたら 10 分受け付けない）。
func (n *Node) releaseWithCode(code string) error {
	n.relMu.Lock()
	defer n.relMu.Unlock()
	now := n.now()
	// 孤立していなければ、締め出し中でも 409（429 にしない）
	snap := n.st.Snapshot()
	if !n.isIsolated(snap) {
		return errNotIsolated
	}
	n.mu.Lock()
	locked := now.Before(n.relLocked)
	memHash := n.isoHashMem
	n.mu.Unlock()
	if locked {
		return errLocked
	}
	want := snap.Isolation.ReleaseCodeHash
	if want == "" {
		want = memHash
	}
	norm, okForm := normalizeReleaseCode(code)
	got := hashReleaseCode(norm)
	match := subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
	if !okForm || want == "" || !match {
		n.mu.Lock()
		n.relFails++
		if n.relFails >= releaseMaxFails {
			n.relFails = 0
			n.relLocked = now.Add(releaseLockout)
			n.log.Warn("release code locked after repeated failures", "until", n.relLocked.UTC().Format(time.RFC3339))
		}
		n.mu.Unlock()
		n.mon.Log("", monitor.KindInfo, "wrong release code")
		return errWrongCode
	}
	return n.releaseIsolation("admin")
}

// remindIsolation は起動時、孤立中なら解除コードをもう一度ログに出す（release-code.txt が合っていれば）。
func (n *Node) remindIsolation() {
	snap := n.st.Snapshot()
	if !snap.Isolation.Isolated {
		return
	}
	code, err := readReleaseCode(n.cfg.DataDir)
	if err == nil && hashReleaseCode(code) == snap.Isolation.ReleaseCodeHash {
		n.log.Warn("node is SELF-ISOLATED", "reason", snap.Isolation.Reason, "source", snap.Isolation.Source,
			"since", snap.Isolation.Since, "release_code", code)
		return
	}
	n.log.Warn("node is SELF-ISOLATED; release code file is missing or does not match (use `aurora-edge release`)",
		"reason", snap.Isolation.Reason, "source", snap.Isolation.Source, "since", snap.Isolation.Since)
}

// readReleaseCode は release-code.txt の 1 行目を読む（形が違えば誤り）。
func readReleaseCode(dataDir string) (string, error) {
	b, err := readSmallFile(filepath.Join(dataDir, ReleaseCodeFile), 256)
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(b), "\n")
	code, ok := normalizeReleaseCode(line)
	if !ok {
		return "", errors.New("edge: bad release code file")
	}
	return code, nil
}

// readSmallFile は通常のファイル（シンボリックリンクでない）を max バイトまで読む。
func readSmallFile(path string, max int64) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("edge: not a regular file")
	}
	if fi.Size() > max {
		return nil, errors.New("edge: file too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// pollRequestFiles は CLI の要求ファイルを見る（2 秒ごと）。両方あれば解除してから孤立する（最後は閉じる側）。
func (n *Node) pollRequestFiles() {
	relPath := filepath.Join(n.cfg.DataDir, ReleaseRequestFile)
	if fi, err := os.Lstat(relPath); err == nil {
		regular := fi.Mode().IsRegular()
		if err := os.Remove(relPath); err != nil {
			// 消せない要求で解除を繰り返さない
			n.log.Error("could not remove release request; ignoring it", "err", err)
		} else if regular {
			if err := n.releaseIsolation("cli"); err != nil && !errors.Is(err, errNotIsolated) {
				n.log.Error("release by request file failed", "err", err)
			}
		}
	}
	if !n.fileTrip {
		return
	}
	isoPath := filepath.Join(n.cfg.DataDir, IsolateRequestFile)
	if _, err := os.Lstat(isoPath); err != nil {
		return
	}
	reason := "isolate.request"
	if b, err := readSmallFile(isoPath, maxRequestFileSize); err == nil {
		var req struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(b, &req) == nil && strings.TrimSpace(req.Reason) != "" {
			reason = req.Reason
		}
	}
	if err := os.Remove(isoPath); err != nil {
		n.log.Error("could not remove isolate request", "err", err)
	}
	n.mon.Log("", monitor.KindTripwire, TripwireFile+"："+protocol.SanitizeText(reason, protocol.MaxReasonRunes, false))
	n.selfIsolate(reason, "cli")
}

// hitTripwire はトリップワイヤーに 1 回記録し、発火したら（別の goroutine で）自分を孤立させる。
func (n *Node) hitTripwire(name, detail string) {
	t, ok := n.trips[name]
	if !ok {
		return
	}
	if !t.Hit() {
		return
	}
	detail = protocol.SanitizeText(detail, 120, false)
	n.mon.Log("", monitor.KindTripwire, name+"："+detail)
	n.log.Warn("tripwire fired", "tripwire", name, "detail", detail)
	n.goAsync(func(_ context.Context) {
		n.selfIsolate("トリップワイヤー "+name+"："+detail, "tripwire:"+name)
	})
}

// coreViolation は core から決まりにない依頼が来たことを数える。
func (n *Node) coreViolation(detail string) {
	detail = protocol.SanitizeText(detail, 200, false)
	n.log.Warn("core violation", "detail", detail)
	n.hitTripwire(TripwireCoreViolation, detail)
}
