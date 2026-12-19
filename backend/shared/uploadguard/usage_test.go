package uploadguard

import (
	"errors"
	"testing"
)

// QueryUsage は、public.music が無い DB（SQLSTATE 42P01）では music を除いた SQL で読み直す。
func TestQueryUsageFallsBackWithoutMusicTable(t *testing.T) {
	var got []string
	err := QueryUsage(func(q string) error {
		got = append(got, q)
		if q == UsageSQL {
			return errors.New(`ERROR: relation "public.music" does not exist (SQLSTATE 42P01)`)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 || got[0] != UsageSQL || got[1] != usageSQLBase {
		t.Fatalf("queries = %q", got)
	}
}

// テーブルが無い以外のエラー（DB に届かないなど）は読み直さずにそのまま返す。
func TestQueryUsageKeepsOtherErrors(t *testing.T) {
	calls := 0
	want := errors.New("connection refused")
	err := QueryUsage(func(q string) error {
		calls++
		return want
	})
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

// lib/pq（静的サイトの API）の文言でも「テーブルが無い」と分かる。
func TestIsUndefinedTableLibPQ(t *testing.T) {
	if !isUndefinedTable(errors.New(`pq: relation "public.music" does not exist`)) {
		t.Fatal("lib/pq message not detected")
	}
}
