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
)

const (
	// LoginPathPrefix は "/aurora/v1/" より後ろの、共通ログインの口の頭。
	LoginPathPrefix = "login/"
	// MaxLoginBodyBytes は相手から来る本文（ログインの要求）の上限。
	MaxLoginBodyBytes = 4 << 10
	// MaxLoginRespBytes は共通ログインの応答（証明を含む）の上限。
	MaxLoginRespBytes = 4 << 10
	// MaxLoginRequestTTL は要求の期限（exp）を今からどこまで先にしてよいか。
	MaxLoginRequestTTL = 15 * time.Minute
	// MaxAssertionLen は証明（auroralogin1. ...）の長さの上限。
	MaxAssertionLen = 2048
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
	}
	return "invalid"
}

// LoginRoute は検証済みの共通ログインの口。
type LoginRoute struct {
	Kind LoginKind
	ID   string // LoginRequest の rid・LoginGrant の gid（UUIDRe）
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
	}
	return ""
}

// Allows はその口で使ってよいメソッドか。
func (r LoginRoute) Allows(method string) bool {
	switch r.Kind {
	case LoginKey, LoginGrant:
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
type LoginRequestBody struct {
	V        int    `json:"v"`
	RID      string `json:"rid"`
	CodeHash string `json:"code_hash"`
	Exp      int64  `json:"exp"`
}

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
	return req, nil
}

// LoginKeyResp は GET login/key の応答。
type LoginKeyResp struct {
	KID       string `json:"kid"`
	Pub       string `json:"pub"`
	WebOrigin string `json:"web_origin,omitempty"`
}

// LoginRequestResp は GET login/requests/{rid} の応答（POST の 201 も {"state":"pending"}）。
type LoginRequestResp struct {
	State     string `json:"state"`
	Assertion string `json:"assertion,omitempty"`
}

// LoginGrantResp は GET login/grants/{gid} の応答。
type LoginGrantResp struct {
	Active bool   `json:"active"`
	Reason string `json:"reason,omitempty"`
}

// LoginError は 200 番台以外の応答（{"error": "<英小文字・_ の短い印>"}）。
type LoginError struct {
	Error string `json:"error"`
}

var loginErrorRe = regexp.MustCompile(`^[a-z_]{1,40}$`)

// LoginStates は要求の状態。
var loginStates = map[string]bool{"pending": true, "approved": true, "denied": true}

// loginReasons は許可が無効なときの理由。
var loginReasons = map[string]bool{"": true, "revoked": true, "gone": true, "admin": true, "disabled": true, "not_shared": true}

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
		return json.Marshal(v)
	case r.Kind == LoginGrant && method == "GET":
		var v LoginGrantResp
		if err := strictDecode(body, &v); err != nil {
			return nil, err
		}
		if !loginReasons[v.Reason] || (v.Active && v.Reason != "") {
			return nil, errors.New("protocol: bad login grant")
		}
		return json.Marshal(v)
	}
	return nil, errors.New("protocol: unexpected login response")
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
