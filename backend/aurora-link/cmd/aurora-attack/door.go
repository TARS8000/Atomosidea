package main

// door：自動公開モードの扉（Docs/AuroraLink.md 4.14.2）に依頼を 1 つ送り、答えを 1 行の JSON で出す。
//
// 送る本体（どれか 1 つ）：
//   --dir D        D の鍵で作った正しい公開カード（invite.CreateCard。--name・--card-endpoint で中身を決める）
//   --card S       S をそのままカードとして送る
//   --garbage N    カードの形だけ似せた N 文字の乱数（表示できる ASCII。扉は `AURN invalid` を返すはず）
//   --raw-hex H    `AURJ` も付けずに H（16 進）をそのまま 1 フレームの本体として送る（--raw になる）
//
// 送り方：既定は本番と同じ tcpbind.DoorRequest（宛先の確かめ・10 秒・答えの形の確かめ。--allow-loopback は試験だけ）。
// --raw は自前で 1 フレームを書き、相手が閉じるまで（--timeout まで）受け取ったバイトを全部数える
// （扉が閉じている鯖が「何も返さずに切る」＝ 0 バイトを確かめる）。
//
// 結果：reply_prefix（AURA・AURN・空）、reason（AURN の理由）、card_*（AURA で返ったカードを ParseCard で読んだもの）、
// bytes_received（--raw は実際の数。既定の送り方では答えがあれば 2 ＋本体、無ければ -1＝分からない）、
// error_kind（closed＝答えずに切られた・timeout・bad_reply・destination・dial・other）。

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"strings"
	"time"

	"aurora-link/internal/invite"
	"aurora-link/internal/tcpbind"
)

// doorOptions は door の 1 回分（cmdDoor が旗から作る。試験は直に作る）。
type doorOptions struct {
	endpoint      string
	body          []byte
	source        string // identity | card | garbage | raw
	nodeID        string // --dir のときの自分のノード ID
	raw           bool
	allowLoopback bool
	timeout       time.Duration
}

// doorResult は door の結果（1 行の JSON）。
type doorResult struct {
	Endpoint      string   `json:"endpoint"`
	Mode          string   `json:"mode"`   // door_request | raw
	Source        string   `json:"source"` // identity | card | garbage | raw
	NodeID        string   `json:"node_id,omitempty"`
	BytesSent     int      `json:"bytes_sent"`
	Replied       bool     `json:"replied"`
	ReplyPrefix   string   `json:"reply_prefix"`
	Reason        string   `json:"reason,omitempty"`
	CardValid     bool     `json:"card_valid"`
	CardNodeID    string   `json:"card_node_id,omitempty"`
	CardName      string   `json:"card_name,omitempty"`
	CardEndpoints []string `json:"card_endpoints,omitempty"`
	CardError     string   `json:"card_error,omitempty"`
	BytesReceived int64    `json:"bytes_received"`
	ClosedByPeer  bool     `json:"closed_by_peer"`
	ErrorKind     string   `json:"error_kind,omitempty"`
	Error         string   `json:"error,omitempty"`
	ElapsedMS     int64    `json:"elapsed_ms"`
}

// maxDoorRead は --raw で受け取るバイトの上限（答えは 1 フレーム 2 ＋ 4100 バイトまで。それより多ければ数えるのを止める）。
const maxDoorRead = 64 << 10

func cmdDoor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("door", flag.ContinueOnError)
	endpoint := fs.String("endpoint", "", "tcp://host:port of the edge TCP transport")
	dir := fs.String("dir", "", "key directory: send a valid public card made from this identity")
	name := fs.String("name", "aurora-attack", "node name in the card (with --dir)")
	var cardEPs multiFlag
	fs.Var(&cardEPs, "card-endpoint", "endpoint written in the card (with --dir; repeatable, comma separated)")
	card := fs.String("card", "", "send this string as the card")
	garbage := fs.Int("garbage", 0, "send a card-looking random printable string of this length")
	rawHex := fs.String("raw-hex", "", "send these bytes (hex) as the whole frame body, without AURJ (implies --raw)")
	raw := fs.Bool("raw", false, "write the frame ourselves and count every byte received until the peer closes")
	allowLoopback := fs.Bool("allow-loopback", false, "allow loopback destinations (tests only; tcpbind.DoorRequest)")
	timeout := fs.Duration("timeout", 15*time.Second, "overall timeout")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if !strings.HasPrefix(*endpoint, "tcp://") {
		return fmt.Errorf("%w: --endpoint must be tcp://host:port", errUsage)
	}
	if *timeout <= 0 || *timeout > 2*time.Minute {
		return fmt.Errorf("%w: --timeout out of range", errUsage)
	}
	n := 0
	for _, set := range []bool{*dir != "", *card != "", *garbage != 0, *rawHex != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("%w: give exactly one of --dir, --card, --garbage, --raw-hex", errUsage)
	}
	o := doorOptions{endpoint: *endpoint, raw: *raw, allowLoopback: *allowLoopback, timeout: *timeout}
	switch {
	case *dir != "":
		id, _, err := loadIdentity(*dir)
		if err != nil {
			return err
		}
		c, err := invite.CreateCard(id, *name, splitEndpoints(cardEPs), time.Now())
		if err != nil {
			return err
		}
		o.body, o.source, o.nodeID = tcpbind.DoorRequestBody(c), "identity", id.NodeID
	case *card != "":
		if len(*card)+len(tcpbind.DoorRequestPrefix) > tcpbind.MaxDoorBody {
			return fmt.Errorf("%w: --card too long", errUsage)
		}
		o.body, o.source = tcpbind.DoorRequestBody(*card), "card"
	case *garbage != 0:
		if *garbage < 1 || *garbage+len(tcpbind.DoorRequestPrefix) > tcpbind.MaxDoorBody {
			return fmt.Errorf("%w: --garbage out of range", errUsage)
		}
		o.body, o.source = tcpbind.DoorRequestBody(garbageCard(*garbage)), "garbage"
	default:
		b, err := hex.DecodeString(*rawHex)
		if err != nil || len(b) == 0 || len(b) > 65535 {
			return fmt.Errorf("%w: --raw-hex must be 1..65535 bytes of hex", errUsage)
		}
		o.body, o.source, o.raw = b, "raw", true
	}
	emit(runDoor(ctx, o))
	return nil
}

// garbageCard はカードの頭（auroracard1.）に似せた、署名の通らない n 文字（表示できる ASCII）を作る。
func garbageCard(n int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_."
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	s := invite.CardPrefix + string(b)
	return s[:n]
}

func runDoor(ctx context.Context, o doorOptions) doorResult {
	res := doorResult{Endpoint: o.endpoint, Mode: "door_request", Source: o.source, NodeID: o.nodeID, BytesReceived: -1}
	start := time.Now()
	defer func() { res.ElapsedMS = time.Since(start).Milliseconds() }()
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	if o.raw {
		res.Mode = "raw"
		reply, err := rawDoor(ctx, o, &res)
		if err == nil && reply != nil {
			fillReply(&res, reply)
		}
		return res
	}
	res.BytesSent = 2 + len(o.body)
	reply, err := tcpbind.DoorRequest(ctx, o.endpoint, o.body, o.allowLoopback)
	if err != nil {
		res.ErrorKind, res.Error = doorErrKind(err), err.Error()
		res.ClosedByPeer = errors.Is(err, tcpbind.ErrDoorClosed)
		return res
	}
	res.BytesReceived = int64(2 + len(reply))
	res.ClosedByPeer = true // DoorRequest は答えを 1 つ読んだら閉じる（相手も書いたら閉じる）
	fillReply(&res, reply)
	return res
}

func doorErrKind(err error) string {
	switch {
	case errors.Is(err, tcpbind.ErrDoorClosed):
		return "closed"
	case errors.Is(err, tcpbind.ErrDoorTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, tcpbind.ErrDoorBadReply):
		return "bad_reply"
	case errors.Is(err, tcpbind.ErrDestinationNotAllowed):
		return "destination"
	case strings.Contains(err.Error(), "dial"):
		return "dial"
	default:
		return "other"
	}
}

// fillReply は答えの本体（頭を含む）を結果に書く。AURA なら返ったカードを読む。
func fillReply(res *doorResult, reply []byte) {
	res.Replied = true
	if len(reply) < len(tcpbind.DoorAcceptPrefix) {
		res.ErrorKind = "bad_reply"
		return
	}
	res.ReplyPrefix = string(reply[:len(tcpbind.DoorAcceptPrefix)])
	rest := string(reply[len(tcpbind.DoorAcceptPrefix):])
	switch res.ReplyPrefix {
	case tcpbind.DoorRefusePrefix:
		res.Reason = truncate(rest, 64)
	case tcpbind.DoorAcceptPrefix:
		inv, err := invite.ParseCard(rest, time.Now())
		if err != nil {
			res.CardError = err.Error()
			return
		}
		res.CardValid, res.CardNodeID, res.CardName, res.CardEndpoints = true, inv.NodeID, inv.Name, inv.Endpoints
	default:
		res.ErrorKind = "bad_reply"
		res.ReplyPrefix = truncate(hex.EncodeToString(reply[:len(tcpbind.DoorAcceptPrefix)]), 16)
	}
}

// rawDoor は 1 フレーム（2 バイトの長さ＋本体）を書き、相手が閉じるか期限まで読み続けて、受け取ったバイトを全部数える。
// 最初のフレームが全部届いていればその本体を返す。
func rawDoor(ctx context.Context, o doorOptions, res *doorResult) ([]byte, error) {
	// 形だけ本番と同じに確かめる（--raw は宛先の決まりを見ない。攻撃者の道具なので）
	if _, err := tcpbind.ParseEndpoint(o.endpoint); err != nil {
		res.ErrorKind, res.Error = "other", err.Error()
		return nil, err
	}
	addr := strings.TrimPrefix(o.endpoint, "tcp://")
	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		res.ErrorKind, res.Error = "dial", err.Error()
		if ctx.Err() != nil {
			res.ErrorKind = "timeout"
		}
		return nil, err
	}
	defer nc.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	}
	frame := binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(o.body)), uint16(len(o.body)))
	frame = append(frame, o.body...)
	n, werr := nc.Write(frame)
	res.BytesSent = n
	res.BytesReceived = 0

	var got []byte
	buf := make([]byte, 4096)
	var rerr error
	for {
		k, err := nc.Read(buf)
		if k > 0 && len(got) < maxDoorRead {
			got = append(got, buf[:min(k, maxDoorRead-len(got))]...)
		}
		res.BytesReceived += int64(k)
		if err != nil {
			rerr = err
			break
		}
		if res.BytesReceived > maxDoorRead {
			rerr = errors.New("too much data")
			break
		}
	}
	res.ClosedByPeer = isClosed(rerr)
	var reply []byte
	if len(got) >= 2 {
		if l := int(binary.BigEndian.Uint16(got[:2])); len(got) >= 2+l {
			reply = got[2 : 2+l]
		}
	}
	switch {
	case reply != nil:
	case res.ClosedByPeer && res.BytesReceived == 0:
		res.ErrorKind = "closed"
	case res.ClosedByPeer:
		res.ErrorKind = "bad_reply"
	case rerr != nil && (errors.Is(rerr, context.DeadlineExceeded) || isTimeout(rerr)):
		res.ErrorKind = "timeout"
	default:
		res.ErrorKind = "other"
	}
	if werr != nil && res.ErrorKind == "" && reply == nil {
		res.ErrorKind = "closed"
	}
	if rerr != nil && reply == nil {
		res.Error = rerr.Error()
	}
	if reply == nil {
		return nil, errors.New("no reply")
	}
	return reply, nil
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
