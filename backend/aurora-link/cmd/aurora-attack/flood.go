package main

// tcp-flood：鍵を知らないまま edge の TCP の待ち受けに接続を開き続け、フレームを流す（または黙って持つ）。
// tcpbind の守り（形の違うフレームですぐ切る・未認証の接続が device に渡せる量・未認証の枠の追い出し・AuthTimeout）が
// 効くこと、その間も正しい相手がつながることを通し試験（run_e2e.py の 12）で確かめる。
//
//	--frame none      何も送らずに持つ（未認証の枠を埋める）
//	--frame tiny      長さ 1 のフレーム（WireGuard の形でない。すぐ切られるはず）
//	--frame valid4    長さ 32 の type 4（transport）のフレーム（形は正しいが鍵がない。device に渡るのは少しだけ）
//	--frame malformed 長さ 60 の type 9 のフレーム（すぐ切られるはず）
//
// 切られたら --reconnect-delay だけ待ってつなぎ直す（--duration まで）。結果は 1 行の JSON。

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"time"
)

const maxFloodConns = 64

func floodFrame(kind string) ([]byte, error) {
	var payload []byte
	switch kind {
	case "none":
		// 何も送らない
		return nil, nil
	case "tiny":
		payload = []byte{4}
	case "valid4":
		payload = make([]byte, 32)
		_, _ = rand.Read(payload[4:])
		payload[0] = 4 // transport。receiver index は乱数なので device は捨てる
	case "malformed":
		payload = make([]byte, 60)
		_, _ = rand.Read(payload)
		payload[0] = 9
	default:
		return nil, fmt.Errorf("%w: --frame must be none|tiny|valid4|malformed", errUsage)
	}
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(payload))), payload...), nil
}

type floodConnResult struct {
	closedByPeer bool
	lifetime     time.Duration
	frames       int
	received     int64
}

func cmdTCPFlood(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("tcp-flood", flag.ContinueOnError)
	addr := fs.String("addr", "", "host:port of the edge TCP transport")
	conns := fs.Int("conns", 8, "concurrent connections")
	frame := fs.String("frame", "none", "none|tiny|valid4|malformed")
	duration := fs.Duration("duration", 15*time.Second, "how long to keep going")
	reconnectDelay := fs.Duration("reconnect-delay", 0, "wait before reconnecting after the peer closed a connection")
	noReconnect := fs.Bool("once", false, "open each connection once (no reconnect)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *addr == "" {
		return fmt.Errorf("%w: --addr is required", errUsage)
	}
	if *conns < 1 || *conns > maxFloodConns {
		return fmt.Errorf("%w: --conns out of range", errUsage)
	}
	if *duration <= 0 || *duration > 10*time.Minute {
		return fmt.Errorf("%w: --duration out of range", errUsage)
	}
	if _, err := floodFrame(*frame); err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, *duration)
	defer cancel()

	var (
		mu       sync.Mutex
		results  []floodConnResult
		dialErrs int
		opened   int
	)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < *conns; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dctx.Err() == nil {
				var d net.Dialer
				c, err := d.DialContext(dctx, "tcp", *addr)
				if err != nil {
					mu.Lock()
					dialErrs++
					mu.Unlock()
					sleepCtx(dctx, 200*time.Millisecond)
					continue
				}
				mu.Lock()
				opened++
				mu.Unlock()
				r := floodOne(dctx, c, *frame)
				mu.Lock()
				if len(results) < 100000 {
					results = append(results, r)
				}
				mu.Unlock()
				if *noReconnect {
					return
				}
				if r.closedByPeer {
					sleepCtx(dctx, *reconnectDelay)
				}
			}
		}()
	}
	wg.Wait()

	var closed, frames int
	var received int64
	var lifetimes []int64
	for _, r := range results {
		frames += r.frames
		received += r.received
		if r.closedByPeer {
			closed++
			lifetimes = append(lifetimes, r.lifetime.Milliseconds())
		}
	}
	sort.Slice(lifetimes, func(i, j int) bool { return lifetimes[i] < lifetimes[j] })
	pick := func(q float64) int64 {
		if len(lifetimes) == 0 {
			return -1
		}
		return lifetimes[min(len(lifetimes)-1, int(q*float64(len(lifetimes))))]
	}
	emit(map[string]any{
		"addr":             *addr,
		"frame":            *frame,
		"conns":            *conns,
		"opened":           opened,
		"dial_errors":      dialErrs,
		"closed_by_peer":   closed,
		"frames_sent":      frames,
		"bytes_received":   received,
		"closed_ms_min":    pick(0),
		"closed_ms_median": pick(0.5),
		"closed_ms_max":    pick(1),
		"elapsed_ms":       time.Since(start).Milliseconds(),
	})
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// floodOne は 1 本の接続でフレームを流し（none なら黙って）、相手が切るか ctx が終わるまで待つ。
func floodOne(ctx context.Context, c net.Conn, kind string) floodConnResult {
	defer c.Close()
	start := time.Now()
	var res floodConnResult
	readDone := make(chan struct{})
	var received int64
	var readErr error
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			received += int64(n)
			if err != nil {
				readErr = err
				return
			}
			if received > maxReadBytes {
				readErr = errors.New("too much data")
				return
			}
		}
	}()
	stopWrite := make(chan struct{})
	writeDone := make(chan int)
	go func() {
		n := 0
		defer func() { writeDone <- n }()
		if kind == "none" {
			return
		}
		for {
			select {
			case <-stopWrite:
				return
			default:
			}
			f, _ := floodFrame(kind)
			_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Write(f); err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					// 相手が読むのを止めた（未認証の上限）。切られるまで待つ
					select {
					case <-stopWrite:
						return
					case <-time.After(200 * time.Millisecond):
					}
					continue
				}
				return
			}
			n++
		}
	}()
	select {
	case <-readDone:
		res.closedByPeer = readErr != nil && (errors.Is(readErr, io.EOF) || isClosed(readErr))
	case <-ctx.Done():
	}
	res.lifetime = time.Since(start)
	close(stopWrite)
	_ = c.Close()
	<-readDone
	res.frames = <-writeDone
	res.received = received
	return res
}
