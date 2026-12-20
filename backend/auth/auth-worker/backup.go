package main

// 鍵とデータのバックアップの記録（Docs/AuroraLoginMove.md 3.6・3.7）。
// backup.sh・restore.sh --check が site_backups に行を書き、auth-service は読むだけ（表は auth-worker が作る）。
//   - GET /api/auth/admin/backup（管理者だけ）：最後のバックアップ・最後に確かめた日・知らせ
//   - 今の鍵（ノード ID と login_kid）の入ったバックアップが 1 つも無ければ、ほかの鯖へのログインを許可しない（3.7）

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

// backupSchemaSQL は site_backups（kind：backup は backup.sh、check は restore.sh --check）。
const backupSchemaSQL = `
CREATE TABLE IF NOT EXISTS site_backups (
    id          BIGSERIAL PRIMARY KEY,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind        TEXT NOT NULL DEFAULT 'backup',
    node_id     TEXT NOT NULL DEFAULT '',
    login_kid   TEXT NOT NULL DEFAULT '',
    scope       TEXT NOT NULL DEFAULT 'keys',
    bytes       BIGINT NOT NULL DEFAULT 0,
    git_commit  TEXT NOT NULL DEFAULT '',
    file        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS site_backups_kind_at_idx ON site_backups (kind, at);
`

// backupDays は知らせの日数（BACKUP_WARN_DAYS・BACKUP_ALERT_DAYS・BACKUP_CHECK_DAYS）。
func backupDays() (warn, alert, check int) {
	warn = int(envInt("BACKUP_WARN_DAYS", 2))
	alert = int(envInt("BACKUP_ALERT_DAYS", 7))
	check = int(envInt("BACKUP_CHECK_DAYS", 90))
	if alert < warn {
		alert = warn
	}
	return
}

// backupRow は site_backups の 1 行（要るところだけ）。
type backupRow struct {
	At     time.Time
	NodeID string
	Kid    string
	Scope  string
	Bytes  int64
	File   string
}

func lastBackup(ctx context.Context, kind string) (*backupRow, error) {
	var r backupRow
	err := dbAuth.QueryRow(ctx, `SELECT at, node_id, login_kid, scope, bytes, file FROM site_backups
		WHERE kind = $1 ORDER BY at DESC, id DESC LIMIT 1`, kind).Scan(&r.At, &r.NodeID, &r.Kid, &r.Scope, &r.Bytes, &r.File)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// hasCurrentBackup は今の鍵（ノード ID と login_kid の両方）の入ったバックアップがあるか。
func hasCurrentBackup(ctx context.Context, nodeID, kid string) (bool, error) {
	var ok bool
	err := dbAuth.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM site_backups WHERE kind = 'backup' AND node_id = $1 AND login_kid = $2)`,
		nodeID, kid).Scan(&ok)
	return ok, err
}

// backupNotice は管理画面の知らせ 1 つ。Level は warn（黄）か alert（赤）。
type backupNotice struct {
	Code  string `json:"code"` // none・key_changed・old・no_check
	Level string `json:"level"`
	Days  int    `json:"days,omitempty"`
}

// backupState は GET /api/auth/admin/backup の中身。
type backupState struct {
	Home          bool           `json:"home"` // この鯖がホーム鯖になれる（ログインを許可できる）
	NodeID        string         `json:"node_id,omitempty"`
	Kid           string         `json:"kid,omitempty"`
	LastAt        *int64         `json:"last_at"`
	LastScope     string         `json:"last_scope,omitempty"`
	LastBytes     int64          `json:"last_bytes,omitempty"`
	LastFile      string         `json:"last_file,omitempty"`
	LastNodeIDOK  *bool          `json:"last_node_id_ok"` // 分からない（Aurora-Link を使っていない・届かない）なら null
	LastKidOK     *bool          `json:"last_kid_ok"`
	CurrentOK     *bool          `json:"current_ok"` // 今の鍵の入ったバックアップがある（3.7 の条件）
	LastCheckAt   *int64         `json:"last_check_at"`
	Warn          string         `json:"warn"` // ""・warn・alert（いちばん強い知らせ）
	Notices       []backupNotice `json:"notices"`
	WarnDays      int            `json:"warn_days"`
	AlertDays     int            `json:"alert_days"`
	CheckDays     int            `json:"check_days"`
	BlocksApprove bool           `json:"blocks_approve"` // いま、ほかの鯖へのログインの許可が止まっている
}

// computeBackupState は記録と今の鍵から状態と知らせを作る（nodeID・kid が空なら鍵は比べない）。
func computeBackupState(last, check *backupRow, currentOK *bool, nodeID, kid string, home bool, now time.Time) backupState {
	warnD, alertD, checkD := backupDays()
	st := backupState{Home: home, NodeID: nodeID, Kid: kid, CurrentOK: currentOK, WarnDays: warnD, AlertDays: alertD, CheckDays: checkD,
		Notices: []backupNotice{}}
	add := func(code, level string, days int) {
		st.Notices = append(st.Notices, backupNotice{Code: code, Level: level, Days: days})
		if level == "alert" || st.Warn == "" {
			st.Warn = level
		}
	}
	if check != nil {
		t := check.At.Unix()
		st.LastCheckAt = &t
	}
	if last == nil {
		add("none", "alert", 0)
		st.BlocksApprove = home
		return st
	}
	t := last.At.Unix()
	st.LastAt, st.LastScope, st.LastBytes, st.LastFile = &t, last.Scope, last.Bytes, last.File
	if nodeID != "" {
		ok := last.NodeID == nodeID
		st.LastNodeIDOK = &ok
	}
	if kid != "" {
		ok := last.Kid == kid
		st.LastKidOK = &ok
	}
	if home && currentOK != nil && !*currentOK {
		add("key_changed", "alert", 0)
		st.BlocksApprove = true
	}
	days := int(now.Sub(last.At) / (24 * time.Hour))
	switch {
	case days >= alertD:
		add("old", "alert", days)
	case days >= warnD:
		add("old", "warn", days)
	}
	if check == nil || now.Sub(check.At) > time.Duration(checkD)*24*time.Hour {
		add("no_check", "warn", 0)
	}
	return st
}

// loadBackupState は DB と core から今の状態を作る。
func loadBackupState(ctx context.Context) (backupState, error) {
	last, err := lastBackup(ctx, "backup")
	if err != nil {
		return backupState{}, err
	}
	check, err := lastBackup(ctx, "check")
	if err != nil {
		return backupState{}, err
	}
	home := aurora.homeCapable()
	var nodeID, kid string
	var currentOK *bool
	if home {
		kid = kidOf(aurora.pub())
		if lp, err := auroraLoginPeers(ctx); err == nil {
			nodeID = lp.Self
			ok, err := hasCurrentBackup(ctx, nodeID, kid)
			if err != nil {
				return backupState{}, err
			}
			currentOK = &ok
		}
	}
	return computeBackupState(last, check, currentOK, nodeID, kid, home, time.Now()), nil
}

// adminBackupHandler: GET /api/auth/admin/backup
func adminBackupHandler(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	st, err := loadBackupState(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "バックアップの記録を読み込めませんでした。"})
		return
	}
	c.JSON(http.StatusOK, st)
}

// backupRequiredMessage は、バックアップが無くて許可できないときの利用者向けの文。
const backupRequiredMessage = "この鯖の管理者が、まだバックアップを取っていないため、ほかの鯖へのログインを許可できません。"

// requireCurrentBackup は、今の鍵の入ったバックアップが無ければ 403 backup_required を書いて false（3.7）。
// 止めるのは新しい許可だけ（もう許可した人の確かめ grants/{gid} は止めない）。古さでは止めない。
func requireCurrentBackup(c *gin.Context, selfNodeID string) bool {
	ok, err := hasCurrentBackup(c.Request.Context(), selfNodeID, kidOf(aurora.pub()))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "処理に失敗しました。"})
		return false
	}
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": backupRequiredMessage, "code": "backup_required"})
		return false
	}
	return true
}
