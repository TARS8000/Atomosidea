package main

// 「ほかの鯖（Aurora-Link）に見せる」印（aurora_share）の一覧と付け外し（backend/shared/aurorashare）。
//   - GET /api/my/aurora-share        … 自分の公開作品（動画・ゲーム・静的サイト・音楽）と印
//   - GET /api/my/aurora-share?all=1  … この鯖の公開作品すべて（サイトの管理者だけ）
//   - PUT /api/my/aurora-share        … 本文 {kind, id, aurora_share}。投稿者本人かサイトの管理者。
//     作品の状態に関係なく保存できる（投稿の直後、まだ公開になる前に付けられる）。印が効くのは公開のあいだだけ。
// 「公開」は Aurora-Link が出せる条件と同じ：status='public' かつ team_id なし（動画・ゲーム・静的サイトはリンク限定でもない）。

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/atmosidea/shared/aurorashare"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

// auroraShareListMax は一覧で返す件数の上限（新しい順）。
const auroraShareListMax = 5000

// AuroraShareItem は印の一覧の 1 件。
type AuroraShareItem struct {
	Kind         string    `json:"kind"`
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	ThumbnailURL string    `json:"thumbnail_url"`
	UploaderID   string    `json:"uploader_id"`
	CreatedAt    time.Time `json:"created_at"`
	AuroraShare  bool      `json:"aurora_share"`
}

// auroraShareRequest は PUT /api/my/aurora-share の本文。
type auroraShareRequest struct {
	Kind        string `json:"kind"`
	ID          string `json:"id"`
	AuroraShare *bool  `json:"aurora_share"`
}

// auroraShareTables は種類ごとのテーブルの読み方（投稿者の列・サムネイルの列・公開の条件）。
var auroraShareTables = []struct {
	kind, table, owner, thumb, public string
}{
	{aurorashare.KindVideo, "videos", "uploader_id", "thumbnail_path", "status = 'public' AND team_id IS NULL AND share_token IS NULL"},
	{aurorashare.KindGame, "games", "user_id", "thumbnail_url", "status = 'public' AND team_id IS NULL AND share_token IS NULL"},
	{aurorashare.KindStaticSite, "static_sites", "user_id", "thumbnail_url", "status = 'public' AND team_id IS NULL AND share_token IS NULL"},
	{aurorashare.KindMusic, "music", "uploader_id", "cover_path", "status = 'public' AND team_id IS NULL"},
}

// migrateAuroraShare は起動時に aurora_share の列を用意する（各コンテンツの API も流す。何度流してもよい）。
func migrateAuroraShare(ctx context.Context) {
	for _, stmt := range aurorashare.SchemaSQL {
		if _, err := dbApp.Exec(ctx, stmt); err != nil {
			log.Printf("WARNING: aurora share schema: %v", err)
		}
	}
}

// existingAuroraShareTables は aurora_share の列がある（まだ作られていないテーブルを除いた）テーブルの読み方を返す。
func existingAuroraShareTables(ctx context.Context) ([]int, error) {
	var out []int
	for i, t := range auroraShareTables {
		var ok bool
		err := dbApp.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			 WHERE table_schema = 'public' AND table_name = $1 AND column_name = 'aurora_share')`, t.table).Scan(&ok)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, i)
		}
	}
	return out, nil
}

// listAuroraShareHandler は GET /api/my/aurora-share（?all=1 は管理者だけ）。
func listAuroraShareHandler(c *gin.Context) {
	ctx := c.Request.Context()
	all := c.Query("all") == "1"
	if all && !c.GetBool("isAdmin") {
		c.JSON(http.StatusForbidden, gin.H{"error": "Admin only"})
		return
	}
	idx, err := existingAuroraShareTables(ctx)
	if err != nil {
		log.Printf("ERROR: listAuroraShareHandler: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retrieve contents"})
		return
	}
	items := []AuroraShareItem{}
	if len(idx) == 0 {
		c.JSON(http.StatusOK, gin.H{"items": items})
		return
	}
	var parts []string
	var args []any
	if !all {
		args = append(args, c.GetString("userID"))
	}
	for _, i := range idx {
		t := auroraShareTables[i]
		where := t.public
		if !all {
			where += " AND " + t.owner + " = $1::uuid"
		}
		parts = append(parts, "SELECT '"+t.kind+"' AS kind, id::text, title, COALESCE("+t.thumb+", ''), "+t.owner+"::text, created_at, aurora_share FROM public."+t.table+" WHERE "+where)
	}
	q := strings.Join(parts, " UNION ALL ") + " ORDER BY created_at DESC LIMIT " + strconv.Itoa(auroraShareListMax)
	rows, err := dbApp.Query(ctx, q, args...)
	if err != nil {
		log.Printf("ERROR: listAuroraShareHandler: query failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retrieve contents"})
		return
	}
	defer rows.Close()
	for rows.Next() {
		var it AuroraShareItem
		if err := rows.Scan(&it.Kind, &it.ID, &it.Title, &it.ThumbnailURL, &it.UploaderID, &it.CreatedAt, &it.AuroraShare); err != nil {
			log.Printf("Error scanning aurora share row: %v", err)
			continue
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		log.Printf("ERROR: listAuroraShareHandler: rows: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to retrieve contents"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// updateAuroraShareHandler は PUT /api/my/aurora-share（投稿者本人かサイトの管理者）。
// 無い作品・他人の作品は存在を明かさないよう 404。
func updateAuroraShareHandler(c *gin.Context) {
	var req auroraShareRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	if err := c.ShouldBindJSON(&req); err != nil || req.AuroraShare == nil || req.ID == "" || len(req.ID) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	var owner, table string
	for _, t := range auroraShareTables {
		if t.kind == req.Kind {
			owner, table = t.owner, t.table
		}
	}
	if table == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid kind"})
		return
	}
	var id string
	err := dbApp.QueryRow(c.Request.Context(),
		"UPDATE public."+table+" SET aurora_share = $1 WHERE id = $2 AND ($3 OR "+owner+" = $4::uuid) RETURNING id::text",
		*req.AuroraShare, req.ID, c.GetBool("isAdmin"), c.GetString("userID")).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Content not found"})
		return
	}
	if err != nil {
		log.Printf("ERROR: updateAuroraShareHandler: %s %s: %v", req.Kind, req.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"kind": req.Kind, "id": id, "aurora_share": *req.AuroraShare})
}
