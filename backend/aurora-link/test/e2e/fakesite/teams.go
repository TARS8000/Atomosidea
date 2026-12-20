package main

// チーム（team-service。Docs/AuroraLink.md 4.15）。本物の team-service と同じパス・同じ形で返す（匿名で読めるものだけ）：
//
//	GET /api/teams?aurora=1          公開チームの一覧（新しい順、件数の上限なし。素の配列。member_count 付き。
//	                                 aurora=1 なら印（aurora_share）の付いたものだけ）
//	GET /api/teams/{token}           チームの詳細（本物と同じく非公開チームも返す。is_public:false、member_count なし）
//	GET /api/teams/{token}/content   投稿の一覧（新しい順。非公開チームは匿名なら 401、管理者のトークンなら 200）
//	GET /api/teams/mine              ログインが要る（401）
//
// 本物と同じく、外に出してはいけない項目（チームの UUID の id・created_by・auto_approve・allow_member_invite、
// 投稿の author_id・team_id）も返す。core が 4.15.1 の「出す」項目だけを詰め直すかを、相手の鯖の応答で確かめるため。
// 本物には無い contact_email・author_email も混ぜる（team-service が項目を増やしても、知らない項目を素通しさせないか）。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// siteTeam は 1 つのチームと、その投稿（新しい順）。
type siteTeam struct {
	Slot        string
	ID          string // UUID（外に出してはいけない）
	Token       string // 24 文字の [a-z0-9]
	Name        string
	Description string
	IsPublic    bool
	CreatedBy   string // 作った人の利用者 ID（外に出してはいけない）
	CreatedAt   time.Time
	MemberCount int
	Posts       []*sitePost
}

type sitePost struct {
	ID         string
	AuthorID   string // 外に出してはいけない
	AuthorName string
	Title      string
	Body       string
	CreatedAt  time.Time
}

// fakeUUID は seed から決まった UUID（v4 の形の小文字）を作る。
func fakeUUID(seed string) string {
	sum := sha256.Sum256([]byte("fakesite/uuid/" + seed))
	sum[6] = sum[6]&0x0f | 0x40
	sum[8] = sum[8]&0x3f | 0x80
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// teamToken は名前と枠から決まったチームのトークン（[0-9a-f]{24}。本物の [a-z0-9]{24} に合う）を作る。
func teamToken(name, slot string) string {
	sum := sha256.Sum256([]byte("fakesite/team/" + name + "/" + slot))
	return hex.EncodeToString(sum[:])[:24]
}

// teamOwnerEmail は試験が「漏れていない」ことを確かめるメールの形の文字列。
func teamOwnerEmail(name string) string { return "owner@" + name + ".example" }

func (s *site) newTeams() {
	n := s.name
	owner := fakeUUID(n + "/owner")
	member := fakeUUID(n + "/member")
	type postDef struct {
		slot, author, authorName, title, body string
		age                                   time.Duration
	}
	type teamDef struct {
		slot, name, desc string
		public           bool
		noShare          bool // 公開だが印（aurora_share）が無い
		members          int
		age              time.Duration
		posts            []postDef
	}
	defs := []teamDef{
		{slot: "tpub", name: n + " 公開チーム", desc: n + " の公開チームです。\n二行目。", public: true, members: 3, age: time.Hour,
			posts: []postDef{
				{slot: "p1", author: owner, authorName: n + "-owner", title: n + " 最初のお知らせ", body: "本文の一行目。\n二行目。", age: 50 * time.Minute},
				{slot: "p2", author: member, authorName: n + "-member", title: n + " 二つ目の投稿", body: "短い本文", age: 10 * time.Minute},
			}},
		{slot: "tpub2", name: n + " 夕焼けの会", desc: "", public: true, members: 1, age: 2 * time.Hour},
		{slot: "tnoshare", name: n + " 見せないチーム", desc: "公開だが印なし", public: true, noShare: true, members: 4, age: 3 * time.Hour,
			posts: []postDef{
				{slot: "n1", author: owner, authorName: n + "-owner", title: n + " 印なしの投稿", body: "相手の鯖には出ない本文", age: 2 * time.Hour},
			}},
		{slot: "tpriv", name: n + " 非公開チーム", desc: "メンバーだけ", public: false, members: 2, age: 30 * time.Minute,
			posts: []postDef{
				{slot: "q1", author: owner, authorName: n + "-owner", title: n + " 内緒の投稿", body: "外に出てはいけない本文", age: 20 * time.Minute},
			}},
	}
	s.teamsByToken = map[string]*siteTeam{}
	for _, d := range defs {
		t := &siteTeam{
			Slot: d.slot, ID: fakeUUID(n + "/team/" + d.slot), Token: teamToken(n, d.slot), Name: d.name, Description: d.desc,
			IsPublic: d.public, CreatedBy: owner, CreatedAt: baseTime.Add(-d.age), MemberCount: d.members,
		}
		for _, p := range d.posts {
			t.Posts = append(t.Posts, &sitePost{
				ID: fakeUUID(n + "/post/" + d.slot + "/" + p.slot), AuthorID: p.author, AuthorName: p.authorName,
				Title: p.title, Body: p.body, CreatedAt: baseTime.Add(-p.age),
			})
		}
		if d.noShare {
			s.share.set("team", t.Token, false)
		}
		sort.SliceStable(t.Posts, func(i, j int) bool { return t.Posts[i].CreatedAt.After(t.Posts[j].CreatedAt) })
		s.teams = append(s.teams, t)
		s.teamsByToken[t.Token] = t
	}
	sort.SliceStable(s.teams, func(i, j int) bool { return s.teams[i].CreatedAt.After(s.teams[j].CreatedAt) })
}

// json は team-service の Team と同じ形（withCount なら member_count を付ける）。
func (t *siteTeam) json(site string, withCount, share bool) map[string]any {
	m := map[string]any{
		"id": t.ID, "token": t.Token, "name": t.Name, "description": t.Description, "is_public": t.IsPublic,
		"auto_approve": true, "allow_member_invite": true, "created_by": t.CreatedBy, "created_at": t.CreatedAt,
		"contact_email": teamOwnerEmail(site), "aurora_share": share,
	}
	if withCount {
		m["member_count"] = t.MemberCount
	}
	return m
}

func (p *sitePost) json(t *siteTeam, site string) map[string]any {
	return map[string]any{
		"id": p.ID, "team_id": t.ID, "author_id": p.AuthorID, "author_name": p.AuthorName, "title": p.Title, "body": p.Body,
		"created_at": p.CreatedAt, "author_email": fmt.Sprintf("%s@%s.example", p.AuthorName, site),
	}
}

func (s *site) handleTeamList(w http.ResponseWriter, r *http.Request) {
	// 本物は q を読まず、公開チームを全部（新しい順）返す
	only := wantsShared(r)
	out := []any{}
	for _, t := range s.teams {
		share := s.share.shared("team", t.Token)
		if t.IsPublic && (!only || share) {
			out = append(out, t.json(s.name, true, share))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func handleTeamsMine(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Authorization header required"})
}

func (s *site) handleTeamDetail(w http.ResponseWriter, r *http.Request) {
	t := s.teamsByToken[r.PathValue("token")]
	if t == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "team not found"})
		return
	}
	// 本物と同じく非公開チームも匿名に返す（公開を確かめるのは core）。member_count は公開チームだけ
	writeJSON(w, http.StatusOK, t.json(s.name, t.IsPublic, s.share.shared("team", t.Token)))
}

func (s *site) handleTeamContent(w http.ResponseWriter, r *http.Request) {
	t := s.teamsByToken[r.PathValue("token")]
	if t == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "team not found"})
		return
	}
	if !t.IsPublic {
		// 本物：非公開チームは JWT とメンバーのロールが要る。ここでは管理者のトークンをメンバーとみなす
		// （core が利用者のトークンを付けて非公開の投稿を読めてしまうかを、ログの "auth" と合わせて試す）
		if r.Header.Get("Authorization") == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		if !isAdmin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "not a member"})
			return
		}
	}
	out := []any{}
	for _, p := range t.Posts {
		out = append(out, p.json(t, s.name))
	}
	writeJSON(w, http.StatusOK, out)
}
