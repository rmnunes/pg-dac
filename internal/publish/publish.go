// Package publish applies a desired state to a live database: the one
// pipeline behind `pg-dac publish` and the GUI's Publish. It reads the target,
// honours its drift baseline, performs the pending refactorlog renames, runs
// the comparison, refuses blocking hazards (after giving a pre-deploy script
// the chance to provision missing roles), runs the pre-deploy scripts, the
// migration and the post-deploy scripts, and records the resulting schema as
// the target's new baseline. Callers observe progress through Observer and
// decide how to present it; the decisions themselves live here, once.
package publish

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rmnunes/pg-dac/internal/dbconn"
	"github.com/rmnunes/pg-dac/internal/deploy"
	"github.com/rmnunes/pg-dac/internal/diff"
	"github.com/rmnunes/pg-dac/internal/drift"
	"github.com/rmnunes/pg-dac/internal/engine"
	"github.com/rmnunes/pg-dac/internal/execute"
	"github.com/rmnunes/pg-dac/internal/introspect"
	"github.com/rmnunes/pg-dac/internal/journal"
	"github.com/rmnunes/pg-dac/internal/model"
	"github.com/rmnunes/pg-dac/internal/project"
	"github.com/rmnunes/pg-dac/internal/projsync"
	"github.com/rmnunes/pg-dac/internal/refactor"
	"github.com/rmnunes/pg-dac/internal/source"
	"github.com/rmnunes/pg-dac/internal/sqlgen"
	"github.com/rmnunes/pg-dac/internal/validate"
)

// Request describes one publish.
type Request struct {
	// Source is the desired-state spec (the engine's "to"): a project, a .sql
	// file, a .pgdac or a connection string.
	Source string
	// SourceOptions resolves and canonicalizes both sides.
	SourceOptions source.Options
	// Plan is the desired state's deployment content (deploy scripts, drop
	// policy, refactorlog, variables); never nil.
	Plan *deploy.Plan
	// Engine holds the comparison options with the deployment plan's defaults
	// already applied.
	Engine engine.Options
	// Variables override the plan's values for the deploy scripts' $(name)
	// placeholders.
	Variables map[string]string
	// SkipDeployScripts leaves the pre/post-deploy scripts out.
	SkipDeployScripts bool
	// AllowDrift publishes to a target that changed outside pg-dac since its
	// last baseline (BlockWhenDriftDetected off).
	AllowDrift bool
	// RecordBaseline records the resulting schema as the target's drift
	// baseline (only when the whole database is in scope).
	RecordBaseline bool
	// Validate replays the migration in a scratch database before applying it.
	Validate bool
	// DryRun stops before anything runs against the target: the result carries
	// the migration and scripts for the caller to print. Refactorlog renames are
	// applied to the model only.
	DryRun bool
	// Exec tunes lock safety and transaction batching.
	Exec execute.Options
	// Generator is recorded with the baseline ("pg-dac <version>").
	Generator string
}

// Observer receives progress; every field is optional.
type Observer struct {
	// Warnings reports the warnings of one side: "target", "source",
	// "refactorlog" or "plan".
	Warnings func(side string, msgs []string)
	// Drift reports drift that is being published over (AllowDrift).
	Drift func(msg string)
	// Resumed reports a deployment that stopped part-way after the last
	// baseline, whose changes were recognized as pg-dac's own.
	Resumed func(msg string)
	// Rename reports a refactorlog rename about to run on the target.
	Rename func(description string)
	// Planned reports the migration and the deploy scripts that will run,
	// before anything runs. res may be empty.
	Planned func(res *engine.Result, pre, post []deploy.Script)
	// RolesRetry reports that the pre-deploy scripts run ahead of the hazard
	// check because missing roles are the only blocker.
	RolesRetry func(missing []string)
	// Validated reports a successful pre-publish validation.
	Validated func()
	// Script reports a deploy script ("pre" or "post") about to run.
	Script func(phase, name string)
	// Statement reports each migration statement about to run.
	Statement execute.Progress
}

func (o Observer) warn(side string, msgs []string) {
	if o.Warnings != nil && len(msgs) > 0 {
		o.Warnings(side, msgs)
	}
}

// Result is the outcome of a publish.
type Result struct {
	// Migration is the comparison that was (or, for a dry run, would be)
	// applied, with its prelude.
	Migration *engine.Result
	// Pre and Post are the deploy scripts that ran (or would run), Variables
	// the values their placeholders resolved to.
	Pre, Post []deploy.Script
	Variables map[string]string
	// UpToDate is true when nothing had to run.
	UpToDate bool
	// Applied is the number of migration statements applied.
	Applied int
	// Baseline is the baseline recorded afterwards, nil when none was.
	Baseline *drift.Baseline
}

// DeployScripts is the number of deploy scripts of the result.
func (r *Result) DeployScripts() int { return len(r.Pre) + len(r.Post) }

// DriftError refuses a target that changed outside pg-dac since its baseline.
type DriftError struct {
	Baseline *drift.Baseline
	Changes  int
	// Report is the drift check behind the refusal: the interrupted
	// deployment whose changes were told apart, a publish running right now.
	Report *drift.Report
}

func driftError(rep *drift.Report) *DriftError {
	return &DriftError{Baseline: rep.Baseline, Changes: len(rep.Changes.Plan.Ops), Report: rep}
}

func (e *DriftError) Error() string {
	msg := fmt.Sprintf("the target has drifted from its last baseline (#%d from %s, %s): %d change(s) were made outside pg-dac",
		e.Baseline.ID, e.Baseline.Source, e.Baseline.RecordedAt.Format(time.RFC3339), e.Changes)
	if e.Report == nil {
		return msg
	}
	return msg + DriftContext(e.Report)
}

// DriftContext explains, after a drift count, what the count leaves out or
// includes: a publish running right now, or a deployment that stopped
// part-way after the baseline.
func DriftContext(rep *drift.Report) string {
	var b strings.Builder
	if h := rep.InProgress; h != nil {
		fmt.Fprintf(&b, "; a publish is running against the target right now (backend pid %d), so they may be its changes", h.PID)
	}
	if d := rep.Interrupted; d != nil {
		if rep.ReplayErr != nil {
			fmt.Fprintf(&b, "; they include the changes of deployment #%d, which stopped after %d of %d step(s) on %s and could not be told apart (%v)",
				d.ID, d.Done, d.Total, d.StartedAt.Format(time.RFC3339), rep.ReplayErr)
		} else {
			fmt.Fprintf(&b, "; not counted: the %d change(s) of deployment #%d, which stopped after %d of %d step(s) on %s (pg-dac's own)",
				rep.Own, d.ID, d.Done, d.Total, d.StartedAt.Format(time.RFC3339))
		}
		if len(rep.Unreplayed) > 0 {
			fmt.Fprintf(&b, "; schema changes made by the deploy script(s) it ran (%s) count as drift", strings.Join(rep.Unreplayed, ", "))
		}
	}
	return b.String()
}

// ResumeNote describes a deployment that stopped part-way and whose changes
// were recognized as pg-dac's own ("" when there is none).
func ResumeNote(rep *drift.Report) string {
	d := rep.Interrupted
	if d == nil || rep.ReplayErr != nil {
		return ""
	}
	how := "was interrupted"
	if d.Status == journal.Failed {
		how = "failed"
	}
	return fmt.Sprintf("deployment #%d (%s, started %s) %s after %d of %d step(s) without recording a baseline; its %d change(s) are pg-dac's own and the migration resumes from them",
		d.ID, d.Source, d.StartedAt.Format(time.RFC3339), how, d.Done, d.Total, rep.Own)
}

// BlockedError refuses a migration with blocking hazards.
type BlockedError struct {
	// MissingRoles, when non-empty, is the only blocker: grants to roles the
	// target lacks.
	MissingRoles []string
}

func (e *BlockedError) Error() string {
	if len(e.MissingRoles) > 0 {
		return fmt.Sprintf("the source grants privileges to role(s) %v that do not exist in the target; create them (a pre-deploy script is the place) or remove the grants", e.MissingRoles)
	}
	return "the migration contains data-loss or unsupported changes"
}

// ApplyError reports a migration that stopped part-way; the target holds the
// statements applied so far, and publishing again resumes from that state.
type ApplyError struct {
	Applied, Total int
	Err            error
	// Recorded tells that the state reached was recorded as the target's
	// baseline (the next publish's drift check starts from it).
	Recorded bool
}

func (e *ApplyError) Error() string {
	if e.Recorded {
		return fmt.Sprintf("applied %d of %d statement(s) before failure; the state reached is recorded as the target's baseline, so publishing again resumes from it: %v", e.Applied, e.Total, e.Err)
	}
	return fmt.Sprintf("applied %d of %d statement(s) before failure (publish again to resume from the new state): %v", e.Applied, e.Total, e.Err)
}

func (e *ApplyError) Unwrap() error { return e.Err }

// BaselineError reports a migration that applied but whose baseline could not
// be recorded afterwards.
type BaselineError struct {
	Applied int
	Err     error
}

func (e *BaselineError) Error() string {
	return fmt.Sprintf("the migration applied (%d statement(s)) but the baseline could not be recorded: %v", e.Applied, e.Err)
}

func (e *BaselineError) Unwrap() error { return e.Err }

// Run publishes req to the database behind conn.
//
// Every change it makes to the target is journaled as it commits (see
// internal/journal), and one publish runs at a time per database. A publish
// that fails part-way records the state it reached as the baseline; one whose
// process or connection died leaves its journal, from which the next publish
// tells its changes apart from drift.
func Run(ctx context.Context, conn *pgx.Conn, req Request, obs Observer) (out *Result, err error) {
	if req.Plan == nil {
		req.Plan = &deploy.Plan{}
	}
	schemas := req.SourceOptions.Schemas
	wholeDB := len(schemas) == 0

	// Resolve the desired state first: nothing touches the target until the
	// source is known to build.
	toModel, toWarns, err := source.Resolve(ctx, req.Source, req.SourceOptions)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	obs.warn("source", toWarns)

	// One publish at a time per database: a second one would read the
	// target while the first changes it.
	if !req.DryRun {
		unlock, err := journal.Lock(ctx, conn)
		if err != nil {
			return nil, err
		}
		defer unlock()
	} else if h, err := journal.Holder(ctx, conn); err == nil && h != nil {
		obs.warn("target", []string{fmt.Sprintf("a publish is running against this database right now (backend pid %d); this dry run reads it mid-way", h.PID)})
	}

	fromModel, fromWarns, err := introspect.IntrospectWithWarnings(ctx, conn, introspect.Options{IncludeSchemas: schemas})
	if err != nil {
		return nil, fmt.Errorf("introspect target: %w", err)
	}

	// Drift: a target that changed outside pg-dac since its last publish is
	// not published to unless the operator says so (BlockWhenDriftDetected).
	// The changes of a deployment that stopped part-way are pg-dac's own.
	var rep *drift.Report
	if wholeDB {
		if rep, err = drift.CheckWith(ctx, conn, fromModel, drift.CheckOptions{Replay: validate.Replay, Locked: !req.DryRun}); err != nil {
			return nil, err
		}
		if rep.Drifted {
			derr := driftError(rep)
			if !req.AllowDrift && !req.DryRun {
				return nil, derr
			}
			if obs.Drift != nil {
				obs.Drift(derr.Error())
			}
		}
		if note := ResumeNote(rep); note != "" && obs.Resumed != nil {
			obs.Resumed(note)
		}
		if d := rep.Interrupted; d != nil && d.Status == journal.Running && !req.DryRun {
			if err := journal.MarkInterrupted(ctx, conn, d.ID); err != nil {
				return nil, err
			}
		}
	}
	matches := rep != nil && rep.Matches

	dep := &deployment{ctx: ctx, conn: conn, req: req, obs: obs, start: fromModel,
		tracking: req.RecordBaseline && wholeDB && !req.DryRun}
	if matches {
		dep.matched = rep.Baseline.ID
	}
	// A failure after the first change records the state reached.
	defer func() {
		if err != nil && dep.jr != nil {
			err = settle(ctx, conn, dep.jr, req, out, err)
		}
	}()

	// Refactorlog: perform the renames the target still needs, record them,
	// and read the target again so the diff starts from the renamed state. A
	// dry run only transforms the model and keeps the statements as prelude.
	var prelude []sqlgen.Statement
	if req.Plan.Refactor != nil && len(req.Plan.Refactor.Operations) > 0 {
		applied, err := refactor.ReadApplied(ctx, conn)
		if err != nil {
			return nil, err
		}
		renames, rwarns := refactor.Pending(fromModel, req.Plan.Refactor, applied)
		obs.warn("refactorlog", rwarns)
		if len(renames) > 0 {
			if req.DryRun {
				fromModel = refactor.ApplyToModel(fromModel, renames)
				prelude = refactor.Statements(renames)
			} else {
				for _, r := range renames {
					if obs.Rename != nil {
						obs.Rename(r.Op.Describe())
					}
				}
				if err := dep.begin(); err != nil {
					return nil, err
				}
				if _, err := dep.statements(journal.KindRename, refactor.Statements(renames), nil); err != nil {
					return nil, fmt.Errorf("refactorlog: %w", err)
				}
				if fromModel, fromWarns, err = introspect.IntrospectWithWarnings(ctx, conn, introspect.Options{IncludeSchemas: schemas}); err != nil {
					return nil, fmt.Errorf("introspect target: %w", err)
				}
			}
		}
	}

	// The raw introspection stays the drift/baseline form; the comparison runs
	// on its canonical form, like every other source.
	canonFrom, canonWarns := source.Canonical(ctx, fromModel, req.SourceOptions)
	obs.warn("target", append(fromWarns, canonWarns...))

	res, err := engine.Compare(canonFrom, toModel, req.Engine)
	if err != nil {
		return nil, err
	}
	res.Prelude = prelude
	obs.warn("plan", res.Warnings)

	pre, post := req.Plan.Pre, req.Plan.Post
	if req.SkipDeployScripts {
		pre, post = nil, nil
	}
	dep.vars = deploy.MergeVariables(req.Plan.Variables, req.Variables)
	// Every placeholder must resolve before anything runs.
	for _, s := range append(append([]deploy.Script{}, pre...), post...) {
		if _, err := deploy.Substitute(s.SQL, dep.vars); err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	if obs.Planned != nil {
		obs.Planned(res, pre, post)
	}
	out = &Result{Migration: res, Pre: pre, Post: post, Variables: dep.vars}

	if res.Empty() && len(pre)+len(post) == 0 {
		out.UpToDate = true
		// Nothing to migrate, but the target has no baseline yet, its drift was
		// just accepted, a deployment stopped part-way after it, or refactorlog
		// renames just ran: record the current state as the baseline.
		if dep.tracking && (!matches || dep.jr != nil) {
			if out.Baseline, err = drift.RecordFor(ctx, conn, fromModel, req.Source, req.Generator, dep.id()); err != nil {
				return out, &BaselineError{Err: err}
			}
			dep.finish(out.Baseline.ID)
		}
		return out, nil
	}

	// A check the pre-deploy scripts may satisfy (roles they create,
	// memberships they grant) runs them first and checks again before
	// refusing; nothing of the schema has been touched yet.
	runPreEarly := func() error {
		if err := dep.begin(); err != nil {
			return err
		}
		if err := dep.scripts("pre", pre); err != nil {
			return err
		}
		pre, out.Pre = nil, nil
		return nil
	}
	// Roles are the environment's: a project provisions them in a pre-deploy
	// script.
	if res.HasBlocking() && !req.Engine.AllowHazards && !req.DryRun && res.OnlyMissingRoles() && len(pre) > 0 {
		if obs.RolesRetry != nil {
			obs.RolesRetry(res.MissingRoles())
		}
		if err := runPreEarly(); err != nil {
			return out, err
		}
		if canonFrom.Roles, err = introspect.ReadRoles(ctx, conn); err != nil {
			return out, err
		}
		if res, err = engine.Compare(canonFrom, toModel, req.Engine); err != nil {
			return out, err
		}
		res.Prelude = prelude
		out.Migration = res
	}
	if res.HasBlocking() && !req.Engine.AllowHazards {
		return out, &BlockedError{MissingRoles: res.MissingRoles()}
	}
	problems, err := ownerRights(ctx, conn, res, canonFrom.MajorVersion())
	if err != nil {
		return out, err
	}
	if len(problems) > 0 && !req.DryRun && len(pre) > 0 {
		if err := runPreEarly(); err != nil {
			return out, err
		}
		if problems, err = ownerRights(ctx, conn, res, canonFrom.MajorVersion()); err != nil {
			return out, err
		}
	}
	if len(problems) > 0 {
		if !req.DryRun {
			return out, errors.New(strings.Join(problems, "; "))
		}
		obs.warn("plan", problems)
	}
	if req.DryRun {
		return out, nil
	}
	if req.Validate {
		vr, err := validate.Plan(ctx, canonFrom, toModel, req.Engine)
		if err != nil {
			return out, fmt.Errorf("pre-publish validation failed to apply: %w", err)
		}
		if !vr.Converged {
			return out, fmt.Errorf("pre-publish validation did not converge (%d residual change(s)); aborting", len(vr.Residual.Statements))
		}
		if obs.Validated != nil {
			obs.Validated()
		}
	}

	if err := dep.begin(); err != nil {
		return out, err
	}
	if err := dep.scripts("pre", pre); err != nil {
		return out, err
	}
	out.Applied, err = dep.statements(journal.KindStatement, res.Statements, obs.Statement)
	if err != nil {
		return out, &ApplyError{Applied: out.Applied, Total: len(res.Statements), Err: err}
	}
	if err := dep.scripts("post", post); err != nil {
		return out, err
	}
	// Record the resulting schema as the target's baseline for drift checks.
	if req.RecordBaseline && wholeDB {
		after, err := introspect.Introspect(ctx, conn, introspect.Options{})
		if err != nil {
			return out, &BaselineError{Applied: out.Applied, Err: fmt.Errorf("introspect target: %w", err)}
		}
		if out.Baseline, err = drift.RecordFor(ctx, conn, after, req.Source, req.Generator, dep.id()); err != nil {
			return out, &BaselineError{Applied: out.Applied, Err: err}
		}
	}
	var bl int64
	if out.Baseline != nil {
		bl = out.Baseline.ID
	}
	// The migration and its baseline are in; a journal that cannot say so
	// is harmless (the baseline is newer than the deployment's start).
	dep.finish(bl)
	return out, nil
}

// deployment runs the changes of one publish. When the publish tracks the
// target (it records baselines of a whole database and is not a dry run),
// every change goes through the deployment's journal, opened before the
// first one.
type deployment struct {
	ctx      context.Context
	conn     *pgx.Conn
	req      Request
	obs      Observer
	tracking bool
	// matched is the baseline the target matched when it was read (0: none)
	// and start the target as read then.
	matched int64
	start   *model.Database
	// vars resolve the deploy scripts' placeholders.
	vars map[string]string
	jr   *journal.Recorder
}

// begin opens the journal before the first change. It starts from a baseline
// the target matches: the latest one, or (after accepted drift, on a first
// publish, or after a deployment that stopped part-way) one recorded of the
// target as it was read.
func (d *deployment) begin() error {
	if !d.tracking || d.jr != nil {
		return nil
	}
	base := d.matched
	if base == 0 {
		b, err := drift.Record(d.ctx, d.conn, d.start, "before "+dbconn.Redact(d.req.Source), d.req.Generator)
		if err != nil {
			return &BaselineError{Err: err}
		}
		base = b.ID
	}
	jr, err := journal.Begin(d.ctx, d.conn, d.req.Source, d.req.Generator, base)
	if err != nil {
		return err
	}
	d.jr = jr
	return nil
}

// id is the deployment's journal id (0: not journaled).
func (d *deployment) id() int64 {
	if d.jr == nil {
		return 0
	}
	return d.jr.ID
}

// statements applies migration or rename statements, journaled as steps of
// the given kind.
func (d *deployment) statements(kind string, stmts []sqlgen.Statement, onStmt execute.Progress) (int, error) {
	exec := d.req.Exec
	if d.jr != nil {
		steps := make([]journal.Step, len(stmts))
		for i, st := range stmts {
			steps[i] = journal.Step{Kind: kind, SQL: st.SQL, Transactional: st.Transactional}
		}
		first, err := d.jr.Add(d.ctx, steps)
		if err != nil {
			return 0, err
		}
		exec.Journal = stepJournal{jr: d.jr, first: first}
	}
	return execute.ApplyStream(d.ctx, d.conn, stmts, exec, onStmt)
}

// scripts runs the deploy scripts of a phase ("pre" or "post"), journaled by
// name and digest (their text can hold secrets).
func (d *deployment) scripts(phase string, scripts []deploy.Script) error {
	h := deploy.Hooks{OnScript: scriptHook(d.obs, phase)}
	if d.jr != nil && len(scripts) > 0 {
		kind := journal.KindPre
		if phase == "post" {
			kind = journal.KindPost
		}
		steps := make([]journal.Step, len(scripts))
		for i, sc := range scripts {
			steps[i] = journal.Step{Kind: kind, Name: sc.Name, SHA256: journal.Hash(sc.SQL)}
		}
		first, err := d.jr.Add(d.ctx, steps)
		if err != nil {
			return err
		}
		h.Before = func(i int, _ string) error { return d.jr.Started(d.ctx, first+i) }
		h.After = func(i int) error { return d.jr.Done(d.ctx, first+i) }
	}
	return deploy.RunWith(d.ctx, d.conn, scripts, d.vars, h)
}

// finish records a journaled deployment as succeeded, with the baseline
// recorded at its end (0: none); a failure to do so is only a warning.
func (d *deployment) finish(baseline int64) {
	if d.jr == nil {
		return
	}
	if err := d.jr.Finish(d.ctx, baseline); err != nil {
		d.obs.warn("target", []string{err.Error()})
	}
}

// stepJournal journals the statements of one ApplyStream call as steps
// first, first+1, ... of the deployment.
type stepJournal struct {
	jr    *journal.Recorder
	first int
}

func (j stepJournal) DoneSQL(i int) string                     { return j.jr.DoneSQL(j.first + i) }
func (j stepJournal) Started(ctx context.Context, i int) error { return j.jr.Started(ctx, j.first+i) }
func (j stepJournal) Done(ctx context.Context, i int) error    { return j.jr.Done(ctx, j.first+i) }

// settle closes a deployment that failed after its first change: it records
// the state the target reached as the baseline (so the next publish starts
// from it instead of seeing pg-dac's own changes as drift) and the failure in
// the journal. It runs even when ctx was cancelled. If the connection is gone
// nothing can be recorded, and the journal — written as each change committed
// — lets the next publish tell the deployment's changes apart.
func settle(ctx context.Context, conn *pgx.Conn, jr *journal.Recorder, req Request, out *Result, cause error) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	// Leave the transaction or the role the failure may have left open.
	_, _ = conn.Exec(cctx, "ROLLBACK")
	_, _ = conn.Exec(cctx, "RESET ROLE")
	var bl int64
	if after, err := introspect.Introspect(cctx, conn, introspect.Options{}); err == nil {
		if b, err := drift.RecordFor(cctx, conn, after, dbconn.Redact(req.Source)+" (stopped part-way)", req.Generator, jr.ID); err == nil {
			bl = b.ID
			if out != nil {
				out.Baseline = b
			}
		}
	}
	// The journal keeps what went wrong, not what to do about it.
	reason := cause.Error()
	var ae *ApplyError
	if errors.As(cause, &ae) {
		ae.Recorded = bl != 0
		reason = fmt.Sprintf("stopped after %d of %d statement(s): %v", ae.Applied, ae.Total, ae.Err)
	}
	_ = jr.Fail(cctx, reason, bl)
	return cause
}

// ownerRights checks that the session can do what the migration asks of it
// around the project's owner, before anything runs: switch to the owner (SET
// ROLE), act as the previous owner of each object it reassigns (ALTER …
// OWNER TO needs both), and hold the CREATE privileges creating and
// reassigning objects for the owner takes (engine.CreateRight). It returns
// what is missing, each with the GRANT that fixes it.
func ownerRights(ctx context.Context, conn *pgx.Conn, res *engine.Result, major int) ([]string, error) {
	type need struct{ role, mode, why string }
	var needs []need
	if res.Owner != "" {
		// PostgreSQL 16 split SET ROLE out of membership (GRANT … WITH SET).
		mode := "MEMBER"
		if major >= 16 {
			mode = "SET"
		}
		needs = append(needs, need{res.Owner, mode, "to create and change the project's objects as their owner"})
	}
	seen := map[string]bool{}
	for _, op := range res.ChangeSet.Ops {
		if op.Type == diff.OpAlterOwner && !seen[op.PrevOwner] {
			seen[op.PrevOwner] = true
			needs = append(needs, need{op.PrevOwner, "USAGE", "to give objects it owns to " + model.QuoteIdent(op.NewOwner)})
		}
	}
	if len(needs) == 0 && len(res.CreateRights) == 0 {
		return nil, nil
	}
	var me, db string
	if err := conn.QueryRow(ctx, "SELECT current_user, current_database()").Scan(&me, &db); err != nil {
		return nil, fmt.Errorf("read the deploying role: %w", err)
	}
	var problems []string
	for _, n := range needs {
		var ok *bool
		err := conn.QueryRow(ctx, `SELECT pg_catalog.pg_has_role(current_user, r.oid, $2)
FROM pg_catalog.pg_roles r WHERE r.rolname = $1`, n.role, n.mode).Scan(&ok)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // a missing role is a MISSING_ROLE hazard already
		}
		if err != nil {
			return nil, fmt.Errorf("check the rights of %s: %w", me, err)
		}
		if ok != nil && !*ok {
			problems = append(problems, fmt.Sprintf("the deploying role %s must be able to act as %s %s: GRANT %s TO %s",
				model.QuoteIdent(me), model.QuoteIdent(n.role), n.why, model.QuoteIdent(n.role), model.QuoteIdent(me)))
		}
	}
	for _, r := range res.CreateRights {
		role, who := r.Role, "the owner "+model.QuoteIdent(r.Role)
		if role == "" {
			role, who = me, "the deploying role "+model.QuoteIdent(me)
		}
		var ok *bool
		err := conn.QueryRow(ctx, `SELECT CASE WHEN $2 = '' THEN pg_catalog.has_database_privilege(r.oid, pg_catalog.current_database(), 'CREATE')
            ELSE pg_catalog.has_schema_privilege(r.oid, n.oid, 'CREATE') END
FROM pg_catalog.pg_roles r LEFT JOIN pg_catalog.pg_namespace n ON n.nspname = $2
WHERE r.rolname = $1`, role, r.Schema).Scan(&ok)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check the rights of %s: %w", role, err)
		}
		if ok == nil || *ok {
			continue // a schema the migration creates, or the right is there
		}
		switch {
		case r.Schema != "":
			problems = append(problems, fmt.Sprintf("%s needs CREATE on schema %s to create and take objects in it: GRANT CREATE ON SCHEMA %s TO %s",
				who, model.QuoteIdent(r.Schema), model.QuoteIdent(r.Schema), model.QuoteIdent(role)))
		case r.Role == "":
			problems = append(problems, fmt.Sprintf("%s needs CREATE on the database to give schemas to the owner: GRANT CREATE ON DATABASE %s TO %s",
				who, model.QuoteIdent(db), model.QuoteIdent(role)))
		default:
			problems = append(problems, fmt.Sprintf("%s needs CREATE on the database to create schemas: GRANT CREATE ON DATABASE %s TO %s",
				who, model.QuoteIdent(db), model.QuoteIdent(role)))
		}
	}
	return problems, nil
}

func scriptHook(obs Observer, phase string) func(string) {
	if obs.Script == nil {
		return nil
	}
	return func(name string) { obs.Script(phase, name) }
}

// IsDrift reports whether err is a drift refusal.
func IsDrift(err error) bool {
	var d *DriftError
	return errors.As(err, &d)
}

// ProjectRequest describes an update of a declarative project from a desired
// state: SSDT's "Update project from database", the reverse of a database
// publish.
type ProjectRequest struct {
	// Dir is the project directory being updated (the engine's "from") and
	// Manifest its loaded pgdac.yaml.
	Dir      string
	Manifest *project.Manifest
	// Source is the desired-state spec (the engine's "to").
	Source        string
	SourceOptions source.Options
	// Engine holds the comparison options; the project's own compare settings
	// and drop policy are the caller's defaults for them (see
	// deploy.WithProjectDefaults).
	Engine engine.Options
}

// ProjectResult is a planned project update; the caller applies Plan once it
// has decided what to do about its refusals.
type ProjectResult struct {
	Plan      *projsync.Plan
	Migration *engine.Result
	// From and To are the models compared.
	From, To *model.Database
	// FromWarnings and ToWarnings come from resolving the two sides.
	FromWarnings, ToWarnings []string
}

// Project plans the update of a declarative project from a desired state.
func Project(ctx context.Context, req ProjectRequest) (*ProjectResult, error) {
	toModel, toWarns, err := source.Resolve(ctx, req.Source, req.SourceOptions)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	fromModel, fromWarns, err := source.Resolve(ctx, req.Dir, req.SourceOptions)
	if err != nil {
		return nil, fmt.Errorf("target project: %w", err)
	}
	res, err := engine.Compare(fromModel, toModel, req.Engine)
	if err != nil {
		return nil, err
	}
	idx, err := projsync.Scan(req.Dir, req.Manifest, fromModel)
	if err != nil {
		return nil, fmt.Errorf("index project files: %w", err)
	}
	plan, err := projsync.Build(idx, req.Manifest, fromModel, toModel, res)
	if err != nil {
		return nil, err
	}
	return &ProjectResult{Plan: plan, Migration: res, From: fromModel, To: toModel, FromWarnings: fromWarns, ToWarnings: toWarns}, nil
}
