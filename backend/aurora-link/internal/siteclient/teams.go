package siteclient

// チーム（team-service。Docs/AuroraLink.md 4.15.4）。動画・アプリと同じく、この鯖の nginx の匿名の公開 API だけを読む：
//   - 一覧：GET /api/teams?aurora=1（匿名。公開チームのうち aurora_share の付いたものだけを新しい順に。件数の上限が無いので
//     要素を 1 つずつ読む。各項目の is_public・aurora_share もここでもう一度確かめる）
//   - 詳細：GET /api/teams/<token>（匿名。非公開チームも返すので、is_public・aurora_share とトークンを必ず確かめる）
//   - 投稿：GET /api/teams/<token>/content（匿名なら公開チームだけ。新しい順。呼び出し側が先に詳細で公開を確かめる）
//
// 詰め直すのは外に見せてよい項目だけ（チームの UUID・created_by・author_id・team_id・auto_approve・
// allow_member_invite は読まない）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"aurora-link/internal/protocol"
)

// MaxTeamListJSONBytes はチームの一覧・投稿の一覧を読む上限（ここまでで読むのをやめ、それまでの項目を使う）。
const MaxTeamListJSONBytes = 8 << 20

// SiteTeam は team-service のチームの応答のうち使う項目（id・created_by・auto_approve・allow_member_invite は読まない）。
type SiteTeam struct {
	Token       string    `json:"token"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	IsPublic    bool      `json:"is_public"`
	CreatedAt   time.Time `json:"created_at"`
	// MemberCount はメンバーの数（公開チームのときだけ。無い版の team-service なら nil）
	MemberCount *int `json:"member_count"`
	// AuroraShare はチームの owner・admin かサイトの管理者が「ほかの鯖に見せる」印を付けたか（無い版なら false ＝出さない）
	AuroraShare bool `json:"aurora_share"`
}

// Shared はほかの鯖に見せてよいチームか（公開・aurora_share）。
func (t SiteTeam) Shared() bool { return t.IsPublic && t.AuroraShare }

// ToProtocol は外に見せる項目だけの protocol.Team にし、Clean する。
func (t SiteTeam) ToProtocol() (protocol.Team, error) {
	pt := protocol.Team{
		Token:       t.Token,
		Name:        t.Name,
		Description: t.Description,
		CreatedAt:   t.CreatedAt.UTC().Format(time.RFC3339),
	}
	if t.MemberCount != nil {
		pt.MemberCount = *t.MemberCount
	}
	if err := pt.Clean(); err != nil {
		return protocol.Team{}, err
	}
	return pt, nil
}

// sitePost は team-service の投稿の応答のうち使う項目（team_id・author_id は読まない）。
type sitePost struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	AuthorName string    `json:"author_name"`
	CreatedAt  time.Time `json:"created_at"`
}

// teamMatches は q（あれば）を名前・説明に大文字小文字を区別せず含むか。
func teamMatches(t protocol.Team, lowerQ string) bool {
	if lowerQ == "" {
		return true
	}
	return strings.Contains(strings.ToLower(t.Name), lowerQ) || strings.Contains(strings.ToLower(t.Description), lowerQ)
}

// ListTeams はほかの鯖に見せてよいチームの一覧（protocol.Team に詰め直し、is_public・aurora_share をもう一度確かめ、q で絞る。
// 形の違う項目・重複は落とす。100 件そろったら読むのをやめる）。
func (c *Client) ListTeams(ctx context.Context, q string) ([]protocol.Team, error) {
	if len(q) > protocol.MaxQueryRunes*4 || utf8.RuneCountInString(q) > protocol.MaxQueryRunes {
		return nil, errors.New("siteclient: query too long")
	}
	lowerQ := strings.ToLower(q)
	out := make([]protocol.Team, 0, 16)
	seen := map[string]bool{}
	// team-service の一覧は ?q= を読まないので、送らずにここで絞る（?aurora=1 で印の付いたものだけ）
	err := c.streamArray(ctx, "/api/teams", url.Values{"aurora": {"1"}}, MaxTeamListJSONBytes, func(dec *json.Decoder) (bool, error) {
		var st SiteTeam
		if err := dec.Decode(&st); err != nil {
			return false, err
		}
		if !st.Shared() || seen[st.Token] {
			return true, nil
		}
		t, err := st.ToProtocol()
		if err != nil || seen[t.Token] || !teamMatches(t, lowerQ) {
			return true, nil
		}
		seen[t.Token] = true
		out = append(out, t)
		return len(out) < protocol.MaxTeamListItems, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PublicTeam はほかの鯖に見せてよいチーム 1 つ（公開でない・印が無い・トークンが違う・無いものは ErrNotFound）。
// GET /api/teams/<token> は非公開チームも返すので、is_public を必ず確かめる。
func (c *Client) PublicTeam(ctx context.Context, token string) (SiteTeam, error) {
	if !protocol.TeamTokenRe.MatchString(token) {
		return SiteTeam{}, ErrNotFound
	}
	var t SiteTeam
	err := c.getJSON(ctx, "/api/teams/"+token, nil, "", MaxSiteJSONBytes, &t)
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return SiteTeam{}, ErrNotFound
	}
	if err != nil {
		return SiteTeam{}, err
	}
	if t.Token != token || !t.Shared() {
		return SiteTeam{}, ErrNotFound
	}
	return t, nil
}

// TeamPosts は公開チームの投稿の一覧（新しい順に 50 件まで。呼び出し側が先に PublicTeam で公開を確かめること）。
// 形の違う項目・重複は落とす。非公開（匿名の依頼に 401・403）・無いチームは ErrNotFound。
func (c *Client) TeamPosts(ctx context.Context, token string) ([]protocol.TeamPost, error) {
	if !protocol.TeamTokenRe.MatchString(token) {
		return nil, ErrNotFound
	}
	out := make([]protocol.TeamPost, 0, 16)
	seen := map[string]bool{}
	err := c.streamArray(ctx, "/api/teams/"+token+"/content", nil, MaxTeamListJSONBytes, func(dec *json.Decoder) (bool, error) {
		var sp sitePost
		if err := dec.Decode(&sp); err != nil {
			return false, err
		}
		p := protocol.TeamPost{
			ID:         sp.ID,
			Title:      sp.Title,
			Body:       sp.Body,
			AuthorName: sp.AuthorName,
			CreatedAt:  sp.CreatedAt.UTC().Format(time.RFC3339),
		}
		if err := p.Clean(); err != nil || seen[p.ID] {
			return true, nil
		}
		seen[p.ID] = true
		out = append(out, p)
		return len(out) < protocol.MaxTeamPostItems, nil
	})
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Code {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
			return nil, ErrNotFound
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}
