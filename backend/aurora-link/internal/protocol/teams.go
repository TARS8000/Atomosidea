package protocol

// チーム（team-service。Docs/AuroraLink.md 4.15）の約束事：パス・JSON の形・上限。
//
// 外に見せるのは「ログインしていない人に見えるもの」だけ：公開チーム（is_public）の名前・説明・作った日・メンバーの数と、
// その公開チームの投稿（題・本文・投稿者の表示名・日時）。チームの UUID・作った人や投稿者の利用者 ID・メンバーの一覧（利用者 ID・ロール）・
// 加入の設定（auto_approve・allow_member_invite）・加入申請は出さない。非公開のチームは一覧にも詳細にも出さない。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxTeamListItems はチームの一覧の件数の上限。
	MaxTeamListItems = 100
	// MaxTeamPostItems は 1 つのチームの投稿の一覧の件数の上限（新しい順）。
	MaxTeamPostItems = 50
	// MaxTeamNameRunes はチーム名の上限（team-service の maxTeamNameLen と同じ）。
	MaxTeamNameRunes = 255
	// MaxTeamPostTitleRunes は投稿の題の上限（team_posts.title VARCHAR(255)）。
	MaxTeamPostTitleRunes = 255
	// MaxTeamPostBodyRunes は投稿の本文の上限（これより長い本文は切る）。
	MaxTeamPostBodyRunes = 10000
	// MaxTeamMemberCount はメンバーの数として受ける上限（範囲の外は 0 ＝分からない）。
	MaxTeamMemberCount = 1000000
)

var (
	// TeamTokenRe はチームのトークン（team-service の generateToken：英小文字と数字 24 文字）。
	TeamTokenRe = regexp.MustCompile(`^[a-z0-9]{24}$`)
	// TeamPostIDRe は投稿の ID（UUID の小文字の正規の形）。
	TeamPostIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Team は外に見せてよい公開チームの項目だけ。
type Team struct {
	Token       string `json:"token"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"created_at"` // RFC3339
	// MemberCount はメンバーの数（0 は分からない。team-service が数を返さない版など）
	MemberCount int `json:"member_count"`
}

// TeamList は GET /aurora/v1/teams の応答。
type TeamList struct {
	Teams []Team `json:"teams"`
}

// TeamPost は外に見せてよい公開チームの投稿の項目だけ（投稿者の利用者 ID・チームの UUID は出さない）。
type TeamPost struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	AuthorName string `json:"author_name"` // 表示名（無ければ空）
	CreatedAt  string `json:"created_at"`  // RFC3339
}

// TeamPostList は GET /aurora/v1/teams/{token}/posts の応答（新しい順）。
type TeamPostList struct {
	Posts []TeamPost `json:"posts"`
}

// parseTeamRoute は "teams/{token}"・"teams/{token}/posts" を読む。teams の形でなければ isTeam=false。
func parseTeamRoute(rest string) (r Route, ok bool, isTeam bool) {
	const tp = "teams/"
	if !strings.HasPrefix(rest, tp) {
		return Route{}, false, false
	}
	tail := rest[len(tp):]
	token, sub, _ := strings.Cut(tail, "/")
	if !TeamTokenRe.MatchString(token) {
		return Route{}, false, true
	}
	switch {
	case tail == token:
		return Route{Kind: KindTeamDetail, TeamToken: token}, true, true
	case sub == "posts":
		return Route{Kind: KindTeamPosts, TeamToken: token}, true, true
	}
	return Route{}, false, true
}

// cleanTime は created_at を読み、MaxFutureSkew より先なら now に直す（future=true）。
func cleanTime(s string, now time.Time) (string, bool, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "", false, fmt.Errorf("protocol: bad created_at: %w", err)
	}
	future := false
	if t.After(now.Add(MaxFutureSkew)) {
		t, future = now, true
	}
	return t.UTC().Format(time.RFC3339), future, nil
}

// Clean は Team を整え（文字列を SanitizeText）、形を確かめる。
func (t *Team) Clean() error {
	_, err := t.clean(nowFunc())
	return err
}

func (t *Team) clean(now time.Time) (future bool, err error) {
	if !TeamTokenRe.MatchString(t.Token) {
		return false, errors.New("protocol: bad team token")
	}
	t.Name = SanitizeText(t.Name, MaxTeamNameRunes, false)
	t.Description = SanitizeText(t.Description, MaxDescRunes, true)
	if t.Name == "" {
		t.Name = "(無題)"
	}
	if t.MemberCount < 0 || t.MemberCount > MaxTeamMemberCount {
		t.MemberCount = 0
	}
	t.CreatedAt, future, err = cleanTime(t.CreatedAt, now)
	return future, err
}

// Clean は一覧の各項目を Clean し、件数の上限とトークンの重複を確かめる。どれかが誤りなら一覧全体が誤り。
// created_at が MaxFutureSkew より先の項目は落とす。
func (l *TeamList) Clean() error {
	if len(l.Teams) > MaxTeamListItems {
		return errors.New("protocol: too many teams")
	}
	now := nowFunc()
	seen := make(map[string]bool, len(l.Teams))
	out := l.Teams[:0]
	for i := range l.Teams {
		t := l.Teams[i]
		future, err := t.clean(now)
		if err != nil {
			return err
		}
		if seen[t.Token] {
			return errors.New("protocol: duplicate team token")
		}
		seen[t.Token] = true
		if future {
			continue
		}
		out = append(out, t)
	}
	clear(l.Teams[len(out):])
	l.Teams = out
	if l.Teams == nil {
		l.Teams = []Team{}
	}
	return nil
}

// Clean は投稿を整え、形を確かめる。
func (p *TeamPost) Clean() error {
	_, err := p.clean(nowFunc())
	return err
}

func (p *TeamPost) clean(now time.Time) (future bool, err error) {
	if !TeamPostIDRe.MatchString(p.ID) {
		return false, errors.New("protocol: bad team post id")
	}
	p.Title = SanitizeText(p.Title, MaxTeamPostTitleRunes, false)
	p.Body = SanitizeText(p.Body, MaxTeamPostBodyRunes, true)
	p.AuthorName = SanitizeText(p.AuthorName, MaxNameRunes, false)
	if p.Title == "" {
		p.Title = "(無題)"
	}
	p.CreatedAt, future, err = cleanTime(p.CreatedAt, now)
	return future, err
}

// Clean は投稿の一覧の各項目を Clean し、件数の上限と ID の重複を確かめる。どれかが誤りなら一覧全体が誤り。
// created_at が MaxFutureSkew より先の項目は落とす。
func (l *TeamPostList) Clean() error {
	if len(l.Posts) > MaxTeamPostItems {
		return errors.New("protocol: too many team posts")
	}
	now := nowFunc()
	seen := make(map[string]bool, len(l.Posts))
	out := l.Posts[:0]
	for i := range l.Posts {
		p := l.Posts[i]
		future, err := p.clean(now)
		if err != nil {
			return err
		}
		if seen[p.ID] {
			return errors.New("protocol: duplicate team post id")
		}
		seen[p.ID] = true
		if future {
			continue
		}
		out = append(out, p)
	}
	clear(l.Posts[len(out):])
	l.Posts = out
	if l.Posts == nil {
		l.Posts = []TeamPost{}
	}
	return nil
}

// decodeListObject は {"<key>":[...]} の形の JSON を、配列の要素を 1 つずつ読みながら読む（Clean はしない）。
// 要素がオブジェクトでないもの・max を超えるものはその場で誤り。key 以外の項目は読み飛ばし、key が 2 度あれば誤り。
func decodeListObject[T any](body []byte, key string, max int) ([]T, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("protocol: %s list is not an object", key)
	}
	var items []T
	found := false
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, errors.New("protocol: bad json")
		}
		k, _ := t.(string)
		if k != key {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, errors.New("protocol: bad json")
			}
			continue
		}
		if found {
			return nil, fmt.Errorf("protocol: duplicate %s", key)
		}
		found = true
		items, err = decodeObjects[T](dec, max, key)
		if err != nil {
			return nil, err
		}
	}
	if err := endObject(dec); err != nil {
		return nil, err
	}
	if items == nil {
		items = []T{}
	}
	return items, nil
}

// DecodeTeamList はチームの一覧の JSON を読む（Clean はしない）。
func DecodeTeamList(body []byte) (TeamList, error) {
	ts, err := decodeListObject[Team](body, "teams", MaxTeamListItems)
	if err != nil {
		return TeamList{}, err
	}
	return TeamList{Teams: ts}, nil
}

// DecodeTeamPostList は投稿の一覧の JSON を読む（Clean はしない）。
func DecodeTeamPostList(body []byte) (TeamPostList, error) {
	ps, err := decodeListObject[TeamPost](body, "posts", MaxTeamPostItems)
	if err != nil {
		return TeamPostList{}, err
	}
	return TeamPostList{Posts: ps}, nil
}

// marshalListObject は {"<key>":[...]} を JSON にし、max バイトを超えるなら後ろの項目から落として収める。
func marshalListObject[T any](key string, items []T, max int) (out []byte, dropped int, err error) {
	head, tail := `{"`+key+`":[`, `]}`
	encoded := make([][]byte, 0, len(items))
	size := len(head) + len(tail)
	for i := range items {
		b, err := json.Marshal(items[i])
		if err != nil {
			return nil, 0, err
		}
		add := len(b)
		if len(encoded) > 0 {
			add++
		}
		if size+add > max {
			dropped = len(items) - i
			break
		}
		size += add
		encoded = append(encoded, b)
	}
	buf := make([]byte, 0, size)
	buf = append(buf, head...)
	for i, b := range encoded {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, b...)
	}
	buf = append(buf, tail...)
	return buf, dropped, nil
}

// MarshalTeamList は一覧を JSON にし、max バイトに収める（MarshalVideoList と同じ）。
func MarshalTeamList(l TeamList, max int) ([]byte, int, error) {
	return marshalListObject("teams", l.Teams, max)
}

// MarshalTeamPostList は投稿の一覧を JSON にし、max バイトに収める（後ろ＝古い投稿から落とす）。
func MarshalTeamPostList(l TeamPostList, max int) ([]byte, int, error) {
	return marshalListObject("posts", l.Posts, max)
}
