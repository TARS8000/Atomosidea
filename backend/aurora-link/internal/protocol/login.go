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
	"unicode/utf8"
)

const (
	// LoginPathPrefix は "/aurora/v1/" より後ろの、共通ログインの口の頭。
	LoginPathPrefix = "login/"
	// MaxLoginBodyBytes は相手から来る本文（ログインの要求）の上限。
	MaxLoginBodyBytes = 4 << 10
	// MaxLoginRespBytes は共通ログインの応答（証明を含む）の上限。引っ越しの証明の鎖（4 つ）が入るので 8 KiB
	// （Docs/AuroraLoginMove.md 6.6。鎖などの新しい項目は login_move を名乗った相手にだけ送るので、古い版の 4 KiB には当たらない）。
	MaxLoginRespBytes = 8 << 10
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
	}
	return "invalid"
}

// LoginRoute は検証済みの共通ログインの口。
type LoginRoute struct {
	Kind LoginKind
	ID   string // LoginRequest の rid・LoginGrant の gid・LoginMove の mid（UUIDRe）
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
	}
	return ""
}

// Allows はその口で使ってよいメソッドか。
func (r LoginRoute) Allows(method string) bool {
	switch r.Kind {
	case LoginKey, LoginGrant, LoginMove:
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

// HasMoveFields は引っ越しの新しい項目（purpose・to_sub）を持つか（古い版の相手には送らない）。
func (b LoginRequestBody) HasMoveFields() bool { return b.Purpose != "" || b.ToSub != "" }

const (
	// PurposeLogin はふつうのログインの要求（省略と同じ）、PurposeMove は引っ越しの要求。
	PurposeLogin = "login"
	PurposeMove  = "move"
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
	case PurposeMove:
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
type LoginRequestResp struct {
	State     string     `json:"state"`
	Assertion string     `json:"assertion,omitempty"`
	Moves     []string   `json:"moves,omitempty"`
	Mid       string     `json:"mid,omitempty"`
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
type LoginGrantResp struct {
	Active    bool         `json:"active"`
	Reason    string       `json:"reason,omitempty"`
	MovedTo   string       `json:"moved_to,omitempty"`
	Moving    *LoginMoving `json:"moving,omitempty"`
	ClosingAt int64        `json:"closing_at,omitempty"`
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

// LoginError は 200 番台以外の応答（{"error": "<英小文字・_ の短い印>"}）。
type LoginError struct {
	Error string `json:"error"`
}

var loginErrorRe = regexp.MustCompile(`^[a-z_]{1,40}$`)

// LoginStates は要求の状態（scheduled は引っ越しの予約）。
var loginStates = map[string]bool{"pending": true, "approved": true, "denied": true, "scheduled": true}

// loginReasons は許可が無効なときの理由（moved は引っ越した）。
var loginReasons = map[string]bool{"": true, "revoked": true, "gone": true, "admin": true, "disabled": true, "not_shared": true, "moved": true}

// moveStates は引っ越しの状態。
var moveStates = map[string]bool{"waiting": true, "done": true, "cancelled": true}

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
		scheduled := v.State == "scheduled"
		if scheduled != UUIDRe.MatchString(v.Mid) || scheduled != (v.At > 0) || (len(v.Peers) > 0 && !scheduled) || !validMovePeers(v.Peers) {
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
		if v.Moving != nil && (!v.Active || v.Moving.At <= 0 || len(v.Moving.ToName) > 200 || !utf8.ValidString(v.Moving.ToName)) {
			return nil, errors.New("protocol: bad login grant moving")
		}
		if v.ClosingAt < 0 || v.ClosingAt > maxClosingAt || (v.ClosingAt != 0 && !v.Active) {
			return nil, errors.New("protocol: bad login grant closing_at")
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
	}
	return nil, errors.New("protocol: unexpected login response")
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
