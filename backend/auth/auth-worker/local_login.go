package main

// 作品鯖で、ふつうのログイン・登録を止める（Docs/AuroraLoginIdServer.md 1.2。段階 I1）。
//
// - LOCAL_LOGIN_MODE=all（既定。今のまま）／admin_only。
//   admin_only では、一般ユーザーのセッションを出す口（login・login/mfa・refresh・register・Google）を全部止める。
//   通すのは管理者（is_admin = TRUE）と、救済した人（auth_aurora_accounts.home_state = 'rescued'。10 章の D-1）。
//   共通ログイン（/api/auth/aurora/*）は今のまま。
// - 守りは画面ではなくここ（auth-service）で断る。セッションを作る共通の関数（respondWithLogin）でも断り、口ごとの断りはその上の守り。
// - AURORA_LOGIN_DEFAULT_HOME：ID 鯖のノード ID。ログイン画面で ID 鯖を最初から選び、作品鯖の上限（1.7）を既定のホームに掛けない。
// - ADMIN_REGISTRATION_DISABLED=true：管理者コードの登録も止める（11 章の L-2-3）。secret-check も ADMIN_REGISTRATION_CODE を求めない。

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"

	"github.com/google/uuid"
)

const (
	localLoginAll       = "all"
	localLoginAdminOnly = "admin_only"
)

// adminOnlyMsg は admin_only の鯖で、一般ユーザーのログインを断るときの文。
const adminOnlyMsg = "この鯖は ID 鯖でログインします。「ID 鯖でログイン」から入ってください。"

// localLoginMode は LOCAL_LOGIN_MODE の値（all か admin_only）。知らない値は WARN を出して admin_only に倒す
// （書き間違えたときに、一般ユーザーのログインが開いたままにならないように）。
func localLoginMode() string {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("LOCAL_LOGIN_MODE")))
	switch v {
	case "", localLoginAll:
		return localLoginAll
	case localLoginAdminOnly:
		return localLoginAdminOnly
	default:
		warnBadLoginModeOnce(v)
		return localLoginAdminOnly
	}
}

var warnedBadLoginMode sync.Once

func warnBadLoginModeOnce(v string) {
	warnedBadLoginMode.Do(func() { log.Printf("WARN: unknown LOCAL_LOGIN_MODE %q; treating it as admin_only", v) })
}

// adminOnlyMode は一般ユーザーのふつうのログインを止めているか。
func adminOnlyMode() bool { return localLoginMode() == localLoginAdminOnly }

// auroraDefaultHome は AURORA_LOGIN_DEFAULT_HOME（ID 鯖のノード ID。無ければ空）。
func auroraDefaultHome() string {
	return strings.TrimSpace(os.Getenv("AURORA_LOGIN_DEFAULT_HOME"))
}

// isDefaultHome は home が既定のホーム（ID 鯖）か。
func isDefaultHome(home string) bool {
	d := auroraDefaultHome()
	return d != "" && home == d
}

// adminRegistrationDisabled は管理者コードの登録も止めているか（ADMIN_REGISTRATION_DISABLED=true）。
func adminRegistrationDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ADMIN_REGISTRATION_DISABLED")), "true")
}

// localSessionAllowed は、ふつうのログイン（共通ログインではないセッション）をこの人に出してよいか。
// all なら常に true。admin_only なら管理者と救済した人だけ。
func localSessionAllowed(ctx context.Context, q singleRowQuerier, userID uuid.UUID, isAdmin bool) (bool, error) {
	if !adminOnlyMode() || isAdmin {
		return true, nil
	}
	var rescued bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_aurora_accounts WHERE user_id = $1 AND home_state = 'rescued')`, userID).Scan(&rescued)
	if err != nil {
		return false, err
	}
	return rescued, nil
}

// adminOnlyRevokeWhere は、admin_only で通さない人（管理者でも救済した人でもないローカル・Google の人）のセッションの条件。
const adminOnlyRevokeWhere = `user_id IN (SELECT u.id FROM users u
	WHERE u.provider IN ('local', 'google') AND NOT COALESCE(u.is_admin, FALSE)
	  AND NOT EXISTS (SELECT 1 FROM auth_aurora_accounts a WHERE a.user_id = u.id AND a.home_state = 'rescued'))`

// revokeAdminOnlySessions は、admin_only に切り替えたときに、通さない人のセッションを全部消す
// （出したアクセストークンもブロックリストへ）。起動のたびに呼ぶ（もう消してあれば何もしない）。
func revokeAdminOnlySessions(ctx context.Context) {
	if !adminOnlyMode() {
		return
	}
	n, err := revokeSessions(ctx, adminOnlyRevokeWhere)
	if err != nil {
		log.Printf("ERROR: LOCAL_LOGIN_MODE=admin_only: could not revoke general users' sessions: %v", err)
		return
	}
	if n > 0 {
		log.Printf("INFO: LOCAL_LOGIN_MODE=admin_only: revoked %d session(s) of general local/Google users", n)
	}
}
