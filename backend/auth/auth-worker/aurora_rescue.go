package main

// 管理者による救済（Docs/AuroraLoginMove.md 7 章）：ホーム鯖が突然消えて戻らないとき、この鯖の管理者が、
// ほかの鯖のアカウントを、この鯖のふつうのアカウント（ユーザー名とパスワード）に切り替える。
// users は ALTER できない（アプリのロールは SELECT・INSERT・UPDATE・DELETE だけ）ので、行の値を UPDATE する（7.3）。
//
// 救済できるのは、ホーム鯖に 7 日以上届いていないときだけ（7.1。飛ばす道は作らない）。
// 「届いた」は利用者の動きと関係なく記録する：edge の一覧でオンライン（トンネルと心拍）の相手を 1 分ごとに見て、
// auth_aurora_home_status.last_ok_at を進める（watchAuroraHomes）。許可の確かめ・ログインが通ったときも書く。
// 7 日は、最後に届いた時刻・つながりの一覧から消えた時刻・まとめて止めた時刻・記録を始めた時刻・自動の隔離が解けた時刻・
// 止まっていた見回りが戻った時刻のうち、いちばん遅いものから数える。edge が自動で隔離しているあいだと、見回りが 5 分より長く
// 成功していないあいだは断る（S-2・S-3。オーナー決定 2026-12-21）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

// rescueMinWait は救済までに待つ最短の時間（Docs/AuroraLoginMove.md 8 章の 11）。
// 届かなくてもログインが続く日数（AURORA_LOGIN_OFFLINE_GRACE_DAYS）がこれより長ければ、そちらに合わせる
// （まだ鯖A のログインで入れるあいだに、別の人に切り替えないように）。設定で短くはできない。
const rescueMinWait = 7 * 24 * time.Hour

func rescueWait() time.Duration {
	if aurora.grace > rescueMinWait {
		return aurora.grace
	}
	return rescueMinWait
}

// markHomeReached はホーム鯖に届いたことを書く（1 分に 1 回まで。まとめて止めている鯖は書かない）。
func markHomeReached(ctx context.Context, node string) {
	if dbAuth == nil || !nodeIDRe.MatchString(node) {
		return
	}
	if _, err := dbAuth.Exec(ctx, `INSERT INTO auth_aurora_home_status AS h (node_id, last_ok_at)
		SELECT $1, now() WHERE NOT EXISTS (SELECT 1 FROM auth_aurora_home_blocks WHERE node_id = $1)
		ON CONFLICT (node_id) DO UPDATE SET last_ok_at = now()
		WHERE h.last_ok_at IS NULL OR h.last_ok_at < now() - interval '1 minute'`, node); err != nil {
		log.Printf("WARN: aurora home status %s: %v", node, err)
	}
}

// watchGap より長く見回りが成功しなかったら、救済を断り、戻った時刻から 7 日を数え直す（7.1。オーナー決定 2026-12-21）。
const watchGap = 5 * time.Minute

var (
	errWatchNoNet      = errors.New("the Aurora-Link edge has had no WireGuard handshake with any peer for 5 minutes (this server may be offline)")
	errWatchNoInternet = errors.New("no handshake with the only Aurora-Link peer (or no peer) and none of AURORA_WATCH_NET_URLS answered (this server may be offline)")
	errWatchIsolated   = errors.New("the Aurora-Link edge of this server is isolated")
	errWatchOldEdge    = errors.New("the Aurora-Link edge is too old to tell automatic quarantines (no \"quarantined\" in login peers)")
	errWatchNewEdge    = errors.New("the node ID of the Aurora-Link edge changed (its data was lost or replaced) and it has no handshake with any peer yet; exchange invitations again")
)

// edgeSelfChanged は、edge のノード ID（self）が、見回りが最後に成功したときと違うか（覚えていない・self が空なら偽）。
// edge のデータ（state.json）を失って空から起きると、新しいノード ID・相手無しで起きる。そのまま見回ると peer_count が 0 になり、
// インターネットで見張れている扱いになって全部のホーム鯖に removed_at が付き、管理者が決めていないのに 7 日を数え始めてしまう。
// そこで、新しい edge がどれかの相手と握手できる（net_ok。管理者が招待を交わし直した）までは見張りを止める（PR #56 見直し 2 のあとで 2）。
func edgeSelfChanged(ctx context.Context, self string) (bool, error) {
	if self == "" {
		return false, nil
	}
	var prev *string
	if err := dbAuth.QueryRow(ctx, "SELECT edge_self FROM auth_aurora_watch WHERE id = 1").Scan(&prev); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return prev != nil && *prev != "" && *prev != self, nil
}

// observeAuroraHomes は edge の一覧を 1 回見て、オンラインの相手に「届いた」を書き、
// 一覧に無いホーム鯖（この鯖の管理者がつながりを消した・止めた・ログイン共有をやめた・手で隔離した）に消えた時刻を書く。
// edge が自分で隔離した（自動の隔離）ホーム鯖は「消えた」にせず、隔離の始まりを書く。解けたら解けた時刻を書く。
// 最後に、見回りが成功した時刻を書く（止まっていたあとなら、戻った時刻も）。この鯖の edge が孤立中・古い edge は失敗にする。
func observeAuroraHomes(ctx context.Context, lp loginPeers) error {
	if lp.Isolated {
		return errWatchIsolated
	}
	if lp.Quarantined == nil || lp.NetOK == nil {
		return errWatchOldEdge
	}
	// この鯖が外とつながっていると言えない（どの相手とも最近握手できていない）：相手を見張れていない（N-1。断る側に倒す）。
	// ただし相手が 1 つだけ（ID 鯖だけなど）か 0（ただ 1 つの相手を管理者が止めた・消した）なら、インターネットに届いていれば
	// 見張れているとみなす（I5 の 2。オーナー決定 2026-12-25。0 を含めるのは PR #56 見直し M-1：止めた・消したホームは removed_at から
	// 数えるので、数え始めは管理者が自分で決めたことのまま）。相手が 2 つ以上なら今までどおり（どれかの相手と握手できていなければ見張れていない）。
	// AURORA_WATCH_NET_URLS=off なら今までどおり（no_net）。
	changed, err := edgeSelfChanged(ctx, lp.Self)
	if err != nil {
		return err
	}
	if changed {
		if !*lp.NetOK {
			return errWatchNewEdge
		}
		log.Printf("WARN: aurora watch homes: the node ID of the Aurora-Link edge changed to %s; watching again from now", lp.Self)
	}
	mode := "peer"
	if !*lp.NetOK {
		if lp.PeerCount == nil || *lp.PeerCount > 1 || !watchNetEnabled() {
			return errWatchNoNet
		}
		if !internetReachable(ctx) {
			return errWatchNoInternet
		}
		mode = "net"
	}
	listed := make([]string, 0, len(lp.Peers))
	for _, p := range lp.Peers {
		listed = append(listed, p.NodeID)
		if p.Online {
			markHomeReached(ctx, p.NodeID)
		}
	}
	held, kinds, since := []string{}, []string{}, []int64{}
	for _, h := range *lp.Quarantined {
		if h.By == "auto" && nodeIDRe.MatchString(h.NodeID) {
			held = append(held, h.NodeID)
			kinds = append(kinds, h.Kind)
			since = append(since, h.Since)
		}
	}
	seen := append(append([]string{}, listed...), held...)
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	steps := []struct {
		sql  string
		args []any
	}{
		// 一覧にある・自動で隔離しているホーム鯖は「消えた」でない
		{`UPDATE auth_aurora_home_status SET removed_at = NULL WHERE removed_at IS NOT NULL AND node_id = ANY($1)`, []any{seen}},
		// 自動の隔離の始まり（続いているあいだは始まりを動かさない）
		// quarantine_since は edge が隔離した時刻（画面に出すだけ。0・先の時刻は使わない）
		{`INSERT INTO auth_aurora_home_status AS h (node_id, quarantined_at, quarantine_kind, quarantine_since)
			SELECT n, now(), k, CASE WHEN s > 0 AND to_timestamp(s) <= now() + interval '1 minute' THEN to_timestamp(s) END
			FROM unnest($1::text[], $2::text[], $3::bigint[]) AS x(n, k, s)
			ON CONFLICT (node_id) DO UPDATE SET quarantined_at = COALESCE(h.quarantined_at, now()), quarantine_kind = EXCLUDED.quarantine_kind,
				quarantine_since = CASE WHEN h.quarantined_at IS NULL THEN EXCLUDED.quarantine_since ELSE COALESCE(h.quarantine_since, EXCLUDED.quarantine_since) END`, []any{held, kinds, since}},
		// 自動の隔離が解けた（または管理者がつながりを消した・止めた）：その時刻から数える
		{`UPDATE auth_aurora_home_status SET quarantined_at = NULL, quarantine_since = NULL, released_at = now()
			WHERE quarantined_at IS NOT NULL AND NOT (node_id = ANY($1))`, []any{held}},
		{`INSERT INTO auth_aurora_home_status AS h (node_id, removed_at)
			SELECT DISTINCT home_node_id, now() FROM auth_aurora_account_homes WHERE NOT (home_node_id = ANY($1))
			ON CONFLICT (node_id) DO UPDATE SET removed_at = now() WHERE h.removed_at IS NULL`, []any{seen}},
		// 見回りの成功。前の成功から watchGap より長くあいていたら（初めても）、edge のノード ID が変わったら、戻った時刻を書く
		{`UPDATE auth_aurora_watch SET resumed_at = CASE WHEN last_seen_at IS NULL OR last_seen_at < now() - $1::interval OR $3
			THEN now() ELSE resumed_at END, last_seen_at = now(), fail_reason = NULL, watch_mode = $2,
			edge_self = COALESCE(NULLIF($4, ''), edge_self) WHERE id = 1`, []any{fmt.Sprintf("%d seconds", int(watchGap.Seconds())), mode, changed, lp.Self}},
	}
	for _, st := range steps {
		if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// watchFailReason は見回りの失敗の理由の記号（画面の文は watchFailText）。
func watchFailReason(err error) string {
	switch {
	case errors.Is(err, errWatchNoNet):
		return "no_net"
	case errors.Is(err, errWatchNoInternet):
		return "no_internet"
	case errors.Is(err, errWatchIsolated):
		return "isolated"
	case errors.Is(err, errWatchOldEdge):
		return "old_edge"
	case errors.Is(err, errWatchNewEdge):
		return "new_edge"
	}
	return "unreachable"
}

// watchFailText は見回りの失敗の理由を管理者に見せる文にする。
func watchFailText(code string) string {
	switch code {
	case "no_net":
		return "Aurora-Link がどの相手とも 5 分以上握手できていない（この鯖の回線が切れているかもしれない）"
	case "no_internet":
		return "Aurora-Link のただ 1 つの相手と握手できず（または相手が無く）、インターネットの確かめの先にもどれも届かない（この鯖の回線が切れているかもしれない）"
	case "isolated":
		return "この鯖の Aurora-Link が孤立している"
	case "old_edge":
		return "aurora-edge が古い（新しくしてください）"
	case "new_edge":
		return "aurora-edge のノード ID が変わった（データを失った・入れ替えた）。どれかの相手と招待を交わし直して握手できるまで見張りを止めています（ホーム鯖とも交わし直してください。交わし直していないホーム鯖は、最初に握手した時刻から日数を数えます。ホーム鯖が落ちていて交わし直せないときは、管理画面の「見張りを始め直す」を使います）"
	case "unreachable":
		return "Aurora-Link（edge・core）に届かない"
	}
	return ""
}

// watchAuroraHomes は 1 分ごとに observeAuroraHomes を呼ぶ。共通ログインがオフでも、core との鍵があれば見る
// （オフのあいだに鯖A が動いていたのに「届いていない」と数えないように）。
func watchAuroraHomes(ctx context.Context) {
	if len(aurora.authKey) < 32 || len(aurora.authKey) > 512 {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	var lastWarn time.Time
	for {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		lp, err := auroraLoginPeers(c)
		if err == nil {
			err = observeAuroraHomes(c, lp)
		}
		cancel()
		// 見回れないあいだは、どの鯖にも「届いた」を書けない（そのあいだも 7 日に数える）。管理者が気づけるよう、1 時間に 1 回ログに出す
		if err != nil {
			// 画面に「なぜ見張れていないか」を出すため、理由を書く（書けなくても見回りは続ける）
			c2, cancel2 := context.WithTimeout(ctx, 10*time.Second)
			_, _ = dbAuth.Exec(c2, "UPDATE auth_aurora_watch SET fail_reason = $1 WHERE id = 1", watchFailReason(err))
			cancel2()
		}
		if err != nil && time.Since(lastWarn) >= time.Hour {
			lastWarn = time.Now()
			log.Printf("WARN: aurora watch homes: cannot read the login peers from Aurora-Link (home servers are not marked reachable while this lasts): %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// homeWatch はホーム鯖ひとつの、救済の条件に使う時刻。
type homeWatch struct {
	LastOK          *time.Time
	Removed         *time.Time
	Blocked         *time.Time
	Quarantined     *time.Time // edge が自動で隔離している（その始まり）
	QuarantineKind  string
	Released        *time.Time // 自動の隔離が解けた時刻
	LastSeen        *time.Time // 見回りが最後に成功した時刻（鯖B 全体で 1 つ）
	Resumed         *time.Time // 止まっていた見回りが戻った時刻（鯖B 全体で 1 つ）
	FailReason      string     // 見回りが失敗している理由（鯖B 全体で 1 つ。成功していれば空）
	WatchMode       string     // 最後に成功した見回りが何で見張っていたか（peer・net。鯖B 全体で 1 つ。記録が無ければ空）
	QuarantineSince *time.Time // edge が隔離した時刻（画面に出すだけ）
	Closing         *time.Time // ホーム鯖が知らせてきた閉じる日（6.4。M5）
	ClosingSeen     *time.Time // その閉じる日を初めて受け取った時刻
	ClosingConfirm  *time.Time // その閉じる日を最後に受け取った時刻
	Started         time.Time
	ClockFrom       time.Time // 7 日を数え始める時刻（上のうち、いちばん遅いもの）
}

func (h homeWatch) readyAt() time.Time { return h.ClockFrom.Add(rescueWait()) }
func (h homeWatch) ready(now time.Time) bool {
	return !h.ClockFrom.IsZero() && !now.Before(h.readyAt())
}

// watchStale は、見回りが watchGap より長く成功していない（または一度も成功していない）か。
func (h homeWatch) watchStale(now time.Time) bool {
	return h.LastSeen == nil || now.Sub(*h.LastSeen) > watchGap
}

// quarantineShownAt は画面に出す隔離の始まり（edge の時刻。無ければ auth が最初に見た時刻）。
func (h homeWatch) quarantineShownAt() time.Time {
	if h.QuarantineSince != nil {
		return *h.QuarantineSince
	}
	return *h.Quarantined
}

// autoQuarantined は、edge がホーム鯖を自動で隔離しているあいだか。管理者がまとめて止めているときは、管理者の決めたことを先にする。
func (h homeWatch) autoQuarantined() bool { return h.Quarantined != nil && h.Blocked == nil }

// problem はホーム鯖の側の条件（7.1）。救済できなければ理由（記号）を返す。
func (h homeWatch) problem(now time.Time) string {
	switch {
	case h.watchStale(now):
		return "watch_stale"
	case h.autoQuarantined():
		return "home_quarantined"
	case !h.ready(now):
		return "home_recent"
	}
	return ""
}

// closingLastOK は 7 日を数えるときの「最後に届いた時刻」。ホーム鯖が閉じる日を知らせていて、閉じる日のあと一度も届いていなければ、
// 「最後に届いた時刻から 7 日」の代わりに「閉じる日」から救済できるよう、閉じる日の 7 日前とみなす
// （Docs/AuroraLoginMove.md 8 章の 11「閉鎖日を過ぎた」。ほかの数え始め・条件はそのまま。まとめ役の確認 2026-12-21）。
// 閉じる日を過ぎても届いていれば（鯖A がまだ動いている）、いつもの数え方。
// 閉じる日を使うのは、その日を閉じる日の 7 日以上前に受け取っていて（近い日・過ぎた日を送ってから消えた鯖A で 7 日を飛ばさない）、
// しかも閉じる日の前の 7 日のうちにも同じ日を受け取っていた（取り下げ・延期を知らないままの古い日で救済を開かない）ときだけ
// （M5 の見直し M-1・S-1）。どちらも無ければ、いつもの 7 日。
func (h homeWatch) closingLastOK() *time.Time {
	if h.Closing == nil || (h.LastOK != nil && h.LastOK.After(*h.Closing)) {
		return h.LastOK
	}
	edge := h.Closing.Add(-rescueWait())
	if h.ClosingSeen == nil || h.ClosingSeen.After(edge) || h.ClosingConfirm == nil || h.ClosingConfirm.Before(edge) {
		return h.LastOK
	}
	t := h.Closing.Add(-rescueWait())
	if h.LastOK != nil && h.LastOK.After(t) {
		return &t
	}
	return h.LastOK
}

// rescueClockFrom は 7 日を数え始める時刻（いちばん遅いもの。記録を始めた時刻より前にはしない）。
func rescueClockFrom(started time.Time, times ...*time.Time) time.Time {
	from := started
	for _, t := range times {
		if t != nil && t.After(from) {
			from = *t
		}
	}
	return from
}

type singleRowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func loadHomeWatch(ctx context.Context, q singleRowQuerier, node string) (homeWatch, error) {
	var h homeWatch
	var kind, fail, mode *string
	err := q.QueryRow(ctx, `SELECT w.started_at, w.last_seen_at, w.resumed_at, w.fail_reason, w.watch_mode, s.last_ok_at, s.removed_at, b.blocked_at,
		s.quarantined_at, s.quarantine_kind, s.released_at, s.quarantine_since, s.closing_at, s.closing_seen_at, s.closing_confirmed_at FROM auth_aurora_watch w
		LEFT JOIN auth_aurora_home_status s ON s.node_id = $1
		LEFT JOIN auth_aurora_home_blocks b ON b.node_id = $1 WHERE w.id = 1`, node).
		Scan(&h.Started, &h.LastSeen, &h.Resumed, &fail, &mode, &h.LastOK, &h.Removed, &h.Blocked, &h.Quarantined, &kind, &h.Released, &h.QuarantineSince, &h.Closing, &h.ClosingSeen, &h.ClosingConfirm)
	if kind != nil {
		h.QuarantineKind = *kind
	}
	if fail != nil {
		h.FailReason = *fail
	}
	if mode != nil {
		h.WatchMode = *mode
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// 記録を始めた時刻が無い（表を作れていない）：今から数える（すぐ救済できる扱いにしない）
		h.Started = time.Now()
		err = nil
	}
	if err != nil {
		return h, err
	}
	// 自動の隔離が解けた時刻・止まっていた見回りが戻った時刻も数え始めにする（そのあいだは見えていなかった。オーナー決定 2026-12-21）
	h.ClockFrom = rescueClockFrom(h.Started, h.closingLastOK(), h.Removed, h.Blocked, h.Released, h.Resumed)
	if h.Quarantined != nil && h.Quarantined.After(h.ClockFrom) {
		h.ClockFrom = *h.Quarantined
	}
	return h, nil
}

// movedRescueState は、引っ越した人（home_state moved）を救済の条件で見るときの home_state。
// 元のホームをまとめて止めているなら、止めたホームが出した moved は数えず、ふつうのアカウントと同じ "ok"（止めた日から 7 日。
// オーナーの決定 2026-12-21。止めた鯖の言う「引っ越した」で救済の道を閉じさせない）。そうでなければ byTarget（引っ越し先が置かれているかで決める）。
func (h homeWatch) movedRescueState(homeState string, byTarget func() string) string {
	if homeState != "moved" {
		return homeState
	}
	if h.Blocked != nil {
		return "ok"
	}
	return byTarget()
}

// rescueAccountProblem はアカウントの側の条件（7.1）。救済できなければ理由（記号）を返す。
func rescueAccountProblem(provider string, isAdmin bool, status, homeState string) string {
	switch {
	case homeState == "rescued" || homeState == "superseded":
		return "rescued"
	case provider != "aurora":
		return "not_aurora"
	case isAdmin:
		return "admin"
	case status != "active":
		return "not_active"
	case homeState == "moved":
		return "moved"
	}
	return ""
}

// homeRescue は救済の条件で見た、入口のホーム 1 つ（Docs/AuroraLoginMultiHome.md 7.4）。
type homeRescue struct {
	Row     accountHome
	Watch   homeWatch
	Code    string // 空なら、そのホームは 7 日届いていない（救済の条件に当たる）
	Pending bool   // 待ちの行（まだ入ってきていない。そこから入れば本当に X に入れるものだけ数える。7.4・付録 A.8）
}

// rescueEval はアカウント 1 つの救済の条件（7.4）：入口になっているホーム全部に 7 日以上届いていないときだけ救済できる。
type rescueEval struct {
	Code  string    // 空なら救済できる
	Watch homeWatch // 文に使うホームの時刻（断ったホーム。入口が 0 なら外した時刻から数えたもの）
	Name  string    // 断ったホームの名前（ホームが 2 つ以上のとき、文の頭に出す）
	Homes []homeRescue
	None  bool // 入口が 0（両方が外した・管理者が外した）
}

// evalAccountRescue は救済の条件を見る。watchOf はホームの時刻（一覧では同じホームを何度も読まないように覚える）、
// movedState は引っ越した行（home_note = moved）を救済でどう見るか（moveTargets.rescueState）。
func evalAccountRescue(ctx context.Context, q rowsQuerier, userID uuid.UUID, provider string, isAdmin bool, status, accountState string, now time.Time,
	watchOf func(string) (homeWatch, error), movedState func() string) (rescueEval, error) {
	var e rescueEval
	if code := rescueAccountProblem(provider, isAdmin, status, accountState); code != "" {
		e.Code = code
		return e, nil
	}
	rows, err := loadAccountHomes(ctx, q, userID, false)
	if err != nil {
		return e, err
	}
	ent := entrances(rows)
	// 待ちの行のうち、入口に数えるもの（7.4・付録 A.8。H4）
	pend, err := countedPendingHomes(ctx, q, userID, rows)
	if err != nil {
		return e, err
	}
	pendingRefuses := func() error {
		for _, p := range pend {
			w, err := watchOf(p.Node)
			if err != nil {
				return err
			}
			hr := homeRescue{Row: accountHome{Node: p.Node, Sub: p.Sub, UserID: userID, Name: p.Name, State: "pending"}, Watch: w, Code: w.problem(now), Pending: true}
			e.Homes = append(e.Homes, hr)
			if hr.Code != "" && e.Code == "" {
				e.Code, e.Watch, e.Name = hr.Code, w, p.Name+"（待ち。まだ入ってきていない）"
			}
		}
		return nil
	}
	if len(ent) == 0 {
		// 入口が 0：すぐには開かず、いちばん遅く外した時刻から 7 日（見直し S-1）。見回りが止まっているあいだは断る
		e.None = true
		w, err := watchOf("")
		if err != nil {
			return e, err
		}
		w.ClockFrom = rescueClockFrom(w.Started, lastRemovedAt(rows), w.Resumed)
		e.Watch = w
		switch {
		case w.watchStale(now):
			e.Code = "watch_stale"
		case !w.ready(now):
			e.Code = "no_entrance_recent"
		}
		if e.Code == "" {
			err = pendingRefuses()
		}
		return e, err
	}
	for _, r := range ent {
		w, err := watchOf(r.Node)
		if err != nil {
			return e, err
		}
		hr := homeRescue{Row: r, Watch: w}
		if r.Note == "moved" && w.movedRescueState("moved", movedState) == "moved" {
			hr.Code = "moved"
		} else {
			hr.Code = w.problem(now)
		}
		e.Homes = append(e.Homes, hr)
		if hr.Code != "" && e.Code == "" {
			e.Code, e.Watch = hr.Code, w
			if len(ent) > 1 {
				e.Name = r.Name
			}
		}
	}
	if err := pendingRefuses(); err != nil {
		return e, err
	}
	if e.Code == "" && len(e.Homes) > 0 {
		e.Watch = e.Homes[0].Watch
	}
	return e, nil
}

// countedPending は救済の入口に数える待ちの行。
type countedPending struct {
	pendingHome
	Name string
}

// countedPendingHomes は待ちの行のうち、救済の入口に数えるもの（pendingCounts）。ログイン共有の相手の一覧が読めなければ、
// 置かれているかが分からないので、ほかの条件に当たるものを全部数える（切り替えないほうに倒す）。
func countedPendingHomes(ctx context.Context, q rowsQuerier, userID uuid.UUID, rows []accountHome) ([]countedPending, error) {
	pend, err := loadPendingHomes(ctx, q, userID)
	if err != nil || len(pend) == 0 {
		return nil, err
	}
	sq, ok := q.(singleRowQuerier)
	if !ok {
		sq = dbAuth
	}
	lp, lpErr := auroraLoginPeers(ctx)
	var out []countedPending
	for _, p := range pend {
		look := lp
		if lpErr != nil {
			look = loginPeers{Peers: []loginPeer{{NodeID: p.Node}}}
		}
		yes, err := pendingCounts(ctx, sq, look, userID, rows, p)
		if err != nil {
			return nil, err
		}
		if yes {
			out = append(out, countedPending{pendingHome: p, Name: nameOr(peerNameIn(lp, p.Node), formatNodeID(p.Node))})
		}
	}
	return out, nil
}

// text は断りの文（ホームが 2 つ以上なら、どのホームで断ったかを頭に出す）。
func (e rescueEval) text() string {
	t := rescueProblemText(e.Code, e.Watch)
	if e.Name != "" {
		return "ホーム「" + e.Name + "」：" + t + "（入口になっているホームの全部に届かないときだけ切り替えられます）"
	}
	return t
}

// rescueProblemText は理由の記号を管理者に見せる文にする。
func rescueProblemText(code string, h homeWatch) string {
	switch code {
	case "rescued":
		return "このアカウントは、もうふつうのアカウントに切り替えてあります。"
	case "not_aurora":
		return "ほかの鯖のアカウントではありません。"
	case "admin":
		return "管理者のアカウントは切り替えられません。"
	case "not_active":
		return "止めている・消したアカウントは切り替えられません（止めているなら、先に戻してください）。"
	case "moved":
		return "このアカウントは別の鯖に引っ越しました。引っ越し先の鯖がこの鯖のログイン共有の相手にいるあいだは（自動で隔離しているあいだも）、本人はそこから入れるので切り替えられません。"
	case "watch_stale":
		since := "記録がありません"
		if h.LastSeen != nil {
			since = h.LastSeen.In(jst).Format("2006-01-02 15:04") + " から"
		}
		if t := watchFailText(h.FailReason); t != "" {
			since += "・" + t
		}
		net := ""
		if watchNetEnabled() {
			net = watchNetRuleText
		}
		return fmt.Sprintf("この鯖は、いまホーム鯖を見張れていません（%s）。見張れないあいだに鯖A が動いていたかもしれないので、救済できません。"+
			"Aurora-Link（edge・core）が動いているか、この鯖が外とつながっているかを確かめてください。見張れるようになったら、その時刻から %d 日を数え直します。%s",
			since, int(rescueWait()/(24*time.Hour)), net)
	case "home_quarantined":
		return fmt.Sprintf("この鯖の Aurora-Link が、ホーム鯖を自動で隔離しています（%s から・%s）。自動の隔離のあいだは救済できず、日数も数えません。"+
			"隔離が解けた時刻か、管理者がつながりを消した・止めた時刻から %d 日を数えます。",
			h.quarantineShownAt().In(jst).Format("2006-01-02 15:04"), quarantineKindText(h.QuarantineKind), int(rescueWait()/(24*time.Hour)))
	case "no_entrance_recent":
		return fmt.Sprintf("このアカウントの入口のホームは、この鯖では全部外れています。いちばん遅く外してから %d 日たっていないので、まだ切り替えられません。%s 以降に切り替えられます"+
			"（本人が外したのを取り消したいときは、管理画面の［戻す］を使えます）。", int(rescueWait()/(24*time.Hour)), h.readyAt().In(jst).Format("2006-01-02 15:04"))
	case "home_recent":
		if h.Blocked != nil {
			// 止めているホーム鯖：止めた鯖を通る引っ越しは断るので（4.8）、「引っ越しを使えます」とは言わない
			return fmt.Sprintf("この鯖はホーム鯖をまとめて止めています。止めてから（数え始めが遅れたときはそこから）%d 日たっていないので、まだ切り替えられません。%s 以降に切り替えられます。",
				int(rescueWait()/(24*time.Hour)), h.readyAt().In(jst).Format("2006-01-02 15:04"))
		}
		closing := ""
		if h.Closing != nil {
			closing = fmt.Sprintf("ホーム鯖は %s に閉じると知らせてきています。閉じる日のあと一度も届かなければ、閉じる日から切り替えられます。", closingDateText(*h.Closing))
		}
		return fmt.Sprintf("ホーム鯖に届かなくなってから %d 日たっていません。%s 以降に切り替えられます（ホーム鯖が動いているあいだは、本人が引っ越しを使えます）。%s",
			int(rescueWait()/(24*time.Hour)), h.readyAt().In(jst).Format("2006-01-02 15:04"), closing)
	}
	return "切り替えられません。"
}

var jst = time.FixedZone("JST", 9*60*60)

// quarantineKindText は自動の隔離のきっかけ（edge の store.Peer.QuarantineKind）を管理者に見せる文にする。
func quarantineKindText(kind string) string {
	switch kind {
	case "report":
		return "ほかの鯖からの隔離の知らせ"
	case "isolating":
		return "相手が孤立すると知らせてきた"
	case "":
		return "きっかけは不明"
	}
	return "相手のふるまいの点数（" + kind + "）"
}

// rescuedDisplayName は救済したアカウントの表示名（7.3・8 章の 12）：「@」から後ろを落とす。
// 残った「@」「＠」は「_」に。表示名の決まり（usernameProblem）に合わなければユーザー名にする。
func rescuedDisplayName(old, loginID string) string {
	name, _, _ := strings.Cut(old, "@")
	name, _, _ = strings.Cut(name, "＠")
	name = stripEmojiSelectors(strings.NewReplacer("@", "_", "＠", "_").Replace(name))
	if usernameProblem(name) != "" {
		return loginID
	}
	return name
}

// syncProfileName は profile-service の表示名を替える（内部 API。救済と、あとで付け替えでも使う）。
func syncProfileName(ctx context.Context, userID uuid.UUID, name string) error {
	if idServer() {
		return nil // ID 鯖には profile-service が無い
	}
	payload, _ := json.Marshal(map[string]string{"username": name})
	return callInternal(ctx, http.MethodPut, fmt.Sprintf("%s/internal/users/%s/username", profileServiceURL, userID), payload)
}

var errRescueConflict = errors.New("rescue: account changed")

// rescueRefusal は救済を断る理由（API の 400・403）。
type rescueRefusal struct {
	status int
	msg    string
}

func (e *rescueRefusal) Error() string { return e.msg }

// rescueResult は切り替えたあとの値。
type rescueResult struct {
	homeNode    string
	oldUsername string
	newUsername string
	revoked     []revokedSession // トランザクションの中で消したセッション（COMMIT のあと、アクセストークンをブロックリストへ）
}

// loginIDTaken は新しいユーザー名がもう使われているか（ローカルのアカウントと、消したアカウントの名前）。
func loginIDTaken(ctx context.Context, q singleRowQuerier, loginID string) (bool, error) {
	var taken bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE provider = 'local' AND email = $1)
		OR EXISTS (SELECT 1 FROM auth_retired_login_ids WHERE login_id = $1)`, loginID).Scan(&taken)
	return taken, err
}

const loginIDTakenMsg = "このユーザー名はもう使われています。別の名前にしてください。"

// rescueAccount は 1 つのトランザクションで切り替える（7.3）。users の列は変えず、行の値を UPDATE する。
func rescueAccount(ctx context.Context, userID, adminID uuid.UUID, loginID, hash, note string, now time.Time) (rescueResult, error) {
	var r rescueResult
	targets := loadMoveTargets(ctx) // 引っ越した人の救済の条件（トランザクションの外で、edge の一覧を読む）
	tx, err := dbAuth.Begin(ctx)
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// 「まとめて止める・やめる」と順に並べる（止めた行を読んだあとに、やめる操作が割り込まないように。見直し L-1）
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", homeBlocksLock); err != nil {
		return r, err
	}
	var (
		provider, status, homeState, providerID string
		username                                *string
		isAdmin                                 bool
	)
	err = tx.QueryRow(ctx, `SELECT u.provider, COALESCE(u.is_admin, FALSE), u.status, u.username, COALESCE(u.provider_id, ''), a.home_state
		FROM auth_aurora_accounts a JOIN users u ON u.id = a.user_id WHERE a.user_id = $1 FOR UPDATE OF u, a`, userID).
		Scan(&provider, &isAdmin, &status, &username, &providerID, &homeState)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, &rescueRefusal{http.StatusNotFound, "見つかりません。"}
	}
	if err != nil {
		return r, err
	}
	// ホームの行も取る（ログイン・外す・付け替えと同時でも、見た行のまま切り替える）
	if _, err := tx.Exec(ctx, "SELECT 1 FROM auth_aurora_account_homes WHERE user_id = $1 FOR UPDATE", userID); err != nil {
		return r, err
	}
	ev, err := evalAccountRescue(ctx, tx, userID, provider, isAdmin, status, homeState, now,
		func(n string) (homeWatch, error) { return loadHomeWatch(ctx, tx, n) },
		func() string { return targets.rescueState("moved", movedToOf(ctx, tx, userID)) })
	if err != nil {
		return r, err
	}
	if ev.Code != "" {
		return r, &rescueRefusal{http.StatusForbidden, ev.text()}
	}
	disp, ok, err := displayHomeOf(ctx, tx, userID)
	if err != nil {
		return r, err
	}
	var homeUser uuid.UUID
	if ok {
		r.homeNode, homeUser = disp.Node, disp.Sub
	}
	if username != nil {
		r.oldUsername = *username
	}
	r.newUsername = rescuedDisplayName(r.oldUsername, loginID)

	if taken, err := loginIDTaken(ctx, tx, loginID); err != nil {
		return r, err
	} else if taken {
		return r, &rescueRefusal{http.StatusBadRequest, loginIDTakenMsg}
	}
	// is_admin は触らない（条件で FALSE を確かめる）。id・status・created_at もそのまま（作品・チームは id を指す）
	tag, err := tx.Exec(ctx, `UPDATE users SET provider = 'local', email = $2, provider_id = NULL, password_hash = $3, username = $4
		WHERE id = $1 AND provider = 'aurora' AND is_admin = FALSE AND status = 'active'`, userID, loginID, hash, r.newUsername)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return r, &rescueRefusal{http.StatusBadRequest, loginIDTakenMsg}
		}
		return r, err
	}
	if tag.RowsAffected() != 1 {
		return r, errRescueConflict
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_password_state (user_id, must_change, changed_at) VALUES ($1, TRUE, now())
		ON CONFLICT (user_id) DO UPDATE SET must_change = TRUE, changed_at = now()`, userID); err != nil {
		return r, err
	}
	// ホームの行は消さない：主キー (home_node_id, home_user_id) が残るので、鯖A・鯖C が戻っても同じ人の新しいアカウントは作られない（T1-1）
	if _, err := tx.Exec(ctx, "UPDATE auth_aurora_accounts SET home_state = 'rescued' WHERE user_id = $1", userID); err != nil {
		return r, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO auth_aurora_rescues (user_id, home_node_id, home_user_id, old_provider_id, old_username, login_id, admin_id, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, userID, r.homeNode, homeUser, providerID, r.oldUsername, loginID, adminID, note); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return r, errRescueConflict
		}
		return r, err
	}
	// ログインは全部、同じトランザクションで消す（COMMIT のあとに管理者の接続が切れても、古いセッションが残らないように）。
	// 共通ログインのログインは、行を FOR SHARE で読んでからセッションを作る（issueTokens）ので、ここより前に作られたものは必ずここで消える
	if r.revoked, err = deleteSessions(ctx, tx, "user_id = $1", userID); err != nil {
		return r, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM auth_aurora_sessions WHERE user_id = $1", userID); err != nil {
		return r, err
	}
	return r, tx.Commit(ctx)
}

// finishRescue は COMMIT のあとの後始末：消したセッションのアクセストークンを使えなくし、プロフィールの表示名を替え、記録を書く。
// 管理者の接続が切れても止まらないよう、呼び出し側はリクエストの ctx でなく、独立した ctx を渡す。プロフィールを替えられたら true。
func finishRescue(ctx context.Context, id, adminID uuid.UUID, loginID string, r rescueResult) bool {
	for _, s := range r.revoked {
		blocklistSession(ctx, s.id, s.jti, s.exp)
	}
	profileSynced := true
	if err := syncProfileName(ctx, id, r.newUsername); err != nil {
		profileSynced = false
		log.Printf("ERROR: aurora rescue: profile name of %s: %v", id, err)
	} else if _, err := dbAuth.Exec(ctx, "UPDATE auth_aurora_rescues SET profile_synced = TRUE WHERE user_id = $1", id); err != nil {
		log.Printf("WARN: aurora rescue: profile_synced of %s: %v", id, err)
	}
	clearLoginFailures(ctx, loginID)
	auroraAudit(ctx, "account_rescued", r.homeNode, &id, "login_id "+loginID+" by "+adminID.String())
	log.Printf("WARN: admin %s rescued aurora account %s (home %s) as local login id %s and issued a temporary password", adminID, id, r.homeNode, loginID)
	return profileSynced
}

// adminAuroraRescueHandler: POST /api/auth/admin/aurora/accounts/:id/rescue
// {login_id, note, confirm_name, admin_password, admin_code} → 200 {temp_password, login_id, username}
func adminAuroraRescueHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	// 仮パスワードを返すので、どこにも控えさせない
	c.Header("Cache-Control", "no-store")
	var req struct {
		LoginID       string `json:"login_id"`
		Note          string `json:"note"`
		ConfirmName   string `json:"confirm_name"`
		AdminPassword string `json:"admin_password"`
		AdminCode     string `json:"admin_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力の形式が正しくありません。"})
		return
	}
	id, _, _, ok := auroraAccountOf(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	loginID := normalizeLoginID(req.LoginID)
	if msg := loginIDProblem(loginID, false); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	note := strings.TrimSpace(cleanDisplayText(req.Note, 500))
	if note == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "本人と確かめた方法をメモに書いてください（秘密は書かないでください）。"})
		return
	}
	// 先に条件を見る（満たさなければ、管理者のパスワードを打たせる前に断る）
	var (
		provider, status, homeState string
		username                    *string
		isAdmin                     bool
	)
	if err := dbAuth.QueryRow(ctx, `SELECT u.provider, COALESCE(u.is_admin, FALSE), u.status, u.username, a.home_state
		FROM auth_aurora_accounts a JOIN users u ON u.id = a.user_id WHERE a.user_id = $1`, id).
		Scan(&provider, &isAdmin, &status, &username, &homeState); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			c.JSON(http.StatusNotFound, gin.H{"error": "見つかりません。"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	ev, err := evalAccountRescue(ctx, dbAuth, id, provider, isAdmin, status, homeState, time.Now(),
		func(n string) (homeWatch, error) { return loadHomeWatch(ctx, dbAuth, n) },
		func() string { return loadMoveTargets(ctx).rescueState("moved", movedToOf(ctx, dbAuth, id)) })
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if ev.Code != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": ev.text()})
		return
	}
	if username == nil || strings.TrimSpace(req.ConfirmName) != *username {
		c.JSON(http.StatusBadRequest, gin.H{"error": "確かめのため、このアカウントの表示名をそのまま打ってください。"})
		return
	}
	// 使われている名前も、管理者のパスワードを打たせる前に断る（トランザクションの中でも、もう一度見る）
	if taken, err := loginIDTaken(ctx, dbAuth, loginID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	} else if taken {
		c.JSON(http.StatusBadRequest, gin.H{"error": loginIDTakenMsg})
		return
	}
	adminID := c.MustGet("userUUID").(uuid.UUID)
	if !reauthenticate(c, adminID, req.AdminPassword, req.AdminCode) {
		return
	}
	temp, err := newTempPassword()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(temp), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	r, err := rescueAccount(ctx, id, adminID, loginID, string(hashed), note, time.Now())
	if err != nil {
		var rr *rescueRefusal
		switch {
		case errors.As(err, &rr):
			c.JSON(rr.status, gin.H{"error": rr.msg})
		case errors.Is(err, errRescueConflict):
			c.JSON(http.StatusConflict, gin.H{"error": "ほかの管理者が同時にこのアカウントを替えました。画面を読み込み直してください。"})
		default:
			log.Printf("ERROR: aurora rescue %s: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		}
		return
	}
	// COMMIT のあと：管理者の画面が閉じても（接続が切れても）後始末を途中で止めない
	bg, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	profileSynced := finishRescue(bg, id, adminID, loginID, r)
	resp := gin.H{"temp_password": temp, "login_id": loginID, "username": r.newUsername}
	if !profileSynced {
		resp["warning"] = "プロフィールの表示名を替えられませんでした。本人がプロフィールの画面で直せます。"
	}
	c.JSON(http.StatusOK, resp)
}

// adminAuroraWatchRestartHandler: POST /api/auth/admin/aurora/watch/restart {node_id, admin_password, admin_code}
// edge のノード ID が変わって見張りが止まっている（new_edge）ときに、管理者が「今の edge のノード ID で見張りを始め直す」
// （PR #59 見直しのあとで 1。オーナー決定 2026-12-26）。ただ 1 つの相手（ID 鯖＝ホーム）が落ちたまま edge のデータも失うと、
// 交わし直す相手がいないので、握手で解けるのを待つと救済がずっと開かない。そのための手の道。
// edge_self を今の self にし、戻った時刻（resumed_at）を押した時刻にする。すぐ一度見回るので、相手 0 ならインターネットで見張り、
// 一覧に無いホーム鯖の removed_at も押した時刻になる（数え始めは管理者が決めたこと）。node_id は画面に出した今の self
// （読み込んだあとで edge が替わっていたら断る）。救済と同じく管理者の打ち直し（パスワード・2 段階認証）を求める。
func adminAuroraWatchRestartHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	var req struct {
		NodeID        string `json:"node_id"`
		AdminPassword string `json:"admin_password"`
		AdminCode     string `json:"admin_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !nodeIDRe.MatchString(req.NodeID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "入力の形式が正しくありません。"})
		return
	}
	ctx := c.Request.Context()
	var fail *string
	if err := dbAuth.QueryRow(ctx, "SELECT fail_reason FROM auth_aurora_watch WHERE id = 1").Scan(&fail); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if fail == nil || *fail != "new_edge" {
		c.JSON(http.StatusConflict, gin.H{"error": "見張りは edge のノード ID が変わったことでは止まっていません。読み込み直してください。"})
		return
	}
	lp, err := auroraLoginPeers(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Aurora-Link（edge・core）に届きません。"})
		return
	}
	if lp.Self != req.NodeID {
		c.JSON(http.StatusConflict, gin.H{"error": "edge のノード ID が画面に出したものと違います。読み込み直してください。"})
		return
	}
	admin := c.MustGet("userUUID").(uuid.UUID)
	if !reauthenticate(c, admin, req.AdminPassword, req.AdminCode) {
		return
	}
	tag, err := dbAuth.Exec(ctx, `UPDATE auth_aurora_watch SET edge_self = $1, resumed_at = now(), fail_reason = NULL
		WHERE id = 1 AND fail_reason = 'new_edge'`, lp.Self)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "見張りはもう始まっています。読み込み直してください。"})
		return
	}
	auroraAudit(ctx, "watch_restarted", lp.Self, nil, "by "+admin.String())
	log.Printf("WARN: aurora watch homes: restarted by admin %s with the edge node ID %s", admin, lp.Self)
	// すぐ一度見回る（失敗しても始め直しは済んでいる。次の見回りで続ける）
	if err := observeAuroraHomes(ctx, lp); err != nil {
		code := watchFailReason(err)
		_, _ = dbAuth.Exec(ctx, "UPDATE auth_aurora_watch SET fail_reason = $1 WHERE id = 1", code)
		c.JSON(http.StatusOK, gin.H{"watching": false, "watch_fail_reason": watchFailText(code)})
		return
	}
	var mode *string
	_ = dbAuth.QueryRow(ctx, "SELECT watch_mode FROM auth_aurora_watch WHERE id = 1").Scan(&mode)
	out := gin.H{"watching": true}
	if mode != nil {
		out["watch_mode"] = *mode
	}
	c.JSON(http.StatusOK, out)
}

// watchNewEdgeInfo は、見張りが new_edge で止まっているとき、画面に出す今と前の edge のノード ID（止まっていなければ nil）。
func watchNewEdgeInfo(ctx context.Context) gin.H {
	var fail, prev *string
	if err := dbAuth.QueryRow(ctx, "SELECT fail_reason, edge_self FROM auth_aurora_watch WHERE id = 1").Scan(&fail, &prev); err != nil ||
		fail == nil || *fail != "new_edge" {
		return nil
	}
	out := gin.H{}
	if prev != nil {
		out["prev"] = *prev
	}
	if lp, err := auroraLoginPeers(ctx); err == nil {
		out["self"] = lp.Self
	}
	return out
}
