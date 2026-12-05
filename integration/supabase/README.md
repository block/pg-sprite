# Reading the Supabase tests

These tests show what pg-sprite can do on the pinned local Supabase stack and
where it must stop. Start with the SQL in a named test, then read its expected
outcome. The [Supabase guide](../../docs/supabase.md#what-works-today) maps the
results to the workflows you can use today and includes commands to run the suite.

## What a passing test means

| Test expectation | What `PASS` establishes |
| --- | --- |
| Succeeds | pg-sprite executed the requested change and the database checks matched the expected result |
| Requires unavailable copy-and-swap | pg-sprite refused the change with `backend-unavailable`; it did not execute the requested DDL |
| Routes to copy-and-swap | With the route opened, its preflight refused the change with `copy-and-swap-refused` before writing anything, and the desired plan routes it to copy-and-swap |
| Refuses a destructive desired plan | Run without a pinned fingerprint and acknowledgement, the entire plan was refused, including any supported additions in the same plan |
| Execution fails | The expected error occurred, and the test verified the durable state left behind |

A passing refusal test does **not** mean the change is supported. When the engine
can safely execute it, that case needs new success and preservation expectations.
Likewise, a failed test means the observed behavior differs from its expectations;
read the assertion before concluding that a capability is unsupported.

## Follow a case

In [ddl_matrix_test.go](ddl_matrix_test.go), each DDL operation has its own named
test with the complete SQL. `%s` is the fixture table name. For successful native
changes, `proof` queries the real database and `want` gives the expected value.
The shared helper also checks existing rows, table identity, row-level security
policies, grants, publication membership, and tenant API access.

Copy-and-swap cases show both an explicit `ALTER TABLE` and a desired
`CREATE TABLE` definition. The `safe_prefix` column is intentional: for a shape
the engine does not carry, neither entry point may apply that harmless addition
before refusing the change; for a shape it carries, the statement's preflight
refuses on the table's Realtime publication and the desired plan routes the
change to copy-and-swap. The helper compares schema and data snapshots, then verifies tenant reads
and new Realtime events on the same subscriptions opened before the refusal.

In [failure_test.go](failure_test.go), unsuccessful execution has specific
consequences. A lock-budget refusal leaves the table unchanged. Failed NOT NULL
validation leaves a `NOT VALID` check constraint. A failed concurrent unique
index build leaves an invalid index. These tests require the expected outcome
and verify those leftovers; they do not assume every failure rolls back all work.

[realtime_test.go](realtime_test.go) separately verifies INSERT/UPDATE delivery
while a column addition and concurrent index build run with ongoing writes.
Preserving publication membership alone would not prove event delivery.

[row_security_api_test.go](row_security_api_test.go) applies complete policy definitions
through the Go executor, then makes real PostgREST requests as two authenticated
users and as an anonymous caller. Table grants deliberately allow these operations:
the policy rules decide which rows are visible and which writes succeed.
The fixture waits for Auth to initialize `auth.uid()` for PostgREST JWT claims,
then waits for PostgREST to discover the table. PostgreSQL readiness alone does
not establish either condition. Empty
results for an unauthorized update or delete mean no rows were changed; a denied
insert or ownership reassignment returns PostgreSQL error `42501` through the API.
The tests also cover changed visibility, removing the last policy, and repeat apply.

[row_security_api_rollback_test.go](row_security_api_rollback_test.go) cancels the
executor immediately after PostgreSQL confirms a live `DROP POLICY`. It verifies
catalog rollback and the same allowed and denied API access afterward. The tracer
only triggers cancellation; all DDL and rollback run against the real database.
These tests do not prove Realtime behavior during RLS changes or hosted support.

## Scope of the evidence

The suite uses real local Supabase services and fixture-signed user tokens.
It does not establish hosted-project compatibility, signup/login behavior, or
support for every DDL operation. Each test covers its stated operation and
assertions. Keep the guide aligned as those checks expand.

## Maintaining the fixture

CI runs each service test once. Investigate intermittent failures and fix their
root cause rather than adding retries or routine repetitions.

Follow the repository's [test conventions](../../AGENTS.md#build-and-test):
investigate failures, find the root cause, and never increase timeouts to fix a
flake. For Supabase timing failures, inspect the assertion and service logs,
including final-server and subscription readiness. After fixing the cause, use
[`scripts/test-flaky.sh`](../../scripts/test-flaky.sh) to prove the fix holds
before declaring it resolved. This targeted verification is separate from normal
CI execution.

**Flag image updates during Supabase work.** The
[agent guideline](../../AGENTS.md#supabase-image-maintenance) asks agents changing
or reviewing the fixture, tests, or compatibility guide to check upstream
releases. Explicitly flag major-version drift and propose a separate update PR.
Report current and candidate versions, release-note links, and any
changes to roles, initialization, pooling, or replication. If the check cannot
be completed, say so rather than treating the pins as current.

Handle unrelated upgrades in a separate follow-up. When making an upgrade:

1. Keep both version tags and immutable digests in `compose/supabase.yml`, and
   run `make check-image-pins` to confirm each tag still resolves to its
   digest. Docker pulls by digest alone, so a tag paired with the wrong digest
   starts and passes the suite while the guide names a version that never ran
2. For Supavisor, compare `pooler.exs` with its upstream source and update its
   source link and validated version together
3. Run the required Supabase CI job and investigate failures before accepting
   new versions
4. Update the tested versions and any changed limits in `docs/supabase.md` in
   the same PR. `make check-guide-versions` (also the first step of
   `make check-image-pins`) confirms, offline, that the first paragraph under
   the "What works today" heading names each pinned tag's version (a leading
   `v` dropped) right after the image's name, as in `Realtime 2.153.6`, and
   fails naming any pin it does not. The database image is the exception: it
   is written as its image reference, `supabase/postgres:17.6.1.136`. Keep the versions in that first paragraph
   and the heading as written: the check reads nothing else. A new image needs
   a name in `short_name` in `scripts/check-guide-versions.sh`, and a tag that
   is not a dotted numeric version (`latest`, or a suffixed tag such as
   `v2.197.0-rc1`) cannot be checked without changing the script; both exit 2

This check is triggered by agent work, not a scheduled update bot. Fresh CI
runners pull the pinned images on each run, which also exposes unavailable pins,
and the Supabase job runs `make check-image-pins` before starting the services.
If that step fails on a PR that did not change `compose/supabase.yml`, the PR is
not the cause: exit 1 means a publisher moved a tag, so re-pin it in a separate
PR as described above; exit 2 means a registry lookup failed, so re-run the job.

## Hosted projects

The separate [hosted suite](hosted/README.md) uses real Auth users and managed
endpoints with an explicit opt-in. Do not redirect this local fixture at a hosted
project: its fixed names, JWT signer, and Docker lifecycle are local-only.
