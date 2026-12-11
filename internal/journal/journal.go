// Package journal records, in the target itself, what a publish does while it
// does it: a deployment row for each publish and a row for each of its steps
// (refactorlog renames, deploy scripts, migration statements). A step is
// marked done in the same transaction as the statement it records, so the
// journal can never miss a change that committed — whether the publish then
// finishes, fails, loses its connection or is killed. That is what lets the
// next publish tell pg-dac's own changes from drift after a publish that
// stopped part-way (Liquibase's changelog, Flyway's schema history and
// Atlas's revisions table follow the same rule).
//
// The package also holds the publish lock: one publish at a time per
// database, through a session-level advisory lock.
package journal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rmnunes/pg-dac/internal/dbconn"
)

const schemaSQL = `CREATE SCHEMA IF NOT EXISTS pgdac;
CREATE TABLE IF NOT EXISTS pgdac.deployment (
    id               bigserial PRIMARY KEY,
    started_at       timestamptz NOT NULL DEFAULT now(),
    finished_at      timestamptz,
    status           text NOT NULL DEFAULT 'running'
                     CHECK (status IN ('running', 'succeeded', 'failed', 'interrupted')),
    source           text NOT NULL,
    generator        text NOT NULL,
    deployer         text NOT NULL,
    base_baseline_id bigint,
    baseline_id      bigint,
    error            text
);
CREATE TABLE IF NOT EXISTS pgdac.deployment_step (
    deployment_id bigint NOT NULL REFERENCES pgdac.deployment (id) ON DELETE CASCADE,
    seq           integer NOT NULL,
    kind          text NOT NULL,
    name          text NOT NULL DEFAULT '',
    sql           text,
    sha256        text NOT NULL,
    transactional boolean NOT NULL,
    state         text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'started', 'done')),
    done_at       timestamptz,
    PRIMARY KEY (deployment_id, seq)
);`

// Deployment statuses.
const (
	Running     = "running"
	Succeeded   = "succeeded"
	Failed      = "failed"
	Interrupted = "interrupted"
)

// Step kinds.
const (
	KindRename    = "rename"
	KindPre       = "pre-deploy"
	KindStatement = "statement"
	KindPost      = "post-deploy"
)

// Step states.
const (
	Pending = "pending"
	Started = "started"
	Done    = "done"
)

// Step is one unit of work of a deployment.
type Step struct {
	Seq  int
	Kind string
	Name string
	// SQL is what ran. Empty for deploy scripts: their text, with variables
	// substituted, can hold secrets and is not stored (SHA256 identifies it).
	SQL           string
	SHA256        string
	Transactional bool
	State         string
}

// Deployment is one publish as the journal recorded it.
type Deployment struct {
	ID         int64
	StartedAt  time.Time
	FinishedAt *time.Time
	Status     string
	Source     string
	Generator  string
	// Deployer is the session user the publish ran as.
	Deployer string
	// BaseBaselineID is the baseline the target matched when the deployment
	// started; BaselineID the one recorded when it ended (0: none).
	BaseBaselineID int64
	BaselineID     int64
	Error          string
	// Steps, Done and Total are filled by Latest and List.
	Steps []Step
	Done  int
	Total int
}

// Unfinished reports a deployment that stopped before recording the state it
// reached: still running (or killed while running), or failed without a
// baseline.
func (d *Deployment) Unfinished() bool {
	return d != nil && d.BaselineID == 0 && d.Status != Succeeded
}

// Applied returns the steps that certainly committed (done) and the step that
// may have (started: a statement that cannot run in a transaction or a deploy
// script, interrupted between running and being marked done), or nil.
func (d *Deployment) Applied() (done []Step, maybe *Step) {
	for i := range d.Steps {
		switch d.Steps[i].State {
		case Done:
			done = append(done, d.Steps[i])
		case Started:
			s := d.Steps[i]
			maybe = &s
		}
	}
	return done, maybe
}

// Recorder writes the journal of one deployment.
type Recorder struct {
	conn *pgx.Conn
	ID   int64
	next int
}

// Begin creates the journal tables if needed and records a new deployment
// that starts from baseline base.
func Begin(ctx context.Context, conn *pgx.Conn, source, generator string, base int64) (*Recorder, error) {
	r := &Recorder{conn: conn}
	err := r.asSession(ctx, func() error {
		if err := conn.PgConn().Exec(ctx, schemaSQL).Close(); err != nil {
			return fmt.Errorf("create the deployment journal: %w", err)
		}
		var baseArg any
		if base != 0 {
			baseArg = base
		}
		return conn.QueryRow(ctx,
			`INSERT INTO pgdac.deployment (source, generator, deployer, base_baseline_id)
			 VALUES ($1, $2, session_user, $3) RETURNING id`,
			dbconn.Redact(source), generator, baseArg).Scan(&r.ID)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42501" {
			return nil, fmt.Errorf("pg-dac keeps its deployment journal and baselines in the target's schema pgdac, "+
				"which the deploying role cannot create or write (%s); grant it CREATE on the database or create schema pgdac "+
				"owned by it, or publish without recording baselines (--no-baseline)", pgErr.Message)
		}
		return nil, fmt.Errorf("record the deployment: %w", err)
	}
	return r, nil
}

// Add records steps about to run, in order, and returns the sequence number of
// the first; the others follow it.
func (r *Recorder) Add(ctx context.Context, steps []Step) (int, error) {
	first := r.next + 1
	if len(steps) == 0 {
		return first, nil
	}
	seqs := make([]int32, len(steps))
	kinds := make([]string, len(steps))
	names := make([]string, len(steps))
	sqls := make([]*string, len(steps))
	shas := make([]string, len(steps))
	txs := make([]bool, len(steps))
	for i, s := range steps {
		seqs[i] = int32(first + i)
		kinds[i], names[i], txs[i] = s.Kind, s.Name, s.Transactional
		shas[i] = s.SHA256
		if s.SQL != "" {
			sql := s.SQL
			sqls[i] = &sql
			if shas[i] == "" {
				shas[i] = Hash(sql)
			}
		}
	}
	err := r.asSession(ctx, func() error {
		_, err := r.conn.Exec(ctx,
			`INSERT INTO pgdac.deployment_step (deployment_id, seq, kind, name, sql, sha256, transactional)
			 SELECT $1, * FROM unnest($2::int[], $3::text[], $4::text[], $5::text[], $6::text[], $7::bool[])`,
			r.ID, seqs, kinds, names, sqls, shas, txs)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("record the deployment's steps: %w", err)
	}
	r.next += len(steps)
	return first, nil
}

// DoneSQL returns the statement that marks step seq done. It runs inside the
// step's own transaction, so the mark commits or rolls back with the step. It
// writes as the session user and leaves the role the step's transaction runs
// under as it found it (a publish with a project owner changes objects under
// SET ROLE, and that role may not write the journal).
func (r *Recorder) DoneSQL(seq int) string {
	return fmt.Sprintf(`DO $pgdac_journal$
DECLARE r text := current_setting('role');
BEGIN
  PERFORM set_config('role', 'none', true);
  UPDATE pgdac.deployment_step SET state = 'done', done_at = clock_timestamp()
   WHERE deployment_id = %d AND seq = %d;
  PERFORM set_config('role', r, true);
END
$pgdac_journal$`, r.ID, seq)
}

// Started marks step seq as about to run, for a step that cannot share a
// transaction with its mark (a statement that cannot run in a transaction, a
// deploy script). Committed on its own, before the step runs.
func (r *Recorder) Started(ctx context.Context, seq int) error {
	return r.mark(ctx, seq, Started)
}

// Done marks step seq done on its own, after a step Started recorded.
func (r *Recorder) Done(ctx context.Context, seq int) error {
	return r.mark(ctx, seq, Done)
}

func (r *Recorder) mark(ctx context.Context, seq int, state string) error {
	err := r.asSession(ctx, func() error {
		_, err := r.conn.Exec(ctx,
			`UPDATE pgdac.deployment_step SET state = $3, done_at = CASE WHEN $3 = 'done' THEN clock_timestamp() END
			 WHERE deployment_id = $1 AND seq = $2`, r.ID, seq, state)
		return err
	})
	if err != nil {
		return fmt.Errorf("journal step %d: %w", seq, err)
	}
	return nil
}

// Finish records the deployment as succeeded, with the baseline recorded at
// its end (0: none).
func (r *Recorder) Finish(ctx context.Context, baseline int64) error {
	return r.end(ctx, Succeeded, "", baseline)
}

// Fail records the deployment as failed with its error, and the baseline of
// the state it reached when one could be recorded (0: none).
func (r *Recorder) Fail(ctx context.Context, cause string, baseline int64) error {
	return r.end(ctx, Failed, cause, baseline)
}

func (r *Recorder) end(ctx context.Context, status, cause string, baseline int64) error {
	var bl, errText any
	if baseline != 0 {
		bl = baseline
	}
	if cause != "" {
		errText = cause
	}
	err := r.asSession(ctx, func() error {
		_, err := r.conn.Exec(ctx,
			`UPDATE pgdac.deployment SET status = $2, error = $3, baseline_id = $4, finished_at = clock_timestamp()
			 WHERE id = $1`, r.ID, status, errText, bl)
		return err
	})
	if err != nil {
		return fmt.Errorf("record the end of the deployment: %w", err)
	}
	return nil
}

// MarkInterrupted records that deployment id, found running by a publish that
// holds the lock (so its own session is gone), was interrupted.
func MarkInterrupted(ctx context.Context, conn *pgx.Conn, id int64) error {
	r := &Recorder{conn: conn, ID: id}
	return r.asSession(ctx, func() error {
		_, err := conn.Exec(ctx,
			`UPDATE pgdac.deployment SET status = 'interrupted', finished_at = clock_timestamp()
			 WHERE id = $1 AND status = 'running'`, id)
		return err
	})
}

// asSession runs fn in a transaction of its own as the session user: the
// journal is the deploying session's, whatever role the migration has set.
func (r *Recorder) asSession(ctx context.Context, fn func() error) error {
	if _, err := r.conn.Exec(ctx, "BEGIN"); err != nil {
		return err
	}
	if _, err := r.conn.Exec(ctx, "SET LOCAL ROLE NONE"); err != nil {
		_, _ = r.conn.Exec(ctx, "ROLLBACK")
		return err
	}
	if err := fn(); err != nil {
		_, _ = r.conn.Exec(ctx, "ROLLBACK")
		return err
	}
	_, err := r.conn.Exec(ctx, "COMMIT")
	return err
}

// Hash is the SHA-256 (hex) the journal identifies a step's text by.
func Hash(sql string) string {
	sum := sha256.Sum256([]byte(sql))
	return hex.EncodeToString(sum[:])
}

// Querier is what reading the journal needs.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func present(ctx context.Context, q Querier) (bool, error) {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('pgdac.deployment') IS NOT NULL AND to_regclass('pgdac.deployment_step') IS NOT NULL`).Scan(&ok); err != nil {
		return false, fmt.Errorf("check the deployment journal: %w", err)
	}
	return ok, nil
}

const deploymentCols = `d.id, d.started_at, d.finished_at, d.status, d.source, d.generator, d.deployer,
	coalesce(d.base_baseline_id, 0), coalesce(d.baseline_id, 0), coalesce(d.error, ''),
	(SELECT count(*) FROM pgdac.deployment_step s WHERE s.deployment_id = d.id AND s.state = 'done'),
	(SELECT count(*) FROM pgdac.deployment_step s WHERE s.deployment_id = d.id)`

func scanDeployment(row pgx.Row) (*Deployment, error) {
	d := &Deployment{}
	var done, total int64
	err := row.Scan(&d.ID, &d.StartedAt, &d.FinishedAt, &d.Status, &d.Source, &d.Generator, &d.Deployer,
		&d.BaseBaselineID, &d.BaselineID, &d.Error, &done, &total)
	d.Done, d.Total = int(done), int(total)
	return d, err
}

// Latest returns the most recent deployment with its steps, or nil when the
// target has none (or no journal).
func Latest(ctx context.Context, q Querier) (*Deployment, error) {
	ok, err := present(ctx, q)
	if err != nil || !ok {
		return nil, err
	}
	d, err := scanDeployment(q.QueryRow(ctx, `SELECT `+deploymentCols+` FROM pgdac.deployment d ORDER BY d.id DESC LIMIT 1`))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the deployment journal: %w", err)
	}
	rows, err := q.Query(ctx, `SELECT seq, kind, name, coalesce(sql, ''), sha256, transactional, state
		FROM pgdac.deployment_step WHERE deployment_id = $1 ORDER BY seq`, d.ID)
	if err != nil {
		return nil, fmt.Errorf("read the deployment's steps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s Step
		if err := rows.Scan(&s.Seq, &s.Kind, &s.Name, &s.SQL, &s.SHA256, &s.Transactional, &s.State); err != nil {
			return nil, err
		}
		d.Steps = append(d.Steps, s)
	}
	return d, rows.Err()
}

// List returns the most recent deployments (without their steps), newest
// first; nil when the target has no journal.
func List(ctx context.Context, q Querier, limit int) ([]*Deployment, error) {
	ok, err := present(ctx, q)
	if err != nil || !ok {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT `+deploymentCols+` FROM pgdac.deployment d ORDER BY d.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("read the deployment journal: %w", err)
	}
	defer rows.Close()
	var out []*Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// The publish lock is a session-level advisory lock on two keys: "pgdc" and 1.
// Advisory locks are scoped to the database, so publishes to different
// databases of one server do not wait on each other.
const lockKeys = "1885824099, 1"

// BusyError refuses a publish while another one holds the lock.
type BusyError struct {
	PID   int
	User  string
	App   string
	Since *time.Time
}

func (e *BusyError) Error() string {
	var b strings.Builder
	b.WriteString("another pg-dac publish is running against this database")
	var who []string
	if e.PID != 0 {
		who = append(who, fmt.Sprintf("backend pid %d", e.PID))
	}
	if e.User != "" {
		who = append(who, "user "+e.User)
	}
	if e.Since != nil {
		who = append(who, "connected "+e.Since.Format(time.RFC3339))
	}
	if len(who) > 0 {
		b.WriteString(" (" + strings.Join(who, ", ") + ")")
	}
	b.WriteString("; wait for it to finish and publish again")
	return b.String()
}

// Lock takes the publish lock, or returns a *BusyError naming the session
// that holds it. The lock is released by unlock or when the session ends.
func Lock(ctx context.Context, conn *pgx.Conn) (unlock func(), err error) {
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+lockKeys+`)`).Scan(&ok); err != nil {
		return nil, fmt.Errorf("take the publish lock: %w", err)
	}
	if !ok {
		busy := &BusyError{}
		// Who holds it only details the refusal.
		if h, err := Holder(ctx, conn); err == nil && h != nil {
			busy = h
		}
		return nil, busy
	}
	return func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = conn.Exec(uctx, `SELECT pg_advisory_unlock(`+lockKeys+`)`)
	}, nil
}

// Holder returns the session holding the publish lock, other than the
// caller's own; nil when there is none. Read-only.
func Holder(ctx context.Context, q Querier) (*BusyError, error) {
	// pg_locks shows a two-key advisory lock as classid = key 1, objid = key 2
	// and objsubid = 2.
	b := &BusyError{}
	err := q.QueryRow(ctx, `SELECT l.pid, coalesce(a.usename::text, ''), coalesce(a.application_name, ''), a.backend_start
		FROM pg_locks l LEFT JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.granted AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND l.classid = 1885824099::oid AND l.objid = 1 AND l.objsubid = 2 AND l.pid <> pg_backend_pid()
		LIMIT 1`).Scan(&b.PID, &b.User, &b.App, &b.Since)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the publish lock: %w", err)
	}
	return b, nil
}
