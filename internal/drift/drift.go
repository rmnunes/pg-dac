// Package drift records what a target database looked like right after a
// publish (a baseline) and detects later changes made outside pg-dac — the
// DACPAC "drift" / BlockWhenDriftDetected idea. Baselines live in the target's
// pgdac.baseline table as the canonical model (gzipped JSON) plus its SHA-256,
// so drift can be both detected (hash) and explained (a diff against the
// baseline model).
//
// A publish that stopped part-way leaves changes of its own after the last
// baseline. The deployment journal (internal/journal) knows exactly which
// statements committed; Check rebuilds the state they produce from the
// baseline and only reports what differs from that as drift.
package drift

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rmnunes/pg-dac/internal/dbconn"
	"github.com/rmnunes/pg-dac/internal/engine"
	"github.com/rmnunes/pg-dac/internal/journal"
	"github.com/rmnunes/pg-dac/internal/model"
)

const schemaSQL = `CREATE SCHEMA IF NOT EXISTS pgdac;
CREATE TABLE IF NOT EXISTS pgdac.baseline (
    id           bigserial PRIMARY KEY,
    recorded_at  timestamptz NOT NULL DEFAULT now(),
    source       text NOT NULL,
    generator    text NOT NULL,
    model_sha256 text NOT NULL,
    model        bytea NOT NULL
);
ALTER TABLE pgdac.baseline ADD COLUMN IF NOT EXISTS model_level integer;
ALTER TABLE pgdac.baseline ADD COLUMN IF NOT EXISTS deployment_id bigint;`

// Baseline is one recorded expected state of a target.
type Baseline struct {
	ID         int64
	RecordedAt time.Time
	Source     string // what was published (artifact name/version, project path, ...)
	Generator  string
	SHA256     string
	Model      *model.Database
	// Level is the model level the baseline was recorded at (model.Level).
	Level int
	// DeploymentID is the deployment whose end recorded the baseline (0: a
	// baseline recorded on its own).
	DeploymentID int64
}

// Hash returns the SHA-256 (hex) of the model's canonical JSON.
func Hash(db *model.Database) (string, error) {
	data, err := db.Marshal()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Record stores db as the target's new baseline.
func Record(ctx context.Context, conn *pgx.Conn, db *model.Database, source, generator string) (*Baseline, error) {
	return RecordFor(ctx, conn, db, source, generator, 0)
}

// RecordFor stores db as the target's new baseline, recorded at the end of
// deployment (0: none).
func RecordFor(ctx context.Context, conn *pgx.Conn, db *model.Database, source, generator string, deployment int64) (*Baseline, error) {
	data, err := db.Marshal()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if err := conn.PgConn().Exec(ctx, schemaSQL).Close(); err != nil {
		return nil, fmt.Errorf("create baseline table: %w", err)
	}
	// The source can be a connection string (a database published as the
	// desired state); only the server it names is recorded.
	source = dbconn.Redact(source)
	b := &Baseline{Source: source, Generator: generator, SHA256: hex.EncodeToString(sum[:]), Model: db,
		Level: model.Level, DeploymentID: deployment}
	var dep any
	if deployment != 0 {
		dep = deployment
	}
	err = conn.QueryRow(ctx,
		`INSERT INTO pgdac.baseline (source, generator, model_sha256, model, model_level, deployment_id)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id, recorded_at`,
		source, generator, b.SHA256, buf.Bytes(), b.Level, dep).Scan(&b.ID, &b.RecordedAt)
	if err != nil {
		return nil, fmt.Errorf("record baseline: %w", err)
	}
	return b, nil
}

// columns reports which of the columns added after the first release the
// baseline table has (reading never alters it: a drift check may run on a
// read-only session).
func columns(ctx context.Context, conn journal.Querier) (level, deployment bool, err error) {
	rows, err := conn.Query(ctx, `SELECT attname FROM pg_attribute
		WHERE attrelid = 'pgdac.baseline'::regclass AND attname IN ('model_level', 'deployment_id') AND NOT attisdropped`)
	if err != nil {
		return false, false, fmt.Errorf("read baseline table: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, false, err
		}
		level = level || name == "model_level"
		deployment = deployment || name == "deployment_id"
	}
	return level, deployment, rows.Err()
}

// Latest returns the most recent baseline, or nil when the target has none.
func Latest(ctx context.Context, conn journal.Querier) (*Baseline, error) {
	var present bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('pgdac.baseline') IS NOT NULL`).Scan(&present); err != nil {
		return nil, fmt.Errorf("check baseline table: %w", err)
	}
	if !present {
		return nil, nil
	}
	hasLevel, hasDeployment, err := columns(ctx, conn)
	if err != nil {
		return nil, err
	}
	levelCol, depCol := "NULL::integer", "NULL::bigint"
	if hasLevel {
		levelCol = "model_level"
	}
	if hasDeployment {
		depCol = "deployment_id"
	}
	b := &Baseline{}
	var blob []byte
	var level *int32
	var dep *int64
	err = conn.QueryRow(ctx,
		`SELECT id, recorded_at, source, generator, model_sha256, model, `+levelCol+`, `+depCol+`
		 FROM pgdac.baseline ORDER BY id DESC LIMIT 1`).
		Scan(&b.ID, &b.RecordedAt, &b.Source, &b.Generator, &b.SHA256, &blob, &level, &dep)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read baseline: %w", err)
	}
	// Baselines recorded before 0.9.9 carry no level: their generator tells.
	if level != nil {
		b.Level = int(*level)
	} else {
		b.Level = model.LevelOfGenerator(b.Generator)
	}
	if dep != nil {
		b.DeploymentID = *dep
	}
	// Baselines recorded before 0.9.4 could hold a full connection string.
	b.Source = dbconn.Redact(b.Source)
	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, fmt.Errorf("decode baseline: %w", err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("decode baseline: %w", err)
	}
	if b.Model, err = model.Unmarshal(data); err != nil {
		return nil, err
	}
	return b, nil
}

// Report is the outcome of a drift check.
type Report struct {
	// Baseline is nil when the target has never been baselined (no drift can
	// be asserted).
	Baseline *Baseline
	// CurrentSHA256 is the hash of the target's current model.
	CurrentSHA256 string
	// Matches is true when the target is exactly its latest baseline.
	Matches bool
	// Drifted is true when the target differs from its baseline in ways pg-dac
	// did not make.
	Drifted bool
	// Changes describes what changed outside pg-dac (the migration that would
	// turn the expected state into the current one); nil when not drifted.
	Changes *engine.Result
	// Interrupted is the deployment that stopped after the baseline without
	// recording the state it reached; its own changes are told apart from
	// drift by replaying its journal. Own counts them.
	Interrupted *journal.Deployment
	Own         int
	// Unreplayed names the deploy scripts the interrupted deployment ran: their
	// text is not journaled (it can hold secrets), so schema changes they made
	// show up as drift.
	Unreplayed []string
	// ReplayErr is why the interrupted deployment's changes could not be told
	// apart; they are then counted as drift.
	ReplayErr error
	// InProgress names the session of a publish running right now: what it
	// has done so far shows up as drift.
	InProgress *journal.BusyError
}

// Replayer rebuilds the state a deployment reached (validate.Replay).
type Replayer func(ctx context.Context, base *model.Database, stmts []string, maybe string, deployer string, roles []string) (without, with *model.Database, err error)

// CheckOptions tune Check.
type CheckOptions struct {
	// Replay separates the changes of a deployment that stopped part-way from
	// drift; without it they count as drift.
	Replay Replayer
	// Locked tells that the caller holds the publish lock, so a deployment
	// still marked running is one whose session died.
	Locked bool
}

// Check compares the target's current model against its latest baseline.
func Check(ctx context.Context, conn *pgx.Conn, current *model.Database) (*Report, error) {
	return CheckWith(ctx, conn, current, CheckOptions{})
}

// describe explains the changes from one model to another as "what happened":
// every drop allowed, no online rewrites, so the report is a plain description.
func describe(from, to *model.Database) (*engine.Result, error) {
	return engine.Compare(from, to, engine.Options{
		Online: false, AllowHazards: true, AllowIncompatiblePlatform: true,
		DropObjectsNotInSource: true, DropConstraintsNotInSource: true, DropIndexesNotInSource: true,
	})
}

// CheckWith is Check with options.
func CheckWith(ctx context.Context, conn *pgx.Conn, current *model.Database, opts CheckOptions) (*Report, error) {
	rep := &Report{}
	var err error
	if rep.CurrentSHA256, err = Hash(current); err != nil {
		return nil, err
	}
	if rep.Baseline, err = Latest(ctx, conn); err != nil {
		return nil, err
	}
	if rep.Baseline == nil {
		return rep, nil
	}
	b := rep.Baseline
	// A baseline recorded at an older model level is compared on its terms.
	cur := current.AtLevel(b.Level)
	sum := rep.CurrentSHA256
	if b.Level < model.Level {
		if sum, err = Hash(cur); err != nil {
			return nil, err
		}
	}
	if sum == b.SHA256 {
		rep.Matches = true
		return rep, nil
	}
	since, err := describe(b.Model, cur)
	if err != nil {
		return nil, err
	}
	if since.Empty() {
		// Equal in substance (a hash can differ across versions that write the
		// same model differently).
		rep.Matches = true
		return rep, nil
	}

	dep, err := journal.Latest(ctx, conn)
	if err != nil {
		return nil, err
	}
	if dep != nil && dep.Status == journal.Running && !opts.Locked {
		if rep.InProgress, err = journal.Holder(ctx, conn); err != nil {
			return nil, err
		}
	}
	if dep.Unfinished() && dep.BaseBaselineID == b.ID && rep.InProgress == nil {
		rep.Interrupted = dep
		expected, err := replay(ctx, rep, b, current, opts)
		if err != nil {
			return nil, err
		}
		if expected != nil {
			own, err := describe(b.Model, expected)
			if err != nil {
				return nil, err
			}
			rest, err := describe(expected, cur)
			if err != nil {
				return nil, err
			}
			rep.Own = len(own.Plan.Ops)
			rep.Drifted = !rest.Empty()
			if rep.Drifted {
				rep.Changes = rest
			}
			return rep, nil
		}
	}
	rep.Drifted = true
	rep.Changes = since
	return rep, nil
}

// replay rebuilds the state the interrupted deployment left the target in,
// at the baseline's level; nil (with rep.ReplayErr set) when it cannot.
func replay(ctx context.Context, rep *Report, b *Baseline, current *model.Database, opts CheckOptions) (*model.Database, error) {
	dep := rep.Interrupted
	done, maybe := dep.Applied()
	var stmts []string
	for _, s := range done {
		if s.SQL == "" {
			rep.Unreplayed = append(rep.Unreplayed, s.Name)
			continue
		}
		stmts = append(stmts, s.SQL)
	}
	maybeSQL := ""
	if maybe != nil {
		if maybe.SQL == "" {
			rep.Unreplayed = append(rep.Unreplayed, maybe.Name)
		} else {
			maybeSQL = maybe.SQL
		}
	}
	if len(stmts) == 0 && maybeSQL == "" {
		return b.Model, nil
	}
	if opts.Replay == nil {
		rep.ReplayErr = errors.New("telling them apart needs a scratch database (run `pg-dac drift` or publish)")
		return nil, nil
	}
	// What the baseline's level does not capture is taken from the target as
	// it is: it is not compared, but it shapes what the statements create
	// (default privileges grant on new objects).
	base := b.Model
	if b.Level < 1 {
		c := *b.Model
		c.DefaultPrivileges = current.DefaultPrivileges
		base = &c
	}
	roles := append(append([]string{}, b.Model.Roles...), current.Roles...)
	without, with, err := opts.Replay(ctx, base, stmts, maybeSQL, dep.Deployer, roles)
	if err != nil {
		rep.ReplayErr = err
		return nil, nil
	}
	cur := current.AtLevel(b.Level)
	expected := without.AtLevel(b.Level)
	if with != nil {
		// The step that may have committed: whichever state the target is in.
		w := with.AtLevel(b.Level)
		a, err := describe(expected, cur)
		if err != nil {
			return nil, err
		}
		c, err := describe(w, cur)
		if err != nil {
			return nil, err
		}
		if len(c.Plan.Ops) < len(a.Plan.Ops) {
			expected = w
		}
	}
	return expected, nil
}

// List returns the most recent baselines without their models, newest first;
// nil when the target has none.
func List(ctx context.Context, conn journal.Querier, limit int) ([]*Baseline, error) {
	var present bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('pgdac.baseline') IS NOT NULL`).Scan(&present); err != nil {
		return nil, fmt.Errorf("check baseline table: %w", err)
	}
	if !present {
		return nil, nil
	}
	hasLevel, hasDeployment, err := columns(ctx, conn)
	if err != nil {
		return nil, err
	}
	levelCol, depCol := "NULL::integer", "NULL::bigint"
	if hasLevel {
		levelCol = "model_level"
	}
	if hasDeployment {
		depCol = "deployment_id"
	}
	rows, err := conn.Query(ctx, `SELECT id, recorded_at, source, generator, model_sha256, `+levelCol+`, `+depCol+`
		FROM pgdac.baseline ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("read baselines: %w", err)
	}
	defer rows.Close()
	var out []*Baseline
	for rows.Next() {
		b := &Baseline{}
		var level *int32
		var dep *int64
		if err := rows.Scan(&b.ID, &b.RecordedAt, &b.Source, &b.Generator, &b.SHA256, &level, &dep); err != nil {
			return nil, err
		}
		if level != nil {
			b.Level = int(*level)
		} else {
			b.Level = model.LevelOfGenerator(b.Generator)
		}
		if dep != nil {
			b.DeploymentID = *dep
		}
		b.Source = dbconn.Redact(b.Source)
		out = append(out, b)
	}
	return out, rows.Err()
}
