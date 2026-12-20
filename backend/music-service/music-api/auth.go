package main

// auth.go：JWT の検証（video-worker と同じ。HS256 固定・jti 必須・Redis のブロックリスト）と、
// team-service へのチームの権限（投稿 can_post・閲覧 can_view）の問い合わせ。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/atmosidea/shared/queue"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// parseToken が返す認証エラーの種類。呼び出し側で errors.Is により応答を振り分ける。
var (
	errNoToken      = errors.New("no token")
	errInvalidToken = errors.New("invalid token")
	errRevoked      = errors.New("token has been invalidated")
)

// parseToken は Authorization ヘッダーの JWT（HS256 固定）を検証し、ブロックリスト（blocklist:<jti>）を確認する。
// Redis エラーは error としてそのまま返す（呼び出し側で fail closed にする）。
func parseToken(c *gin.Context) (userID string, isAdmin bool, err error) {
	authHeader := c.GetHeader("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return "", false, errNoToken
	}
	tokenString := strings.TrimPrefix(authHeader, "Bearer ")
	// アルゴリズム混同攻撃（alg=none や RS256 との取り違え）を防ぐため、HS256 以外は受け付けない。
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		return jwtSecret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	if err != nil || !token.Valid {
		return "", false, errInvalidToken
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return "", false, errInvalidToken
	}
	// ログアウト済みトークンを拒否できるよう、jti を持たないトークンは無効とする。
	jti, _ := claims["jti"].(string)
	if jti == "" {
		return "", false, errInvalidToken
	}
	exists, rerr := queue.RedisClient.Exists(c.Request.Context(), "blocklist:"+jti).Result()
	if rerr != nil {
		return "", false, fmt.Errorf("redis blocklist check failed: %w", rerr)
	}
	if exists > 0 {
		return "", false, errRevoked
	}
	// 発行元ごとのクレーム名の違いに対応するため、ユーザー ID は複数のキーを順に探す。
	for _, key := range []string{"sub", "userID", "user_id"} {
		if val, ok := claims[key].(string); ok && val != "" {
			userID = val
			break
		}
	}
	if userID == "" {
		return "", false, errInvalidToken
	}
	isAdmin, _ = claims["isAdmin"].(bool)
	return userID, isAdmin, nil
}

// authMiddleware は JWT を必須とし、userID / isAdmin をコンテキストに設定する。Redis エラー時は拒否する（fail closed）。
func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, isAdmin, err := parseToken(c)
		switch {
		case err == nil:
		case errors.Is(err, errNoToken):
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Authorization header is missing"})
			return
		case errors.Is(err, errRevoked):
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Token has been invalidated"})
			return
		case errors.Is(err, errInvalidToken):
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
			return
		default:
			logger.Errorf("authMiddleware: %v", err)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify token"})
			return
		}
		c.Set("userID", userID)
		c.Set("isAdmin", isAdmin)
		c.Next()
	}
}

// optionalUser は公開 API 向け。トークンが無い・無効・失効済み・検証不能（Redis エラー）なら匿名として扱う。
func optionalUser(c *gin.Context) (userID string, isAdmin bool) {
	userID, isAdmin, err := parseToken(c)
	if err != nil {
		if !errors.Is(err, errNoToken) && !errors.Is(err, errInvalidToken) && !errors.Is(err, errRevoked) {
			logger.Warnf("optionalUser: treating caller as anonymous: %v", err)
		}
		return "", false
	}
	return userID, isAdmin
}

// teamPermission は team-service の /api/teams/<token>/permission に呼び出し元の Authorization ヘッダーを転送し、
// 本人の投稿権限（can_post）と閲覧権限（can_view）を返す。
// 通信失敗・200 以外の応答・応答の解析失敗はすべて権限なし（false, false）として扱う（fail closed）。
func teamPermission(c *gin.Context, teamToken string) (canPost, canView bool) {
	req, err := http.NewRequestWithContext(c.Request.Context(), "GET", teamServiceURL+"/api/teams/"+url.PathEscape(teamToken)+"/permission", nil)
	if err != nil {
		logger.Errorf("teamPermission: failed to create request: %v", err)
		return false, false
	}
	if authHeader := c.GetHeader("Authorization"); authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logger.Errorf("teamPermission: request failed for team %s: %v", teamToken, err)
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logger.Warnf("teamPermission: team service returned %d for team %s", resp.StatusCode, teamToken)
		return false, false
	}
	var body struct {
		CanPost bool `json:"can_post"`
		CanView bool `json:"can_view"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		logger.Errorf("teamPermission: failed to decode response: %v", err)
		return false, false
	}
	return body.CanPost, body.CanView
}

// teamCanPost は呼び出し元がチームへ投稿できるかを返す。teamToken が空（全体公開）なら問い合わせずに true。
func teamCanPost(c *gin.Context, teamToken string) bool {
	if teamToken == "" {
		return true
	}
	canPost, _ := teamPermission(c, teamToken)
	return canPost
}

// teamCanView は呼び出し元がチームの投稿を見られるかを返す。teamToken が空（全体公開）なら問い合わせずに true。
func teamCanView(c *gin.Context, teamToken string) bool {
	if teamToken == "" {
		return true
	}
	_, canView := teamPermission(c, teamToken)
	return canView
}

// canManage は呼び出し元が投稿者本人か管理者か（更新・削除してよいか）を返す。authMiddleware の後で使う。
func canManage(c *gin.Context, uploaderID string) bool {
	userID := c.GetString("userID")
	return c.GetBool("isAdmin") || (userID != "" && strings.EqualFold(userID, uploaderID))
}
