package protocol

// 共通ログイン（Docs/AuroraLogin.md）の鯖どうしの口。
//
// edge・core は中身（証明の署名）を見ない。ここで決めるのはパス・メソッド・本文と応答の形と大きさだけで、
// だれのログインかを決め、証明に署名し、確かめるのは両方の鯖の auth-service。

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// LoginPathPrefix は "/aurora/v1/" より後ろの、共通ログインの口の頭。
	LoginPathPrefix = "login/"
	// MaxLoginBodyBytes は相手から来る本文（ログインの要求）の上限。
	MaxLoginBodyBytes = 4 << 10
	// MaxLoginRespBytes は共通ログインの応答（証明を含む）の上限。引っ越しの証明の鎖（4 つ、6 KiB まで）と
	// ホームの証明（5 つ、5 KiB まで）とログインの証明（2 KiB まで）が一緒に入りうるので 16 KiB
	// （Docs/AuroraLoginMultiHome.md 3.4。ホームの証明は login_multihome を名乗った相手にだけ送るので、それより前の版の 8 KiB には当たらない）。
	MaxLoginRespBytes = 16 << 10
	// MaxLoginRespBytesV2 は、引っ越しは知っているがホームを増やすを知らない版の上限（Docs/AuroraLoginMove.md 6.6 の 8 KiB）。
	MaxLoginRespBytesV2 = 8 << 10
	// MaxLoginRespBytesV1 は引っ越しを知らない古い版の上限（login_move を名乗らない相手に返す応答はこれに収める）。
	MaxLoginRespBytesV1 = 4 << 10
	// MaxLoginRequestTTL は要求の期限（exp）を今からどこまで先にしてよいか。
	MaxLoginRequestTTL = 15 * time.Minute
	// MaxAssertionLen は証明（auroralogin1. ...）の長さの上限。
	MaxAssertionLen = 2048
	// MaxMoveCertLen は引っ越し証明（auroramove1. ...）1 つの長さの上限、MaxMoveChain は鎖の長さの上限（Docs/AuroraLoginMove.md 4.4・4.9）。
	MaxMoveCertLen = 1536
	MaxMoveChain   = 4
	// MaxMovePeers は引っ越しの予約の応答に載せる「本人が許可していた鯖」の数の上限（4.9 の 2）。
	MaxMovePeers = 24
	// MoveCertPrefix は引っ越し証明の頭。
	MoveCertPrefix = "auroramove1."
	// MaxHomeCertLen はホームの証明（aurorahome1. ...）1 つの長さの上限、MaxHomeCerts はログインの応答に添える数の上限
	// （今の組の足す 2 つと、すぐ前の組の 3 つ。Docs/AuroraLoginMultiHome.md 3.4）。
	MaxHomeCertLen = 1024
	MaxHomeCerts   = 5
	// HomeCertPrefix はホームの証明の頭。
	HomeCertPrefix = "aurorahome1."
)

// UUIDRe は要求・許可の ID（小文字の UUID）。
var UUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// hexRe64 は SHA-256 の 16 進。
var hexRe64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// kidRe はログインの鍵の指紋（16 進 16 文字）。
var kidRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// LoginKind は共通ログインの口の種類。
type LoginKind int

const (
	LoginInvalid LoginKind = iota
	// LoginKey：GET login/key（相手のログインの鍵の公開部分）
	LoginKey
	// LoginRequests：POST login/requests（ログインの要求を出す）
	LoginRequests
	// LoginRequest：GET・DELETE login/requests/{rid}（要求の結果・取り下げ）
	LoginRequest
	// LoginGrant：GET login/grants/{gid}（許可がまだ有効か）
	LoginGrant
	// LoginSessions：DELETE login/sessions（送り手を家にする人の、こちらのセッションを消す。つながりを切る前の知らせ。5.1）
	LoginSessions
	// LoginMove：GET login/moves/{mid}（引っ越しの証明を受け取る。Docs/AuroraLoginMove.md 4.6。login_move を名乗った相手にだけ送る）
	LoginMove
	// LoginHome：GET login/homes/{hid}（ホームの組の相手の状態と証明。Docs/AuroraLoginMultiHome.md 3.6。login_multihome を名乗った相手にだけ送る）
	LoginHome
)

func (k LoginKind) String() string {
	switch k {
	case LoginKey:
		return "login_key"
	case LoginRequests:
		return "login_requests"
	case LoginRequest:
		return "login_request"
	case LoginGrant:
		return "login_grant"
	case LoginSessions:
		return "login_sessions"
	case LoginMove:
		return "login_move"
	case LoginHome:
		return "login_home"
	}
	return "invalid"
}

// LoginRoute は検証済みの共通ログインの口。
type LoginRoute struct {
	Kind LoginKind
	ID   string // LoginRequest の rid・LoginGrant の gid・LoginMove の mid・LoginHome の hid（UUIDRe）
}

// IsLoginPath は "/aurora/v1/" より後ろが共通ログインの口の形か（中身はまだ確かめない）。
func IsLoginPath(rest string) bool { return strings.HasPrefix(rest, LoginPathPrefix) }

// ParseLoginPath は "/aurora/v1/" より後ろ（例 "login/requests/<uuid>"）を読む。形が少しでも違えば ok=false。
func ParseLoginPath(rest string) (LoginRoute, bool) {
	if len(rest) > 128 || strings.ContainsAny(rest, "%\\?#") {
		return LoginRoute{}, false
	}
	tail, ok := strings.CutPrefix(rest, LoginPathPrefix)
	if !ok {
		return LoginRoute{}, false
	}
	switch tail {
	case "key":
		return LoginRoute{Kind: LoginKey}, true
	case "requests":
		return LoginRoute{Kind: LoginRequests}, true
	case "sessions":
		return LoginRoute{Kind: LoginSessions}, true
	}
	if id, ok := strings.CutPrefix(tail, "requests/"); ok && UUIDRe.MatchString(id) {
		return LoginRoute{Kind: LoginRequest, ID: id}, true
	}
	if id, ok := strings.CutPrefix(tail, "grants/"); ok && UUIDRe.MatchString(id) {
		return LoginRoute{Kind: LoginGrant, ID: id}, true
	}
	if id, ok := strings.CutPrefix(tail, "moves/"); ok && UUIDRe.MatchString(id) {
		return LoginRoute{Kind: LoginMove, ID: id}, true
	}
	if id, ok := strings.CutPrefix(tail, "homes/"); ok && UUIDRe.MatchString(id) {
		return LoginRoute{Kind: LoginHome, ID: id}, true
	}
	return LoginRoute{}, false
}

// Rest は "/aurora/v1/" より後ろの正規の形（ParseLoginPath の逆）。
func (r LoginRoute) Rest() string {
	switch r.Kind {
	case LoginKey:
		return "login/key"
	case LoginRequests:
		return "login/requests"
	case LoginRequest:
		return "login/requests/" + r.ID
	case LoginGrant:
		return "login/grants/" + r.ID
	case LoginSessions:
		return "login/sessions"
	case LoginMove:
		return "login/moves/" + r.ID
	case LoginHome:
		return "login/homes/" + r.ID
	}
	return ""
}

// Allows はその口で使ってよいメソッドか。
func (r LoginRoute) Allows(method string) bool {
	switch r.Kind {
	case LoginKey, LoginGrant, LoginMove, LoginHome:
		return method == "GET"
	case LoginRequests:
		return method == "POST"
	case LoginRequest:
		return method == "GET" || method == "DELETE"
	case LoginSessions:
		return method == "DELETE"
	}
	return false
}

// AllowHeader は 405 の Allow ヘッダー。
func (r LoginRoute) AllowHeader() string {
	switch r.Kind {
	case LoginRequests:
		return "POST"
	case LoginRequest:
		return "GET, DELETE"
	case LoginSessions:
		return "DELETE"
	}
	return "GET"
}

// LoginRequestBody は POST login/requests の本文（鯖B → 鯖A）。コードそのものは送らず、ハッシュだけ。
// Purpose・ToSub は引っ越しの要求（鯖C → 鯖A。Docs/AuroraLoginMove.md 4.3）。相手が login_move を名乗ったときだけ送る
// （古い版は知らない項目を誤りにして、送り手の点数にするため。6.6）。
// Purpose "add_home" はホームを増やす要求（鯖C → 鯖A。Docs/AuroraLoginMultiHome.md 3.3。to_sub は鯖C の users.id）。
// 相手が login_multihome を名乗ったときだけ送る（7.7）。
type LoginRequestBody struct {
	V        int    `json:"v"`
	RID      string `json:"rid"`
	CodeHash string `json:"code_hash"`
	Exp      int64  `json:"exp"`
	Purpose  string `json:"purpose,omitempty"`
	ToSub    string `json:"to_sub,omitempty"`
}

// IsMove は引っ越しの要求か。
func (b LoginRequestBody) IsMove() bool { return b.Purpose == PurposeMove }

// IsAddHome はホームを増やす要求か。
func (b LoginRequestBody) IsAddHome() bool { return b.Purpose == PurposeAddHome }

// HasMoveFields は引っ越しの新しい項目（purpose・to_sub）を持つか（古い版の相手には送らない）。
func (b LoginRequestBody) HasMoveFields() bool { return b.Purpose != "" || b.ToSub != "" }

const (
	// PurposeLogin はふつうのログインの要求（省略と同じ）、PurposeMove は引っ越しの要求、PurposeAddHome はホームを増やす要求。
	PurposeLogin   = "login"
	PurposeMove    = "move"
	PurposeAddHome = "add_home"
)

// DecodeLoginRequest は本文を知らない項目なしで読み、形と期限を確かめる。
func DecodeLoginRequest(b []byte, now time.Time) (LoginRequestBody, error) {
	var req LoginRequestBody
	if len(b) > MaxLoginBodyBytes {
		return req, errors.New("protocol: login request too large")
	}
	if err := strictDecode(b, &req); err != nil {
		return req, err
	}
	if req.V != 1 {
		return req, errors.New("protocol: login request version")
	}
	if !UUIDRe.MatchString(req.RID) {
		return req, errors.New("protocol: login request rid")
	}
	if !hexRe64.MatchString(req.CodeHash) {
		return req, errors.New("protocol: login request code_hash")
	}
	if req.Exp <= now.Unix() || req.Exp > now.Add(MaxLoginRequestTTL).Unix() {
		return req, errors.New("protocol: login request exp")
	}
	switch req.Purpose {
	case "", PurposeLogin:
		if req.ToSub != "" {
			return req, errors.New("protocol: login request to_sub without move")
		}
	case PurposeMove, PurposeAddHome:
		if !UUIDRe.MatchString(req.ToSub) {
			return req, errors.New("protocol: login request to_sub")
		}
	default:
		return req, errors.New("protocol: login request purpose")
	}
	return req, nil
}

// LoginKeyResp は GET login/key の応答。
type LoginKeyResp struct {
	KID       string `json:"kid"`
	Pub       string `json:"pub"`
	WebOrigin string `json:"web_origin,omitempty"`
}

// LoginRequestResp は GET login/requests/{rid} の応答（POST の 201 も {"state":"pending"}）。
// 引っ越し（Docs/AuroraLoginMove.md）で足した項目：
//   - state "scheduled"・Mid・At・Peers：引っ越しの要求を本人が許可した（予約。At に決まる）。Peers は本人が許可していた鯖（4.9 の 2）
//   - Moves：approved のとき、ホーム鯖が保管している引っ越し証明の鎖（古い順。4.7）
//
// ホームを増やす（Docs/AuroraLoginMultiHome.md）で足した項目（login_multihome を名乗った相手にだけ）：
//   - state "scheduled"・Hid・At・Peers：増やす要求を本人が許可した（予約。Mid の代わりに Hid。3.6）
//   - Homes：approved のとき、ホームの証明（今の組の足す 2 つと、すぐ前の組の 3 つまで。3.4・5.1）
type LoginRequestResp struct {
	State     string     `json:"state"`
	Assertion string     `json:"assertion,omitempty"`
	Moves     []string   `json:"moves,omitempty"`
	Homes     []string   `json:"homes,omitempty"`
	Mid       string     `json:"mid,omitempty"`
	Hid       string     `json:"hid,omitempty"`
	At        int64      `json:"at,omitempty"`
	Peers     []MovePeer `json:"peers,omitempty"`
}

// MovePeer は引っ越しの予約の応答に載せる、本人が許可していた鯖（ノード ID と、引っ越し元の鯖が付けた名前）。
type MovePeer struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
}

// LoginGrantResp は GET login/grants/{gid} の応答。
// 引っ越しで足した項目：理由 "moved" と MovedTo（引っ越し先のノード ID）、有効なあいだの Moving（予約中の引っ越し。4.5 の鯖B の知らせ）。
// 閉鎖の予告で足した項目：有効なあいだの ClosingAt（ホーム鯖が閉じる日。Unix 秒。6.4 の 3。login_close を名乗った相手にだけ送る）。
// ホームを増やすで足した項目：理由 "left"（本人がこのホームを外した。5.1）とその組の Hid（無くてもよい。付録 A.4）、
// 有効なあいだの AddingHome（増やす予約。3.6。引っ越しの予約 Moving とは同時に持てない。7.5）。
// login_multihome を名乗った相手にだけ送る（7.7）。
// ID 鯖で足した項目：有効なあいだの Name（ホームでの今の表示名。Docs/AuroraLoginIdServer.md 1.6。login_name を名乗った相手にだけ送る）。
type LoginGrantResp struct {
	Active     bool         `json:"active"`
	Reason     string       `json:"reason,omitempty"`
	Hid        string       `json:"hid,omitempty"`
	MovedTo    string       `json:"moved_to,omitempty"`
	Moving     *LoginMoving `json:"moving,omitempty"`
	AddingHome *LoginMoving `json:"adding_home,omitempty"`
	ClosingAt  int64        `json:"closing_at,omitempty"`
	Name       string       `json:"name,omitempty"`
}

// LoginMoving は予約中の引っ越し（引っ越し先の名前と、決まる時刻）。
type LoginMoving struct {
	ToName string `json:"to_name"`
	At     int64  `json:"at"`
}

// LoginMoveResp は GET login/moves/{mid} の応答（Docs/AuroraLoginMove.md 4.6）：
// {"state":"waiting","at"} / {"state":"done","chain":[...]}（最後が引っ越し元の鯖の証明）/ {"state":"cancelled"}。
type LoginMoveResp struct {
	State string   `json:"state"`
	At    int64    `json:"at,omitempty"`
	Chain []string `json:"chain,omitempty"`
}

// LoginHomeResp は GET login/homes/{hid} の応答（ホームの組の相手に、こちらの組の行の状態を答える。Docs/AuroraLoginMultiHome.md 3.6・5.1）：
//   - {"state":"waiting","at"}：予約中（at に決まる）
//   - {"state":"done","cert"}：決まった。cert はこちらの足す証明
//   - {"state":"left","cert"?,"left_cert"}：本人がこちらのホームを外した。left_cert はこちらの外す証明
//   - {"state":"cancelled"}・{"state":"ended","cert"?}・{"state":"failed"}：取り消した・終えた・決まらなかった
//
// Peers は本人がこちらで許可している鯖（3.6 の承認画面・3.7 の一覧）。Account はこちらのアカウントが消された（gone）・
// 止められた（revoked）とき（5.4）。組の相手でない鯖からの依頼には、auth-service が 404 を返す。
type LoginHomeResp struct {
	State    string     `json:"state"`
	At       int64      `json:"at,omitempty"`
	Cert     string     `json:"cert,omitempty"`
	LeftCert string     `json:"left_cert,omitempty"`
	Peers    []MovePeer `json:"peers,omitempty"`
	Account  string     `json:"account,omitempty"`
}

// LoginError は 200 番台以外の応答（{"error": "<英小文字・_ の短い印>"}）。
type LoginError struct {
	Error string `json:"error"`
}

var loginErrorRe = regexp.MustCompile(`^[a-z_]{1,40}$`)

// LoginStates は要求の状態（scheduled は引っ越しの予約）。
var loginStates = map[string]bool{"pending": true, "approved": true, "denied": true, "scheduled": true}

// loginReasons は許可が無効なときの理由（moved は引っ越した）。
// left は本人がこのホームを外した（Docs/AuroraLoginMultiHome.md 5.1）。
var loginReasons = map[string]bool{"": true, "revoked": true, "gone": true, "admin": true, "disabled": true, "not_shared": true, "moved": true, "left": true}

// moveStates は引っ越しの状態。
var moveStates = map[string]bool{"waiting": true, "done": true, "cancelled": true}

// homeStates はホームの組の行の状態（GET login/homes/{hid} の応答）。
var homeStates = map[string]bool{"waiting": true, "done": true, "left": true, "cancelled": true, "ended": true, "failed": true}

// homeAccounts はホームの組の応答の、こちらのアカウントの状態（"" はふつう）。
var homeAccounts = map[string]bool{"": true, "gone": true, "revoked": true}

// validHomeCert はホームの証明 1 つの形（長さ・頭・使える字）だけを確かめる（署名は auth-service が確かめる）。
func validHomeCert(c string) bool {
	return len(c) <= MaxHomeCertLen && strings.HasPrefix(c, HomeCertPrefix) && certCharsRe.MatchString(c[len(HomeCertPrefix):])
}

// validHomeCerts はログインの応答に添えるホームの証明の形（数と 1 つずつの形）。
func validHomeCerts(certs []string) bool {
	if len(certs) > MaxHomeCerts {
		return false
	}
	for _, c := range certs {
		if !validHomeCert(c) {
			return false
		}
	}
	return true
}

// validMoveCerts は証明の鎖の形（数・長さ・頭・使える字）だけを確かめる（署名は auth-service が確かめる）。
func validMoveCerts(certs []string) bool {
	if len(certs) > MaxMoveChain {
		return false
	}
	for _, c := range certs {
		if len(c) > MaxMoveCertLen || !strings.HasPrefix(c, MoveCertPrefix) || !certCharsRe.MatchString(c[len(MoveCertPrefix):]) {
			return false
		}
	}
	return true
}

// certCharsRe は証明の本体（base64url の 2 つを「.」でつないだもの）の字。
var certCharsRe = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

// validMovePeers は予約の応答の「本人が許可していた鯖」の形。
func validMovePeers(ps []MovePeer) bool {
	if len(ps) > MaxMovePeers {
		return false
	}
	for _, p := range ps {
		if !NodeIDRe.MatchString(p.NodeID) || len(p.Name) > 200 || !utf8.ValidString(p.Name) {
			return false
		}
	}
	return true
}

// CleanLoginResponse は共通ログインの応答の本文を、決まった形に読み直して返す（知らない項目は誤り）。
// status が 200 番台でなければ {"error": "..."} の形だけを認める（204 は本文なし）。
func CleanLoginResponse(r LoginRoute, method string, status int, body []byte) ([]byte, error) {
	if len(body) > MaxLoginRespBytes {
		return nil, errors.New("protocol: login response too large")
	}
	if status == 204 {
		if len(bytes.TrimSpace(body)) != 0 {
			return nil, errors.New("protocol: body on 204")
		}
		return nil, nil
	}
	if status < 200 || status >= 300 {
		var e LoginError
		if err := strictDecode(body, &e); err != nil || !loginErrorRe.MatchString(e.Error) {
			return nil, errors.New("protocol: bad login error body")
		}
		return json.Marshal(e)
	}
	switch {
	case r.Kind == LoginKey && method == "GET":
		var v LoginKeyResp
		if err := strictDecode(body, &v); err != nil {
			return nil, err
		}
		if !kidRe.MatchString(v.KID) || len(v.Pub) != 44 || len(v.WebOrigin) > 200 {
			return nil, errors.New("protocol: bad login key")
		}
		return json.Marshal(v)
	case (r.Kind == LoginRequests && method == "POST") || (r.Kind == LoginRequest && method == "GET"):
		var v LoginRequestResp
		if err := strictDecode(body, &v); err != nil {
			return nil, err
		}
		if !loginStates[v.State] || len(v.Assertion) > MaxAssertionLen || (v.Assertion != "") != (v.State == "approved") {
			return nil, errors.New("protocol: bad login request state")
		}
		if r.Kind == LoginRequests && v.State != "pending" {
			return nil, errors.New("protocol: bad login request state")
		}
		if (len(v.Moves) > 0 && v.State != "approved") || !validMoveCerts(v.Moves) {
			return nil, errors.New("protocol: bad login moves")
		}
		if (len(v.Homes) > 0 && v.State != "approved") || !validHomeCerts(v.Homes) {
			return nil, errors.New("protocol: bad login homes")
		}
		// 予約は引っ越し（mid）か、ホームを増やす（hid）のどちらか 1 つ。予約でなければどちらも無い
		scheduled := v.State == "scheduled"
		mid, hid := UUIDRe.MatchString(v.Mid), UUIDRe.MatchString(v.Hid)
		if (v.Mid != "" && !mid) || (v.Hid != "" && !hid) || (mid && hid) || scheduled != (mid || hid) || scheduled != (v.At > 0) ||
			(len(v.Peers) > 0 && !scheduled) || !validMovePeers(v.Peers) {
			return nil, errors.New("protocol: bad login move schedule")
		}
		return json.Marshal(v)
	case r.Kind == LoginGrant && method == "GET":
		var v LoginGrantResp
		if err := strictDecode(body, &v); err != nil {
			return nil, err
		}
		if !loginReasons[v.Reason] || (v.Active && v.Reason != "") {
			return nil, errors.New("protocol: bad login grant")
		}
		if (v.Reason == "moved") != (v.MovedTo != "") || (v.MovedTo != "" && !NodeIDRe.MatchString(v.MovedTo)) {
			return nil, errors.New("protocol: bad login grant moved_to")
		}
		if v.Moving != nil && !validMoving(v.Active, v.Moving) {
			return nil, errors.New("protocol: bad login grant moving")
		}
		if v.AddingHome != nil && (!validMoving(v.Active, v.AddingHome) || v.Moving != nil) {
			return nil, errors.New("protocol: bad login grant adding_home")
		}
		if v.Hid != "" && (v.Reason != "left" || !UUIDRe.MatchString(v.Hid)) {
			return nil, errors.New("protocol: bad login grant hid")
		}
		if v.ClosingAt < 0 || v.ClosingAt > maxClosingAt || (v.ClosingAt != 0 && !v.Active) {
			return nil, errors.New("protocol: bad login grant closing_at")
		}
		if v.Name != "" && (!v.Active || !validLoginName(v.Name)) {
			return nil, errors.New("protocol: bad login grant name")
		}
		return json.Marshal(v)
	case r.Kind == LoginMove && method == "GET":
		var v LoginMoveResp
		if err := strictDecode(body, &v); err != nil {
			return nil, err
		}
		if !moveStates[v.State] || (v.State == "waiting") != (v.At > 0) || (v.State == "done") != (len(v.Chain) > 0) || !validMoveCerts(v.Chain) {
			return nil, errors.New("protocol: bad login move")
		}
		return json.Marshal(v)
	case r.Kind == LoginHome && method == "GET":
		var v LoginHomeResp
		if err := strictDecode(body, &v); err != nil {
			return nil, err
		}
		if !homeStates[v.State] || !homeAccounts[v.Account] || !validMovePeers(v.Peers) {
			return nil, errors.New("protocol: bad login home")
		}
		// at は予約中だけ。こちらの足す証明は決まったあと（done・left・ended）だけで、done には必ず。外す証明は left には必ず。
		// ended にも添えてよい（答えた鯖の行が peer_left のとき、聞いてきた鯖の外す証明を返す。Docs/AuroraLoginMultiHome.md 6.2・PR #48 再見直し）
		certOK := v.Cert == "" || validHomeCert(v.Cert)
		leftOK := v.LeftCert == "" || validHomeCert(v.LeftCert)
		hasCert := v.State == "done" || v.State == "left" || v.State == "ended"
		if (v.State == "waiting") != (v.At > 0) || v.At < 0 || !certOK || !leftOK ||
			(v.State == "done" && v.Cert == "") || (v.Cert != "" && !hasCert) ||
			(v.State == "left" && v.LeftCert == "") || (v.LeftCert != "" && v.State != "left" && v.State != "ended") {
			return nil, errors.New("protocol: bad login home state")
		}
		return json.Marshal(v)
	}
	return nil, errors.New("protocol: unexpected login response")
}

// LoginRespLimit は、相手の名乗りに応じた、共通ログインの応答の大きさの上限（相手から読むとき。古い版の相手は大きな応答を返さない）。
func LoginRespLimit(move, multiHome bool) int {
	switch {
	case move && multiHome:
		return MaxLoginRespBytes
	case move:
		return MaxLoginRespBytesV2
	}
	return MaxLoginRespBytesV1
}

// validMoving は予約中の知らせ（moving・adding_home）の形。有効な許可にだけ付く。
func validMoving(active bool, m *LoginMoving) bool {
	return active && m.At > 0 && len(m.ToName) <= 200 && utf8.ValidString(m.ToName)
}

// DropLoginMultiHome は、ホームを増やすを知らない相手（hello・心拍で login_multihome と login_move の両方を名乗らない）に返す前に、
// 検査済みの応答から新しい項目を落とす（Docs/AuroraLoginMultiHome.md 7.7）：ホームの証明・増やす予約の知らせは落とし、
// 理由 left は revoked にする。増やす予約（scheduled の hid）は、増やす要求を出した相手（= 新しい版）にしか起きないので、
// 名乗らない相手に返そうとしたら誤り（返さない）。login/homes はそのまま（名乗らない相手は聞いてこない）。
// その版の上限（8 KiB）を超えたら誤り（返さない）。
func DropLoginMultiHome(r LoginRoute, method string, status int, clean []byte) ([]byte, error) {
	if status < 200 || status >= 300 || status == 204 {
		return clean, nil
	}
	out, err := dropLoginMultiHome(r, method, clean)
	if err != nil {
		return nil, err
	}
	if len(out) > MaxLoginRespBytesV2 {
		return nil, errors.New("protocol: login response too large for a peer without login_multihome")
	}
	return out, nil
}

func dropLoginMultiHome(r LoginRoute, method string, clean []byte) ([]byte, error) {
	switch {
	case (r.Kind == LoginRequests && method == "POST") || (r.Kind == LoginRequest && method == "GET"):
		var v LoginRequestResp
		if err := json.Unmarshal(clean, &v); err != nil {
			return nil, err
		}
		if v.Hid != "" {
			return nil, errors.New("protocol: add_home schedule for an old peer")
		}
		if len(v.Homes) == 0 {
			return clean, nil
		}
		v.Homes = nil
		return json.Marshal(v)
	case r.Kind == LoginGrant && method == "GET":
		var v LoginGrantResp
		if err := json.Unmarshal(clean, &v); err != nil {
			return nil, err
		}
		if v.Reason != "left" && v.AddingHome == nil && v.Hid == "" {
			return clean, nil
		}
		if v.Reason == "left" {
			v.Reason = "revoked"
		}
		v.Hid, v.AddingHome = "", nil
		return json.Marshal(v)
	}
	return clean, nil
}

// DowngradeLoginResponse は、引っ越しを知らない古い版の相手（hello・心拍で login_move を名乗らない）に返す前に、
// 検査済みの応答から新しい項目を落とす（Docs/AuroraLoginMove.md 6.6）：証明の鎖・予約中の知らせ・引っ越し先は落とし、
// 理由 moved は revoked にする。古い版の上限（4 KiB）を超えたら誤り（返さない）。予約（scheduled）と login/moves は、
// 引っ越しの要求を出した相手（= 新しい版）にしか起きないので、そのまま返す。
func DowngradeLoginResponse(r LoginRoute, method string, status int, clean []byte) ([]byte, error) {
	if status < 200 || status >= 300 || status == 204 {
		return clean, nil
	}
	switch {
	case (r.Kind == LoginRequests && method == "POST") || (r.Kind == LoginRequest && method == "GET"):
		var v LoginRequestResp
		if err := json.Unmarshal(clean, &v); err != nil {
			return nil, err
		}
		if len(v.Moves) == 0 {
			return clean, nil
		}
		v.Moves = nil
		clean, _ = json.Marshal(v)
	case r.Kind == LoginGrant && method == "GET":
		var v LoginGrantResp
		if err := json.Unmarshal(clean, &v); err != nil {
			return nil, err
		}
		if v.Reason != "moved" && v.Moving == nil && v.MovedTo == "" && v.ClosingAt == 0 {
			return clean, nil
		}
		if v.Reason == "moved" {
			v.Reason = "revoked"
		}
		v.MovedTo, v.Moving, v.ClosingAt = "", nil, 0
		clean, _ = json.Marshal(v)
	}
	if len(clean) > MaxLoginRespBytesV1 {
		return nil, errors.New("protocol: login response too large for an old peer")
	}
	return clean, nil
}

// maxClosingAt は closing_at の上限（9999-12-31。おかしな値を受けない）。
const maxClosingAt = 253402300799

// DropLoginClose は、閉鎖の予告を知らない相手（hello・心拍で login_close を名乗らない）に返す前に、
// 検査済みの許可の確かめの応答から closing_at を落とす（Docs/AuroraLoginMove.md 6.4・6.6。古い版は知らない項目を誤りにするため）。
// 引っ越しを知らない相手には、このあと DowngradeLoginResponse も通す。
func DropLoginClose(r LoginRoute, method string, status int, clean []byte) ([]byte, error) {
	if r.Kind != LoginGrant || method != "GET" || status != 200 {
		return clean, nil
	}
	var v LoginGrantResp
	if err := json.Unmarshal(clean, &v); err != nil {
		return nil, err
	}
	if v.ClosingAt == 0 {
		return clean, nil
	}
	v.ClosingAt = 0
	return json.Marshal(v)
}

// MaxLoginNameBytes は許可の確かめの name の上限（バイト。表示名は 30 文字まで。余裕を持たせる）。
const MaxLoginNameBytes = 200

// validLoginName は許可の確かめの name の形（UTF-8・上限まで・制御文字なし。中身の整えは auth-service がする）。
func validLoginName(s string) bool {
	if len(s) > MaxLoginNameBytes || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// DropLoginName は、許可の確かめの name を知らない相手（hello・心拍で login_name を名乗らない）に返す前に、
// 検査済みの応答から name を落とす（Docs/AuroraLoginIdServer.md 1.6。古い版は知らない項目を誤りにするため）。
func DropLoginName(r LoginRoute, method string, status int, clean []byte) ([]byte, error) {
	if r.Kind != LoginGrant || method != "GET" || status != 200 {
		return clean, nil
	}
	var v LoginGrantResp
	if err := json.Unmarshal(clean, &v); err != nil {
		return nil, err
	}
	if v.Name == "" {
		return clean, nil
	}
	v.Name = ""
	return json.Marshal(v)
}

// LoginStatusOK は共通ログインで相手から受け取ってよい応答の状態か（ほかは相手の不調として 502）。
func LoginStatusOK(status int) bool {
	switch status {
	case 200, 201, 204, 400, 403, 404, 409, 410, 429:
		return true
	}
	return false
}

// strictDecode は JSON を 1 つだけ、知らない項目なしで読む。
func strictDecode(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("protocol: bad json")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("protocol: trailing data")
	}
	return nil
}
