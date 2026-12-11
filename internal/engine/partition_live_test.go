package engine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rmnunes/pg-dac/internal/build"
	"github.com/rmnunes/pg-dac/internal/devdb"
	"github.com/rmnunes/pg-dac/internal/engine"
	"github.com/rmnunes/pg-dac/internal/execute"
	"github.com/rmnunes/pg-dac/internal/introspect"
	"github.com/rmnunes/pg-dac/internal/model"
)

// Tables that join, leave or move within a partitioned table on a populated
// database: the table is attached, detached, or detached and attached again,
// its rows stay, and the target converges on the desired state — online
// (constraints added NOT VALID, then validated) and offline.
func TestPartitionAttachDetachOnPopulatedDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("needs embedded postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ctx, cleanup := devdb.WithShared(ctx)
	defer cleanup()

	// The partitioned table both sides share: a key, a CHECK, a NOT NULL, an
	// index, a row trigger and a foreign key, all of which a partition takes
	// from it. The trigger logs each inserted row, so a partition that ends up
	// with no trigger or with two shows in the log. It fires AFTER the insert:
	// PostgreSQL 11 and 12 take no BEFORE ROW trigger on a partitioned table.
	const parent = `
CREATE TABLE kinds(k text PRIMARY KEY);
INSERT INTO kinds VALUES ('a'), ('b');
CREATE TABLE stamped(id int);
CREATE FUNCTION stamp() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN INSERT INTO stamped VALUES (NEW.id); RETURN NULL; END$$;
CREATE TABLE m(id int NOT NULL, d date NOT NULL, v text NOT NULL, k text REFERENCES kinds(k),
  CONSTRAINT m_pk PRIMARY KEY (id, d), CONSTRAINT v_nonempty CHECK (v <> '')) PARTITION BY RANGE (d);
CREATE INDEX m_v ON m(v);
CREATE TRIGGER m_stamp AFTER INSERT ON m FOR EACH ROW EXECUTE FUNCTION stamp();
CREATE TABLE m_2023 PARTITION OF m FOR VALUES FROM ('2023-01-01') TO ('2024-01-01');`

	cases := []struct {
		name, from, desired string
		check               func(t *testing.T, conn *pgx.Conn)
		wantOps             []string
	}{{
		// A table loaded on its own joins m: it gives up a column m does not
		// have, gains m's NOT NULL and CHECK, keeps its key and index (the
		// attach adopts them) and loses a trigger m would clone onto it.
		name: "attach",
		from: parent + `
CREATE TABLE m_2024(id int NOT NULL, d date, v text, k text, extra int, CONSTRAINT m_2024_key PRIMARY KEY (id, d));
CREATE INDEX m_2024_v ON m_2024(v);
CREATE TRIGGER m_stamp AFTER INSERT ON m_2024 FOR EACH ROW EXECUTE FUNCTION stamp();
INSERT INTO m_2024 VALUES (1, '2024-03-01', 'x', 'a', 7), (2, '2024-06-01', 'y', NULL, 8);`,
		desired: parent + `
CREATE TABLE m_2024 PARTITION OF m FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');`,
		wantOps: []string{"DROP COLUMN \"extra\"", "ALTER COLUMN \"v\" SET NOT NULL", "ADD CONSTRAINT \"v_nonempty\"",
			"DROP TRIGGER \"m_stamp\"", "ATTACH PARTITION \"public\".\"m_2024\" FOR VALUES FROM ('2024-01-01') TO ('2025-01-01')"},
		check: func(t *testing.T, conn *pgx.Conn) {
			wantRows(t, ctx, conn, `SELECT string_agg(id || ':' || v, ' ' ORDER BY id) FROM m WHERE d >= '2024-01-01'`, "1:x 2:y")
			wantRows(t, ctx, conn, `SELECT count(*)::text FROM pg_class WHERE relname IN ('m_2024_key', 'm_2024_v')`, "2")
			// m's trigger fires once for the attached partition: its own copy is gone.
			if _, err := conn.Exec(ctx, `INSERT INTO m VALUES (3, '2024-09-01', 'w', 'b')`); err != nil {
				t.Fatal(err)
			}
			wantRows(t, ctx, conn, `SELECT count(*)::text FROM stamped WHERE id = 3`, "1")
		},
	}, {
		// A partition moves to a wider bound and keeps its rows.
		name: "rebound",
		from: parent + `
CREATE TABLE m_2024 PARTITION OF m FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');
INSERT INTO m VALUES (1, '2024-03-01', 'x', 'a');`,
		desired: parent + `
CREATE TABLE m_2024 PARTITION OF m FOR VALUES FROM ('2024-01-01') TO ('2026-01-01');`,
		wantOps: []string{"DETACH PARTITION \"public\".\"m_2024\"", "ATTACH PARTITION \"public\".\"m_2024\" FOR VALUES FROM ('2024-01-01') TO ('2026-01-01')"},
		check: func(t *testing.T, conn *pgx.Conn) {
			wantRows(t, ctx, conn, `SELECT string_agg(id || ':' || v, ' ') FROM m_2024`, "1:x")
			if _, err := conn.Exec(ctx, `INSERT INTO m VALUES (2, '2025-06-01', 'z', 'b')`); err != nil {
				t.Fatalf("the wider bound must take 2025 rows: %v", err)
			}
			wantRows(t, ctx, conn, `SELECT count(*)::text FROM stamped WHERE id = 2`, "1")
		},
	}, {
		// A partition becomes a table of its own: what it held through m is
		// its own after the detach, under the names it had; the desired table
		// names its CHECK differently and drops the index.
		name: "detach",
		from: parent + `
CREATE TABLE m_2024 PARTITION OF m FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');
INSERT INTO m VALUES (1, '2024-03-01', 'x', 'a');`,
		desired: parent + `
CREATE TABLE m_2024(id int NOT NULL, d date NOT NULL, v text NOT NULL, k text REFERENCES kinds(k),
  CONSTRAINT m_2024_pkey PRIMARY KEY (id, d), CONSTRAINT archived_v CHECK (v <> ''));`,
		wantOps: []string{"DETACH PARTITION \"public\".\"m_2024\"", "DROP CONSTRAINT \"v_nonempty\"", "ADD CONSTRAINT \"archived_v\"", "DROP INDEX"},
		check: func(t *testing.T, conn *pgx.Conn) {
			wantRows(t, ctx, conn, `SELECT string_agg(id || ':' || v, ' ') FROM m_2024`, "1:x")
			wantRows(t, ctx, conn, `SELECT count(*)::text FROM m WHERE d >= '2024-01-01'`, "0")
			wantRows(t, ctx, conn, `SELECT relispartition::text FROM pg_class WHERE relname = 'm_2024'`, "false")
			// The table of its own keeps no copy of m's trigger.
			if _, err := conn.Exec(ctx, `INSERT INTO m_2024 VALUES (5, '2024-05-01', 'v', 'a')`); err != nil {
				t.Fatal(err)
			}
			wantRows(t, ctx, conn, `SELECT count(*)::text FROM stamped WHERE id = 5`, "0")
		},
	}, {
		// A partition moves to another partitioned table with one more column.
		name: "move",
		from: parent + `
CREATE TABLE archive(id int NOT NULL, d date NOT NULL, v text NOT NULL, k text, note text,
  CONSTRAINT archive_pk PRIMARY KEY (id, d), CONSTRAINT v_nonempty CHECK (v <> '')) PARTITION BY RANGE (d);
CREATE TABLE m_2024 PARTITION OF m FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');
INSERT INTO m VALUES (1, '2024-03-01', 'x', 'a');`,
		desired: parent + `
CREATE TABLE archive(id int NOT NULL, d date NOT NULL, v text NOT NULL, k text, note text,
  CONSTRAINT archive_pk PRIMARY KEY (id, d), CONSTRAINT v_nonempty CHECK (v <> '')) PARTITION BY RANGE (d);
CREATE TABLE m_2024 PARTITION OF archive FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');`,
		wantOps: []string{"DETACH PARTITION \"public\".\"m_2024\"", "ADD COLUMN \"note\"", "ATTACH PARTITION \"public\".\"m_2024\""},
		check: func(t *testing.T, conn *pgx.Conn) {
			wantRows(t, ctx, conn, `SELECT string_agg(id || ':' || v, ' ') FROM archive`, "1:x")
			wantRows(t, ctx, conn, `SELECT count(*)::text FROM m WHERE d >= '2024-01-01'`, "0")
		},
	}}

	for _, c := range cases {
		for _, online := range []bool{false, true} {
			name := c.name + "/offline"
			if online {
				name = c.name + "/online"
			}
			t.Run(name, func(t *testing.T) {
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
				mustExec(t, ctx, conn, c.from)

				from := liveModel(t, ctx, conn)
				to, _, err := build.FromSQL(ctx, c.desired, build.Options{})
				if err != nil {
					t.Fatalf("build desired: %v", err)
				}
				opts := engine.DefaultOptions()
				opts.Online = online
				opts.AllowHazards = true
				opts.DropObjectsNotInSource = true
				res, err := engine.Compare(from, to, opts)
				if err != nil {
					t.Fatal(err)
				}
				script := res.Script(true)
				if strings.Contains(script, "DROP TABLE") || strings.Contains(script, "UNSUPPORTED") {
					t.Fatalf("the table must be attached or detached, not recreated:\n%s", script)
				}
				for _, w := range c.wantOps {
					if !strings.Contains(script, w) {
						t.Errorf("script lacks %q:\n%s", w, script)
					}
				}
				if err := execute.ApplyStatements(ctx, conn, res.Statements); err != nil {
					t.Fatalf("apply: %v\n--- script ---\n%s", err, script)
				}
				c.check(t, conn)
				again, err := engine.Compare(liveModel(t, ctx, conn), to, opts)
				if err != nil {
					t.Fatal(err)
				}
				if !again.Empty() {
					t.Fatalf("did not converge; residual:\n%s\n--- applied ---\n%s", again.Script(true), script)
				}
			})
		}
	}
}

// liveModel introspects the database conn is connected to and canonicalizes
// the model the way any source is.
func liveModel(t *testing.T, ctx context.Context, conn *pgx.Conn) *model.Database {
	t.Helper()
	raw, err := introspect.Introspect(ctx, conn, introspect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := build.Canonicalize(ctx, raw, build.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func wantRows(t *testing.T, ctx context.Context, conn *pgx.Conn, query, want string) {
	t.Helper()
	var got *string
	if err := conn.QueryRow(ctx, query).Scan(&got); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if got == nil || *got != want {
		t.Fatalf("%s: got %v, want %q", query, got, want)
	}
}
