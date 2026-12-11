# pg-dac — Status & Roadmap

_Last updated: 2026-12-11 — **v0.9.10**, a release candidate on the way to 1.0. What changed in each
release is in [CHANGELOG.md](CHANGELOG.md)._

A **DACPAC / SqlPackage-equivalent for PostgreSQL**: compare schemas, generate dependency-ordered
lock-safe migration scripts, package a schema into a portable **signed `.pgdac` artifact**, and
publish — via a CLI, a local daemon, a declarative project model, and a Tauri desktop GUI.

---

## Status at a glance

| Area | State |
|---|---|
| CLI engine: compare / script / report / plan / lint | ✅ Verified on production schemas (a ~290-object compare, a ~900-object extract round trip); `pg-dac lint` reports hazards by code, severity and object and exits 2 at or above `--fail-on` |
| Publish into an existing database | ✅ Dependents are dropped and recreated around blocking changes: views, materialized views and triggers around altered or dropped columns, tables and functions; column defaults, CHECK constraints, indexes and policies around a function the migration drops |
| View column changes / function result-type changes | ✅ `DROP` + `CREATE` when `CREATE OR REPLACE` cannot apply |
| Publish into an empty database (bootstrap) | ✅ Regression-gated by `TestBootstrap_FromEmpty` |
| Deterministic output | ✅ The differ walks model order; the same inputs give the same script and the same artifact hash |
| Canonical comparison | ✅ Every side, a live database included, is brought to PostgreSQL's deparse fixed point through a scratch server of the target major before diffing (memoized), so an expression never differs only by how it was deparsed; introspection pins `search_path = ''` |
| Comparison semantics (SSDT options) | ✅ Routine bodies compared modulo whitespace (`--compare-whitespace`), comments optional (`--ignore-comments`), privileges optional (`--ignore-privileges`), ownership optional (`--ignore-ownership`), column order `ignore`/`warn`/`rebuild` (`--column-order`), object types excluded (`--exclude-object-type`); defaults per project in `pgdac.yaml` `compare:` |
| Table rebuild (declared column order) | ✅ Opt-in: one atomic block creates the table in the declared order, copies rows and swaps; constraints, indexes, triggers, policies, privileges, owned sequences, foreign keys from other tables and dependent views are recreated; the drop policy decides what target-only columns do |
| Index rebuild without a gap | ✅ A changed index is built `CONCURRENTLY` under a temporary name while the current one serves, then swapped in; offline or partitioned: drop + create in one transaction |
| Partitioning | ✅ `PARTITION BY` parents and `PARTITION OF` children; existing tables join and leave partitioned tables, and partitions change bounds, with `ATTACH`/`DETACH PARTITION` — rows stay |
| Sequence seeding | ✅ A column that gains an identity or a default on a new sequence on a populated table has the sequence seeded past `max(col)` |
| Privileges and ownership | ✅ GRANT/REVOKE on schemas, tables, views, sequences, routines, types and columns; `ALTER DEFAULT PRIVILEGES`; a project's owner (`owner:`) builds and publishes its objects as that role and is given what another role owns, with the rights checked before the publish starts |
| Target platform check | ✅ A desired state normalized for a newer PostgreSQL major than the target runs is refused (`--target-major`, `--allow-incompatible-platform`); version-gated statements follow the target's version |
| Production publish controls | ✅ `--single-transaction` (CONCURRENTLY-aware batching), `--statement-timeout`, `--lock-timeout`, `--var` deploy variables, `--validate` (replay in a scratch database and check convergence), `--dry-run`; one publish at a time per target (advisory lock) |
| Drift detection | ✅ Every publish records a baseline in `pgdac.baseline` with its model level; `pg-dac drift` (exit 2 on drift), `pg-dac baseline`; publish refuses a drifted target unless `--allow-drift`; upgrading pg-dac is not drift |
| Publishes that stop part-way | ✅ Deployment journal (`pgdac.deployment`, `pgdac.deployment_step`): each statement marked done in its own transaction; a caught failure records the state reached as the baseline; after a killed process or lost connection the next publish or `drift` replays the journal in a scratch database to tell its changes from drift; `pg-dac history` |
| Refactorlog (renames without drop + create) | ✅ `refactorlog.json` + `pg-dac refactor rename`; applied as `ALTER … RENAME`, recorded per target in `pgdac.refactorlog` |
| Projects | ✅ `pgdac.yaml` (`include`/`exclude`/`schemas`/`targetMajor`/`owner`/`roles`/`variables`/`preDeploy`/`postDeploy`/`dropPolicy`/`compare`); order-free files (the build retries deferred statements, like an SSDT project); `extract --to-project` writes one file per object at `schema/<schema>/<kind>/<name>.sql` |
| Project as a publish target | ✅ `publish --from <project> --to <db>`: files of changed objects rewritten in place, new files at stable paths, drops per policy, `roles:` kept current; file-level `--dry-run`; imperative definitions refused with directions |
| Signed `.pgdac` artifact (format 4) | ✅ Merkle root + Ed25519 signature over the whole manifest; carries `pgdac.yaml`, pre/post-deploy scripts, refactorlog and drop policy; `--require-key` on every verb and the daemon; optional `trusted_keys` file |
| Export / Import of schema and data (`.pgbac`) | ✅ One consistent snapshot, gzip CSV per table, sequence positions, Merkle root and signature over the data; import into an empty database pg_restore-style: objects, rows, sequences, then each object given back to its archived owner (`--no-owner` keeps the importing role), with a baseline recorded |
| `pg-dac serve` daemon | ✅ Warm embedded PostgreSQL per major, HTTP/SSE, cancel, bearer token |
| Desktop GUI | ✅ SSDT-style layout: toolbar, source dropdowns, Options dialog, change list grouped by action with dependency-gated include/exclude and keyboard navigation, Risks tab, notes panel, native dialogs; axe-core clean |
| Desktop updates | ✅ Tauri updater driven from the Rust layer so the sidecar is stopped before the installer replaces it; signed `latest.json` on GitHub Releases (`docs/UPDATES.md`) |
| Connection resiliency | ✅ Live-database connects retry with backoff what heals by waiting (DNS, dial failures, a server starting up or full); authentication and other server answers are not retried; errors name the server, never the password |
| Saved passwords | ✅ Kept in the OS credential store (Windows Credential Manager, macOS Keychain, Secret Service), never in `profiles.json`, the frontend or a baseline |
| Text encoding | ✅ The scratch cluster is UTF-8 with the C locale on every platform and every session is UTF-8; `PGCLIENTENCODING` is ignored |
| PostgreSQL versions | ✅ 11 to 18; CI runs the full suite once per major (`PGDAC_SCRATCH_MAJOR`); scenarios a major cannot express are skipped there, not passed |
| CI / release | ✅ GitHub Actions CI (Go on Linux/Windows/macOS, embedded-PG integration per major, GUI type-check/lint/tests/build, cargo fmt + clippy); tag-driven release (CLI for five targets, signed Tauri installers, checked `latest.json`, published as a draft); versions pinned and test-enforced |

---

## Architecture

```
            pg-dac-ui (Tauri v2 desktop)                      pg-dac (Go, single binary)
  React/Monaco/TanStack  ──invoke──▶  src-tauri (thin       ──spawn──▶  pg-dac serve (daemon)
   object tree + diff       supervisor: spawn sidecar,       ├─ warm embedded Postgres (per PG version)
   + publish modal)         port handshake, bearer token,    ├─ HTTP/SSE: /health /plan /script /publish /shutdown
        ▲   │ SSE→events     HTTP/SSE proxy)                  └─ engine: introspect → model → diff → plan → sqlgen
        └───┘                                                            → PlanDoc (structured per-object diff)
```

**Engine pipeline (pure Go):** `introspect (pg_catalog via pgx, search_path pinned)` → `typed model`
→ `diff (deterministic, typed ops)` → `plan (toposort over dependency edges + pg_dump-style
priority)` → `sqlgen (lock-safe SQL + typed hazards)`.

A "source" is resolved to the **same model** regardless of kind — a live DB, a project directory, a
`.sql` file, or a `.pgdac` — so DB↔DB, project↔DB, artifact↔DB, and artifact↔artifact all use one
code path. Every source, a live database included, is brought to its canonical fixed point through
a real (embedded) PostgreSQL of the target major: the model is rendered to SQL, applied to a scratch
database and re-introspected until it stops changing, so the text PostgreSQL deparses for an
expression is the same on both sides whatever created the object. Drift detection keeps the raw
introspection (baseline and current are read the same way).

---

## Object coverage

**Managed (introspected, diffed, generated, published):** schemas, extensions, enums (labels added
in position), domains, composite types, collations, sequences (standalone, serial-owned,
identity-implicit), functions & procedures (incl. result-type changes), tables (columns incl.
identity/generated/defaults/not-null/storage/compression/statistics; `UNLOGGED`; storage parameters;
partitioning — `PARTITION BY` parents and `PARTITION OF` children, attached and detached in place),
PK/FK/unique/check/exclude constraints (incl. `NOT VALID` state), indexes (on tables and
materialized views), triggers (on tables and views, incl. enabled state), RLS policies (+ table RLS
enable/force), views (incl. column list, `CHECK OPTION`, `security_barrier`/`security_invoker`),
materialized views, comments on all of the above, privileges (GRANT/REVOKE, incl. `WITH GRANT
OPTION` and column privileges) on schemas, tables, views, materialized views, sequences, routines,
enums, domains and composite types, default privileges (`ALTER DEFAULT PRIVILEGES`, scoped to a
modeled schema or database-wide for the roles the desired state names), and the owner of every
object for a project with `owner:`.

**Reported as `UNSUPPORTED_CHANGE` (error-severity hazard; the script will not converge until done by
hand):** removing or reordering enum values, changing a domain or composite type definition,
changing a table's partition key, rebuilding a partitioned table or a partition for column order.

**Warned about, not managed:** column-level privileges on views, database-level grants,
aggregate/window functions, range/multirange types, foreign tables and servers, rules, event
triggers, publications/subscriptions, `INHERITS` (non-partition) inheritance. Roles are cluster
objects: never created or dropped, only required to exist.

---

## Known limitations

1. **Generated columns are not recreated around the changes that block them.** A generated column
   whose expression calls a function the migration drops, or reads a column whose type changes,
   makes PostgreSQL refuse the change at publish time ([#5](https://github.com/rmnunes/pg-dac/issues/5)).
   A recreated materialized view is rebuilt (`WITH DATA`), which recomputes its contents, and an
   index rebuilt because it calls a recreated function is dropped and created, not swapped in.
2. **Ownership needs `owner:`.** Without it, objects are created by and owned by the deploying
   role, so default privileges `FOR ROLE` another role do not apply to what a publish creates.
   With it, there is one owner per project; an object the project gives to another role
   (`ALTER … OWNER TO` in a project file) is not modeled.
3. **Detaching a partition is planned from the live target's catalog**, which says what the
   partition holds through its parent. Compared against an artifact or a project instead, it is
   reported as an unsupported change.
4. **Deploy scripts are plain SQL.** psql meta-commands (`\i`, `\echo`) cannot run server-side;
   pre/post-deploy scripts run as one implicit transaction each and are re-run on every publish,
   so they must be idempotent.
5. **`USING` casts are plain conversions.** `ALTER COLUMN TYPE` emits `USING "col"::type`; when
   values need a real transformation the script must be edited by hand. The hazard note says so.
6. **Embedded PostgreSQL** is downloaded once per major version on first use, so the first
   compare on a machine (or a CI runner without a cache) is slow.
7. `.pgdac` and `.pgbac` are compressed, not encrypted. An artifact built by another pg-dac format
   than 4 does not open: rebuild it.
8. A true dependency cycle (possible only for objects that were themselves created via ALTERs)
   is reported as a `plan` warning and the cyclic operations are appended in priority order; the
   migration may still fail to apply.
9. **Updating a project from a database rewrites declarative statements only.** An object defined
   by migration steps (`CREATE … IF NOT EXISTS` followed by `ALTER TABLE … ADD COLUMN`, `DO`
   blocks) is refused with directions; unqualified names in project files are taken to be in
   `public`; a rename in the database appears as a drop plus an add, as in SSDT — record it in the
   refactorlog instead.

---

## Roadmap

pg-dac ships 0.9.x patch releases until the first production pilot completes without a
correctness change; then **1.0** is cut. Problems the pilot finds are fixed with a regression test
and a patch release.

**Next, in order:**

1. **Generated columns around blocking changes** ([#5](https://github.com/rmnunes/pg-dac/issues/5)):
   drop the generated column before the change and add it back after, with what uses it; the
   re-added column follows the column-order policy (`rebuild` keeps its declared position).
2. **Code signing** for the Windows and macOS installers (needs a signing certificate and an Apple
   developer account).

**Deferred:** a GUI for authoring the refactorlog (today: `pg-dac refactor rename`) and for
export/import (today: the CLI); in-place update of imperative project files (refused with
directions).

---

## Repo layout

```
pg-dac/
  cmd/pg-dac/            CLI + verbs: diff script report plan lint publish build extract inspect serve init refactor drift baseline history export import
  .github/workflows/     CI (Go matrix + embedded-PG integration + GUI + cargo) and tag-driven release
  internal/
    model/              canonical schema model (+ JSON); lookups, identity-sequence predicate
    introspect/         live DB → model (pg_catalog via pgx); search_path pinned; dependency edges
    build/              .sql project/file → model (apply to scratch + introspect); canonicalization
    devdb/              embedded Postgres lifecycle; per-version warm servers (WithShared/Acquire)
    diff/               deterministic name-keyed diff → typed ops
    plan/               pg_dump-style dependency ordering (toposort + priority + derived edges)
    sqlgen/             ops → lock-safe SQL + hazards
    safety/             hazard taxonomy + severity + version gating
    execute/            apply (session preamble, lock_timeout + retry, deferred apply for projects)
    engine/             Compare(), Result, dependents (drop/recreate around blocking changes), PlanDoc, project files
    artifact/           .pgdac read/write (signed manifest, deploy parts, grants), Merkle, Ed25519 signing, trusted_keys
    deploy/             pre/post-deploy scripts, variables, drop policy and refactorlog from a project or artifact
    refactor/           refactorlog.json: renames applied as ALTER … RENAME, recorded in pgdac.refactorlog
    drift/              baselines in pgdac.baseline; drift detection and explanation (replaying an interrupted deployment)
    journal/            the deployment journal (pgdac.deployment, pgdac.deployment_step) and the publish lock
    project/            pgdac.yaml manifest (+ doublestar globs)
    source/             resolve any source spec → model; OptionsFor (schemas, target major, signer trust)
    dbconn/             live-database connect with retry of transient failures; DSN redaction
    publish/            the publish pipeline the CLI and the daemon share (drift gate, refactorlog, deploy scripts, baseline)
    projsync/           update a project's files from a desired state (publish with a project as target)
    pgbac/              .pgbac export/import of schema and data
    sqltext/            SQL statement splitting, head parsing and whitespace-insensitive normalization
    validate/           replay a migration in a scratch database and check convergence
  ui/                   Tauri GUI (src/ React, src-tauri/ Rust supervisor, binaries/ sidecar)
  testdata/             demo project + fixtures
```
Module: `github.com/rmnunes/pg-dac` (Go 1.25). License Apache-2.0.

---

## How to run

**CLI** (sources: connection string · project dir · `.sql` file · `.pgdac`; `--to` is desired,
`--from` is the target being changed):
```bash
go build -o bin/pg-dac ./cmd/pg-dac
pg-dac diff    --from "postgres://…/db" --to ./project
pg-dac script  --from "postgres://…/db" --to ./project --validate > migrate.sql
pg-dac publish --from "postgres://…/db" --to ./project            # runs pre-deploy, migration, post-deploy; blocking hazards refused w/o --allow-hazards
pg-dac publish --from "postgres://…/db" --to app.pgdac --require-key <fingerprint>
pg-dac extract --from "postgres://…/db" --out app.pgdac           # or --to-project ./dir (schema/<schema>/<kind>/<name>.sql)
pg-dac build   --from ./project --out app.pgdac --target-major 18
pg-dac init    --dir ./project --name myapp
pg-dac inspect app.pgdac
pg-dac refactor rename --dir ./project --kind table --schema app --from customers --to clients
pg-dac drift   --from "postgres://…/db"                           # exit 2 when the target changed outside pg-dac
pg-dac lint    --from "postgres://…/db" --to ./project --fail-on error
```
> Connection strings: `.NET` form (`Host=…;Database=…;SSL Mode=Require`) → libpq form
> `host=… dbname=… sslmode=require` (or `postgres://…?sslmode=require`); pass the password via
> `PGPASSWORD` to keep it out of argv. Point a project source at the directory holding only schema
> DDL (not psql scripts), or add a `pgdac.yaml`.

**GUI:**
```bash
# build the sidecar for your Rust target triple, then run the app
$triple = (rustc -Vv | Select-String '^host:').ToString().Split(' ')[1]
$version = "$((Get-Content ui/PGDAC_VERSION).Trim())-dev+$(git rev-parse --short HEAD)"
go build -ldflags "-X main.version=$version" -o "ui/src-tauri/binaries/pg-dac-$triple.exe" ./cmd/pg-dac
cd ui && pnpm install && pnpm tauri dev
```
Restart `pnpm tauri dev` after rebuilding the sidecar: the app runs the copy Tauri placed in
`src-tauri/target/debug/`, not the file in `binaries/`. The status bar shows the running engine as
`<version>-dev+<commit>` so a stale sidecar is obvious.

**Tests:** `go test -short ./...` (no DB) · `go test -p 1 -timeout 50m ./...` (+ embedded-Postgres
integration: bootstrap gate, scenario matrix, introspection invariants, publish lifecycle) · in
`ui/`: `pnpm lint`, `pnpm test` (vitest), `pnpm exec tsc --noEmit` · in `ui/src-tauri/`:
`cargo clippy --all-targets -- -D warnings`.
