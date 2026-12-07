package publish_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rmnunes/pg-dac/internal/deploy"
	"github.com/rmnunes/pg-dac/internal/devdb"
	"github.com/rmnunes/pg-dac/internal/drift"
	"github.com/rmnunes/pg-dac/internal/engine"
	"github.com/rmnunes/pg-dac/internal/execute"
	"github.com/rmnunes/pg-dac/internal/introspect"
	"github.com/rmnunes/pg-dac/internal/journal"
	"github.com/rmnunes/pg-dac/internal/publish"
	"github.com/rmnunes/pg-dac/internal/refactor"
	"github.com/rmnunes/pg-dac/internal/sqlgen"
	"github.com/rmnunes/pg-dac/internal/validate"
)

// resumeTarget starts a scratch target and returns a connection to it, a way
// to open more, and a writer for the desired state.
func resumeTarget(t *testing.T) (context.Context, *pgx.Conn, func() *pgx.Conn, func(sql string) string) {
	t.Helper()
	if testing.Short() {
		t.Skip("needs embedded postgres")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	ctx, cleanup := devdb.WithShared(ctx)
	t.Cleanup(cleanup)
	sc, err := devdb.Acquire(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Release() })
	connect := func() *pgx.Conn {
		c, err := pgx.Connect(ctx, sc.ConnString)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	dir := t.TempDir()
	n := 0
	write := func(sql string) string {
		n++
		p := filepath.Join(dir, "desired"+string(rune('a'+n))+".sql")
		if err := os.WriteFile(p, []byte(sql), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return ctx, connect(), connect, write
}

func mustExec(t *testing.T, ctx context.Context, c *pgx.Conn, sql string) {
	t.Helper()
	if _, err := c.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func resumeRequest(src string) publish.Request {
	return publish.Request{Source: src, Plan: &deploy.Plan{}, Engine: engine.DefaultOptions(), RecordBaseline: true,
		Exec: execute.DefaultOptions(), Generator: "pg-dac test"}
}

// v1 is the starting schema; v2 adds a table, a column, a function and a
// check its existing rows break, so the migration stops part-way.
const (
	resumeV1 = `CREATE SCHEMA app; CREATE TABLE app.t (a int);`
	resumeV2 = `CREATE SCHEMA app;
CREATE TABLE app.t (a int, b text, CONSTRAINT t_a_positive CHECK (a >= 0));
CREATE TABLE app.u (x int PRIMARY KEY);
CREATE FUNCTION app.f() RETURNS int LANGUAGE sql AS 'select 1';`
)

func latestDeployment(t *testing.T, ctx context.Context, c *pgx.Conn) *journal.Deployment {
	t.Helper()
	d, err := journal.Latest(ctx, c)
	if err != nil || d == nil {
		t.Fatalf("latest deployment: %+v err=%v", d, err)
	}
	return d
}

// TestRun_ResumeAfterFailure is the failure the journal exists for: a
// migration that stops part-way records the state it reached, so the next
// publish resumes without calling pg-dac's own changes drift — and still
// refuses a change made by hand in between.
func TestRun_ResumeAfterFailure(t *testing.T) {
	ctx, conn, _, write := resumeTarget(t)
	v1 := write(resumeV1)
	if _, err := publish.Run(ctx, conn, resumeRequest(v1), publish.Observer{}); err != nil {
		t.Fatalf("v1: %v", err)
	}
	mustExec(t, ctx, conn, `INSERT INTO app.t VALUES (-1)`)

	v2 := write(resumeV2)
	res, err := publish.Run(ctx, conn, resumeRequest(v2), publish.Observer{})
	var applyErr *publish.ApplyError
	if !errors.As(err, &applyErr) || applyErr.Applied == 0 || applyErr.Applied >= applyErr.Total || !applyErr.Recorded {
		t.Fatalf("v2 must stop part-way and record the state reached: %v", err)
	}
	if !strings.Contains(err.Error(), "recorded as the target's baseline") || res.Baseline == nil {
		t.Fatalf("the failure must say the state is recorded: %v (baseline %v)", err, res.Baseline)
	}
	d := latestDeployment(t, ctx, conn)
	if d.Status != journal.Failed || d.BaselineID != res.Baseline.ID || d.Done != applyErr.Applied || d.Error == "" {
		t.Fatalf("journal after the failure: %+v", d)
	}

	// The data is fixed (not the schema): the next publish resumes.
	mustExec(t, ctx, conn, `UPDATE app.t SET a = 0`)
	res, err = publish.Run(ctx, conn, resumeRequest(v2), publish.Observer{})
	if err != nil || res.UpToDate || res.Applied == 0 {
		t.Fatalf("v2 again must resume without --allow-drift: %+v err=%v", res, err)
	}
	if d := latestDeployment(t, ctx, conn); d.Status != journal.Succeeded || d.BaselineID != res.Baseline.ID {
		t.Fatalf("journal after the resume: %+v", d)
	}
	if res, err := publish.Run(ctx, conn, resumeRequest(v2), publish.Observer{}); err != nil || !res.UpToDate {
		t.Fatalf("v2 a third time must find nothing to do: %+v err=%v", res, err)
	}

	// Fail again, then change the schema by hand: that is drift.
	v3 := write(resumeV2 + `CREATE TABLE app.w (y int); ALTER TABLE app.u ADD CONSTRAINT u_x_small CHECK (x < 10);`)
	mustExec(t, ctx, conn, `INSERT INTO app.u VALUES (50)`)
	if _, err := publish.Run(ctx, conn, resumeRequest(v3), publish.Observer{}); !errors.As(err, &applyErr) || !applyErr.Recorded {
		t.Fatalf("v3 must stop part-way: %v", err)
	}
	mustExec(t, ctx, conn, `CREATE TABLE app.rogue (z int)`)
	_, err = publish.Run(ctx, conn, resumeRequest(v3), publish.Observer{})
	var drifted *publish.DriftError
	if !errors.As(err, &drifted) || drifted.Changes != 1 {
		t.Fatalf("a hand change after a failed publish must still be drift: %v", err)
	}
}

// TestRun_ResumeAfterCrash covers a publish whose connection died part-way:
// nothing could be recorded at the time, and the next publish replays the
// journal from the baseline to tell the dead deployment's changes from
// drift.
func TestRun_ResumeAfterCrash(t *testing.T) {
	ctx, conn, connect, write := resumeTarget(t)
	// New tables get a grant from default privileges: the replay has to
	// reproduce it to tell the deployment's tables from drift.
	mustExec(t, ctx, conn, `CREATE ROLE crash_reader NOLOGIN; ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO crash_reader`)
	v1 := write(resumeV1)
	if _, err := publish.Run(ctx, conn, resumeRequest(v1), publish.Observer{}); err != nil {
		t.Fatalf("v1: %v", err)
	}
	var pid int
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	killer := connect()

	// Kill the publishing session when it reaches its third statement: the
	// first two committed with their journal marks, nothing else did.
	v2 := write(resumeV2)
	obs := publish.Observer{Statement: func(i, _ int, _ sqlgen.Statement) {
		if i == 3 {
			mustExec(t, ctx, killer, "SELECT pg_terminate_backend("+itoa(pid)+")")
			time.Sleep(200 * time.Millisecond)
		}
	}}
	if _, err := publish.Run(ctx, conn, resumeRequest(v2), obs); err == nil {
		t.Fatal("the killed publish must fail")
	}

	conn = connect()
	d := latestDeployment(t, ctx, conn)
	if d.Status != journal.Running || d.BaselineID != 0 || d.Done != 2 {
		t.Fatalf("the dead deployment's journal: %+v", d)
	}
	current, err := introspect.Introspect(ctx, conn, introspect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := drift.CheckWith(ctx, conn, current, drift.CheckOptions{Replay: validate.Replay})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Interrupted == nil || rep.ReplayErr != nil || rep.Drifted || rep.Own == 0 || rep.Matches {
		t.Fatalf("the dead deployment's changes are pg-dac's own: %+v replay=%v", rep, rep.ReplayErr)
	}
	if rep.InProgress != nil {
		t.Fatalf("a dead session holds no lock: %+v", rep.InProgress)
	}

	// A hand change on top is drift, and only it is counted: the table and
	// the grant default privileges gave it.
	mustExec(t, ctx, conn, `CREATE TABLE app.rogue (z int)`)
	_, err = publish.Run(ctx, conn, resumeRequest(v2), publish.Observer{})
	var drifted *publish.DriftError
	if !errors.As(err, &drifted) || drifted.Changes != 2 || !strings.Contains(err.Error(), "pg-dac's own") {
		t.Fatalf("drift on top of an interrupted deployment: %v", err)
	}
	mustExec(t, ctx, conn, `DROP TABLE app.rogue`)

	var note string
	res, err := publish.Run(ctx, conn, resumeRequest(v2), publish.Observer{Resumed: func(m string) { note = m }})
	if err != nil || res.Applied == 0 || !strings.Contains(note, "was interrupted after 2 of") {
		t.Fatalf("v2 must resume from the interrupted deployment: %+v err=%v note=%q", res, err, note)
	}
	deps, err := journal.List(ctx, conn, 10)
	if err != nil || len(deps) != 3 || deps[0].Status != journal.Succeeded || deps[1].Status != journal.Interrupted {
		t.Fatalf("history: %+v err=%v", deps, err)
	}
	if res, err := publish.Run(ctx, conn, resumeRequest(v2), publish.Observer{}); err != nil || !res.UpToDate {
		t.Fatalf("nothing left to do: %+v err=%v", res, err)
	}
}

// TestRun_PublishLock refuses a second publish while one holds the lock, and
// lets a dry run read the target with a warning.
func TestRun_PublishLock(t *testing.T) {
	ctx, conn, connect, write := resumeTarget(t)
	other := connect()
	mustExec(t, ctx, other, `SELECT pg_advisory_lock(1885824099, 1)`)
	src := write(resumeV1)
	_, err := publish.Run(ctx, conn, resumeRequest(src), publish.Observer{})
	var busy *journal.BusyError
	if !errors.As(err, &busy) || busy.PID == 0 {
		t.Fatalf("a publish while another holds the lock must be refused: %v", err)
	}
	dry := resumeRequest(src)
	dry.DryRun = true
	var warned bool
	if _, err := publish.Run(ctx, conn, dry, publish.Observer{Warnings: func(side string, msgs []string) {
		warned = warned || (side == "target" && strings.Contains(strings.Join(msgs, " "), "running against this database"))
	}}); err != nil || !warned {
		t.Fatalf("dry run during a publish: err=%v warned=%v", err, warned)
	}
	mustExec(t, ctx, other, `SELECT pg_advisory_unlock(1885824099, 1)`)
	if _, err := publish.Run(ctx, conn, resumeRequest(src), publish.Observer{}); err != nil {
		t.Fatalf("publish once the lock is free: %v", err)
	}
}

// TestRun_JournalUnderOwner journals a publish that changes objects as the
// project's owner: the marks are written as the session user, and the role
// the statements run under is left as it was.
func TestRun_JournalUnderOwner(t *testing.T) {
	ctx, conn, _, write := resumeTarget(t)
	mustExec(t, ctx, conn, `CREATE ROLE jo_owner NOLOGIN`)
	var db string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		t.Fatal(err)
	}
	mustExec(t, ctx, conn, `GRANT CREATE ON DATABASE `+pgx.Identifier{db}.Sanitize()+` TO jo_owner`)
	src := write(resumeV2)
	req := resumeRequest(src)
	req.Engine.Owner = "jo_owner"
	req.Exec.SingleTransaction = true
	if _, err := publish.Run(ctx, conn, req, publish.Observer{}); err != nil {
		t.Fatalf("publish as the owner: %v", err)
	}
	var owner string
	if err := conn.QueryRow(ctx, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'app.u'::regclass`).Scan(&owner); err != nil || owner != "jo_owner" {
		t.Fatalf("app.u owned by %q err=%v", owner, err)
	}
	if d := latestDeployment(t, ctx, conn); d.Status != journal.Succeeded || d.Done != d.Total || d.Total == 0 {
		t.Fatalf("journal: %+v", d)
	}
	var stepOwner string
	if err := conn.QueryRow(ctx, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'pgdac.deployment_step'::regclass`).Scan(&stepOwner); err != nil || stepOwner == "jo_owner" {
		t.Fatalf("the journal belongs to the session user: %q err=%v", stepOwner, err)
	}
}

// TestRun_SingleTransactionFailure: a failing batch rolls back with its
// marks, so the journal never claims a statement that did not commit.
func TestRun_SingleTransactionFailure(t *testing.T) {
	ctx, conn, _, write := resumeTarget(t)
	v1 := write(resumeV1)
	if _, err := publish.Run(ctx, conn, resumeRequest(v1), publish.Observer{}); err != nil {
		t.Fatalf("v1: %v", err)
	}
	mustExec(t, ctx, conn, `INSERT INTO app.t VALUES (-1)`)
	req := resumeRequest(write(resumeV2))
	req.Engine.Online = false
	req.Exec.SingleTransaction = true
	_, err := publish.Run(ctx, conn, req, publish.Observer{})
	var applyErr *publish.ApplyError
	if !errors.As(err, &applyErr) || applyErr.Applied != 0 {
		t.Fatalf("the single transaction must roll back as a whole: %v", err)
	}
	if d := latestDeployment(t, ctx, conn); d.Done != 0 || d.Status != journal.Failed {
		t.Fatalf("no step may be marked done: %+v", d)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'app'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("nothing of v2 may remain: tables=%d err=%v", n, err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// TestRun_RenameOnlyIsRecorded: refactorlog renames with nothing else to do
// are journaled and recorded as the baseline, so they are not drift later.
func TestRun_RenameOnlyIsRecorded(t *testing.T) {
	ctx, conn, _, write := resumeTarget(t)
	if _, err := publish.Run(ctx, conn, resumeRequest(write(resumeV1)), publish.Observer{}); err != nil {
		t.Fatalf("v1: %v", err)
	}
	req := resumeRequest(write(`CREATE SCHEMA app; CREATE TABLE app.t2 (a int);`))
	req.Plan = &deploy.Plan{Refactor: &refactor.Log{Operations: []refactor.Op{
		{ID: "r1", Kind: refactor.KindTable, Schema: "app", From: "t", To: "t2"}}}}
	res, err := publish.Run(ctx, conn, req, publish.Observer{})
	if err != nil || !res.UpToDate || res.Baseline == nil {
		t.Fatalf("the rename is all there is to do, and it is recorded: %+v err=%v", res, err)
	}
	d := latestDeployment(t, ctx, conn)
	if d.Status != journal.Succeeded || d.BaselineID != res.Baseline.ID || d.Done == 0 || d.Done != d.Total {
		t.Fatalf("journal of the rename: %+v", d)
	}
	current, err := introspect.Introspect(ctx, conn, introspect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := drift.Check(ctx, conn, current)
	if err != nil || rep.Drifted || !rep.Matches {
		t.Fatalf("after the rename the target matches its baseline: %+v err=%v", rep, err)
	}
	if res, err := publish.Run(ctx, conn, req, publish.Observer{}); err != nil || !res.UpToDate || res.Baseline != nil {
		t.Fatalf("a second run has nothing to do or record: %+v err=%v", res, err)
	}
}
