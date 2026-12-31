package main

// ID 鯖のログイン画面へ飛んで戻る形（Docs/AuroraLoginIdServer.md 1.5。オーナーの決め直し 2026-12-31）。
//
// 作品鯖（鯖B）で「ログイン」を押すと、ID 鯖（鯖A）のふつうのログイン画面へ移り、ログインすると作品鯖の元のページへ戻る。
// コードの打ち込みと「許可する」の画面は出さない。コードが防いでいたなりすまし（Docs/AuroraLogin.md 6.1）は、
// 認可コードの流れ（state・PKCE に当たるもの）と同じ形で防ぐ：
//
//  1. 鯖B は要求を作るとき、行きの値（handle、32 バイトの乱数）の redirectHandleHash だけを鯖A へトンネルで送る
//     （今の POST login/requests の code_hash。形は変えないので、edge・core は今のまま）。要求を始めたブラウザーには
//     今までどおり Cookie（atm_aurora_login）を渡し、handle は ID 鯖の URL のフラグメント（#h=）に載せる。
//  2. ID 鯖の画面はフラグメントを読み、ログインしている人の JWT と一緒に POST /api/auth/aurora/continue {h} を送る。
//     ID 鯖は要求を引き、ログイン共有がオンの相手（招待・有効・未隔離。止めた相手は edge が出さない）で、管理者でない
//     本人のときだけ、許可を書き、証明に署名する。証明には、そのとき作った戻りの値（ret、32 バイトの乱数）の SHA-256 を入れる。
//  3. ID 鯖は戻り先を、トンネルで相手から聞いた相手の画面のオリジン（login/key の web_origin）＋ 決まったパスだけにする
//     （ブラウザーから来た戻り先は使わない）。ret はそのフラグメント（#r=）に載せて返す。
//  4. 鯖B の画面は POST /api/auth/aurora/finish {r} を送る。鯖B は Cookie の要求の証明を鯖A から受け取り、証明の ret が
//     returnHash(r) と合うときだけログインを出す。
//
// 攻撃者が始めた要求の URL を他人に踏ませても、戻りの値は他人のブラウザーに届き、攻撃者の Cookie と組にならない（入れない）。
// 攻撃者が自分で許可した戻りの値を他人に踏ませても、他人のブラウザーには攻撃者の Cookie が無い（入らせられない）。
// 行きの値と戻りの値はどちらも 1 回きり（要求は 1 回だけ決まり、証明は 1 回だけ渡す）・10 分まで・その要求と相手の鯖に結び付く。
// コードの形の要求とは、ハッシュの頭を変えて分けている（打ち込んだコードで飛んで戻る形の要求は引けず、逆もできない）。

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
)

// continueHandler: POST /api/auth/aurora/continue {h}（ID 鯖。JWT）→ 200 {return_url, name}
func continueHandler(c *gin.Context) {
	ctx := c.Request.Context()
	// 自動の許可は ID 鯖だけ（オーナーが決めたのは ID 鯖での自動の許可。ふつうの鯖どうしは今までどおりコードと「許可する」）。
	// edge も ID 鯖だけが login_redirect を名乗るので、作品鯖はふつうの鯖をこの形に飛ばさない（AURORA_LOGIN_REDIRECT）
	if !idServer() {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖では、この形のログインは使えません。作品鯖で、もう一度ログインを押してください。"})
		return
	}
	var req struct {
		H string `json:"h"`
		// Check は、許可を書かずに行きの値がまだ生きているかだけを答える（画面が「ログイン画面を必ず出す」ためにログアウトする前。
		// 他人のリンクだけでログアウトさせられないように）
		Check bool `json:"check"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !handleRe.MatchString(req.H) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "作品鯖からのログインの値が正しくありません。作品鯖で、もう一度ログインを押してください。"})
		return
	}
	if req.Check {
		_, found, err := peekRedirect(ctx, req.H)
		switch {
		case err != nil:
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
		case !found:
			c.JSON(http.StatusNotFound, gin.H{"error": redirectGoneText})
		default:
			c.JSON(http.StatusOK, gin.H{"live": true})
		}
		return
	}
	userID := c.MustGet("userUUID").(uuid.UUID)
	t, ok := lookupRedirect(c, userID, req.H)
	if !ok {
		return
	}
	// 戻り先は、トンネルで相手から聞いた相手の画面のオリジンだけ（ブラウザーから来た値は使わない）
	origin := peerWebOrigin(ctx, t.req.Peer)
	if origin == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "作品鯖の URL が分からないため、戻れません。しばらくしてからお試しください。"})
		return
	}
	back := func(status int, msg string, extra gin.H) {
		out := gin.H{"error": msg, "back_url": origin + "/"}
		for k, v := range extra {
			out[k] = v
		}
		c.JSON(status, out)
	}
	if block, _, partner := oldPeerCheck(ctx, userID, t.peer); block {
		back(http.StatusForbidden, oldPeerBlockText(partner), gin.H{"old_version": true})
		return
	}
	var displayName string
	var isAdmin bool
	var status string
	if err := dbAuth.QueryRow(ctx, "SELECT COALESCE(username, ''), COALESCE(is_admin, FALSE), status FROM users WHERE id = $1", userID).
		Scan(&displayName, &isAdmin, &status); err != nil || homeEligible(isAdmin, status) != "" {
		back(http.StatusForbidden, "このアカウントでは、ほかの鯖に入れません。", nil)
		return
	}
	ret, err := randomURLToken(32)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
		return
	}
	t.ret = returnHash(ret)
	gid, err := grantAndApprove(ctx, userID, displayName, t)
	if err != nil {
		if errors.Is(err, errAReqDecided) {
			back(http.StatusConflict, "このログインは、もう終わっています。作品鯖で、もう一度ログインを押してください。", nil)
			return
		}
		log.Printf("ERROR: aurora continue: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return
	}
	redisClient.Del(ctx, aCodeKey(t.req.CodeHash))
	auroraAudit(ctx, "approved", t.req.Peer, &userID, "grant "+gid.String()+" redirect")
	c.JSON(http.StatusOK, gin.H{"return_url": origin + auroraReturnPath + "#r=" + ret, "name": t.peer.Name})
}

// lookupRedirect は行きの値から要求を引き、この人が自動で許可してよいかを確かめる。ok=false ならレスポンスを書き終えている。
// 決まりは lookupApprove と同じ（管理者・止めたアカウント・ほかの鯖のアカウント・引っ越したあと・バックアップ・ログイン共有が
// いま使える相手）。行きの値は 256 ビットなので、コードの間違いとしては数えない（作品鯖で押し直した古い URL で締め出さない）。
func lookupRedirect(c *gin.Context, userID uuid.UUID, handle string) (approveTarget, bool) {
	ctx := c.Request.Context()
	var t approveTarget
	if !aurora.homeCapable() {
		c.JSON(http.StatusForbidden, gin.H{"error": "この鯖では、ほかの鯖へのログインは使えません。"})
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
		c.JSON(http.StatusForbidden, gin.H{"error": "管理者のアカウントでは、ほかの鯖に入れません。ふつうのアカウントでログインし直してください。", "admin": true})
		return t, false
	case "disabled":
		c.JSON(http.StatusForbidden, gin.H{"error": "このアカウントは使えません。"})
		return t, false
	}
	if !userIsHomeAccount(ctx, userID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "ほかの鯖のアカウントで入っているときは、ほかの鯖に入れません。"})
		return t, false
	}
	// 仮パスワードのままの人には許可を出さない（画面はパスワードの設定へ移し、終わったら続きへ戻る）
	if mustChangePassword(ctx, userID) {
		c.JSON(http.StatusForbidden, gin.H{"error": mustChangeText, "must_change_password": true})
		return t, false
	}
	if st, err := loadMoveOut(ctx, dbAuth, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return t, false
	} else if st.MovedTo != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": movedAwayText(st), "moved": true})
		return t, false
	}
	self, err := auroraLoginPeers(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Aurora-Link に届きません。しばらくしてからお試しください。"})
		return t, false
	}
	if !requireCurrentBackup(c, self.Self) {
		return t, false
	}
	req, found, err := peekRedirect(ctx, handle)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "いまは受け付けられません。しばらくしてからお試しください。"})
		return t, false
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": redirectGoneText})
		return t, false
	}
	p, ok := self.find(req.Peer)
	if !ok {
		// こちらがログイン共有をオフにした・止めた・隔離した・つながりを外した
		c.JSON(http.StatusForbidden, gin.H{"error": "その作品鯖とのログイン共有は、いまは使えません。"})
		return t, false
	}
	t.req, t.peer, t.self = req, p, self
	return t, true
}

// redirectGoneText は、行きの値が期限切れ・使用済み・でたらめのときの文。
const redirectGoneText = "このログインは期限が切れたか、もう使われています。作品鯖で、もう一度ログインを押してください。"

// peekRedirect は行きの値から、まだ決まっていない飛んで戻る形の要求を引く（許可は書かない）。
// 無い・期限切れ・決まった・引っ越しなどの要求・ハッシュが合わないときは found=false。Redis に届かなければ err。
func peekRedirect(ctx context.Context, handle string) (aReq, bool, error) {
	data, err := redisClient.Get(ctx, aCodeKey(redirectHandleHash(handle))).Bytes()
	if errors.Is(err, redis.Nil) {
		return aReq{}, false, nil
	}
	if err != nil {
		return aReq{}, false, err
	}
	var ref struct {
		Peer string `json:"peer"`
		RID  string `json:"rid"`
	}
	if json.Unmarshal(data, &ref) != nil {
		return aReq{}, false, nil
	}
	req, found, err := loadAReq(ctx, ref.Peer, ref.RID)
	if err != nil {
		return aReq{}, false, err
	}
	// 引っ越し・ホームを増やす要求は、飛んで戻る形では決めない（今までどおりコードと確かめ直しで）
	if !found || time.Now().Unix() >= req.Exp || req.Purpose != "" || req.CodeHash != redirectHandleHash(handle) || req.State != "pending" {
		return aReq{}, false, nil
	}
	return req, true, nil
}
