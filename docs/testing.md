# Testing

How the test suite is organized, what it covers today, and what each build
phase is obligated to add. Core logic is validated against a **real
PostgreSQL** — no mocked-DB tests for core logic (see
[design-principles.md](design-principles.md)).

## The coverage invariant

The suite is part of the safety argument, not a formality. The standing rule,
binding on every merge:

> **No behavior lands without a test that would fail without it. Core logic
> is proven against real PostgreSQL on every supported major. CI runs the
> whole suite — unit, integration, TLS, and the 14 → 18 version matrix — as
> a merge gate on every PR. Coverage only ratchets up.**

Concretely:

- **Same-PR tests.** New behavior and the tests proving it land in the same
  PR — code never merges ahead of its tests, and an invariant from
  [invariants.md](invariants.md) lands with the test named for it (see the
  build-phase mapping there).
- **Regression-first bug fixes.** A bug fix lands with a test that reproduces
  the bug and fails on the pre-fix code.
- **Real database, race-enabled.** Unit tests run with `-race`; core (`pkg/`)
  logic is never validated against mocks — integration tests run against
  real PostgreSQL, across every supported major in CI. The integration
  suite runs under `-race` on the newest major only (PostgreSQL 18): the
  code that runs goroutines does not branch on the server version, so a
  data race CI catches surfaces there whatever version it is named for.
  That race run is split across two jobs, `pkg/schemachange` alone and
  every other package, so the slowest package does not set its length. The
  other majors run the suite without the detector.
- **The matrix is a gate, not advisory.** The `all-green` sentinel job
  requires the full version matrix; docs-only changes are the only path
  that skips it, and even they must pass the unit job — the guards that
  pin prose to code (`internal/safety/proof_types_test.go` for the
  proof-type registries, the `docs_test.go` files for report and CLI
  output examples) run on every PR regardless of what it touches.
- **Coverage never regresses.** Deleting or skipping a test to get green is
  forbidden (same rule as the hooks: no `--no-verify`, no `nolint`). A
  numeric coverage ratchet on `pkg/` packages is not yet wired into CI, so
  this clause remains enforced in review.

## Supabase compatibility

The required Supabase CI job runs the database suites and
[`integration/supabase`](../integration/supabase) against pinned, disposable
Supabase services. The [Supabase guide](supabase.md#what-works-today) maps each
compatibility claim to its tests. The [test reader guide](../integration/supabase/README.md)
explains the cases, shared assertions, and what a passing result establishes.

When a new DDL route affects Supabase tables, extend this suite in the same PR.
Verify the resulting schema and data, access policies and grants, and the app's
API or Realtime behavior where relevant. Refusals must assert a typed reason and
unchanged durable state; execution failures must assert any committed leftovers.
When copy-and-swap can run on a Supabase table, replace the corresponding refusal
expectation with successful execution and preservation checks—do not simply
remove it. Keep the guide's support claims aligned with that evidence.

## Test-methodology invariants (TM)

How tests are *built*, mined from the peer suites (pgroll, pg_repack,
pg-delta — the topology survey below covers *what environments* they test;
this covers *how*). Each rule binds from the phase noted.

### TM-1 — Lifecycle fixture, not happy-path tests

Every executor/schema-change integration test drives the **full lifecycle
through one shared fixture** — start → assert → abort → assert → restart →
complete → assert — so interrupted-and-retried is the default tested path,
not a special case. Where a run checkpoints (the copy-and-swap `Runner`),
kill → resume is part of the lifecycle. *Binds:* Phase 3 (native executor)
onward. *Source:* pgroll `ExecuteTests` (`pkg/migrations/op_common_test.go`).

### TM-2 — Two oracles for safety-encoding SQL

Generated SQL whose exact shape carries a safety property (chunk
continuation predicates, `ON CONFLICT` arbiters, timeout preludes,
trigger bodies if trigger capture is ever built) is **frozen by exact-string test AND proven
behaviorally against a real database** — never just one of the two.
*Binds:* Phase 3 onward. *Source:* pgroll trigger/backfill template tests;
pg-delta's snapshot + roundtrip pairing.

### TM-3 — Fault injection is real, and asserts durable state

Contention tests hold a real `ACCESS EXCLUSIVE` lock from a second
connection; cancellation tests use context deadlines. A statement-budget
overrun is forced with a `ddl_command_end` event trigger that sleeps inside
the statement, never with a table large enough to be slow: a fixed row
count is a bet on how fast the server is. For the same reason a race between
two of the engine's own steps is staged, not timed: a test wraps the one read
the code under test makes and does real work at it (`PaceOverMark` for the
copy's lag reading, `WrapLiveConfirmed` for the verification pass's
confirmed position) rather than racing a ticker to it. After any injected
failure the test asserts the **durable state** (no wedged schema-change record,
no leaked shadow objects/slots/triggers) and the ability to proceed — not
merely the returned error type. *Binds:* Phase 3 onward; full
phase-boundary kill/resume matrix at Phases 4–8. *Source:* pgroll's
lock-holder pattern — and pg_repack's absence of it, the gap peers left
that our copy-and-swap phases must fill.

### TM-4 — The adversarial schema corpus only grows

Integration fixtures include the shapes that break naive engines: quoted
and whitespace identifiers, dropped-column tuple layouts, TOASTed values,
expression/partial indexes, non-default reloptions, generated and identity
columns, partitioned parents, tablespaces (including quoted names). The
corpus is shared across phases and **never shrinks to make a phase land**.
*Binds:* Phase 1 onward. *Source:* pg_repack `regress/sql/repack-setup.sql`.

### TM-5 — Convergence is the diff oracle

Every declarative-diff test proves, against two real databases: the derived
plan applies cleanly; re-introspect + re-diff yields **empty**; a second
derivation emits nothing (idempotency). Comparison is **semantic catalog
state** (normalized), with SQL snapshots as the secondary oracle; failures
print the residual diff and the original plan. *Binds:* Phase 2 declarative diff onward.
*Source:* pg-delta `tests/integration/roundtrip.ts`.

`testutil.ReadTableCatalog` is the catalog-state side. It reads a table's
columns (attribute options included), owned sequences, constraints, indexes,
and table settings (persistence, access method, tablespace, storage
parameters, replica identity, row security) with direct catalog queries, never through `pkg/schemadiff`, so a property the diff model
ignores on both sides still fails the comparison. A re-diff alone would come
back empty for that property. `TestRunDesiredRoundTrip` in `pkg/migrate` holds
`RunDesired` to it: each case converges a live table to a desired file and
compares the result with the same table built directly from that file.

#### Test harness

`internal/testutil` provides a workload table with identity and unique keys,
numeric and TOAST-able values, and timestamps. Its shape is fixed except for what
`WorkloadShape` varies, such as an `integer` identity key for a test that retypes the
key. Its seeded load generator runs inserts, updates, deletes, and transactional
unique-key swaps while a copy is active, and `Snapshot` reads what it has committed so
far without stopping it, so a test can prove a write landed inside a phase. The
convergence oracle implements TM-5 with a typed symmetric difference computed in a
single read-only `REPEATABLE READ` snapshot, so both directions and both row counts
describe the same instant. It can ignore columns that a test deliberately excludes,
except the primary key, which every comparison projects so rows stay distinct.

A background writer in a test runs each statement detached from its own stop context
under a short bound (`context.WithTimeout(context.WithoutCancel(ctx), …)`), and observes
the stop only between statements. A stop then never cancels a statement mid-flight, so
every write the writer made is decided on the server, committed or failed, before the
stop returns, and a statement held past its bound is a recorded failure rather than a
hang. The load generator in `internal/testutil` and the per-package writers follow this
one convention.

A load spec with `RecordFailures` keeps its workers writing through statements that
fail for a reason other than an expected race, and lists each with its SQLSTATE and
time, so a test measures what a swap does to an application's statements.
`Touches` lists the key of every row a committed mutation wrote, in commit order
(both keys of a unique-key swap or a key move), each with the server's WAL insert
position the mutation read inside its write, and `Progress` reads the counts and the
list's length without copying it. Every mutation names its keys before it writes, so a
write that runs out its client-side deadline, which the server may still commit, lists
its keys in `Ambiguous` instead. The oracle's `ExcludeKeys` leaves keys out of both
sides and both counts, so a test can leave out every key a write touched after a
boundary it chose. The [load proof](#the-load-proof) is built on these, with the
swap's WAL position as its boundary.

To hold a copy chunk in flight, a test pins a shadow row: `PinShadowKey` returns a pin
whose `Clock` the copier takes as its `Options.Clock`. At the clock's first reading,
at the start of the first chunk, the pin inserts the key into the shadow in a
transaction it leaves open, so the chunk that holds the key waits on it. The test calls
`Wait` before relying on the pin, then `Release` (roll back) or `Commit` (publish the
row). The pin's cleanup rolls back a pin still open, and disarms a clock that was never
read. A `Wait` that times out means the copier never read its clock, or the pin's
insert is waiting on another writer. `HookedClock` is the same first-reading hook
without the pin.

### TM-6 — Every mutation direction per property

For each object property the diff handles: absent → present, present →
changed, present → absent — plus replacement where PostgreSQL cannot ALTER
in place. *Binds:* Phase 2 declarative diff onward. *Source:* pg-delta operation suites.

### TM-7 — Benchmarks carry correctness assertions

Performance tests (copy throughput at multiple row scales; fallback-mode
trigger write amplification) verify post-benchmark data correctness and tag
results with commit SHA + PG version. A fast wrong answer is a failure.
*Binds:* Phase 4 onward. *Source:* pgroll `internal/benchmarks`.

### TM-8 — A compiled-binary e2e path is required in CI

Separate from Go package tests, CI runs the **built `pg-sprite` binary**
against a real database with checked-in example inputs as the acceptance
corpus — exit codes, output, and resulting database state asserted.
CI's `demo` job does this: `make demo-check` runs the demo tour
([demo/tour.sh](../demo/tour.sh)) in check mode against the compose
database, asserting on `--json` fields and exit codes only, never on prose.
The same job then runs `make check-demo-recordings`, which compares the
README and docs demo recordings with what the binary prints, prose
included: those recordings are the prose, so this check is the one place
the job asserts on it. The operator-run [corpus replay](../replay/README.md)
(`make replay`) drives
the same binary through a real project's schema-change history and is not
a CI gate; so is the [load proof](#the-load-proof) (`make load-proof`), which
drives it through a copy-and-swap under a concurrent write load, and its
[library variant](#the-library-load-proof) (`make load-proof-library`), which
drives the same change through `migrate.Run`, with its
[immediate-resume variant](#resuming-at-once-while-the-slot-is-held)
(`make load-proof-library-immediate`), which resumes while a lost host's
stream still holds the slot, and its
[kill variant](#the-kill-load-proof) (`make load-proof-kill`), which kills
the binary with SIGKILL and runs it again. *Binds:*
Phase 2 (first executing command). *Source:* pgroll `make examples` CI job; pg_repack driving its CLI through `pg_regress`.

### TM-9 — The operation must outlive the observer

Any test that observes or interrupts an operation **in flight** (progress
polling, kill/resume mid-copy, injected faults between phases) seeds enough
rows that the operation demonstrably spans the observation or injection
point — otherwise the operation can finish before the fault lands and the
test passes without testing anything. Vacuous runs are a failure: the test
asserts the interruption actually hit mid-operation (e.g. the checkpoint
shows partial progress), not just the final state. *Binds:* Phase 1
(budget-cancellation fixtures, which seed enough rows that a rewrite cannot
finish inside its statement budget) onward. *Source:* SchemaBot's in-flight
progress tests, which seed large row counts so an operation spans a poll
interval.

**Beyond the peers:** none of the three does generative testing. From
Phase 3 we add **seeded schema/DDL generation** (generate desired state →
plan → apply → re-diff must be empty), printing the seed on failure and
promoting failing seeds to fixed regression cases. This is deliberately a
capability no peer suite has.

## How to run

| Command | What it does |
| --- | --- |
| `make test-unit` | Race-enabled unit tests, no Docker (`SKIP_INTEGRATION=1`). |
| `make test` | Full suite; integration tests start disposable PostgreSQL containers (testcontainers). `PG_VERSION` selects the major (default 16). |
| `make test-supported-postgres` | Full suite against every supported major, 14 → 18 — the local mirror of the CI matrix, except that it runs `-race` on every major where CI runs it on PostgreSQL 18 only. The README's PostgreSQL badge names the same majors; `TestReadmePostgresBadgeNamesTheSupportedMajors` fails when the badge image, its alt text, this target's list, or CI's `test` matrix disagree. |
| `make db-up` / `make test-db` / `make db-down` | Long-lived compose database on localhost; the suite connects to it via `PG_DSN` instead of starting per-test containers. Fastest loop for repeated integration runs, and the path CI's version matrix uses — per-test containers oversubscribe a small CI runner and get killed mid-test. Runs under `-race` by default; `make test-db RACE=` drops the detector for a faster loop. `TEST_PKGS` narrows the packages (default `./...`). `make test-db-slow` and `make test-db-rest` are the two halves CI's race job runs on separate runners: `pkg/schemachange` alone, and every other package. |
| `make test-own-server` | The tests that need a server of their own — they create a cluster-level role or a tablespace, or check which image the harness chose — and therefore skip when `PG_DSN` is set. Runs exactly those tests against disposable containers, with `PG_DSN` cleared. CI's version matrix and the release workflow run it right after `make test-db`, so a `PG_DSN` run plus this target is the whole suite. A test opts in through `testutil.SkipOnSharedServer`, and a completeness test holds the target's `-run` list to the set of callers. |
| `make test-aws-boundary` | AWS-boundary tests against Ministack's RDS/Aurora control plane. Needs Docker only; see the tier table below. |
| `make demo-check` | The demo tour in check mode against the built `bin/pg-sprite` and the compose database — CI's artifact smoke test (TM-8). Needs Docker and `jq`. |
| `make check-demo-recordings` | Records every README/docs demo scene again against the compose database and fails, with a line diff, when a committed recording in `docs/demos/recordings/` no longer matches what the CLI prints (timestamps, the server's minor version, a slot's retained WAL, and a verify's chunk count are masked), when a GIF was rendered from another recording than the committed one, or when a scene and its recording do not pair up. CI's `demo` job runs it after the tour; fix a failure with the `make demos DEMO_SCENES=<scene>` it prints. Needs Docker, node, and `jq` (two scenes pipe through `jq`). |
| `make check-capabilities` | Regenerates the generated regions of [capabilities.md](capabilities.md) from `pkg/capabilities/capabilities.yaml` and fails if the committed page differs. CI runs it; no Docker. This target does not check the README: its maturity badge reads `preview` (orange) while any row is in preview and `ga` (bright green) once none is, and `TestReadmeMaturityBadgeMatchesTheCapabilityMatrix`, a unit test that runs under `make test-unit`, fails when the badge image, its alt text, its color, or the presence of the preview notice under the badges disagrees with the matrix. |
| `make check-vulnerabilities` | Scans the module with a pinned `govulncheck` and fails if the code calls into a known vulnerability. CI runs it as the `Vulnerability Scan` workflow on every pull request, on every push to `main`, and daily on `main`; the workflow is not part of `all-green`, and the README's Vulnerability Scan badge shows its latest run on `main`, the daily one included. Exit 3 means reachable findings; any other failure means the scan itself could not run. No Docker. |
| `make check-guide-versions` | `scripts/check-guide-versions.sh [compose-file] [guide]` confirms, offline, that the first paragraph under the "What works today" heading in [supabase.md](supabase.md) names each pin's tag version right after the image's name, as a word of its own (a leading `v` dropped, so `supabase/gotrue:v2.197.0` needs `Auth 2.197.0`; `2.197.0-rc1` does not count, and neither does another image's mention of the same version), and fails naming each pin it does not: a refresh that moves a tag and its digest together otherwise leaves the guide naming a version that never ran. The name the guide writes for each image is in the script's `short_name`; a new image needs an entry there. It exits 1 for a missing version and 2 when it cannot check (the heading not found, no paragraph under it, no pins, an unreadable `image:` line, an image with no `short_name` entry, or a tag that is not a dotted numeric version, such as `latest`, `14` or `v2.197.0-rc1`). `PINS_FILE` and `GUIDE_FILE` select other files; their images need `short_name` entries too, so a fork that checks its own files edits that map. CI's `unit` job runs it on every PR, docs-only ones included. No Docker, no network. |
| `make check-image-pins` | Runs `make check-guide-versions` first. Then it asks each image's registry whether every `image: repo:tag@sha256:…` pin in `compose/supabase.yml` still names its digest (the index digest or one platform manifest in it), and fails naming each pin whose tag resolves elsewhere. Docker pulls by digest and ignores the tag, so a wrong tag otherwise passes CI and misstates the tested versions. `PINS_FILE` selects another compose file. The script, `scripts/check-image-pins.sh [compose-file]`, exits 1 for a mismatched or missing tag and 2 when an image could not be checked — a registry lookup failed twice (unreachable, rate-limited, or not authorized) or an `image:` line is not a pin it can read — so the check is incomplete; through `make` both are a failure. CI's Supabase job runs it before starting the services; on a PR that did not touch `compose/supabase.yml`, exit 1 means a publisher moved a tag (re-pin in a separate PR) and exit 2 is usually the registry (re-run the job). Needs `docker buildx` and network access; no login for public images, `docker login` first for private ones. `make test-image-pins` drives both scripts through each outcome, the registry check against a stand-in docker, with no network; CI's Supabase job runs it first. |
| `make test-lint-fix` | Drives `scripts/lint-fix.sh`, the pre-commit hook's lint step, against stand-in `golangci-lint`, `docker` and `lsof`: a local run waits for golangci-lint's lock with `--allow-serial-runners` on both passes and names the pids holding or waiting on it, and a Docker run takes neither. No real lint run and no Docker daemon; CI's unit job runs it. |
| `make replay` / `make replay-refresh` / `make replay-down` | Corpus replay ([replay/README.md](../replay/README.md)): drive the built binary through a pinned real-project schema-change history, asserting each statement's typed outcome. Operator-run, not a CI gate. |
| `make load-proof LOAD_PROOF_FREE_DISK=…` | The [load proof](#the-load-proof): the built binary carries a copy-and-swap over a large table while a concurrent workload writes it, and writes `results.json`. Operator-run, not a CI gate; skipped unless `LOAD_PROOF=1`, which the target sets. |
| `make load-proof-library LOAD_PROOF_FREE_DISK=…` | The [library load proof](#the-library-load-proof): the same change under the same load, driven in-process through `migrate.Run`, cancelled through its context mid-copy and mid-verify and resumed each time, and writes `results-library.json`. Operator-run, not a CI gate; skipped unless `LOAD_PROOF_LIBRARY=1`, which the target sets. |
| `make load-proof-library-immediate LOAD_PROOF_FREE_DISK=…` | The [immediate-resume variant](#resuming-at-once-while-the-slot-is-held) of the library load proof: after each stop a stand-in for a lost host holds the slot, the host resumes at once and retries while the call is refused as `resume-slot-held`, and writes `results-library-immediate.json`. Operator-run, not a CI gate; skipped unless `LOAD_PROOF_LIBRARY_IMMEDIATE=1`, which the target sets. |
| `make load-proof-kill LOAD_PROOF_FREE_DISK=…` | The [kill load proof](#the-kill-load-proof): the same change under the same load, run through the built binary, killed with SIGKILL mid-copy and mid-verify and run again each time, and writes `results-kill.json`. Operator-run, not a CI gate; skipped unless `LOAD_PROOF_KILL=1`, which the target sets. |
| `make slot-release-proof` | The slot release proof: a catch-up on a busy source runs on the real clock through two of PostgreSQL's own slot releases (about 15 seconds apart) with the slot's retained WAL crossing the lag ceiling before each, and logs the slot's positions at every reading. `PG_VERSION` selects the major. A minute or more of wall-clock time per run, so not a merge gate; skipped unless `SLOT_RELEASE_PROOF=1`, which the target sets. CI runs it as the `Slot Release Proof` workflow weekly on `main` (and on demand), once per major 14 → 18 with each major a separate job, and on any pull request that changes the workflow or the proof's test file; the workflow is not part of `all-green`. Each scheduled run also re-enables the workflow through the API, so GitHub's 60-day inactivity rule does not switch the schedule off. A red job is the first place to look when a major's release cadence may have changed, but on a shared runner it can also be contention or an image pull, so read the logged positions before changing the sizing rule. GitHub itself opens no issue for a failed scheduled run (it emails only whoever last edited the schedule), so the workflow's `report` job does: after every scheduled run, a run that did not pass on every major opens one issue labelled `slot-release-proof`, or comments on the open one, with the run's link, the date, and the majors that did not pass; the next scheduled run that passes comments with its link and closes the issue. The job adopts only an issue it opened (the label and its own title), so a hand-written issue that shares the label is never commented on or closed, and it creates the label only when it opens an issue. A cancelled or skipped proof counts as not passing, since it proved nothing that week, and never closes the issue; on-demand and pull-request runs never touch it, and neither does a re-run of an older scheduled run once a newer one exists. The issue reports scheduled runs that happened and whose proof finished: a schedule GitHub or an admin disabled files nothing, and a failed `keepalive` turns the run red without filing, so the badge and the Actions tab remain the check for those. The job runs `scripts/slot-release-proof-issue.sh`, which `make test-slot-release-proof-issue` drives through each outcome against a stand-in `gh` in CI's unit job. The badge at the top of the README shows the latest scheduled run on `main`. Unit tests in `internal/testutil` pin the target to a test that exists, the matrix to the majors `make test-supported-postgres` runs, and the `report` job to every matrix job, the schedule alone, and the only `issues: write` token. The unit tests in `pkg/applier` pin the same release model on every pull request. |

The harness is [internal/testutil](../internal/testutil/postgres.go):
`StartPostgres` returns a connection URL (container, or `PG_DSN` when set)
and `NewSchema` gives each test a throwaway schema so parallel tests never
collide — which also means every integration test runs against a
**non-`public` schema**, an axis some peer tools (pgroll) treat as a separate
matrix dimension. `StartPostgresTLS` starts a TLS-only server with a
generated CA for verify-full tests. `StartPrimaryWithStandby` starts a
primary and a hot standby streaming from it through a physical slot on the
primary, applies its settings to both, and returns once the standby is in
recovery and has replayed the primary's position, for tests of what the engine
reads on a server in recovery. The harness has its own tests proving the
version selected by `PG_VERSION` is the version actually running, that
throwaway schemas are isolated, and that the replication pair applies its
settings to both servers and streams through the primary's slot.

Event triggers are database-global, and under `make test-db` every package
shares one database, so a test installs one only through
`InstallEventTrigger` (or `RunDuringDDL`, built on it): its cleanup keeps
the trigger's function alive until every transaction that may still hold
the trigger in its event-trigger cache has ended, where an inline drop
would fail another package's in-flight DDL with `cache lookup failed for
function`. A harness test fails the build on an inline
`CREATE EVENT TRIGGER` elsewhere in the suite. A trigger's body runs for
every other test's DDL too, as whatever role issues it, so it finds its
schema's objects by name in the catalogs and never resolves a
schema-qualified name in an expression its guard evaluates; otherwise an
unrelated test fails with `permission denied for schema`.
`InstallEventTrigger` holds each DDL trigger to this when it is installed,
by running a probe statement as a role without access to the schema.
A trigger that injects a fault must also confine it to its own schema's
objects — matching the `schema_name` or `object_identity` that
`pg_event_trigger_ddl_commands()` reports, not statement text alone —
or another package's DDL on the shared database is refused or loses its
connection. The same holds for a test that holds a lock to stop a run:
`pgsprite.pgsprite_checkpoint` is one table per database, shared by every
test on the server, so a hold on it names the run's own `(schema_name,
table_name)` row, as `holdCheckpointRowAtCutover` in `pkg/migrate` does, or
the test takes a database of its own (`newCopySwapFixtureOwnStore`);
otherwise another package's checkpoint save waits out its lock timeout.

The privilege-ladder tests additionally create throwaway **cluster-level
roles** (`NewRole`), so the role behind an external `PG_DSN` needs
`CREATEROLE` — a step up from "a database you can create schemas in" — and
the tests that take a database of their own (`NewDatabase`), such as every
row-security executor test, need `CREATEDB`; they fail, rather than skip,
when the server refuses it.
The compose database and per-test containers connect as superuser, so
this only matters when pointing `PG_DSN` at a shared server; tests whose
requirements go further (replication attributes, extension ownership) skip
themselves when the server refuses.

### The load proof

`make load-proof LOAD_PROOF_FREE_DISK=<free space>` builds `bin/pg-sprite` and runs
`TestLoadProof` in [integration/loadproof](../integration/loadproof/loadproof_test.go).
It seeds a workload table with `LOAD_PROOF_ROWS` rows (default 1,000,000), starts
`LOAD_PROOF_WORKERS` × `LOAD_PROOF_RATE` mutations a second (default 8 × 100: inserts,
updates and deletes, half the updates rewriting the out-of-line column, and
`LOAD_PROOF_HOT` of the updates aimed at ten keys), and runs
`pg-sprite migrate --copy-and-swap --keep-old --json` with
`ALTER TABLE … ALTER COLUMN id TYPE bigint` while the load writes. The CLI calls the
same `migrate.Run` an importer calls, so the proof covers that entry point with the
options the CLI sets; an importer's own cancellation and resume are the
[library load proof](#the-library-load-proof)'s.

A pass proves:

- the binary exits 0 with `executed-via-copy-and-swap`;
- the retained `_old` table and the live table agree row for row over every key whose
  last write the load recorded below the verdict's `swap_lsn`, the WAL position the
  swap read under its lock: writes made during the drain and while the swap waited for
  its lock are compared too. A write above that position exists only in the live
  table, and a write that ran out its client-side deadline may have committed on
  either side, so their keys are left out; `rows.excluded` in `results.json` counts
  them and `rows.ambiguous` the deadline ones. The mark, the last checkpoint poll
  before the cutover, must fall in the verify pass, after the run inserted, updated
  and deleted, so the judged writes span the stream;
- the live table's catalog equals that of a table the statement changed natively;
- every load failure is one the swap causes, when it can cause it: a lock timeout or a
  client deadline between the mark and one statement deadline after the binary exits,
  or a stale prepared statement (`0A000`) after the mark;
- the load inserts again after the swap, so the identity sequence the swapped-in table
  took over is past every key it holds.

A run needs a server with `wal_level=logical`, a role that can create replication
slots and publications, and disk for two full tables (the retained source and the
live one) plus the WAL the slot retains. The workload row is about 10 KiB with its
out-of-line column, so the default size is about 10 GiB a table. `LOAD_PROOF_FREE_DISK`
has no default: it is the operator's statement of the free space on the data volume,
and the preflight refuses the run when twice the table plus the 1 GiB default slot lag
ceiling would not fit. A target other
than this machine (`localhost`, a loopback address, or a Unix socket) is refused unless
`LOAD_PROOF_ALLOW_REMOTE=1` says that server is disposable; overriding
`LOAD_PROOF_DSN` also skips starting the compose database. The test refuses to start
when `go test`'s `-timeout` would end it before the binary's own two-hour budget and
the cleanup's budget have run out, because a test the deadline ends skips the cleanup
that drops the run's replication slot; the target passes `3h`. An interrupt (Ctrl-C,
or SIGTERM sent to the test binary) does not skip it: the test kills the binary, waits
for it, and fails, and its cleanups drop the slot and publication — under the names
the checkpoint row records and the name the engine derives for the table, so a run
killed before it saved its row is covered too — the checkpoint row, and the seeded
schema; a second interrupt while they run is ignored so they finish. `go test` does not
pass SIGTERM on to the test binary it runs, so a supervisor that stops the proof must
signal the test binary's own process or its whole process group (`kill -TERM -<pgid>`);
Ctrl-C reaches it because the terminal signals the group. The slot cleanup waits the
server's own `wal_sender_timeout` (the default when it is zero) plus 30 seconds for the
server to let go of the slot the killed binary held, and fails, leaving the slot, when
something still holds it after that; the whole leftover cleanup is bounded by that wait
plus a minute. SIGQUIT ends the test at once, leaving what the cleanups have not
removed. The record, `results.json` in the package directory
(`LOAD_PROOF_RESULTS` moves it), is written whether the run passed or failed: phase
timings, peak slot lag per phase, load counts, failures by SQLSTATE, the slowest
mutation, and the verdict as the binary printed it, whose `verification` object carries
the verify pass's figures: rows hashed, chunks compared, chunks settled key by key,
chunks left unsettled, and keys carried to the swap.

Copy-and-swap at the default table size has not yet been shown to pass: the default run
needs a host with the disk and I/O for two tables of about 10 GiB. The defaults stay at
this size so the engine is proven at it by the same command. On a laptop with `fsync=off`,
a table of about 1 GiB (`LOAD_PROOF_ROWS=100000`) passed both of its runs at the default
8 × 100 uniform writes a second, where the engine before key-by-key settling and slot-lag
pacing stopped in the catch-up with the slot over its lag ceiling, and half that size passed
all three of its runs, where that engine stopped in the live verify pass on a chunk that
never read equal as a whole, in both of its runs
([the record](copy-and-swap-design.md#evidence-key-by-key-settling-under-the-load-proofs-default-load)).
Half that size also passes with a fifth of the updates on ten keys:
`make load-proof LOAD_PROOF_ROWS=50000 LOAD_PROOF_HOT=0.2 LOAD_PROOF_FREE_DISK=10GiB`.
The hottest of those keys change at every reread of the live verify pass, which leaves
them for the swap to compare under its lock.
A load much lighter than `LOAD_PROOF_WORKERS=2 LOAD_PROOF_RATE=5` can commit no delete
before the mark, and the run then
fails as one that judged no stream.

### The library load proof

`make load-proof-library LOAD_PROOF_FREE_DISK=<free space>` runs `TestLoadProofLibrary` in
[integration/loadproof](../integration/loadproof/library_test.go): the load proof's change,
table, and load, driven in-process through `migrate.Run` the way an importer such as
SchemaBot drives it, rather than through the binary. It takes the load proof's variables and
database, and writes its record to `results-library.json` (`LOAD_PROOF_RESULTS` moves it).
It is operator-run, not a CI gate; it is skipped unless `LOAD_PROOF_LIBRARY=1`, which the
target sets, and needs no binary.

The host starts from `migrate.DefaultOptions()` and the copy-and-swap fields the CLI sets for
`--copy-and-swap --keep-old --free-disk`, on a pool dialed as the CLI dials it, with
`Options.Logger` writing the engine's decisions and warnings into the test's output, and adds three
options only the library exposes: `Options.Progress`, a tracker it reads from its own
goroutine; `CopySwap.OnCheckpoint`, its hook on every checkpoint save; and
`CopySwap.CheckpointInterval`, set to a tenth of a second so a cancelled copy resumes from
close by. It then makes three calls with the same statement:

1. The first is cancelled through its context, with a cause of the host's, from
   `OnCheckpoint` on the first periodic save of a copy still running — in `copying`, with a
   landed watermark short of the key space.
2. The second resumes from that row and is cancelled from the host's tracker poll once the
   verification pass (`checksum`) has compared a chunk.
3. The third resumes from the `verifying` row and runs to its verdict.

Before each resume the host waits for the server to show the slot the cancelled call held
free. A host's own cancel has already let go of it when `migrate.Run` returns, so that wait
ends at once; a host that starts after the previous one died meets the slot held until the
server ends the lost walsender, and is refused as `resume-slot-held` until then, which
[the immediate-resume variant](#resuming-at-once-while-the-slot-is-held) proves. The host
also waits for the load to commit a few writes per worker while no call runs.
Only a write at or below the cancelled copy's saved watermark needs the kept slot, since the
resumed copy starts above it and copies a write above it by itself, and the load's random
keys can all land above it. So after the copy's cancel, once it has read the watermark the
row saved, the host itself updates the highest key at or below it and deletes the next one
down, beside the load's writes, as [the kill proof](#the-kill-load-proof) does after its
copy kill. Nothing is timed: the phases are read from the save and the tracker, and each
wait is a poll with a named deadline.

A pass proves, beyond what the load proof's oracles prove of the result:

- each cancelled call returns a failed verdict coded `cancelled-by-caller` whose error
  carries both `context.Canceled` and the host's cause, and leaves the row in the phase the
  host cancelled in — after the first, in `copying` at the watermark the save recorded — so
  each cancel landed inside its phase, not after it;
- each call after a stop resumed the stopped run rather than starting over: the shadow it
  leaves, and in the end the swapped-in table, is the relation the first call built (by OID);
  the second call's first copying save is at or above the watermark the first stopped at; and
  the third saves no `copying` row;
- the interval after the copy's cancel held a write only the kept slot can carry: the host
  updates and deletes keys at or below the watermark the cancelled call saved, and at least
  one of those writes changed a row (`outage_keys_written`,
  `outage_writes_at_or_below_watermark`). The load's own writes there are not counted;
  `load_writes_at_or_below_watermark` records them as a diagnostic. The row oracle below
  then holds the new table to those keys, and the proof fails if it left every one of them
  out, so a pass shows at least one of the update and the delete reached the new table, not
  both. The host cancels the copy from a save, and an attempt whose row carries no
  watermark fails, so the first attempt of every passing record carries all three fields;
  the second, cancelled in verify after the copy finished, carries none;
- every call, cancelled or not, gives back every connection it took from the host's pool;
- the third call returns `executed-via-copy-and-swap` with the swap's WAL position, the
  row is `done`, and no replication slot is left under the name the engine derives for the
  table or the one the row named;
- the retained `_old` table and the live table agree row for row, the live table's catalog
  equals a natively changed table's, every load failure is one the swap causes, and the load
  inserts after the swap — the load proof's own oracles, with its exclusions, judged against
  the last call's swap and exit.

The record has the load proof's shape, without `binary`, plus `attempts`: per call, when it
started and how long it ran, how long the host waited for the slot before it, the phases
`OnCheckpoint` was handed with the watermark each first carried, the phase it was cancelled
in, the row's phase and watermark after it, the shadow's OID, the pool connections still
counted as acquired when it returned, the writes the load committed before the next call,
after the copy's cancel the keys the host wrote at or below the save
(`outage_keys_written`), how many of them landed there
(`outage_writes_at_or_below_watermark`) and how many of the load's writes did
(`load_writes_at_or_below_watermark`), the last tracker counters the host read, and its
outcome, code, and error. The phase list the checkpoint poll records spans all three
calls, and `verdict` is the last call's verdict, encoded as the binary prints it, with the
same `verification` object.

The library proof has been shown to pass at 20,000 and 50,000 rows on a laptop with
`fsync=off` under the default load, and not yet at the default table size, which needs the
same host as the load proof's default run.

#### Resuming at once while the slot is held

`make load-proof-library-immediate LOAD_PROOF_FREE_DISK=<free space>` runs
`TestLoadProofLibraryImmediateResume` in
[integration/loadproof](../integration/loadproof/library_immediate_test.go): the same
proof, with a host that does not wait for the slot before it resumes. It is skipped unless
`LOAD_PROOF_LIBRARY_IMMEDIATE=1`, which the target sets, and writes
`results-library-immediate.json`.

A cancelled call has already let go of its slot when `migrate.Run` returns, since its
capture waits for the walsender to leave, so a host's own cancel never leaves the slot
held. What does is a host that died or lost its network mid-stream: its walsender holds the
slot until the server's `wal_sender_timeout` ends it. After each stop the proof stands one
in: a replication connection, opened with its own `wal_sender_timeout` of 5 seconds, starts
streaming from the stopped run's slot and then never reads or answers again, and the host
resumes once the server shows that walsender holding the slot. The host calls `migrate.Run`
at once, and calls again while the verdict is `refused` with cause `resume-slot-held` —
read from the verdict's cause, never its text — backing off from 50 ms, doubling to at most
a second, for at most the stand-in's timeout plus 30 seconds. A host's own bound must
exceed its server's `wal_sender_timeout` (60 seconds by default), not the stand-in's
5 seconds, which the proof sets only to keep itself quick. Every refused call must give
back the host's connections and leave the checkpoint row exactly as it was before the first
call, which the proof checks after each refusal.

A pass proves what the library proof proves, and that every call after a stop was made
while the stand-in held the slot and was refused as `resume-slot-held` at least once before
the server let go and the resume went through. Each attempt's record adds
`slot_held_retries`, the refused calls before it; `slot_held_wait_ms`, how long after its
first call the one that went through started; and `slot_holder_pid`, the stand-in's
backend.

### The kill load proof

`make load-proof-kill LOAD_PROOF_FREE_DISK=<free space>` builds `bin/pg-sprite` and runs
`TestLoadProofKill` in [integration/loadproof](../integration/loadproof/kill_test.go): the
load proof's change, table, and load, run through the binary with the load proof's flags,
and killed with SIGKILL, the way a crash, an out-of-memory kill, or a node loss ends it: no
cleanup runs, nothing more is saved, and the server drops the binary's connections. The
operator then runs the same command again. It takes the load proof's variables and database,
and writes its record to `results-kill.json` (`LOAD_PROOF_RESULTS` moves it). It is
operator-run, not a CI gate; it is skipped unless `LOAD_PROOF_KILL=1`, which the target sets.
A run takes up to three runs' worth of copying (less when each rerun resumes from a save),
plus up to a few minutes of waits for the server to let go of the dead binary's backends and
slot, which scale with the server's `wal_sender_timeout`; run as `go test` directly, it
needs a `-timeout` above the two-hour run budget plus the cleanup, as the target's
`-timeout 3h` is.

The harness polls the checkpoint row, the same read a status command makes, every 50
milliseconds, and kills the binary from that poll; nothing is timed. The runs it kills print
no verdict, so they run with `--progress=always` in place of `--json`, and the binary prints
a plain progress line on stderr per change of step, operation, or ten-percent mark, and
every tenth poll that moves a line with no percent, such as the catch-up's; the run
it lets finish keeps `--json`. The harness seeds the table and runs `ANALYZE` on it, so the
verify pass's line carries a percent from the source's catalog row count. That line is
human-facing prose, so the harness reads only two of its fields: the `checksum` operation
and the percent right after it.

1. The first run is killed in `copying` at the first poll that sees the row carry a saved
   watermark short of the key space, so the rerun has a save to resume from and the rows
   landed above it to clear. The binary saves the copy's watermark as soon as its first
   chunk lands and every ten seconds after, so even at a smoke size, where the copy lasts
   about a second, the kill lands after a save. Only while the row carries no watermark
   does the poll fall back to the heap sizes, killing once the shadow's heap is at least
   half the source's.
2. The second run resumes from that row and is killed once the row is in `verifying` and
   the run has printed a verify progress line above 0%. The percent counts rows from chunks
   whose comparison has ended, so the pass has compared at least one chunk. A line is
   printed only while the pass runs, and the harness reads the row again as soon as one
   arrives rather than at its next poll, so the kill follows the line by milliseconds. The
   binary samples progress at most once a second, so this kill needs a pass that runs at
   least that long after its first chunk compares; unlike the copy kill, it may not land
   at a smoke size, and a pass that ends first fails the proof as not killed, quoting the
   last verify line, with the hint to seed more rows (`LOAD_PROOF_ROWS`). The poll also
   notes the first watermark it sees this run save in `copying`.
3. The third run resumes from the `verifying` row and runs to its verdict, under the same
   poll, which sends nothing.

After each kill the harness waits, for at most the server's `wal_sender_timeout` plus 30
seconds (and never less than the binary's default `statement_timeout` plus 30 seconds),
for every backend carrying the binary's `application_name` to leave the server, and only
then reads the row the dead run left: a backend still in a statement when its process died
runs on until the statement ends, and a save it was making can still commit.

Before each rerun the harness waits, for at most the server's `wal_sender_timeout` plus 30
seconds, for the server to let go of the slot the dead binary held, since a rerun that meets
it held is refused as `resume-slot-held`; it never drops or takes over the slot. It also waits
for the load to commit a few writes per worker, so the interval in which no binary runs holds
writes only the kept slot can carry into the new table. Only a write at or below the copy's
saved watermark needs the slot, since the resumed copy starts above it and copies a write
above it by itself, and the load's random writes may all land above a watermark that stands
low in the key space. So after the copy kill, once it has read the watermark the row saved,
the harness itself updates the highest key at or below it and deletes the next one down,
beside the load's writes. A kill in `catching_up` is not made:
at a smoke size that phase lasts less than a poll or two, so a kill aimed at it would land
only some of the time.

A pass proves, beyond what the load proof's oracles prove of the result:

- each kill landed inside its phase: the binary died of the SIGKILL the harness sent, not
  of its own accord or of a SIGKILL from elsewhere (the run budget's deadline, the
  out-of-memory killer), and the row it left stands in the phase the poll saw, a killed
  copy's watermark still short of the key space, and the last verify progress line before
  the kill in `verifying` above 0%;
- the killed copy's rerun resumed from its save: the first watermark the poll saw the rerun
  save is at or above the one the killed run left, where a copy started over would save one
  below it first, and the run's `resumed_from_save` is `true`. At a size where the kill
  lands before the copy's first save, the row carries no watermark (`watermark_at_kill` is
  absent), the rerun copies again from the first key into the same shadow, and the proof
  asserts only what the next bullets do; `resumed_from_save` is then `false` on every run,
  so such a pass is not read as a proof of resuming from a save;
- the interval after the copy kill held a write only the kept slot can carry: the harness
  updates and deletes keys at or below the watermark the killed run saved, and at least one
  of those writes changed a row (`outage_keys_written`,
  `outage_writes_at_or_below_watermark`). The load's writes are not counted, since its
  progress counter can publish a write that committed just before the kill after it;
  `load_writes_at_or_below_watermark` records them as a diagnostic. The row oracle below
  then holds the new table to those keys, and the proof fails if it left every one of them
  out. A copy killed before its first save has no watermark, and this is not asserted: the
  test log says so, and the record has neither `watermark_at_kill` nor
  `outage_writes_at_or_below_watermark` for that run;
- the run resumed from the `verifying` row did not copy again: the first row the poll saw
  while it ran stood in `verifying` or a later phase, and no poll saw the row in `copying`
  after it had seen it in `verifying`;
- each rerun resumed the killed run rather than starting over: the shadow every killed run
  leaves, and in the end the swapped-in table, is the relation the first run built (by OID);
- the last run exits 0 with `executed-via-copy-and-swap` and the swap's WAL position, the row
  is `done`, and no replication slot is left under the name the engine derives for the table
  or the one the row named;
- the retained `_old` table and the live table agree row for row, the live table's catalog
  equals a natively changed table's, every load failure is one the swap causes, and the load
  inserts after the swap — the load proof's own oracles, with its exclusions, judged against
  the last run's swap and exit.

The record has the load proof's shape plus `runs`: per run, when it started and how long it
ran, how long the harness waited for the slot before it, the phase it was killed in with the
two heap sizes the poll read then, the last verify progress line it judged and that line's
percent (`verify_progress_at_kill`, `verify_percent_at_kill`), the signal that ended it and
its exit code, how long the dead binary's backends took to leave (`backends_exit_wait_ms`),
the row's phase and watermark after it (`watermark_at_kill`), for the killed copy's rerun
the first watermark the poll saw it save (`first_saved_watermark`) and whether that was
held to the killed run's save (`resumed_from_save`), the shadow's OID, the writes the load
committed before the next run, and, for the last run, the verdict's outcome and code. After
the copy kill it also records the keys the harness wrote at or below the save
(`outage_keys_written`), how many of them landed there
(`outage_writes_at_or_below_watermark`), and how many of the load's writes did
(`load_writes_at_or_below_watermark`).
Each run also carries its own `phases`, from the kill poll's reads of the row during that run
alone: each stretch of consecutive reads in one phase, with when the poll first and last saw
it relative to the run's start (`first_seen_ms`, `last_seen_ms`), how many reads saw it
(`polls`), and how long it lasted (`duration_ms`): until the poll first saw the next stretch,
or, for the last, until it last saw it. Reads before the first run had saved its row are the
stretch `no_row`; a rerun starts on the row the killed run left, so its first stretch begins in
the phase that run was killed in, which the new run's own saves then continue or replace. A
phase the row went back to is a stretch of its own. `poll_gap_ms` is the longest time the poll
went without a read in the run: from the start to its first read, between two reads, or from
its last read to the exit, so a stall in the middle of a run shows there rather than inside a
stretch's duration. The durations and the gap are reported, not asserted, since they carry the
poll's own read latency; the proof fails a run only when the poll never read its row, after the
checks on how the run ended. Each run also keeps the end of the binary's output, killed runs
included: `stdout_tail` and `stderr_tail` hold at most the last 16 KiB of each stream, starting
at a whole line when cut, and `stdout_bytes` and `stderr_bytes` each stream's full size. The
tails are the binary's output as printed, so read them before sharing a record. The record has
no top-level `phases`, since a list across the three runs would time each phase across kills
and outages; `phase_sequence` lists every phase the checkpoint poll saw across the runs, in
order, and `verdict` is the last run's stdout.

The kill proof has been shown to pass at 20,000 and 50,000 rows on a laptop with `fsync=off`
under the default load, and not yet at the default table size, which needs the same host as
the load proof's default run.

## Aurora-shaped environments: three tiers, each proving what it can

CI runs the matrix against **vanilla PostgreSQL 14 → 18 images** — the floor
promised in [postgresql-version-support.md](postgresql-version-support.md) is
enforced by CI, not just documented. Vanilla PostgreSQL is *not* Aurora:
storage internals, replication, and failover behavior differ. The suite is
explicit about which environment proves which claim, and never lets a
cheaper tier stand in for a claim it cannot prove:

| Tier | Environment | Proves | Cannot prove |
| --- | --- | --- | --- |
| Data plane | Real PostgreSQL containers, majors 14 → 18 (the CI matrix) | All core SQL/DDL/catalog behavior | Aurora-only semantics |
| AWS boundary | [Ministack](https://github.com/ministackorg/ministack) (`ProvisionAuroraPostgres` in [internal/testutil](../internal/testutil/ministack.go)) | The RDS/Aurora **control plane**: cluster + instance provisioning through the real RDS API, endpoint discovery, connecting to the discovered endpoint through `pkg/dbconn` | Aurora data-plane behavior — the database behind the endpoint is real vanilla PostgreSQL in a sibling container, not Aurora. The production RDS TLS path (`pkg/dbconn`'s `IsRDSHost` detection and verify-full against the embedded Amazon CA bundle) — no emulator can present a chain that bundle trusts; that path is proven by `pkg/dbconn`'s TLS unit and integration tests instead |
| Real Aurora | Environment-specific gate outside public CI | Aurora-only semantics: `rds.logical_replication`, failover slot loss, storage-level replication, fast DDL | — |

The AWS-boundary tier is **never** a substitute for the data-plane tier:
core logic keeps its no-mocked-DB rule and runs against real PostgreSQL.
Ministack earns its keep only at the seam where the engine talks to AWS —
today the provisioning/discovery flow, and as those features land, Secrets
Manager DSN resolution and reader/writer endpoint selection. To be honest
about what that means right now: **no production pg-sprite code makes an
AWS API call yet**, so today's test proves the harness itself — that the
real RDS API shapes provision a cluster, that discovery returns the
endpoint the test then connects to, and that the emulator serves the
requested PostgreSQL major. It pins the seam in place for the features
that will sit on it; it does not yet exercise shipped code the data-plane
tier misses. One platform caveat: the discovered endpoint is the sibling
database's container-internal address, which CI's Linux host routes to
directly; on macOS, where Docker runs in a VM, the test detects the
unreachable address and falls back to the sibling's host-published port —
so "connects to the discovered endpoint" is proven by CI, not by a macOS
laptop.

Ministack is MIT-licensed and needs no auth token, so the tier runs
anywhere Docker runs — locally and on every CI PR, forks included. Both
tiers take the target major from the same `PG_VERSION` (`PGVersion()` in
`internal/testutil`), and the AWS-boundary test asserts the provisioned
server's major matches — an invariant, not a convention: the two tiers
cannot silently drift onto different majors, so version-specific behavior
has nowhere to hide. The Ministack container mounts the host Docker socket
to start the sibling database container; run it only on Docker hosts you
own (the CI job refuses to run on anything but an ephemeral GitHub-hosted
runner). `MINISTACK_IMAGE` overrides the pinned image for upgrades or
mirrors.

### How much of the suite runs on Ministack

Deliberately almost none: one test whose subtests share one provisioned
cluster ([ministack_integration_test.go](../internal/testutil/ministack_integration_test.go))
— provisioning costs minutes, so the tier provisions once. The harness
enables Ministack's cluster replication (`MINISTACK_RDS_PG_CLUSTER_REPLICATION`),
which adds a second, reader member to the cluster: the reader and stop/start
subtests need a real standby, and the price is a longer provisioning wait
while the emulator brings both members to `available`. Two subtest
orderings are load-bearing, and the test documents them where it fixes the
order: stop/start restarts cluster compute and waits for every member to
return before the metadata failover, which targets the reader member; the
password rotation runs last because it changes the shared cluster's master
password. Each subtest pins one AWS seam:

- **provision & connect** — provision → instance `available` → endpoint
  discovery → `dbconn` connect → PG-major assertion → DDL smoke;
- **control-plane error contract** — unknown identifiers and duplicate
  creations surface as the AWS SDK's typed RDS faults, matched with
  `errors.As` — exactly the match an AWS-facing caller makes. The pinned image
  reports the duplicate-instance fault under the wire code real AWS uses,
  so the test carries no divergence workaround;
- **password rotation** — RDS-managed password generation, rotation, and
  Secrets Manager resolution, plus what a rotation does to a running schema
  change (see below) and pg-sprite's contract that the resulting auth failure
  is terminal, not retryable;
- **reader read-only boundary** — a real streaming-replication standby accepts
  catalog preflight reads, refuses writes with SQLSTATE `25006`, and the
  connection layer classifies that refusal as terminal;
- **stop/start resilience** — stopping real cluster compute interrupts active
  DDL, and the test pins the *cause*, not just the failure: the backend's
  `admin_shutdown` / `crash_shutdown` SQLSTATE or a connection-level error
  carrying no server response — never `query_canceled` from the session's own
  `statement_timeout`, which would pass a test that proved nothing about the
  stop. The interruption is terminal for `dbconn.Retryable`, so the engine's
  outcome is the fail-closed `execution-failed`. Starting compute again
  restores every member, the interrupted DDL has left no trace in the
  catalog, and a fresh schema change succeeds;
- **metadata failover keeps the writer session** — `FailoverDBCluster` flips
  the API-visible writer and reports `failing-over` while an established
  writer transaction remains usable. Ministack does not yet promote the
  standby at the data plane, so the test deliberately makes no such claim.

### What a password rotation does to a running schema change

PostgreSQL authenticates a session at connection time only, so a master
password rotation does **not** break a schema change in flight — the
established sessions keep working, possibly for hours. The failure lands
on the next *dial*: the pool growing past its idle set, a
`MaxConnLifetime` recycle, or a reconnect after a network blip. That
delayed failure carries no causal link to the rotation an operator will
remember, which is exactly why it is pinned by a test: the stale
credentials fail with SQLSTATE `28P01`, and `dbconn.Retryable` classifies
that as terminal, so the engine surfaces one clean failure rather than
retrying against an endpoint that will keep refusing it.

This is the design input for the planned credential-refresh hook: because
the failure is per-dial, the hook must resolve credentials per-dial
(`BeforeConnect`), not capture a password at pool construction. It matters
most where the engine dials twice far apart — an executor that acquires a
fresh connection for a post-failure verdict, hours into an index build,
must not lose a provable verdict to a rotation that happened in between.

Everything else — all parser, planner, executor, and connection
behavior — runs on the data-plane tier against real PostgreSQL. That
split is policy, not accident: Ministack exists only for the seam where
the engine talks to AWS APIs, and its share grows only when AWS-facing
features land, never by moving core-logic tests onto it. Planned growth,
in dependency order:

- reader/writer topology tests — writer-endpoint targeting with a reader
  present, endpoint re-discovery after a global-cluster failover
  (metadata-level: every Ministack endpoint resolves to one shared
  container) — once the engine has endpoint-selection logic to test. Which
  endpoint a schema change targets is a *safety* property, not a
  performance one: DDL against a reader endpoint fails in confusing ways,
  and against the wrong cluster member is worse — so when endpoint
  selection lands it must be visible in the plan report, not just inside
  `dbconn`;
- Secrets Manager DSN resolution, when that feature lands;
- rotation *recovery* — the engine re-resolving credentials and
  reconnecting mid-schema-change — once `pkg/dbconn` grows a
  credential-refresh hook (per-dial, for the reason above).

Logical-replication behavior is a data-plane concern and is tested on
real PostgreSQL, never on this tier.

The harness and its test are behind the `ministack` build tag: a plain
`go test ./...` (and therefore `make test`) never compiles them, so the
default suite needs no Docker-socket mount and the AWS SDK stays out of
ordinary builds. `make test-aws-boundary` is the only way in. In CI the
tier runs as the `aws-boundary` job — a **signal, not a merge gate**: it
is deliberately outside `all-green`'s required set while no production
code makes AWS API calls, because an emulator or infrastructure failure
should not block a merge the tier can say nothing about. It gets promoted
to the required set when the first AWS-facing feature (Secrets Manager
DSN resolution) lands — the day a failure means something an author can
fix. It is also intentionally **not** part of the pre-push hook, which
stays unit-only so pushes remain fast.

## Current coverage

The table names the entry-point test file for each area; sibling `*_test.go` files in the
same package cover the rest of it.

| Area | Tests |
| --- | --- |
| CLI grammar / config | [internal/cli](../internal/cli/cli_test.go) |
| Pool config, bounded session timeouts | [pkg/dbconn](../pkg/dbconn/pool_config_test.go), [integration](../pkg/dbconn/dbconn_integration_test.go) |
| Retry classification and behavior | [pkg/dbconn/retry_test.go](../pkg/dbconn/retry_test.go) |
| RDS/Aurora TLS (unit), every host of a multi-host URL included | [pkg/dbconn/rds_test.go](../pkg/dbconn/rds_test.go), [multi-host (unit)](../pkg/dbconn/rds_tls_test.go) |
| Verify-full TLS against a live TLS-only server; a CA bundle never falls back to plaintext against a server that accepts both (`TestTLSIntegrationNoPlaintextFallback`, `StartPostgresTLSOrPlaintext`) | [pkg/dbconn/tls_integration_test.go](../pkg/dbconn/tls_integration_test.go), [CA pinning (unit)](../pkg/dbconn/ca_tls_test.go) |
| Targeted blocker termination | [pkg/dbconn/dbconn_integration_test.go](../pkg/dbconn/dbconn_integration_test.go) |
| Test harness self-checks | [internal/testutil](../internal/testutil/postgres_test.go) |
| RDS control-plane provisioning → endpoint discovery → `dbconn` connect, reader read-only behavior, stop/start resilience, metadata failover, error contract, password rotation (Ministack) | [internal/testutil/ministack_integration_test.go](../internal/testutil/ministack_integration_test.go) |
| Parse boundary, typed operations, and advisory rewrites | [pkg/statement](../pkg/statement/statement_test.go), [operation tests](../pkg/statement/ops_test.go) |
| Native / copy-and-swap / refuse classification and safer SQL | [pkg/planner](../pkg/planner/planner_test.go) |
| Backend routing and copy-and-swap unavailable disposition | [pkg/router](../pkg/router/router_test.go) |
| Plan report contract: exact JSON shape, versioning, field omissions | [pkg/plan](../pkg/plan/plan_test.go) |
| Offline lint findings: typed codes, severities, counts, JSON contract; CLI exit contract; `--desired` admission verdicts | [pkg/lint](../pkg/lint/lint_test.go), [CLI lint](../internal/cli/lint_test.go) |
| Script splitting through the grammar (canonical statements, parse failures) | [pkg/statement](../pkg/statement/split_test.go) |
| Scratch execute-and-introspect, ordered diff, and convergence (`TestDiffConverges`) | [pkg/schemadiff](../pkg/schemadiff/schemadiff_integration_test.go), [diff tests](../pkg/schemadiff/diff_test.go) |
| CLI `diff`, `fmt`, and classified `migrate --dry-run`, including applying text output and re-diffing to empty (`TestDiffTextPlanIsExecutableSQL`) | [diff integration](../internal/cli/diff_integration_test.go), [fmt](../internal/cli/diff_test.go), [dry-run integration](../internal/cli/dryrun_integration_test.go) |
| Library front door (`diffplan.Plan`): ordered routed plan, missing-table, no-op, copy-and-swap refusal, never-writes, deterministic fingerprint | [diffplan unit](../pkg/diffplan/diffplan_test.go), [diffplan integration](../pkg/diffplan/diffplan_integration_test.go) |
| Bounded optimistic native attempt and table preflight | [pkg/executor](../pkg/executor/optimistic_integration_test.go), [pkg/preflight](../pkg/preflight/preflight_integration_test.go) |
| Table usage evidence (`ReadTableUsage`, `Judge`): window edges, recent scans and lock holders, PostgreSQL 14/15 unknown, resets never idle, one statistics snapshot per read, `track_counts` turned off by a saved setting, partitioned tables judged across every leaf partition | [pkg/preflight](../pkg/preflight/table_usage_integration_test.go), [coverage](../pkg/preflight/table_usage_coverage_integration_test.go), [partitions](../pkg/preflight/table_usage_partitions_integration_test.go), [verdict (unit)](../pkg/preflight/table_usage_verdict_test.go), [partition aggregation (unit)](../pkg/preflight/table_usage_partitions_test.go) |
| Index usage evidence (`ReadIndexUsage`): each index's own scan count, uniqueness, last scan time on PostgreSQL 16+, a partitioned index summed over its leaf indexes at any depth, `track_counts` turned off by a saved setting, a non-index OID refused | [pkg/preflight](../pkg/preflight/index_usage_integration_test.go), [partitions](../pkg/preflight/index_usage_partitions_integration_test.go), [evidence and detail (unit)](../pkg/migrate/index_usage_evidence_test.go) |
| Safer-sequence runner: autocommit steps, committed-prefix semantics on a mid-sequence failure | [pkg/executor](../pkg/executor/sequence_integration_test.go) |
| Concurrent index build: caller-owned session, invalid-index detection into a typed state, and the proven recovery (`RebuildAbandonedIndex`, `DropAbandonedIndex`) | [pkg/executor](../pkg/executor/recover_integration_test.go) |
| Greenfield `CREATE TABLE` path: shape refusals, claimed-name collisions, post-commit name verification | [pkg/executor](../pkg/executor/create_integration_test.go) |
| Accepted-blocking execution primitive (`ExecuteAcceptedBlocking`) and its eligibility rule | [pkg/executor](../pkg/executor/accepted_blocking_integration_test.go), [pkg/verdict](../pkg/verdict/accepted_blocking_test.go) |
| Imperative front door (`migrate.Run`): gate, resolve, route, execute, verdict; `--force` acknowledgement; refusal reason → class registry | [pkg/migrate](../pkg/migrate/run_integration_test.go), [registry](../pkg/migrate/refusal_registry_test.go) |
| Irreversible-operations registry: every entry refused without its acknowledgement and a usage error from its own check when the acknowledgement names another table, with nothing executed; a restart's leftover left standing; each CLI acknowledgement flag reaching exactly its own field and sentinel | [pkg/migrate](../pkg/migrate/irreversible_registry_integration_test.go), [registry (unit)](../pkg/migrate/irreversible_registry_test.go), [CLI flags](../internal/cli/acknowledgement_flags_test.go) |
| Desired-state execution loop (`migrate.RunDesired`): whole-plan admission, destructive guard, fingerprint pin, per-statement verdicts | [pkg/migrate](../pkg/migrate/desired_integration_test.go) |
| Offline `suggest`: safer-form mapping, typed caveats, and residue checks against a live server | [pkg/suggest](../pkg/suggest/suggest_test.go), [residue](../pkg/suggest/residue_integration_test.go) |
| `pull`: per-table export, refuse-don't-guess shapes, create-only file writes, and the managed-table catalog query | [CLI pull](../internal/cli/pull_integration_test.go), [pkg/schemadiff](../pkg/schemadiff/managed_tables_integration_test.go) |
| Capability matrix: YAML validity, tier rules, rendered page agreement, `capabilities --json` contract | [pkg/capabilities](../pkg/capabilities/capabilities_test.go), [CLI](../internal/cli/capabilities_test.go) |
| Progress snapshots, the observer seam, and `CancelBuild` | [pkg/progress](../pkg/progress/progress_test.go) |
| Copy-and-swap preflight: privilege, shape, statistics access, and environment refusals | [pkg/preflight](../pkg/preflight/copy_swap_check_integration_test.go) |
| Chunked copy: keyset chunks, the guarded never-overwriting chunk insert, the in-flight ledger, resume from the watermark | [pkg/copier](../pkg/copier/copier_integration_test.go), [chunker](../pkg/copier/chunker_test.go) |
| Logical decoding and the slot lifecycle | [pkg/decode](../pkg/decode/stream_integration_test.go), [slots](../pkg/decode/slot_integration_test.go) |
| Catch-up apply: buffer, flusher, and the stream consumer loop | [pkg/applier](../pkg/applier/catchup_integration_test.go), [flusher](../pkg/applier/flusher_integration_test.go) |
| Checksum gate: divergence policies, repair and recopy, the live pass under the stream | [pkg/checksum](../pkg/checksum/check_integration_test.go), [live](../pkg/checksum/live_integration_test.go) |
| Checkpoint store and orphan-slot reaper | [pkg/checkpoint](../pkg/checkpoint/store_integration_test.go), [reaper](../pkg/checkpoint/reap_integration_test.go) |
| Shadow build, cutover gate and swap, slot-loss reconcile, and the `Runner` end to end, kill/resume included | [shadow](../pkg/schemachange/shadow_integration_test.go), [cutover](../pkg/schemachange/cutover_integration_test.go), [reconcile](../pkg/schemachange/reconcile_integration_test.go), [Runner](../pkg/schemachange/runner_integration_test.go), [live Runner](../pkg/schemachange/runner_live_integration_test.go), [crash](../pkg/schemachange/runner_crash_integration_test.go) |
| Copy-and-swap through `migrate.Run`: write-blocking and live runs, refusals, restart | [pkg/migrate](../pkg/migrate/copy_swap_integration_test.go), [block writes](../pkg/migrate/copy_swap_block_writes_integration_test.go), [live](../pkg/migrate/copy_swap_live_integration_test.go), [restart](../pkg/migrate/copy_swap_restart_integration_test.go) |
| Supabase compatibility: pooler connections through `pkg/dbconn`, and the DDL, RLS, realtime, and failure matrix against pinned Supabase services | [pkg/dbconn](../pkg/dbconn/supabase_integration_test.go), [integration/supabase](../integration/supabase/README.md) |

## Landed and deferred test obligations

Completed obligations are recorded alongside those owed when the corresponding implementation
lands; tests are not written speculatively against unimplemented behavior. The authoritative
per-phase test lists live in the build plan; the invariant registry
([invariants.md](invariants.md)) carries the per-invariant enforcement
points.

| Status | Test obligations (summary) |
| --- | --- |
| Done — Phases 2.1–2.5 | Parse-based operation descriptors and classification, refusal contracts, declarative desired-state → ordered `ALTER` derivation, routing, the versioned plan report, offline lint and suggest, and convergence testing against real PostgreSQL. |
| Done — Phase 3 native executor | Each native idiom (`CONCURRENTLY`, `NOT VALID` + `VALIDATE`, fast default, `USING INDEX`) exercised against all supported majors; bounded lock behavior under contention with the lock-timeout retry; invalid-index detection and the proven recovery; the greenfield create path; the accepted-blocking primitive. |
| Done — copy-and-swap engine | Shadow build, chunked copy, logical decoding and catch-up, the checksum gate under every divergence policy and under the stream, the cutover fidelity gate and swap, checkpoint/resume, slot-loss reconcile, and kill/resume fault injection, each against real PostgreSQL. |
| Remaining — continuous checker | The checker that runs `CheckLive` on a loop lands with its tests. |

## Topology obligations from peer-tool CIs

A survey of the CI setups of pgroll, Reshape, pg-osc, pg_repack,
pg-schema-diff, pg-delta, migra, Atlas, SchemaHero, and Bytebase found no
peer testing physical replicas, poolers as live intermediaries, failover, or
cloud-managed PostgreSQL. The pooler is now covered here: a pooled
connection string is what a hosted platform hands an operator by default, so
`StartPostgresBehindPgBouncer` runs a real PgBouncer in each pool mode —
session (accepted), transaction and statement (both refused with
`ErrNoSessionAffinity`) — as part of the default suite, and returns its URL
only once a login through it has run a statement on the server behind it
([sessionstate_integration_test.go](../pkg/dbconn/sessionstate_integration_test.go),
[table_lock_pooler_integration_test.go](../pkg/dbconn/table_lock_pooler_integration_test.go)).
Replicas, failover, and cloud-managed PostgreSQL remain environment-gate
territory (see above). The patterns worth carrying, tied to the phase whose
implementation makes them meaningful:

| Pattern (peer precedent) | Where it lands here |
| --- | --- |
| TLS-required server, verify-full + untrusted-CA rejection (pg-delta) | **Done** — `StartPostgresTLS` + [tls_integration_test.go](../pkg/dbconn/tls_integration_test.go); `StartPostgresTLSOrPlaintext` proves a CA bundle never falls back to plaintext. |
| Non-`public` schema placement (pgroll matrix dimension) | Structural — every test already runs in a throwaway non-`public` schema; Phase 1 classifier tests must keep qualifying objects. |
| Partitioned tables (pg_repack regression, pg-schema-diff acceptance) | Phases 1–2 — classifier and native-executor cases for partitioned parents/partitions (`DETACH PARTITION CONCURRENTLY` is PG 14+). |
| Tablespaces, including quoted names (pg_repack) | **Done** — the shadow is built in the source's tablespace (`TestBuildShadowKeepsTheSourceTablespace`). |
| `wal_level=logical` server + publication interaction (pg_repack, pg-delta) | **Done** — the compose database runs `wal_level=logical`, and `StartPostgresWithSettings` starts a server of its own with it for the decoding tests; a publication other than the engine's own is a preflight refusal (`copy-and-swap-publication-member`). |
| Pinned minor versions in the matrix (pgroll, SchemaHero) vs floating major tags | Deliberate choice: we track floating major tags (`postgres:14` … `postgres:18`) so CI follows each major's latest minor automatically. Revisit if a minor-specific regression ever matters. |
