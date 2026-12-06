# Using pg-sprite with Supabase

Your Supabase app runs on PostgreSQL. pg-sprite helps you change its tables as
you build: add a column for a new feature, or add an index as your queries grow.

Local tests cover column additions and concurrent index builds alongside
Supabase's access policies, Data API, and Realtime subscriptions. An opt-in [hosted suite](../integration/supabase/hosted/README.md) also exercises
real Auth users and service endpoints. Its Realtime schema change cases initialize
one shared fixture and verify baseline delivery before applying changes, then
check that events and tenant isolation survive on the same connections. Changes
that need a replacement table are refused on the tested tables: copy-and-swap
refuses a table in a publication, as every table Realtime publishes is, and the
rewrites it does not carry refuse `backend-unavailable`.

Start with [your first change](#make-your-first-change). The [test results](#what-works-today)
and [roadmap](#where-we-go-next) show how far the current coverage goes.

## The Supabase features involved

You may know these through the Supabase dashboard or client library. Here is
what sits behind them, and why they matter when a table changes:

| Name | What it does here |
| --- | --- |
| **Supavisor** | Supabase's connection pooler: it sits between clients and PostgreSQL and manages database connections |
| **Row-level security (RLS)** | PostgreSQL policies that control which rows a user can read or change—for example, letting each customer see only their own data |
| **Auth and JSON Web Tokens (JWTs)** | Auth handles sign-in and issues signed tokens identifying the user; policies can use `auth.uid()` to read that user's ID |
| **PostgREST** | Serves database tables through a REST API; its schema cache must refresh before newly added columns are available through the API |
| **Realtime** | Lets your app subscribe to live updates; a schema change should preserve the subscriptions your app depends on |

See Supabase's guides to [database connections](https://supabase.com/docs/guides/database/connecting-to-postgres),
[row-level security](https://supabase.com/docs/guides/database/postgres/row-level-security),
and the [Data API](https://supabase.com/docs/guides/api) for more detail.

## Make your first change

This walkthrough adds a nullable `title` column to an existing `public.documents`
table. Substitute your own app table and column. Start on a development project;
the capability matrix below describes the pinned local Supabase services.

### Install pg-sprite

With Go installed:

```sh
go install github.com/block/pg-sprite/cmd/pg-sprite@latest
```

This installs the `pg-sprite` binary in Go's bin directory. Add that directory
to your `PATH` if your shell cannot find it. See [installation options](../README.md#install).

### Connect to your project

In your Supabase dashboard, open **Connect** and choose **Direct connection**
or **Session pooler**. pg-sprite needs that PostgreSQL connection URL; the API
key your app uses with the Supabase client is not a database credential.
Connect as a role that owns the application table. Supabase's `postgres` role
worked for the tested changes without superuser access.
See [engine-role.md](engine-role.md) for the operation-specific grants.

Supavisor offers two pooling modes:

- **Session mode** keeps the same PostgreSQL connection for the client's session.
  The locally tested session endpoint works with pg-sprite and can help on IPv4-only networks
- **Transaction mode** can assign a different PostgreSQL connection after each
  transaction. Do not use it for pg-sprite: execution limits need a stable session

Copy the full connection string from **Connect**, replace its password placeholder
with your database password, and set it in your shell. Keep the host, port, and
username from the selected connection mode; direct and pooled usernames differ.
URL-encode special characters in the password.

```sh
export PGSPRITE_URL='YOUR_POSTGRES_CONNECTION_URL'
```

Replace the example value with your connection string. This sets an environment
variable without opening a connection. Keep credentials out of source control;
your secret manager can also set this variable for you or your agent.

For certificate and hostname verification, download the CA from **Database
Settings → SSL Configuration** and follow [Supabase's verification instructions](https://supabase.com/docs/guides/platform/ssl-enforcement#a-note-about-postgres-ssl-modes).
Use `sslmode=verify-full` with `sslrootcert` in the URL, or point pg-sprite at the CA:

```sh
export PGSPRITE_CA_CERT='/absolute/path/to/project-ca.crt'
```

That variable sets the certificate file used by the commands below. It overrides
the URL's `sslmode`: every connection attempt is verified against the file, none
falls back to an unencrypted or unverified session, and a URL with
`sslmode=disable` is refused. A certificate
error should be fixed by checking the hostname and trusted certificate, rather
than disabling verification. Hosted checks passed with the default URI,
`sslmode=require`, and `verify-full` with the downloaded CA. The default connection
used TLS, which alone does not establish server identity verification. An unrelated
CA and a mismatched expected hostname were rejected in the [hosted TLS tests](../integration/supabase/hosted/tls_test.go).

### Preview the change

Run a dry run against your database:

```sh
pg-sprite migrate --alter 'ALTER TABLE public.documents ADD COLUMN title text' --dry-run --json
```

It inspects the live table and returns a plan without applying the change.
For this column addition, an executable plan includes these fields (excerpt):

```json
{
  "schema": "public",
  "table": "documents",
  "table_exists": true,
  "disposition": "execute"
}
```

Review the full report's `statements`, including `exec_sql` and `destructive`.
If the table is missing, check the project and table name. If the change is
refused, inspect the reason before proceeding.

### Apply the change

When you are ready, run the same command without `--dry-run`:

```sh
pg-sprite migrate --alter 'ALTER TABLE public.documents ADD COLUMN title text' --json
```

This command changes the database. A successful result includes (excerpt):

```json
{"outcome": "executed-natively"}
```

The execution checks the database again; an earlier dry run is not a guarantee
that the change will still be executable. Existing rows have `NULL` in `title`
until your app writes a value.

### Check it in Supabase

Open the table in **Table Editor**, or run this in **SQL Editor**:

```sql
SELECT column_name, data_type, is_nullable
FROM information_schema.columns
WHERE table_schema = 'public'
  AND table_name = 'documents'
  AND column_name = 'title';
```

Expected result:

| column_name | data_type | is_nullable |
| --- | --- | --- |
| title | text | YES |

Then read the table through your app with a normal signed-in user. Confirm that
the new column is available and each user still sees only the rows they should.
If your app uses Realtime, check its subscriptions too. An owner query in SQL
Editor confirms the schema, but does not prove your users' access policies work.

### Using a coding agent

Give your agent the table and desired change, with database credentials supplied
through its environment. Have it preview the change, explain the plan, apply it
when authorized, and verify the result through your app's access path.

Agents should read the structured plan and verdict fields; the JSON formats and
exit codes are in [CLI output examples](cli-output-examples.md). A refusal is a
stopping point to inspect, not a reason to retry with `--force`. Keep RLS policies,
grants, and Supabase-managed schemas outside this workflow.

## Apply your RLS definition

Use a direct or session-pooled connection with table-owner privileges and database
CREATE permission for scratch inspection. Keep Supabase-managed schemas outside
the target. In the [declarative RLS example](declarative-row-security.md#keep-the-sql-people-already-use),
`authenticated` and `auth.uid()` come from Supabase; your application grants remain
separately managed.

Save the complete definition as `schema/documents.sql`, matching the existing
table's columns, indexes, and constraints. Review before applying:

```sh
pg-sprite diff --url "$PG_DSN" --schema public --desired schema/documents.sql
```

The preview lists policy/settings differences and access warnings, then exits 2
because RLS diff output is review-only. Apply the reviewed declaration:

```sh
pg-sprite migrate --url "$PG_DSN" --schema public --desired schema/documents.sql
```

The result lists the statements committed in one transaction. Applying it again
reports that row security already matches. A mixed column/index and RLS edit
refuses without committing either part. See [output and failure handling](declarative-row-security.md#apply-the-declaration).
This CLI route is covered by PostgreSQL integration tests; local Supabase API
coverage uses the same executor. The [hosted suite](../integration/supabase/hosted/README.md)
also exercised preview, apply, convergence, and atomic rollback as the owning
`postgres` role. Hosted non-owner privilege validation remains a follow-up.

### Create a new table with its RLS

On a default Supabase project, every table `postgres` creates in `public` is
granted to `anon` and `authenticated`, and the Data API serves it as soon as it
exists. Put a new table and its RLS in the same file, and create both with one
run:

```sh
pg-sprite diff --url "$PG_DSN" --schema public --desired schema/notes.sql
pg-sprite migrate --url "$PG_DSN" --schema public --desired schema/notes.sql
```

`diff` previews the create and exits 0. `migrate` creates the table, its
indexes, and its RLS in one transaction, so the Data API never serves the table
without its policies. See [creating a table with its row security](declarative-row-security.md#create-a-new-table-with-its-row-security).
This route is covered by PostgreSQL integration tests that grant new tables to a
client role the way Supabase does; the local Supabase suite does not cover it yet.

Do not create the table from a file without RLS and add the RLS later. Until the
second run commits, anyone with your project's anon key can read and write the
table.

<!-- scripts/check-guide-versions.sh reads the first paragraph under this heading: keep the heading text and the tested versions in that paragraph, each version right after its image's name (`Auth 2.197.0`). -->
## What works today

A disposable local `supabase/postgres:17.6.1.136` database (PostgreSQL 17.6)
was exercised as its non-superuser `postgres` role. This is the actual
Supabase database image, not an ordinary PostgreSQL image with renamed roles.
An additional local services test uses PostgREST 14.18, Supavisor 2.10.0
and Auth 2.197.0. The Realtime test adds Realtime 2.153.6. It is not a
hosted-project or complete Supabase stack test. PostgREST follows the major
line Supabase's own stack ships rather than the newest PostgREST major.
Since Supavisor 2.10, clients over the pooler's connection limit wait about
1.5 seconds for a slot instead of failing at once with `EMAXCONN`.

| Experiment | Result | Test |
| --- | --- | --- |
| Add a nullable column to an RLS-protected table | Executed natively; existing policy and RLS remained intact | [RLS preservation](../pkg/migrate/rls_integration_test.go) |
| Add an index to that table | Executed as `CREATE INDEX CONCURRENTLY`; RLS remained intact | [RLS preservation](../pkg/migrate/rls_integration_test.go) |
| Diff desired SQL containing `DEFAULT auth.uid()` | Applied successfully; follow-up diff empty | [Desired schema](../integration/supabase/schema_test.go) |
| Diff a column using `extensions.citext` | Applied with a schema-qualified type; follow-up diff empty | [Desired schema](../integration/supabase/schema_test.go) |
| Diff a column written as unqualified `citext`, naming `extensions` as an extension schema | Planned as `ADD COLUMN email extensions.citext`; applied; follow-up diff empty | [Desired schema](../integration/supabase/schema_test.go) |
| Defaults, nullability, widening `varchar`, and converting `varchar` to `text` | Executed without replacing the table; policies, grants, publication membership, data, and tenant API access preserved | [Native DDL matrix](../integration/supabase/ddl_matrix_test.go) |
| Check and unique constraints, column removal, and a column rename run with `--force` (refused by default as app-breaking) | Catalog changes verified; tenant API access and existing protections preserved | [Native DDL matrix](../integration/supabase/ddl_matrix_test.go) |
| Foreign key from an app table to `auth.users` | Statement workflow added and validated the constraint; orphan writes rejected | [Auth foreign key](../integration/supabase/failure_test.go) |
| Integer widening, text-to-integer, `varchar` shrinking, and numeric scale changes on a Realtime-published table | Desired-schema plans route them to copy-and-swap; the statement workflow, with the route opened, refused at its preflight with `copy-and-swap-refused`, cause `copy-and-swap-publication-member`; full schema/data snapshots unchanged, including a safe addition in the same statement | [Copy-and-swap refusals](../integration/supabase/ddl_matrix_test.go) |
| Volatile defaults | Both statement and desired-schema workflows refused with `backend-unavailable`; full schema/data snapshots unchanged, including a safe addition in the same plan | [Copy-and-swap refusals](../integration/supabase/ddl_matrix_test.go) |
| Retype a column a policy reads, such as `owner_id` compared to `auth.uid()` or a `varchar` a restrictive policy filters on | Both statement and desired-schema workflows refused at plan time with `dependent-policy`, naming the policies; schema, data, policies, and tenant API access unchanged | [Dependent policies](../integration/supabase/dependent_policy_test.go) |
| Stored generated column | Statement workflow refused with `backend-unavailable`; schema and data unchanged | [Additional refusals](../integration/supabase/failure_test.go) |
| Explicit `USING` expression on a Realtime-published table | Statement workflow, with copy-and-swap opened, refused at its preflight with `copy-and-swap-publication-member`; schema and data unchanged | [Additional refusals](../integration/supabase/failure_test.go) |
| Desired plan containing a column removal | Refused with `destructive-change`; no safe prefix applied | [Whole-plan admission](../integration/supabase/failure_test.go) |
| Lock contention, null rows during `SET NOT NULL`, and duplicate rows during a unique index build | Typed outcomes and durable database state verified; tenant API access preserved | [Failure paths](../integration/supabase/failure_test.go) |
| API and Realtime after each copy-and-swap refusal | Tenant reads and new INSERT events still worked on the original sockets | [Service continuity](../integration/supabase/continuity_test.go) |
| Apply a complete RLS declaration through the Go API | PostgREST enforces tenant reads and writes, anonymous denial, changed visibility, and default deny; repeated apply is a no-op | [RLS application behavior](../integration/supabase/row_security_api_test.go) |
| Cancel an RLS apply after a live policy is dropped | Transaction rollback restores the catalog and previous API access, including allowed and denied writes | [RLS rollback](../integration/supabase/row_security_api_rollback_test.go) |
| Enable RLS through `migrate --alter` | Refused with `unsupported-statement` | [Refusals](../integration/supabase/schema_test.go) |
| Supavisor session endpoint | Column addition and concurrent index succeeded; session timeouts verified | [Execution](../integration/supabase/services_test.go), [timeouts](../pkg/dbconn/supabase_integration_test.go) |
| Supavisor transaction endpoint | Refused with `ErrNoSessionAffinity`, even with named prepared statements disabled | [Pooler boundary](../pkg/dbconn/supabase_integration_test.go) |
| PostgREST after direct/session schema changes | New columns became available through automatic schema-cache reload | [API and tenants](../integration/supabase/services_test.go) |
| Signed JWTs before and after schema changes | Each tenant saw only its own row; unrelated tenant saw none | [API and tenants](../integration/supabase/services_test.go) |
| Realtime during column addition and concurrent index build | Both sockets stayed connected; all expected INSERT/UPDATE events arrived with tenant isolation and new-column payloads | [Realtime](../integration/supabase/realtime_test.go) |

The required **Supabase compatibility** CI job runs every test linked above,
plus the `schemadiff`, `diffplan`, and `migrate` integration suites against this
image, on code PRs and pushes to `main`. Docs-only PRs keep the usual lighter
checks. See the [workflow](../.github/workflows/ci.yml). `TestNativeChangesPreserveRowSecurity` verifies tenant
visibility before and after native changes, in addition to checking the
stored policy definitions. Here, each tenant is a separate customer whose rows
must stay private. An owner-only SELECT is insufficient evidence of RLS because
owners normally bypass it.

A refusal and an execution failure have different consequences. A refused rewrite
leaves the tested table unchanged. Failed constraint validation can leave a
`NOT VALID` check constraint, and a failed concurrent unique index build can leave
an invalid index. The failure tests verify those leftovers and the reported
outcome; they do not assume every unsuccessful change rolls back completely.

## What to keep in mind

- RLS declarations can be exported, compared, and applied through the
  [atomic Go API](atomic-row-security.md). Use `migrate --desired` for the same atomic execution from the CLI.
  Table-only files do not compare access rules. Grants and roles remain separately
  managed; see [declarative RLS](declarative-row-security.md)
- A new `public` table created from a file without RLS is open to the Data API
  as soon as it exists. Declare its RLS in the same file; see
  [create a new table with its RLS](#create-a-new-table-with-its-rls)
- A desired schema file resolves names against the target schema and `public`
  only. Supabase installs extensions such as `citext`, `uuid-ossp`, and
  `pg_trgm` in the `extensions` schema, so either qualify them
  (`extensions.citext`) or pass `--extension-schema extensions` to `diff` and
  `migrate --desired` (Go: `DesiredSchema.WithExtensionSchemas`, or
  `DesiredWithRowSecurity.WithExtensionSchemas` for a file that declares row
  security). The plan still names each such object qualified. The flag
  applies to the table definition only. In policy expressions, qualify
  external types and functions even in `public` or `extensions`, such as
  `public.doc_status` or `extensions.citext`; the policy workspace searches
  neither
- A desired schema file may declare a foreign key into `auth.users` when
  `diff` and `migrate --desired` get `--foreign-key-schema auth` (Go:
  `ForeignKeySchemas`). Without it the file is refused. Planning reads
  `auth.users` through an empty copy, so it takes only `ACCESS SHARE` on the
  live table; see [capabilities.md](capabilities.md)
- PostgreSQL refuses to retype or drop a column an RLS policy reads, even a
  `varchar` widening it would otherwise run in place. pg-sprite refuses the change
  at plan time with `dependent-policy`, names the policies, and gives the manual
  path. For an in-place change like that widening, drop the policies, run the
  change, and recreate them in one transaction, so no request sees the table
  without them. A change that rewrites the table, such as `uuid` to `text`, needs a
  new column of the new type that the policies move to
- Work on tables your app owns. Leave Supabase-managed schemas such as
  `auth` and `storage` to Supabase
- Realtime coverage is limited to INSERT/UPDATE subscriptions during the tested
  native changes. Deletes, reconnect recovery, column removal, and table
  replacement need separate validation
- PostgREST cache refresh was exercised with the image's schema change event triggers;
  a deployment without those triggers needs its own reload workflow

Hosted checks have passed as the owning `postgres` role on PostgreSQL 17.6,
including CA-based TLS verification, the CLI schema lifecycle, real Auth defaults
and foreign keys, and atomic RLS rollback. Hosted poolers remain untested and
Realtime checks cover continuity after fixture initialization; see the
[hosted suite](../integration/supabase/hosted/README.md) for cases and limits.
In the local suite, Auth runs its schema initialization and the fixture signs JWTs,
so those cases do not test login. Hosted cases create
confirmed test users through the Auth admin API and sign in with their passwords;
they do not test public signup, email delivery, or OAuth. Neither suite establishes
unrestricted Supabase support.

## Where we go next

The next milestones build on the local and scoped hosted tests. Each needs repeatable evidence
before we expand the support claim:

1. **Finish hosted validation.** Core direct-connection and TLS cases have passed;
   validate the hosted pooler endpoints
2. **Publish a reproducible declarative workflow.** The hosted CLI cases cover
   create, export, edit, apply, RLS, and convergence. Complete a fresh-project
   walkthrough from the published guide, with clear boundaries for managed objects
   and Realtime behavior
3. **Cover more app workflows.** Exercise deletes and reconnects in Realtime,
   Realtime payloads after column renames and removals, and real signup/login
   flows. Make the limits of desired schema files and access-policy handling
   clear in each case
4. **Validate table rewrites.** Copy-and-swap carries a general column retype but
   refuses a table in a publication, which covers every table Realtime publishes.
   Running it on Supabase must preserve data and the surrounding policies, grants,
   and replication setup.
   A successful copy alone is not enough to claim Supabase compatibility

Have a Supabase workflow you want covered? The local fixture below gives you
a place to reproduce a problem or contribute a new case.

## Repeat the database checks

The compose target binds only to localhost and uses disposable test credentials.
Choose an unused port if 55438 is occupied.

```sh
docker compose -p pgsprite-supabase -f compose/supabase.yml up --wait -d
PG_DSN='postgres://postgres:pgsprite_test_only@127.0.0.1:55438/postgres?sslmode=disable' \
  go test -race -count=1 ./pkg/schemadiff ./pkg/diffplan ./pkg/migrate
docker compose -p pgsprite-supabase -f compose/supabase.yml down -v
```

Success prints `ok` for each package. Failures retain the normal Go test
assertion output. This suite uses disposable schemas and roles on the test
server; never point it at a project containing real application data.

## Repeat the service checks

The opt-in Go tests use the real local services and pg-sprite's public library
entry point. They need Go and Docker; no separately built CLI, Python, or Node.
Use the default fixture ports and run one experiment at a time.

```sh
docker compose -p pgsprite-supabase -f compose/supabase.yml --profile services --profile realtime up --wait -d
SUPABASE_SERVICES_TEST=1 go test -race -count=1 -v ./integration/supabase
SUPABASE_SESSION_URL='postgres://postgres.pgsprite:pgsprite_test_only@127.0.0.1:55440/postgres?sslmode=disable' \
SUPABASE_TRANSACTION_URL='postgres://postgres.pgsprite:pgsprite_test_only@127.0.0.1:55441/postgres?sslmode=disable' \
  go test -race -count=1 ./pkg/dbconn -run TestSupavisorSessionBoundary
docker compose -p pgsprite-supabase -f compose/supabase.yml --profile services --profile realtime down -v
```

Expect `PASS` for every test and subtest, followed by `ok` for each package. Without `SUPABASE_SERVICES_TEST=1`, the
service tests skip. The fixed localhost addresses prevent accidentally pointing
these destructive fixtures at a hosted project.

`TestAPIAndPooler` verifies tenant visibility, automatic PostgREST schema-cache
refresh, and native changes through direct and session connections. It requires
the typed `ErrNoSessionAffinity` error for transaction pooling; an unrelated
connection failure cannot satisfy it. `TestSupavisorSessionBoundary` additionally
checks the session endpoint's actual lock and statement timeout values.

Auth must initialize its schema before the JWT test: the database image's
bootstrap `auth.uid()` reads a legacy setting, while the Auth service updates
it to read PostgREST's JSON claims. The fixture runs the real Auth service
instead of replacing that function with a test implementation.

`TestRealtimeDuringNativeChanges` creates an RLS-protected table with 100,000
seed rows and opens subscriptions for two tenants. It checks baseline delivery,
then adds a column and builds an index through the session endpoint while writes
continue. The writer stays active until both changes finish. The test verifies
every committed INSERT/UPDATE event and the new column in subsequent payloads,
plus the table's PostgreSQL identifier (OID), RLS flag, publication membership,
and index validity. A publication defines which tables PostgreSQL exposes to
replication; Realtime uses it to receive these row changes.

The DDL matrix checks PostgreSQL catalogs and actual tenant API responses.
Rewrite refusal tests snapshot columns, data, constraints, indexes, policies,
grants, and publication membership before both entry points run. The continuity
test then inserts rows after each refusal and requires delivery to the original
Realtime subscriptions, with tenant isolation intact.

Each run recreates its disposable table and restarts only the fixture's Realtime
service **before** opening subscriptions. Realtime [caches publication table
identities](https://github.com/supabase/realtime/blob/v2.153.6/lib/extensions/postgres_cdc_rls/subscription_manager.ex);
recreating a table between runs otherwise leaves stale subscription state until
its periodic refresh. Readiness excludes the temporary HTTP server used during
seeding. There are no service restarts or socket reconnections during the schema
changes. This checks delivery of the expected events, not an exactly-once guarantee.
