# Changelog

All notable changes to pg-dac. The format follows Keep a Changelog; versions follow SemVer.
pg-dac ships 0.9.x releases until the first production pilot completes without a correctness
change; then `1.0.0` is cut.

## 0.9.10 — 2026-12-11

### Fixed
- **Tables that join or leave a partitioned table.** A table both sides have whose partition
  membership differed was mishandled:
  - **Joining:** a table that becomes a partition was compared as if all its columns were
    dropped, because a partition's columns belong to its parent.
  - **Leaving:** a partition that becomes a table got ADD COLUMN for columns it already had.
  - **New bound:** a partition with a new bound was dropped and recreated, losing its rows.

  These are now planned as `ATTACH PARTITION` and `DETACH PARTITION`, and the rows stay:
  - **Before an attach**, the table is given the parent's columns, NOT NULLs and CHECK
    constraints. Keys and indexes the parent has an equivalent of are kept for the attach to
    adopt.
  - **A detach** is planned from what the partition holds through its parent, read from the
    target's catalog under the names the detach leaves behind. Without a live target it is
    reported, not guessed.
  - **A new bound or a new parent** is a detach followed by an attach.
- **A function that gains OUT parameters but keeps a `record` result** was replaced with
  `CREATE OR REPLACE`, which PostgreSQL refuses. It is dropped and created, with its dependents.
- **Names pg-dac generates could be invalid.** A staging constraint, a rebuild's temporary table
  or a rebuilt identity sequence whose name passed 63 bytes was cut in the middle of a multibyte
  character, which PostgreSQL rejects. A table name of 63 bytes even gave the rebuild's temporary
  table the table's own name. Names are now cut on character boundaries, the rebuild keeps its
  suffix, and the identity sequence gets the name PostgreSQL itself would choose.
- **Scratch databases were left behind on PostgreSQL 11 and 12.** They were dropped with
  `DROP DATABASE … WITH (FORCE)`, which those versions lack, and the error was ignored, so the
  desktop app's background server collected them. Their sessions are now ended first and the
  database dropped plainly.
- **A project file ending in an unterminated quoted identifier** (`CREATE TABLE "`) crashed
  pg-dac while it updated the project from a database.
- **An artifact whose embedded `pgdac.yaml` or refactorlog cannot be read** was used without
  them: its renames became drops and creates. It is now refused, naming the broken part.
- **`import` hid a failed canonicalization** of the target and planned from its raw catalog
  silently. It now says so, as `export` does.
- **A connection string's password could appear in an error message.** A spec pg-dac did not
  recognize as a connection string — an upper-case `POSTGRES://` scheme, a .NET-style
  `Host=…;Password=…` string — was echoed as typed by `drift`, `history`, `publish` and the
  daemon. Such a spec is now never shown.
- **The desktop app sent a saved password to its frontend** when no OS credential store was
  available and the password therefore stayed in `profiles.json`. The profile list now leaves it
  out; the saved source still connects.
- **The desktop app could publish without its deploy scripts.** When the source's deploy plan
  could not be read (a missing pre- or post-deploy file, an unreadable refactorlog), the daemon
  went on without it. The compare, script and publish now fail with the reason.
- **`extract --to-project` could write an empty project**, and updating a project could plan
  from nothing, when rendering the project files failed: the error was dropped. It is reported.
- **`lint --fail-on` accepted any value.** A misspelled level (`warn`) never failed, so a CI gate
  built on it could not trip. An unknown level is now an error; `info` is documented.

### Changed
- **`import` restores the archive's owners.** Objects were created as, and owned by, the importing
  role. Each object is now given back to the role that owned it in the exported database, as
  `pg_restore` does; `--no-owner` keeps the old behaviour. Before anything is created, the import
  checks that each owner exists, that the importing role can act as it, and that it will hold
  CREATE on the schemas it owns objects in. Each problem names the GRANT that fixes it.
- **Artifacts from older pg-dac formats no longer open.** A `.pgdac` or `.pgbac` whose format is
  not 4 (written by pg-dac before 0.9.0) is refused with directions to rebuild it with
  `pg-dac build`, `extract` or `export`. Baselines recorded on databases by any 0.9.x release are
  still read, so upgrading is not drift.
- **Release builds use `tauri-action` v1.** The updater manifest (`latest.json`) is checked before
  the draft is published: the version, the three platforms, their signatures and that each link
  names an asset of the release. Its links point at the release downloads, not the GitHub API,
  so updates are not subject to the API's rate limit.

## 0.9.9 — 2026-12-07

### Fixed
- **A publish that stopped part-way turned its own changes into drift.** Without
  `--single-transaction` each statement commits on its own, but the baseline was only recorded
  after a full success. A publish that failed part-way left the statements it had applied without
  a baseline, and the next publish refused them as changes made outside pg-dac, although the
  failure message said to publish again to resume.
  - **Deployment journal.** Each publish is recorded in `pgdac.deployment`, and each of its steps
    in `pgdac.deployment_step`. A statement is marked done in the same transaction as the
    statement, so no change can commit unrecorded, whatever happens to the process. A statement
    that cannot run in a transaction and a deploy script are marked before and after. Script
    text is not stored (it can hold secrets).
  - **A caught failure** records the state the target reached as its baseline, and the error says
    so: publishing again resumes from it.
  - **A killed process or a lost connection** leaves the deployment marked running. The next
    `publish` or `drift` rebuilds, in a scratch database, the state its committed steps produce
    from the last baseline and compares the target with that: only the rest is drift. The
    publish notes which deployment it resumes; the drift report says what it did not count.
- **Upgrading pg-dac showed drift.** A baseline recorded before 0.9.7 had no default privileges,
  so a newer pg-dac reported every default privilege as a change made outside pg-dac. Baselines
  now record the model level they were read at (older ones are dated by their generator), and are
  compared only on what that level reads.

### Added
- **One publish at a time.** A publish takes a session-level advisory lock on the target and
  refuses while another one holds it, naming that session. A dry run reads anyway, with a warning.
- **`pg-dac history --from <db>`** lists the publishes (when, as whom, from what, how many steps,
  how each ended) and the baselines a database recorded.
- `drift --format json` and the daemon's `/drift` report the interrupted deployment, the changes
  it made, and a publish running right now.

### Changed
- The journal is created before the first change, so a deploying role that cannot write schema
  `pgdac` is refused before anything runs (it used to fail after the migration, recording the
  baseline). The refusal names the grant that fixes it, or `--no-baseline`.
- The first publish to a target, and one that accepts drift, first record the target's state as
  a baseline, so every deployment starts from a recorded state.

## 0.9.8 — 2026-11-24

### Added
- **The project's owner.** `owner: <role>` in `pgdac.yaml` names the role that owns the project's
  objects, whoever deploys them. The scratch build runs the project as that role, so its default
  privileges apply to what the project creates, as they will on the target; in a project file,
  `ALTER DEFAULT PRIVILEGES` without `FOR ROLE` is the owner's.
  - A publish changes each object as its owner. It creates objects and changes what the owner
    owns after `SET ROLE`, and changes what another role owns, and the extensions, as the
    deploying role. The script shows each `SET ROLE` and `RESET ROLE`.
  - An object the target has under another role is given to the owner (`ALTER … OWNER TO`, a
    blocking `CHANGES_OWNER` hazard: the previous owner keeps only what is granted to it).
    `--ignore-ownership`, `compare.ownership: false` or the app's "Object ownership" option leave
    such objects with their owner.
  - Before anything runs, `publish` checks the rights this needs and refuses with the `GRANT` that
    fixes each missing one: `SET ROLE` to the owner, acting as the previous owners, and `CREATE`
    on the database and schemas. The owner's own privileges and its database-wide default
    privileges are part of the project.
  - `extract --to-project` sets `owner:` when one role owns everything it extracts.

### Fixed
- **A source's revoke of a built-in default was lost.** A project that creates a function and runs
  `REVOKE EXECUTE … FROM PUBLIC` (or revokes `USAGE` on a type) was published with PUBLIC keeping
  the privilege. Even the generated script granted it back. A new object now gets revokes for
  what PostgreSQL gives it and the source does not hold. An existing one loses such a privilege
  whatever the drop policy, because the source lacks it only by revoking it.
- The `BLOCKED` comment above a blocked statement in a script names the hazard that blocks it.

## 0.9.7 — 2026-11-23

### Added
- **Default privileges are managed.** `ALTER DEFAULT PRIVILEGES` entries are read from
  `pg_default_acl`, compared grantee by grantee, scripted and published, and appear in the app as
  their own changes ("default privileges app_owner on tables in app"). In scope are the entries
  scoped to the source's schemas and the database-wide ones of the roles the source has
  database-wide entries for, so another application sharing the database keeps its own. An entry
  the source declares is applied in full, including a `REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`;
  privileges the target adds without the source declaring the entry are revoked under the drop
  policy, like object privileges. A project declares them with ordinary `ALTER DEFAULT PRIVILEGES
  FOR ROLE …` statements (the role in `roles:`); extracting or updating a project writes them to
  `schema/<schema>/default_privileges/<role>.<type>.sql`, or `schema/default_privileges.<role>.<type>.sql`
  for database-wide ones. `--exclude-object-type defaultPrivilege` leaves them out. They are no
  longer reported as an unmanaged object.

## 0.9.6 — 2026-11-23

### Fixed
- **Defaults, CHECK constraints, indexes and policies that call a recreated function.** When a
  function had to be dropped (removed, or recreated because its result type changed), PostgreSQL
  refused while a column default, CHECK constraint, index expression or predicate, or policy still
  called it. pg-dac now reads those references from `pg_depend`, removes the dependent before the
  drop and puts it back after the function exists again, in its desired form or, when the desired
  state does not describe it, its current one. An index that is also being rebuilt is dropped and
  created rather than swapped in. A dropped table or column that calls the function is ordered
  before the drop the same way.
- **An object dropped and created again is always dropped first.** The order used to come from
  the planner's priority bands alone, which another ordering constraint could override.

### Changed
- **The release workflow no longer waits on macOS runners for the CLI.** All five CLI binaries
  cross-compile on Linux, every job has a time limit, and *Run workflow* on the Release workflow is
  a dry run: it builds and signs everything as workflow artifacts without creating a release.

## 0.9.5 — 2026-11-23

### Fixed
- **PostgreSQL 11 targets could not be read at all.** Introspection asked for two catalog columns
  that arrived in PostgreSQL 12 (`pg_collation.collisdeterministic`, `pg_attribute.attgenerated`);
  both are now read only where they exist.
- **PostgreSQL 17 domains with NOT NULL.** PostgreSQL 17 also records a domain's NOT NULL as a
  named constraint, so the rebuilt `CREATE DOMAIN` declared it twice and failed. It is read once.

### Added
- **CI tests every supported PostgreSQL major.** The integration suite runs once per major, 11 to
  18. `PGDAC_SCRATCH_MAJOR` chooses the scratch server's major when nothing else names one; tests
  and scenarios that need a newer major than 11 are skipped below it.

## 0.9.4 — 2026-11-23

### Security
- **Saved passwords move to the OS credential store.** The desktop app kept saved connection
  strings, passwords included, in plain text in `profiles.json`. A password now goes to Windows
  Credential Manager, the macOS Keychain or the Secret Service on Linux; the file keeps the rest
  of the connection string. The frontend no longer receives saved passwords at all: it refers to a
  saved source as `profile:<id>` and the Rust layer adds the password when a request goes to the
  engine. Existing files are migrated the first time the app reads them. A connection string whose
  password cannot be located safely is refused instead of saved.
- **No passwords in baselines.** Publishing with a database as the desired state recorded that
  database's full connection string, password included, as the baseline source in the target's
  `pgdac.baseline` table, and drift messages printed it. Only the server it names (`host:port/db`)
  is recorded now, older rows are redacted when they are read, and the GUI engine's progress
  events name sources the same way.

## 0.9.3 — 2026-11-23

### Fixed
- **Non-ASCII text on Windows.** The scratch PostgreSQL pg-dac normalizes and validates in took
  its encoding from the OS (WIN1252 on Windows) and pg-dac's sessions took theirs from the
  environment, so with `PGCLIENTENCODING=UTF8` a project with an arrow or other character outside
  WIN1252 failed to build, and with any other non-UTF-8 value the scratch server never came up
  (reported as a start timeout). The scratch cluster is now UTF-8 with the C locale on every
  platform, every pg-dac session is UTF-8, and `PGCLIENTENCODING` (meant for `psql`) is ignored.
- **A project newer than the database.** Comparing a project normalized for a newer PostgreSQL
  major than the target runs planned what the newer server makes of the project, such as
  `ALTER EXTENSION btree_gist UPDATE TO '1.8'` against PostgreSQL 16. Like SqlPackage's platform
  check, that comparison is now refused with the fix (`--target-major <target's major>`), and
  `--allow-incompatible-platform` compares anyway. Version-gated statements now follow the target
  database's version instead of the project's, since they run on the target.

### Changed
- The README is now a short introduction with screenshots of the desktop app, install steps and a
  quick start; the full command reference moved to `docs/cli.md` and the internals to
  `docs/how-it-works.md`.
- Contributor guide, security policy, code of conduct, and issue and pull request templates.
- `pnpm screenshots` in `ui/` regenerates the README screenshots from the browser harness.

## 0.9.2 — 2026-11-21

### Added
- First release published from GitHub. Installers are signed with the pg-dac updater key, so
  from this version on the desktop app finds and verifies new releases on its own.

### Fixed
- The mock engine used by the browser harness reported a hard-coded version; it now follows
  `ui/PGDAC_VERSION` like a local sidecar build.

## 0.9.1 — 2026-11-20

### Added
- **The desktop app updates itself** (docs/UPDATES.md): it checks the signed release manifest
  after launch and every six hours, a strip under the toolbar offers a newer version, the user
  downloads it (signature verified against the key built into the app) and restarts when ready.
  Restarting stops the engine first and waits while a compare, script or publish runs. A manual
  check sits in the status bar. The release workflow signs the installers, uploads `latest.json`,
  and refuses to run until the updater key is configured; `pnpm release <version>` in `ui/` sets
  every version field.

### Changed
- New app icon: a stack of schema layers with the top one sliding into place. A simplified
  drawing is used at 16-32 px so the taskbar icon stays legible; `pnpm icons` in `ui/` rebuilds
  the set from `ui/src-tauri/icons/source/`.
- The toolbar no longer repeats the app name the window title already shows, and starts at the
  left edge like SSDT's.

## 0.9.0 — 2026-10-07 — release candidate

### Added
- **Privileges are part of the model** (WP5): GRANT/REVOKE on schemas, tables, views,
  materialized views, sequences, routines, enums, domains, composite types and table columns,
  compared with SSDT semantics (`--ignore-privileges`, revokes under drop policy `all`); an
  object pg-dac drops and recreates always gets its privileges back; `MISSING_ROLE` blocks a grant
  to a role the target lacks, and publish runs pre-deploy scripts first when that is the only
  blocker; `pgdac.yaml roles:`.
- **Column-order policy** (WP5): `compare.columnOrder` / `--column-order` = `ignore` | `warn`
  (default) | `rebuild` (the SSDT table rebuild as one atomic block, drop policy respected).
- **Sequence seeding** (WP5): identity/serial changes on populated tables seed the sequence past
  `max(col)`.
- **Live databases are canonicalized** (WP5) through the scratch PostgreSQL like every other
  source, so an expression never differs only by how it was deparsed.
- **Routine bodies compare modulo whitespace** (WP5); `--compare-whitespace`, `--ignore-comments`.
- **Update a project from a database** (WP6): `publish --from <project> --to <db>`, file-level
  `--dry-run`, GUI "Update Target project"; declarative statements rewritten in place, new files
  at stable paths, drops per policy, `roles:` maintained; imperative definitions refused with
  directions.
- **Order-insensitive build** (WP6): project files need no numbering; statements that fail are
  retried after the rest.
- **Stable project layout** (WP6): `schema/<schema>/<kind>/<name>.sql`, one file per object with
  its sub-objects, comments and grants; `extract --to-project` writes it.
- **Single-transaction publish** (WP7): `--single-transaction`, `--statement-timeout`.
- **Object-type exclusion** (WP7): `compare.excludeObjectTypes`, `--exclude-object-type`.
- **Deploy variables** (WP7): `pgdac.yaml variables:`, `--var name=value`, `$(name)` in pre/post
  scripts.
- **Export / Import of schema and data** (WP7): `pg-dac export` writes a `.pgbac` (one consistent
  snapshot, gzip CSV per table, sequence positions, Merkle root and signature over the data);
  `pg-dac import` fills an empty database pg_dump-style and records the baseline; `inspect` reads
  both archive kinds.
- Daemon warnings carry the side they concern (Target / Source / Plan); GUI options for every
  comparison setting and publish control.
- **GUI redesign, SSDT-faithful** (after a UX evaluation): toolbar
  with `Ctrl+Enter` compare, Source/Target dropdowns holding the saved sources, an Options dialog
  (Comparison / Deployment tabs), the change list grouped by action with tri-state group
  checkboxes, filter and full keyboard navigation, a Risks tab and publish acknowledgements that
  explain each hazard code and name the affected objects, a collapsible notes panel for the
  engine's warnings, native dialogs with focus management, contrast-checked dark theme (editors
  included), Lucide icons; axe-core reports no violations. A browser-only dev harness
  (`pnpm dev` without Tauri) replays a real plan through a mock daemon.
- **Selection re-plans instantly** (daemon `/replan`): the GUI asks the engine what the migration
  is under the current include/exclude selection without re-reading the sources, so an excluded
  object that must still be dropped and recreated for a dependency shows up as "recreated" with
  the reason, an excluded object nothing runs for says so, and the statement count is the one a
  publish runs. Excluded objects stay listed so they can be re-included. A re-plan the daemon
  refuses is reported above the list, and Apply waits for the re-plan.
- **Dependency visibility**: a Dependencies tab lists what the selected object depends on and what
  depends on it within the plan, each with its include state and a jump; rows excluded by
  dependency carry a "needs X" badge; a toggle that pulls other rows out (or back in) says so above
  the list; the publish dialog lists excluded objects the engine still has to recreate.
- Each plan object carries `reason`, the engine's explanation when it touches an object beyond the
  plain diff (a view recreated because a column it reads changes type, a rebuild, an object kept).
  The GUI marks such objects "recreated" in the list and the Definition tab says why.
- Schemas and extensions have a definition in the plan like every other object, so the GUI's
  Definition diff shows `CREATE SCHEMA` (with comment and grants) or `CREATE EXTENSION` (with the
  installed version noted) instead of two empty panes.
- Frontend checks: ESLint (recommended JS/TS and React Hooks rules) and vitest unit tests for the
  selection logic, version parsing and mock parity; CI runs them, and rustfmt and clippy
  (`-D warnings`) on the Tauri layer.

### Changed
- **Gap-free index rebuilds.** An index whose definition changed is rebuilt the way
  `REINDEX CONCURRENTLY` works: built `CONCURRENTLY` under a temporary name while the current
  index keeps serving queries, then the old one is dropped and the replacement takes its name
  (SHARE UPDATE EXCLUSIVE only). The table is never without the index and no `INDEX_DROPPED`
  risk is raised. Offline, or on a partitioned table, it is dropped and recreated inside the
  transaction and the statements say they are a rebuild. The GUI shows further risk types on a
  change as "+N risks".
- **One publish pipeline.** `internal/publish` holds the publish the CLI and the GUI both run —
  drift gate, refactorlog renames, missing-roles retry, deploy scripts, migration, baseline — with
  typed refusals (drift, blocked hazards, partial apply, baseline); a project update shares
  `publish.Project`. The two copies had begun to differ.
- **Connections retry what heals by waiting**: DNS, dial/read failures before the handshake, and a
  server that is starting up (57P03), full (53300) or reports a connection exception (08xxx);
  authentication and other answers fail at once. Connection errors name the server, never the
  password.
- **Daemon hardening**: every endpoint answers errors as `{"error": …}`, checks its method, bounds
  the request body and the header read; binding a non-loopback address requires `PGDAC_TOKEN`;
  the re-plan cache is keyed by everything that shapes how the sources are read (target major and
  signer key included). Request JSON spells the selection `includeIds` / `excludeIds`, like the rest of the API.
- Statement failures carry PostgreSQL's DETAIL and HINT on every path — streaming, batched,
  deferred project builds and deploy scripts.
- Plan format 2, artifact format 4 (models carry grants). Older artifacts open with a warning.
- Privilege warnings are gone (privileges are managed); default privileges, view column
  privileges and database-level grants are reported as unmanaged.
- `extract --to-project` refuses an existing project directory: use `publish` with the project as
  the target to update it.
- The GUI's Tauri layer is a single proxy and stream helper; the unused one-shot build/inspect
  commands are gone.

### Fixed
- Functions that depend on a dropped object — a relation whose row type their signature uses, an
  enum in their signature, what a SQL-standard body references — are recreated around the drop,
  like dependent views and triggers: dropped before it, recreated after it, kept with their
  current definition when the source does not define them, and dropped only (saying so) when
  what they need disappears for good. Before, PostgreSQL refused the drop ("other objects depend
  on it") at publish time.
- An offline index rebuild on a table whose indexed column the same plan drops failed (the column
  drop had already taken the index); the rebuild's drop is now `IF EXISTS`.
- An index left under its rebuild name by an interrupted run was kept forever when the drop policy
  kept unknown indexes; it is pg-dac's own leftover, so it is removed, and the next rebuild takes
  the name back.
- A definition that failed to render showed as an empty pane; the error now reaches the caller.
- The GUI list no longer resets its filter, collapsed groups and keyboard position on every
  include/exclude toggle, and the notes panel no longer reopens after the user collapsed it.
- A jump from the Dependencies tab moves the list's keyboard position to that row and keeps focus
  on the tab; a backdrop click no longer cancels a running compare; a dialog Chromium closes on a
  repeated Escape is reopened while its operation runs.
- identity → serial conversions order `CREATE SEQUENCE` after `DROP IDENTITY`.
- A `CREATE OR REPLACE` of a view or function no longer re-grants its privileges.
- Column-order warnings name only the misplaced columns.

## 0.1.0 — 2026-10-07

Roadmap WP0–WP4: compare/script/publish engine with dependency-aware migrations, bootstrap into an
empty database, deterministic output, signed `.pgdac` artifacts carrying deployment content,
refactorlog renames, drift detection with baselines, lint, the Tauri GUI with dependency-gated
include/exclude, CI and release workflows. See the audit notes for the audit and each work package's
acceptance on the real project.
