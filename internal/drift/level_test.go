package drift_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rmnunes/pg-dac/internal/devdb"
	"github.com/rmnunes/pg-dac/internal/drift"
	"github.com/rmnunes/pg-dac/internal/introspect"
	"github.com/rmnunes/pg-dac/internal/model"
)

// TestDrift_OlderBaselineLevel: a baseline recorded at model level 0 (by a
// pg-dac that did not read default privileges) is compared without them, so
// upgrading pg-dac is not reported as drift; a baseline at the current level
// compares them.
func TestDrift_OlderBaselineLevel(t *testing.T) {
	if testing.Short() {
		t.Skip("needs embedded postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	sc, err := devdb.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Release()
	conn, err := pgx.Connect(ctx, sc.ConnString)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`CREATE ROLE lvl_reader; CREATE SCHEMA app; CREATE TABLE app.t (a int);
ALTER DEFAULT PRIVILEGES IN SCHEMA app GRANT SELECT ON TABLES TO lvl_reader;`)
	cur, err := introspect.Introspect(ctx, conn, introspect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cur.DefaultPrivileges) == 0 {
		t.Fatal("the target must have default privileges for this test")
	}

	// A level-0 baseline: the model without default privileges, no level.
	old := cur.AtLevel(0)
	data, err := old.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(data)
	_ = zw.Close()
	bl, err := drift.Record(ctx, conn, cur, "app v1", "pg-dac 0.9.3")
	if err != nil {
		t.Fatal(err)
	}
	sum, _ := drift.Hash(old)
	if _, err := conn.Exec(ctx, `UPDATE pgdac.baseline SET model = $2, model_sha256 = $3, model_level = NULL WHERE id = $1`,
		bl.ID, buf.Bytes(), sum); err != nil {
		t.Fatal(err)
	}

	check := func() *drift.Report {
		t.Helper()
		cur, err := introspect.Introspect(ctx, conn, introspect.Options{})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := drift.Check(ctx, conn, cur)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := check(); rep.Drifted || !rep.Matches || rep.Baseline.Level != 0 {
		t.Fatalf("an older baseline must not drift on what it never read: %+v", rep)
	}
	// What it did read is still compared.
	exec(`CREATE TABLE app.extra (b int)`)
	if rep := check(); !rep.Drifted {
		t.Fatalf("a new table is drift whatever the level: %+v", rep)
	}
	exec(`DROP TABLE app.extra`)

	// A generator at the current level: default privileges count.
	exec(`UPDATE pgdac.baseline SET generator = 'pg-dac 0.9.8'`)
	if rep := check(); !rep.Drifted || rep.Baseline.Level != model.Level {
		t.Fatalf("a baseline at the current level compares default privileges: %+v", rep)
	}
}

func TestLevelOfGenerator(t *testing.T) {
	for gen, want := range map[string]int{
		"pg-dac 0.9.3": 0, "pg-dac 0.9.6": 0, "pg-dac 0.9.7": 1, "pg-dac 0.9.10": 1, "pg-dac 1.0.0": 1,
		"pg-dac v0.9.8": 1, "pg-dac 0.9.9-rc1": 1, "pg-dac dev": 0, "pg-dac test": 0, "": 0, "pg-dac 0.9.x": 0,
	} {
		if got := model.LevelOfGenerator(gen); got != want {
			t.Errorf("LevelOfGenerator(%q) = %d, want %d", gen, got, want)
		}
	}
}
