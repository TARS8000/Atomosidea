package aurorashare

import (
	"strings"
	"testing"
)

func TestTable(t *testing.T) {
	cases := map[string]string{KindVideo: "videos", KindGame: "games", KindStaticSite: "static_sites", KindMusic: "music", "team": "", "": "", "videos": ""}
	for kind, want := range cases {
		if got := Table(kind); got != want {
			t.Errorf("Table(%q) = %q, want %q", kind, got, want)
		}
	}
}

func TestWantsOnlyShared(t *testing.T) {
	for v, want := range map[string]bool{"1": true, "true": true, "": false, "0": false, "false": false, "yes": false} {
		if got := WantsOnlyShared(v); got != want {
			t.Errorf("WantsOnlyShared(%q) = %v, want %v", v, got, want)
		}
	}
}

// マイグレーションは「列が無いときだけ」足して既存の行の値を決める（あとで外した印を戻さない）。
// 本物の PostgreSQL での確かめ（2 回・同時に流す、外した印が残る）は PR の説明を参照。
func TestSchemaSQL(t *testing.T) {
	if len(SchemaSQL) != 4 {
		t.Fatalf("SchemaSQL has %d statements, want 4", len(SchemaSQL))
	}
	for i, table := range []string{"videos", "games", "static_sites", "music"} {
		s := SchemaSQL[i]
		for _, want := range []string{
			"pg_advisory_xact_lock(",
			"to_regclass('public." + table + "') IS NOT NULL",
			"table_name = '" + table + "' AND column_name = 'aurora_share'",
			"ALTER TABLE public." + table + " ADD COLUMN aurora_share BOOLEAN;",
			"ALTER TABLE public." + table + " ALTER COLUMN aurora_share SET DEFAULT FALSE;",
			"ALTER TABLE public." + table + " ALTER COLUMN aurora_share SET NOT NULL;",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: missing %q", table, want)
			}
		}
		if strings.Contains(s, "IF NOT EXISTS aurora_share") {
			t.Errorf("%s: backfill must run only when the column is created", table)
		}
	}
	// 音楽は今までほかの鯖に出ていなかったので全部 FALSE。ほかは今見えているものだけ TRUE
	if !strings.Contains(SchemaSQL[3], "SET aurora_share = (FALSE)") {
		t.Errorf("music backfill must be FALSE: %s", SchemaSQL[3])
	}
	for _, s := range SchemaSQL[:3] {
		if !strings.Contains(s, "status = 'public' AND team_id IS NULL AND share_token IS NULL") {
			t.Errorf("backfill must keep currently visible works: %s", s)
		}
	}
}
