package pgbac_test

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rmnunes/pg-dac/internal/build"
	"github.com/rmnunes/pg-dac/internal/devdb"
	"github.com/rmnunes/pg-dac/internal/engine"
	"github.com/rmnunes/pg-dac/internal/introspect"
	"github.com/rmnunes/pg-dac/internal/pgbac"
)

// Export a populated database, import the archive into an empty one: rows,
// identity and serial positions, generated values, foreign keys, triggers,
// a materialized view's contents and grants all come across, and the two
// schemas compare equal.
func TestExportImportRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("needs embedded postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	ctx, cleanup := devdb.WithShared(ctx)
	defer cleanup()

	src, err := devdb.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	dst, err := devdb.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Release()

	a, err := pgx.Connect(ctx, src.ConnString)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close(ctx)
	if _, err := a.Exec(ctx, `
DO $$BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='bac_reader') THEN CREATE ROLE bac_reader NOLOGIN; END IF; END$$;
CREATE SCHEMA app;
`+parentTable()+`
CREATE TABLE app.child(id serial PRIMARY KEY, parent_id int NOT NULL REFERENCES app.parent(id), note text, "Odd Col" int DEFAULT 7);
CREATE FUNCTION app.tf() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN NEW.note := coalesce(NEW.note, '') || '!'; RETURN NEW; END$$;
CREATE TRIGGER tg BEFORE INSERT ON app.child FOR EACH ROW EXECUTE FUNCTION app.tf();
INSERT INTO app.parent(name) VALUES ('a'), ('b'), ('c, with "quotes"
and a newline');
`+parentFill()+`
INSERT INTO app.child(parent_id, note) VALUES (1, 'x'), (2, NULL), (3, 'z');
CREATE MATERIALIZED VIEW app.mv AS SELECT count(*) AS n FROM app.child WITH DATA;
GRANT SELECT ON app.parent TO bac_reader;
CREATE TABLE app.empty_table(id int PRIMARY KEY);`); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "x.pgbac")
	man, _, err := pgbac.Export(ctx, src.ConnString, archive, pgbac.ExportOptions{Name: "x", Version: "1", Generator: "test"})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if man.Kind != pgbac.Kind || man.Data == nil || len(man.Data.Tables) != 3 {
		t.Fatalf("manifest: kind=%q tables=%v", man.Kind, man.Data)
	}
	// A generated column is computed on import, so its values are not copied;
	// before PG12 upper_name is a plain column and is.
	wantColumns := "id,name"
	if devdb.DefaultMajor() < 12 {
		wantColumns = "id,name,upper_name"
	}
	for _, td := range man.Data.Tables {
		if td.Name == "parent" && (td.Rows != 3 || strings.Join(td.Columns, ",") != wantColumns) {
			t.Errorf("parent data: %+v (want columns %s)", td, wantColumns)
		}
	}

	rep, err := pgbac.Import(ctx, dst.ConnString, archive, pgbac.ImportOptions{Generator: "test"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.Tables != 3 || rep.Rows != 6 {
		t.Fatalf("report: %+v", rep)
	}

	b, err := pgx.Connect(ctx, dst.ConnString)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	var names, notes, uppers string
	if err := b.QueryRow(ctx, `SELECT string_agg(name, '|' ORDER BY id), string_agg(upper_name, '|' ORDER BY id) FROM app.parent`).Scan(&names, &uppers); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(names, "a|b|c, with \"quotes\"\nand a newline") || !strings.HasPrefix(uppers, "A|B|C, WITH") {
		t.Fatalf("parent rows wrong: %q / %q", names, uppers)
	}
	if err := b.QueryRow(ctx, `SELECT string_agg(coalesce(note, '<null>'), '|' ORDER BY id) FROM app.child`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	// The source trigger ran once at insert time ('!' appended, NULL became
	// '!'); the import must copy those values verbatim, not fire it again.
	if notes != "x!|!|z!" {
		t.Fatalf("child rows must be loaded without firing the trigger again: %q", notes)
	}
	var pid, cid int
	if err := b.QueryRow(ctx, `INSERT INTO app.parent(name) VALUES ('d') RETURNING id`).Scan(&pid); err != nil || pid != 4 {
		t.Fatalf("identity must continue at 4: %d %v", pid, err)
	}
	if err := b.QueryRow(ctx, `INSERT INTO app.child(parent_id) VALUES (4) RETURNING id`).Scan(&cid); err != nil || cid != 4 {
		t.Fatalf("serial must continue at 4: %d %v", cid, err)
	}
	if _, err := b.Exec(ctx, `INSERT INTO app.child(parent_id) VALUES (99)`); err == nil {
		t.Fatal("foreign key must be enforced after import")
	}
	var mvN int
	if err := b.QueryRow(ctx, `SELECT n FROM app.mv`).Scan(&mvN); err != nil || mvN != 3 {
		t.Fatalf("materialized view must be populated with the imported rows: %d %v", mvN, err)
	}
	var canRead bool
	if err := b.QueryRow(ctx, `SELECT has_table_privilege('bac_reader', 'app.parent', 'SELECT')`).Scan(&canRead); err != nil || !canRead {
		t.Fatalf("grant must come across: %v %v", canRead, err)
	}
	var baselines int
	if err := b.QueryRow(ctx, `SELECT count(*) FROM pgdac.baseline`).Scan(&baselines); err != nil || baselines != 1 {
		t.Fatalf("import must record a baseline: %d %v", baselines, err)
	}

	// Schemas equal.
	rawA, _ := introspect.Introspect(ctx, a, introspect.Options{})
	rawB, _ := introspect.Introspect(ctx, b, introspect.Options{})
	ma, _ := build.Canonicalize(ctx, rawA, build.Options{})
	mb, _ := build.Canonicalize(ctx, rawB, build.Options{})
	if res, _ := engine.Compare(mb, ma, engine.DefaultOptions()); !res.Empty() {
		t.Fatalf("imported schema differs:\n%s", res.Script(true))
	}

	// A second import into the now-populated database is refused.
	if _, err := pgbac.Import(ctx, dst.ConnString, archive, pgbac.ImportOptions{}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("import into a non-empty database must be refused: %v", err)
	}

	// Tampering with a data part is detected before anything is loaded.
	tampered := filepath.Join(t.TempDir(), "t.pgbac")
	corruptDataPart(t, archive, tampered)
	third, err := devdb.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Release()
	if _, err := pgbac.Import(ctx, third.ConnString, tampered, pgbac.ImportOptions{}); err == nil || !strings.Contains(err.Error(), "integrity check failed") {
		t.Fatalf("a tampered archive must be refused: %v", err)
	}
}

// corruptDataPart rewrites the archive with one data part's bytes flipped
// (the manifest unchanged), so part digests no longer match.
func corruptDataPart(t *testing.T, from, to string) {
	t.Helper()
	zr, err := zip.OpenReader(from)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	zw := zip.NewWriter(out)
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(zf.Name, pgbac.DataDir) && len(data) > 20 {
			data[len(data)-5] ^= 0xff
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: zf.Name, Method: zf.Method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

// parentTable and parentFill give app.parent a generated column where the
// scratch major has them (PG12+): export must leave it out of the copied
// rows. Before PG12 upper_name is a plain column the fixture fills, so the
// rows still round-trip.
func parentTable() string {
	if devdb.DefaultMajor() >= 12 {
		return `CREATE TABLE app.parent(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL, upper_name text GENERATED ALWAYS AS (upper(name)) STORED);`
	}
	return `CREATE TABLE app.parent(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL, upper_name text);`
}

func parentFill() string {
	if devdb.DefaultMajor() >= 12 {
		return ""
	}
	return `UPDATE app.parent SET upper_name = upper(name);`
}

// Objects come back under the roles that owned them in the exported database
// (pg_restore's default); NoOwner keeps them under the importing role; an
// owner that does not exist, or that will not hold CREATE on the schema it
// owns objects in, is refused before anything is created.
func TestImportRestoresOwners(t *testing.T) {
	if testing.Short() {
		t.Skip("needs embedded postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	ctx, cleanup := devdb.WithShared(ctx)
	defer cleanup()

	acquire := func() *devdb.Scratch {
		t.Helper()
		l, err := devdb.Acquire(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Release() })
		return l
	}
	connect := func(cs string) *pgx.Conn {
		t.Helper()
		c, err := pgx.Connect(ctx, cs)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(context.Background()) })
		return c
	}
	src := acquire()
	a := connect(src.ConnString)
	if _, err := a.Exec(ctx, `
DO $$BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='bo_owner') THEN CREATE ROLE bo_owner NOLOGIN; END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='bo_other') THEN CREATE ROLE bo_other NOLOGIN; END IF;
END$$;
CREATE SCHEMA bo AUTHORIZATION bo_owner;
GRANT CREATE, USAGE ON SCHEMA bo TO bo_other;
CREATE TABLE bo.t(id serial PRIMARY KEY, v text);
ALTER TABLE bo.t OWNER TO bo_owner;
INSERT INTO bo.t(v) VALUES ('one');
CREATE FUNCTION bo.f() RETURNS int LANGUAGE sql AS 'SELECT 1';
ALTER FUNCTION bo.f() OWNER TO bo_other;
CREATE VIEW bo.v AS SELECT id FROM bo.t;
ALTER VIEW bo.v OWNER TO bo_other;
CREATE TYPE bo.mood AS ENUM ('ok');
ALTER TYPE bo.mood OWNER TO bo_other;`); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "owners.pgbac")
	if _, _, err := pgbac.Export(ctx, src.ConnString, archive, pgbac.ExportOptions{Name: "o", Version: "1", Generator: "test", Schemas: []string{"bo"}}); err != nil {
		t.Fatalf("export: %v", err)
	}

	owners := func(c *pgx.Conn) string {
		t.Helper()
		var s string
		if err := c.QueryRow(ctx, `SELECT string_agg(o, ' ' ORDER BY o) FROM (
  SELECT 'schema=' || nspowner::regrole AS o FROM pg_namespace WHERE nspname = 'bo'
  UNION ALL SELECT c.relname || '=' || c.relowner::regrole FROM pg_class c WHERE c.relnamespace = 'bo'::regnamespace AND c.relkind IN ('r', 'v', 'S')
  UNION ALL SELECT p.proname || '=' || p.proowner::regrole FROM pg_proc p WHERE p.pronamespace = 'bo'::regnamespace
  UNION ALL SELECT t.typname || '=' || t.typowner::regrole FROM pg_type t WHERE t.typnamespace = 'bo'::regnamespace AND t.typtype = 'e') x`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	want := owners(a)
	if want != "f=bo_other mood=bo_other schema=bo_owner t=bo_owner t_id_seq=bo_owner v=bo_other" {
		t.Fatalf("fixture owners: %s", want)
	}

	// Restored by default; the serial's sequence follows its table.
	dst := acquire()
	rep, err := pgbac.Import(ctx, dst.ConnString, archive, pgbac.ImportOptions{Generator: "test"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	b := connect(dst.ConnString)
	if got := owners(b); got != want {
		t.Fatalf("owners after import:\n got %s\nwant %s", got, want)
	}
	if rep.Owners != 5 {
		t.Errorf("owners restored: %d, want 5 (schema, table, view, function, type)", rep.Owners)
	}
	// A baseline is recorded once the owners are restored.
	var hasBaseline bool
	if err := b.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pgdac.baseline)`).Scan(&hasBaseline); err != nil || !hasBaseline {
		t.Fatalf("baseline: %v %v", hasBaseline, err)
	}

	// NoOwner: everything under the importing role.
	plain := acquire()
	if _, err := pgbac.Import(ctx, plain.ConnString, archive, pgbac.ImportOptions{Generator: "test", NoOwner: true}); err != nil {
		t.Fatalf("import --no-owner: %v", err)
	}
	c := connect(plain.ConnString)
	var me string
	if err := c.QueryRow(ctx, "SELECT current_user").Scan(&me); err != nil {
		t.Fatal(err)
	}
	if got, w := owners(c), strings.NewReplacer("bo_owner", me, "bo_other", me).Replace(want); got != w {
		t.Fatalf("owners after --no-owner:\n got %s\nwant %s", got, w)
	}

	// An owner without CREATE on the schema it owns objects in is refused
	// before anything is created.
	if _, err := a.Exec(ctx, `REVOKE CREATE ON SCHEMA bo FROM bo_other`); err != nil {
		t.Fatal(err)
	}
	noCreate := filepath.Join(t.TempDir(), "nocreate.pgbac")
	if _, _, err := pgbac.Export(ctx, src.ConnString, noCreate, pgbac.ExportOptions{Name: "o", Version: "1", Generator: "test", Schemas: []string{"bo"}}); err != nil {
		t.Fatal(err)
	}
	refused := acquire()
	_, err = pgbac.Import(ctx, refused.ConnString, noCreate, pgbac.ImportOptions{Generator: "test"})
	if err == nil || !strings.Contains(err.Error(), `"bo_other" owns objects in schema "bo" but will not hold CREATE`) ||
		!strings.Contains(err.Error(), "--no-owner") {
		t.Fatalf("an owner without CREATE must be refused with directions: %v", err)
	}
	r := connect(refused.ConnString)
	var n int
	if err := r.QueryRow(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = 'bo'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("nothing may be created before the owners are checked: %d %v", n, err)
	}

	// A missing owner role is refused with directions; --no-owner still works.
	if _, err := a.Exec(ctx, `GRANT CREATE ON SCHEMA bo TO bo_other;
DO $$BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname='bo_gone') THEN CREATE ROLE bo_gone NOLOGIN; END IF; END$$;
ALTER FUNCTION bo.f() OWNER TO bo_gone;`); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone.pgbac")
	if _, _, err := pgbac.Export(ctx, src.ConnString, gone, pgbac.ExportOptions{Name: "o", Version: "1", Generator: "test", Schemas: []string{"bo"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(ctx, `DROP SCHEMA bo CASCADE; DROP ROLE bo_gone`); err != nil {
		t.Fatal(err)
	}
	missing := acquire()
	if _, err := pgbac.Import(ctx, missing.ConnString, gone, pgbac.ImportOptions{Generator: "test"}); err == nil ||
		!strings.Contains(err.Error(), `role(s) "bo_gone" that do not exist`) {
		t.Fatalf("a missing owner must be refused: %v", err)
	}
	if _, err := pgbac.Import(ctx, missing.ConnString, gone, pgbac.ImportOptions{Generator: "test", NoOwner: true}); err != nil {
		t.Fatalf("--no-owner must import without the missing role: %v", err)
	}
}
