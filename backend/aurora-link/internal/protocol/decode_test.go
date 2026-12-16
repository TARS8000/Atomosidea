package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// {"videos":[0,0,...]}（1 MiB）は、要素を 1 つ読んだところで誤りにする（json.Unmarshal は全部の要素に
// Video を確保してから型の誤りを返し、1 MiB の本文で約 190 MiB を使っていた）。
func TestDecodeVideoListBoundedAllocation(t *testing.T) {
	var b bytes.Buffer
	b.WriteString(`{"videos":[0`)
	for b.Len() < MaxJSONBytes-4 {
		b.WriteString(",0")
	}
	b.WriteString("]}")
	body := b.Bytes()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := DecodeVideoList(body)
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "not an object") {
		t.Fatalf("err = %v", err)
	}
	if d := after.TotalAlloc - before.TotalAlloc; d > 8<<20 {
		t.Fatalf("decode allocated %d bytes for a %d-byte body", d, len(body))
	}

	// 101 個のオブジェクトは 101 個目で断る
	var many bytes.Buffer
	many.WriteString(`{"videos":[`)
	for i := 0; i <= MaxListItems; i++ {
		if i > 0 {
			many.WriteByte(',')
		}
		fmt.Fprintf(&many, `{"id":"v%09d","title":"t","created_at":"2026-01-01T00:00:00Z"}`, i)
	}
	many.WriteString("]}")
	if _, err := DecodeVideoList(many.Bytes()); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("101 items: %v", err)
	}
}

func TestDecodeVideoListShapes(t *testing.T) {
	good := `{"other":{"x":[1,2,3]},"videos":[{"id":"abc0123456","title":"t","description":"d","created_at":"2026-01-01T00:00:00Z","has_thumbnail":true,"extra":1}]}`
	l, err := DecodeVideoList([]byte(good))
	if err != nil || len(l.Videos) != 1 || l.Videos[0].ID != "abc0123456" || !l.Videos[0].HasThumbnail {
		t.Fatalf("good: %+v %v", l, err)
	}
	if l, err := DecodeVideoList([]byte(`{}`)); err != nil || l.Videos == nil || len(l.Videos) != 0 {
		t.Fatalf("empty: %+v %v", l, err)
	}
	if l, err := DecodeVideoList([]byte(`{"videos":null}`)); err != nil || l.Videos == nil {
		t.Fatalf("null: %+v %v", l, err)
	}
	for _, bad := range []string{
		`[]`, `{"videos":{}}`, `{"videos":[1]}`, `{"videos":["x"]}`, `{"videos":[[]]}`,
		`{"videos":[],"videos":[]}`, `{"videos":[]} x`, `{"videos":[{"id":1}]}`, `{"videos":[`, ``,
	} {
		if _, err := DecodeVideoList([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestDecodeSignalBoundedReports(t *testing.T) {
	var b bytes.Buffer
	b.WriteString(`{"type":"heartbeat","node_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","status":"ok","reports":[0`)
	for b.Len() < MaxSignalBytes-4 {
		b.WriteString(",0")
	}
	b.WriteString("]}")
	if _, err := DecodeSignal(b.Bytes()); err == nil {
		t.Fatal("array of numbers accepted")
	}
	reps := make([]string, MaxReports+1)
	for i := range reps {
		reps[i] = `{"node_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","reason":"r","at":1}`
	}
	body := `{"type":"heartbeat","node_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","status":"ok","reports":[` + strings.Join(reps, ",") + `]}`
	if _, err := DecodeSignal([]byte(body)); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("33 reports: %v", err)
	}
	ok := `{"type":"heartbeat","node_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","status":"ok","version":"v","time":5,"reports":[` + reps[0] + `]}`
	s, err := DecodeSignal([]byte(ok))
	if err != nil || len(s.Reports) != 1 || s.Reports[0].At != 1 || s.Time != 5 || s.Version != "v" {
		t.Fatalf("ok: %+v %v", s, err)
	}
	if s, err := DecodeSignal([]byte(`{"type":"isolating","node_id":"x","status":"isolating","reason":"r"}`)); err != nil || s.Reports != nil || s.Reason != "r" {
		t.Fatalf("no reports: %+v %v", s, err)
	}
}

// 100 件・説明 5000 文字の "&"（json.Marshal で 1 文字 6 バイト）の一覧は 1 MiB を超える。後ろから落として収める。
func TestMarshalVideoListFitsLimit(t *testing.T) {
	l := VideoList{}
	for i := 0; i < MaxListItems; i++ {
		l.Videos = append(l.Videos, Video{
			ID: fmt.Sprintf("v%09d", i), Title: "t", Description: strings.Repeat("&", MaxDescRunes),
			CreatedAt: "2026-01-01T00:00:00Z",
		})
	}
	full, _ := json.Marshal(l)
	if len(full) <= MaxJSONBytes {
		t.Fatalf("test setup: full list is only %d bytes", len(full))
	}
	out, dropped, err := MarshalVideoList(l, MaxJSONBytes)
	if err != nil || len(out) > MaxJSONBytes || dropped == 0 {
		t.Fatalf("len %d dropped %d err %v", len(out), dropped, err)
	}
	var back VideoList
	if err := json.Unmarshal(out, &back); err != nil || len(back.Videos) != MaxListItems-dropped || back.Videos[0].ID != "v000000000" {
		t.Fatalf("round trip: %d items, %v", len(back.Videos), err)
	}
	// 小さい一覧は json.Marshal と同じバイト列
	small := VideoList{Videos: l.Videos[:2]}
	want, _ := json.Marshal(small)
	got, dropped, _ := MarshalVideoList(small, MaxJSONBytes)
	if !bytes.Equal(got, want) || dropped != 0 {
		t.Fatalf("small list differs:\n%s\n%s", got, want)
	}
	empty, _, _ := MarshalVideoList(VideoList{}, MaxJSONBytes)
	if string(empty) != `{"videos":[]}` {
		t.Fatalf("empty: %s", empty)
	}
}

// 遠い未来の created_at（9999 年）で「すべての鯖」の並びの先頭を取らせない。
func TestCreatedAtFutureBound(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	old := nowFunc
	nowFunc = func() time.Time { return now }
	defer func() { nowFunc = old }()

	l := VideoList{Videos: []Video{
		{ID: "aaa0123456", Title: "spam", CreatedAt: "9999-12-31T23:59:59Z"},
		{ID: "bbb0123456", Title: "ok", CreatedAt: "2026-12-15T00:00:00Z"},
		{ID: "ccc0123456", Title: "skew", CreatedAt: now.Add(time.Hour).Format(time.RFC3339)},
	}}
	if err := l.Clean(); err != nil {
		t.Fatal(err)
	}
	if len(l.Videos) != 2 || l.Videos[0].ID != "bbb0123456" || l.Videos[1].ID != "ccc0123456" {
		t.Fatalf("future item not dropped: %+v", l.Videos)
	}
	v := Video{ID: "aaa0123456", Title: "x", CreatedAt: "9999-12-31T23:59:59Z"}
	if err := v.Clean(); err != nil || v.CreatedAt != now.Format(time.RFC3339) {
		t.Fatalf("detail not clamped: %+v %v", v, err)
	}
}
