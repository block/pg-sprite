# Use the CLI

Check DDL before it reaches a database, see the exact SQL a change will run,
and apply it without blocking the application. Start with one table; the same
commands manage every table in a schema from reviewed files.

| To do this | Go to |
|---|---|
| Try pg-sprite for the first time | [Install](../README.md#install), then [connect to a database](#connect-to-a-database) |
| Check a DDL file in CI, with no database | [Check DDL before you connect](#check-ddl-before-you-connect) |
| Find out whether pg-sprite supports a change | [Read the support matrix](#read-the-support-matrix) |
| Run an `ALTER TABLE` safely | [Run a schema change](#run-a-schema-change) |
| Change a column's type on a large table | [Rewrite a table online](#rewrite-a-table-online) |
| Keep tables in sync with `CREATE TABLE` files | [Manage tables from schema files](#manage-tables-from-schema-files) |
| Watch a long change while it runs | [Follow a running change](#follow-a-running-change) |
| Call pg-sprite from a script, a pipeline, or an agent | [Use the CLI from scripts and agents](#use-the-cli-from-scripts-and-agents) |
| Use pg-sprite with a Supabase project | [Using pg-sprite with Supabase](supabase.md) |

The examples use the `users` and `orders` tables from the demo tour's
[seed](../demo/seed.sql), on the local database `make db-up` starts
(PostgreSQL 16). Every output block was captured from a real session; long
ones are trimmed where marked. Substitute your own tables and connection.

## Connect to a database

Commands that read or change a database take a connection URL or a
`key=value` DSN, from `--url` or `PGSPRITE_URL`:

```sh
export PGSPRITE_URL='postgres://pgsprite:…@localhost:5432/pgsprite?sslmode=disable'
```

Every session pg-sprite opens runs under a bounded `lock_timeout` (3s) and,
for ordinary statements, a `statement_timeout` (30s); `--lock-timeout` and
`--statement-timeout` change them. `--lock-timeout` is also the `lock_timeout`
of every copy-and-swap step that locks the table, its shadow, or the old table
(the shadow build, the write fence, the copy, the verification, the cutover
attempts, the drop of the old table), and with `--copy-and-swap` must be
shorter than 15s, half those steps' own 30s `statement_timeout`, since the swap
waits for two locks in one statement. `discard`'s shadow drop (of a standing or
a gone table) and fence removal wait for one lock each, so there it must be
shorter than their 30s `statement_timeout`. The two long steps have budgets of their
own, which `--statement-timeout` does not extend: a concurrent index build
(`--index-build-timeout`, 30m) and a `VALIDATE CONSTRAINT`
(`--validate-timeout`, 30m). For TLS, pass a CA bundle with `--ca-cert` (or
`PGSPRITE_CA_CERT`): every host in the URL is then verified against it, with no plaintext fallback.
RDS and Aurora endpoints are verified against an embedded CA bundle without
any flag. For any other host, `sslmode=verify-ca` with no root certificate
verifies the server against the system roots and checks its host name too, as
`verify-full` does. To skip the host name check, name the server's root
certificate with `sslrootcert`.

To refuse any connection that does not negotiate a post-quantum key exchange,
pass `--require-pq-tls` (or `PGSPRITE_REQUIRE_PQ_TLS=true`). Every session
then offers only `X25519MLKEM768` over TLS 1.3. The URL must verify the server
(`sslmode=verify-full` or `verify-ca`, or `--ca-cert`), or the command is
refused before it connects. The server must support the group: PostgreSQL 18
or later with it in `ssl_groups`, built against a TLS library that implements
it. A server that cannot negotiate it refuses the handshake with a TLS alert
(`remote error: tls: handshake failure`), and the command fails with an error
that says post-quantum TLS was required, names `X25519MLKEM768` and
`ssl_groups`, and carries that alert; a library caller matches it with
`errors.Is(err, dbconn.ErrNoPQTLS)`. A certificate that does not verify fails
as a certificate error, not as this one.
Behind a connection pooler or proxy the requirement covers the hop to the
pooler, not the hop from the pooler to PostgreSQL.

The connecting role needs more than `SELECT` for most changes: ownership (or
membership in the owning role) for `ALTER TABLE`, and replication access for a
live table rewrite. [engine-role.md](engine-role.md) lists each grant, and a
refusal names the one that is missing. pg-sprite needs one PostgreSQL session
per connection; [session-affinity.md](session-affinity.md) says which poolers
work.

A `search_path` that lists `pg_catalog` after a user schema has that entry
removed, so the schema no longer shadows the catalog; every other entry is left
as configured. The connection pool holds at least six connections unless the URL
sets `pool_max_conns`: one for each of a copy-and-swap run's four copy workers,
and two more so its catch-up's flushes and its checkpoint saves do not wait
behind the copy. A `pool_max_conns` in the URL is kept as given, and a
copy-and-swap run refuses a pool below six before it creates anything
(`code: pool-too-small`).

Only `migrate` without `--dry-run` ever commits a schema change. Two other
commands write to the database, and neither touches table data: `reap` without
`--dry-run` drops only the engine's orphan replication slots and their
publications, and `discard` drops what a stopped copy-and-swap run left on one
table (its shadow table, write fence or replication slot and publication, and
checkpoint row).

`lint`, `suggest`, `fmt`, and `capabilities` take no connection flags at all,
so they cannot reach a database by accident.

## Check DDL before you connect

### Find blocking statements

Put the statements you plan to run in a file:

```sql
CREATE INDEX orders_user_id_idx ON orders (user_id);
ALTER TABLE orders ADD CONSTRAINT orders_total_positive CHECK (total > 0);
```

Excerpt, the first of two findings:

```console
$ pg-sprite lint changes.sql
/home/dev/shop/changes.sql:1:1:
  CREATE INDEX orders_user_id_idx ON orders (user_id);

warning[blocking-idiom]:
  CREATE INDEX orders_user_id_idx — holds a blocking lock on the table for
  the whole operation — writes (and for some forms reads) wait until it
  finishes

help:
  a safer online form exists — not a semantic equivalent, and running it
  by hand forgoes the engine's execution-time guards:
  1. CREATE INDEX CONCURRENTLY orders_user_id_idx ON orders USING btree (user_id);

note:
  run each statement in its own transaction, never one block; after a
  failed CONCURRENTLY build, check pg_index.indisvalid and rebuild

docs:
  https://github.com/block/pg-sprite/blob/main/docs/postgres-online-ddl-reference.md#safer-idiom

lint:
  /home/dev/shop/changes.sql — 2 findings, 0 errors, 2 warnings
```

`lint` reads only the text, so it runs in any CI job. It exits 2, the refusal
code every command shares, when a file has error-severity findings, the
statements pg-sprite would refuse; warnings alone exit 0, and a clean file
still closes with the `lint:` summary, `<file> — no findings`, or `<file> — no
statements` for a file with none to check. A missing or unparsable file exits 1, so a
gate can tell a refused script from a broken job. Earlier releases exited 1 for error
findings too, so a gate that tests for exit 1 must test for 2, or for any nonzero exit. A desired schema file is not a script: check it with
`lint --desired` (see [Manage tables from schema files](#manage-tables-from-schema-files)). Each code is listed in the [lint report contract](lint-report.md).

### Get the safer form

`suggest` maps each risky statement to the online form pg-sprite would run,
with the caveats of running it yourself. Excerpt, the second suggestion:

```console
$ pg-sprite suggest changes.sql
/home/dev/shop/changes.sql:2:1:
  ALTER TABLE orders ADD CONSTRAINT orders_total_positive CHECK (total > 0);

warning[safer-idiom]:
  ADD CONSTRAINT orders_total_positive — holds a blocking lock on the
  table for the whole operation — writes (and for some forms reads) wait
  until it finishes

help:
  a safer online form exists — not a semantic equivalent, and running it
  by hand forgoes the engine's execution-time guards:
  1. ALTER TABLE orders ADD CONSTRAINT orders_total_positive CHECK (total > 0) NOT VALID;
  2. ALTER TABLE "orders" VALIDATE CONSTRAINT "orders_total_positive";

note:
  caveats: separate-transactions, validation-scan,
  scaffold-constraint-on-failure
```

`suggest` is advisory and exits 0 on any file it can parse. The caveat codes
are explained in the [suggest report contract](suggest-report.md#caveats-caveats).

### Read the support matrix

Excerpt, the first area's opening row and its two column-retype rows:

```console
$ pg-sprite capabilities
column_changes:
  `ADD COLUMN` (no default, a constant default, or a non-volatile default
  such as `now()`)
    ✅ t1 · ga · native_as_is · migrate: yes · diff: yes

  `ALTER COLUMN TYPE`, binary-coercible (proven against live column facts)
    ✅ t1 · ga · native_as_is · migrate: yes · diff: yes

  `ALTER COLUMN TYPE`, general (or with `USING`)
    ✅ t1 · preview · copy_and_swap · migrate: yes · diff: yes
    preview: runs only with migrate --copy-and-swap
```

Each operation is one block under its area: the full name, wrapped, then
its status mark and tier, its maturity (supported rows only), its backend,
and whether `migrate` and the declarative `diff` admit it (`yes` runs,
`ref` is refused today, `n/a` does not apply). `ga` is generally available;
a `preview` row also names the `migrate` flag a run passes to opt in
(`diff` plans the route without opening it). A row that runs only from a
later PostgreSQL major names it on a `needs PostgreSQL` line, as the
`constraints` area's partitioned `NOT VALID` foreign key does:

```text
  `ADD FOREIGN KEY ... NOT VALID` on a **partitioned parent**
    ✅ t1 · ga · native_safer_sequence · migrate: yes · diff: yes
    needs PostgreSQL 18 or later
```

A row that another tool owns names it on an `owner:` line. The full matrix,
with the reason for every row, is [capabilities.md](capabilities.md);
`--json` prints it for automation.

## Run a schema change

### Preview the plan

```console
$ pg-sprite migrate --dry-run --alter "ALTER TABLE users ADD CONSTRAINT users_email_key UNIQUE (email)"
statement 1:
  ALTER TABLE users ADD CONSTRAINT users_email_key UNIQUE (email);

warning[safer-idiom]:
  ADD CONSTRAINT users_email_key — holds a blocking lock on the table for
  the whole operation — writes (and for some forms reads) wait until it
  finishes

note:
  pg-sprite will run a safer online sequence instead:
  1. CREATE UNIQUE INDEX CONCURRENTLY "users_email_key" ON "users" ("email");
  2. ALTER TABLE "users" ADD CONSTRAINT "users_email_key" UNIQUE USING INDEX "users_email_key";

note:
  each step commits on its own — not transactionally equivalent, and the
  sequence must not run inside a transaction block

docs:
  https://github.com/block/pg-sprite/blob/main/docs/postgres-online-ddl-reference.md#safer-idiom

plan:
  public.users (PostgreSQL 16.15) — 1 statement, 2 steps to run, 0 refused

dry-run:
  nothing was executed

apply:
  re-run without --dry-run
```

The dry run reads the live table, so the plan reflects its real size and
shape, and executes nothing. A plan pg-sprite would refuse exits 2, so a
pipeline can gate on the dry run without parsing it. Why the substituted
sequence is safer is worked through in [safer-sequences.md](safer-sequences.md).

### Apply it

```console
$ pg-sprite migrate --alter "ALTER TABLE users ADD CONSTRAINT users_email_key UNIQUE (email)"
executed natively
  table:     public.users
  statement: ALTER TABLE public.users ADD CONSTRAINT users_email_key UNIQUE (email)
  detail:    the submitted form blocks; pg-sprite ran the safer native sequence instead — all 2 steps committed
  executed as:
    1. CREATE UNIQUE INDEX CONCURRENTLY "users_email_key" ON "public"."users" ("email")
    2. ALTER TABLE "public"."users" ADD CONSTRAINT "users_email_key" UNIQUE USING INDEX "users_email_key"
```

Each step commits on its own. If a later step fails, the steps before it stay
committed and the verdict names where it stopped;
[execution-model.md](execution-model.md) says what each partial state means
and how to retry. A failed concurrent index build is covered by the
[invalid-index runbook](invalid-index-recovery.md).

A statement passed to `--alter` may carry `--` and `/* */` comments, such as
a note above one of its subcommands. pg-sprite removes them before it plans
the statement, using the PostgreSQL lexer, and checks that the statement
without them parses to exactly the same tree. The statement then runs as it
would have without the comments. The dry run and the verdict say so: the text
output has a note and a `comments:` line, and the JSON plan and verdict carry
`"comments_removed": true`, and the verdict's `statement` shows it without
the comments. The plan's fingerprint is the one the statement without
comments gets. A desired file is different: `fmt` refuses a file with
comments, because reformatting it would discard them.

### Hold your application's schema lock for the run

An application that serializes its own schema changes on one advisory lock
key, holding it exclusively to change the schema and shared for work a schema
change must not meet, can hand that key to the run with `--run-lock`. pg-sprite
then holds it exclusively on a session of its own for the whole run, so the
exclusion does not depend on a connection the calling tool keeps open:

```console
$ pg-sprite migrate --desired schema/orders.sql --run-lock 0x62757a7a64656c31 --run-lock-wait 2m
```

- The key is one bigint, in decimal or `0x` hexadecimal, taken with the
  single-bigint form `pg_advisory_lock(bigint)` and `pg_advisory_lock_shared(bigint)`
  use. The two-argument `(int4, int4)` form is a separate key space in
  PostgreSQL, so a lock taken that way never conflicts with it.
- The key is taken before anything is planned and released when the run ends,
  with `--alter`, with `--drop-table`, and with every `--desired` file: a
  table, a table with row security, an enum type, a sequence, or a partitions
  file. Each statement is checked against the key before it runs. The key is
  held for one invocation; a schema of several files takes it once per file.
- A held key, exclusive or shared, is retried with backoff for `--run-lock-wait`
  (one minute unless set; `0` makes one attempt). pg-sprite never waits inside
  `pg_advisory_lock`: a backend blocked there holds a snapshot, which a
  `CREATE INDEX CONCURRENTLY` in the same database waits out.
- A key still held when the wait ends refuses the run (exit 2, reason
  `run-lock-held`) and nothing is planned or executed; `run_lock_holders`
  names each holder's `pid`, `application_name`, and `mode` (`exclusive` or
  `shared`). An application that calls pg-sprite must release its own hold on
  the key first: its own session is a holder like any other, so the run waits
  out `--run-lock-wait` and is refused naming the application.
- If the lock's session dies or loses the key while the run holds it, the
  statement in flight is cancelled and the run stops before its next
  statement (exit 1, an `invariant-violation` error saying the run lock was
  lost). Statements that committed before the loss stay committed; run the
  same command again once you know why the session ended.
- `--dry-run` changes nothing, so it takes no lock and accepts the flags, so
  the run's command line with `--dry-run` added still previews it.

### Understand a refusal

When no online form exists, nothing runs:

```console
$ pg-sprite migrate --dry-run --alter "ALTER TABLE orders ADD COLUMN ref text UNIQUE"
statement 1:
  ALTER TABLE orders ADD COLUMN ref text UNIQUE;

error[rewrite-required]:
  refused — blocks as written and no online replacement could be
  constructed; rewrite the change as separate online steps and dry-run
  each one

note[safer-idiom]:
  ADD COLUMN ref — holds a blocking lock on the table for the whole
  operation — writes (and for some forms reads) wait until it finishes

help[add-column-then-constraint]:
  add the plain column first, then build the constraint as a separate,
  named ADD CONSTRAINT with its online pattern
…
warning[row-type-change]:
  column "ref" is added, dropped, or retyped by the plan, which changes
  the table's row type: a session holding a statement it prepared before
  the change that selects * from the table, or selects this column, fails
  until it prepares the statement again (a changed result type fails with
  SQLSTATE 0A000, "cached plan must not change result type") — list
  columns instead of SELECT *, or let the driver prepare again
…
```

The `help` line is the fix: here, add the column, then add the constraint as
its own statement, which runs online. A refusal exits 2 and touches nothing.
Every refusal reason and what to do about it is in
[limitations.md](limitations.md); [refusal-classes.md](refusal-classes.md) is
the machine-readable version.

### Acknowledge a destructive change

A change that discards data runs only when you name its table:

```console
$ pg-sprite migrate --alter "ALTER TABLE orders DROP COLUMN note"
refused (destructive-change)
  table:     public.orders
  class:     by-design
  statement: ALTER TABLE public.orders DROP note
  detail:    the statement discards live data or structure (DROP COLUMN note); pg-sprite runs no destructive statement unless the destructive acknowledgement names its table — review what is lost, then rerun with --allow-destructive public.orders
```

Rerun with `--allow-destructive public.orders`. The value must name the
resolved table exactly, so an acknowledgement copied from another command
cannot apply here. The other acknowledgements work the same way:

- `--force SCHEMA.TABLE` runs the statement as written instead of the safer
  sequence, or past a `rewrite-required` refusal like the one above, still
  under the lock budgets and the table-size guard. It cannot lift a refusal
  where pg-sprite knows of no safe path, or a statement kind it does not
  support.
- `--accept-blocking SCHEMA.TABLE` runs a refused `DROP INDEX` or `REINDEX`
  as written under the lock budgets, and exits 3 rather than 0, since pg-sprite
  does not vouch for it as online. It also needs an explicit
  `--statement-timeout` longer than `--lock-timeout`, and a `DROP INDEX` also
  needs `--allow-destructive` naming the same table:

  ```sh
  pg-sprite migrate --alter 'DROP INDEX public.users_email_idx' \
    --accept-blocking public.users --allow-destructive public.users \
    --lock-timeout 3s --statement-timeout 10m
  ```

  With `--desired` it lifts one refusal only, a reviewed plan's drop of a
  partitioned table's index, and needs `--expect-fingerprint` and
  `--allow-destructive` too, all naming the desired file's table.

  A partitioned table's invalid index, the leftover of a partitioned index
  build that did not finish, needs no `--accept-blocking`: its plain
  `DROP INDEX` with `--allow-destructive` alone runs once no build of it is
  running, and exits 0
  ([runbook](invalid-index-recovery.md#an-unfinished-partitioned-index-build)).

  See [lock-budgeted-passthrough.md](lock-budgeted-passthrough.md).
- `--accept-default-write-window SCHEMA.TABLE` lets an
  `ATTACH PARTITION ... FOR VALUES`, or a bare
  `CREATE TABLE ... PARTITION OF ... FOR VALUES`, run online on a table that
  has a `DEFAULT` partition. To spare the attach a scan of the `DEFAULT` partition, the run
  adds a `CHECK` to it that excludes the new bound, so from then until the
  attach commits, a write the table routes there inside the new bound fails
  with SQLSTATE `23514`. The window lasts as long as that `CHECK`'s validation
  scans the `DEFAULT` partition, up to `--validate-timeout`, and then the
  attach. A plain stop takes the `CHECK` off again; a run killed without that
  chance (SIGKILL, a lost host) leaves it, and the window, until the same
  statement is run again. Name the partitioned table, not the partition being
  attached or created. A `DEFAULT` bound (`ATTACH PARTITION ... DEFAULT`, or
  `CREATE TABLE ... PARTITION OF ... DEFAULT`) opens no window, so the flag
  changes nothing for it: it is still checked against the table and recorded in
  the audit log. With `--dry-run`, the dry run plans the attach as the accepted run
  takes it: the text plan warns of the window
  (`warning[default-write-window]`), and the JSON plan's statement carries
  `accepts_default_write_window: true`, both only when the table has a
  `DEFAULT` partition; without the flag, it ends in the same refusal as the run, exit 2.
  The dry run of an attach also ends in the run's refusal for a table the run
  refuses (missing, neither a plain nor a partitioned table, a partitioned one
  with a foreign table or an unfinished detach below it, or already a child of
  another table)
  and for a bound it cannot prove. It cannot be combined with `--force` or
  `--desired`.

### What the application sees after a column change

Adding, dropping, retyping, or renaming a column changes the table's row
type, and an application session that prepared a statement on the table
before the change can fail after it, even when the change was instant.
PostgreSQL
[analyzes a prepared statement again](https://www.postgresql.org/docs/current/sql-prepare.html#SQL-PREPARE-NOTES)
after a change to a table it uses, and
[refuses to run it](https://github.com/postgres/postgres/blob/91b0627aeb4ce1af2504c63c09ab9a8b81c0f551/src/backend/utils/cache/plancache.c#L861-L868)
when the result type that analysis gives differs from the one it had, with
SQLSTATE `0A000`. MySQL has no equivalent, so a team coming from
[Spirit](https://github.com/block/spirit) will not expect it. Here a psql
session holds a prepared `SELECT *` while pg-sprite adds a column from another
session:

```console
=> PREPARE by_id AS SELECT * FROM users WHERE id = $1;
PREPARE
=> EXECUTE by_id(1);
 id |     email      |  name  | status
----+----------------+--------+--------
  1 | u1@example.com | user 1 | active
(1 row)

$ pg-sprite migrate --alter 'ALTER TABLE users ADD COLUMN note text'
executed natively
  table:     public.users
  statement: ALTER TABLE public.users ADD COLUMN note text
  detail:    committed within budgets (lock 3s, statement 30s): the change was effectively instant

=> EXECUTE by_id(1);
ERROR:  cached plan must not change result type
=> DEALLOCATE by_id;
DEALLOCATE
=> PREPARE by_id AS SELECT * FROM users WHERE id = $1;
PREPARE
=> EXECUTE by_id(1);
 id |     email      |  name  | status | note
----+----------------+--------+--------+------
  1 | u1@example.com | user 1 | active |
(1 row)
```

The error comes back on every run of the statement, inside a transaction too,
where it aborts the transaction, until the session prepares the statement
again. What fails depends on what the statement returns, as observed on
PostgreSQL 16:

| Statement prepared before the change | `ADD COLUMN` | `DROP COLUMN` | `ALTER COLUMN TYPE` | `RENAME COLUMN` |
|---|---|---|---|---|
| `SELECT *`, or `INSERT ... RETURNING *` | fails, `0A000` | fails, `0A000` | fails, `0A000` | fails, `0A000` |
| Returns the changed column, by name or in an expression (`SELECT amount + 1`) | — | fails, `42703` (column does not exist) | fails, `0A000` | fails, `42703` (the old name does not exist) |
| Names the changed column anywhere else (`INSERT INTO t (id, legacy)`, `UPDATE t SET legacy = $1`, a `WHERE`) | — | fails, `42703`, even when prepared again | runs | fails, `42703`, even when prepared again |
| Names only other columns, or returns no rows without naming the column | runs | runs | runs | runs |

A dropped column is a change preparing again does not fix: a statement that
names the column fails with `42703` until the application stops naming it,
so deploy code that no longer reads or writes the column before the plan
drops it. A renamed column fails the same way under its old name, which the
advisory carries as `previous_column`: no rolling deploy can switch every
instance to the new name the moment the rename commits, so prefer adding the
new column and dropping the old one as separate steps, as the rename's
refusal says.

A copy-and-swap retype behaves the same as an in-place one. The swap points
the table's name at the new table, and a prepared statement does not stay on
the old one: PostgreSQL analyzes it again by name, so a statement whose result
type did not change runs against the new table, and one that selects `*` or
the retyped column fails with `0A000`. This holds with `--keep-old` too,
while the old table is still there under its `_pgsprite_<hash>_old` name.

Drivers that prepare statements for you meet this on their own schedule.
What three common ones do, from their documentation and source:

| Driver | When it prepares | What happens after the change |
|---|---|---|
| pgJDBC ([docs](https://jdbc.postgresql.org/documentation/server-prepare/#re-execution-of-failed-statements), [source](https://github.com/pgjdbc/pgjdbc/blob/e1119fd5455ee0c59686f9a88afcfdbb43990fb8/pgjdbc/src/main/java/org/postgresql/jdbc/PgStatement.java#L453)) | From a statement's fifth run on a connection (`prepareThreshold`, default 5) | Outside a transaction it prepares the statement again and reruns it. Inside one, the error has aborted the transaction: with the default `autosave=never` the application gets the error; with `autosave=conservative` the driver sets a savepoint before each statement, rolls back to it, and reruns the statement. `flushCacheOnDdl` does not help, since it reacts only to DDL on the same connection. |
| pgx v5 ([source](https://github.com/jackc/pgx/blob/v5.14.1/rows.go#L198-L206)) | On first use, in the default `QueryExecModeCacheStatement` | The first run on each connection returns the error to the caller, and pgx drops the cached statement, so the next run prepares it again. It does not retry the failed query. |
| Rails Active Record, PostgreSQL adapter ([source](https://github.com/rails/rails/blob/e161052799860af757e4b9f604bc992269187d15/activerecord/lib/active_record/connection_adapters/postgresql/database_statements.rb#L192-L205)) | On first use (`prepared_statements`, on by default) | Outside a transaction it drops the cached statement and retries. Inside one it raises `ActiveRecord::PreparedStatementCacheExpired`, and the application must retry the transaction. |

To avoid the error for an added column, list the columns a statement needs
instead of `SELECT *`, which keeps the column out of its result. For a
retyped column that does not help, since a statement that returns the column
by name fails too. For both, let the driver prepare again: retry the
transaction on the error, or for pgJDBC set `autosave=conservative`.
`prepareThreshold=0` turns off server-side prepared statements in pgJDBC
altogether, at the cost of parsing every statement. For a dropped column,
stop naming it in the application first, as above.

The plan says so before the change runs: `migrate --alter --dry-run`, `diff`,
and `migrate --desired --dry-run` print a `warning[row-type-change]` for each
column the change adds, drops, or retypes, with the advice for that change, and
the JSON report carries it in `advisories` with the column and `change`
(`add`, `drop`, `retype`, or `rename`)
([plan-report.md](plan-report.md#advisory-kinds-advisorieskind)).
An alter dry run warns once per operation that names the column, so a
statement that drops and re-adds a column gets both warnings, and does not
warn about an operation that leaves the live table as it is: an
`ADD COLUMN IF NOT EXISTS` of a column the table has, a `DROP COLUMN IF EXISTS`
of one it lacks, or a retype to the column's own type. A desired-state
plan does not warn about a change it refuses, since that change runs nothing.
`migrate --alter --dry-run` also warns on a `RENAME COLUMN` (`change`
`rename`), naming the column by its new name, though it refuses the rename
itself (`app-breaking-rename`), since every statement that names the old
column breaks. A desired file cannot express a rename: a column under a new
name is a drop of the old one and an add of the new one, and the plan warns
on both.
The warning changes neither the plan, its fingerprint, nor the exit code. A
run without `--dry-run` does not repeat it: its verdict reports what ran.

## Rewrite a table online

Some changes, such as a general column retype, make PostgreSQL rewrite the
whole table under a lock that blocks reads and writes. pg-sprite routes them
to copy-and-swap: it copies the rows into a shadow table while streaming live
writes, verifies the copy, and swaps the tables under a brief lock.

```console
$ pg-sprite migrate --copy-and-swap --free-disk 10GiB --dry-run --alter "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
statement 1:
  ALTER TABLE orders ALTER COLUMN user_id TYPE bigint;

note[type-rewrite]:
  ALTER COLUMN user_id TYPE int8 — the column's new type forces a full
  table rewrite, or a rebuild of every index on the column (every
  partition's, on a partitioned table), under an exclusive lock that blocks
  reads and writes

note:
  pg-sprite will run it as a copy-and-swap: build a shadow table with the
  change applied, copy the rows into it, verify, then swap the two under a
  brief lock

note:
  this dry run ran the route's preflight under this command's flags —
  privileges, the table's shape, logical decoding for a live run, free
  disk — and wrote nothing; the run reads it again before anything
  executes
…
warning[row-type-change]:
  column "user_id" is added, dropped, or retyped by the plan, which
  changes the table's row type: a session holding a statement it prepared
  before the change that selects * from the table, or selects this column,
  fails until it prepares the statement again (a changed result type fails
  with SQLSTATE 0A000, "cached plan must not change result type") — list
  columns instead of SELECT *, or let the driver prepare again

docs:
  https://github.com/block/pg-sprite/blob/main/docs/cli.md#what-the-application-sees-after-a-column-change

copy-and-swap:
  - live: writes to public.orders keep flowing and stream through a
    replication slot, and a run that streams stops once the slot holds
    more than 1.0 GiB of WAL (the --slot-lag-ceiling default)
  - free disk (--free-disk): 10.0 GiB declared, which the preflight found
    covers the space this run still needs, that ceiling included
  - the old table is dropped before the run reports done
…
apply:
  re-run without --dry-run
```

The route is in preview, so the run must open it with `--copy-and-swap`, and
must say how much disk is free so the preflight can check the shadow fits.
Add `--dry-run` to the run's command line to preview that run: the dry run
takes every flag the run takes (`--copy-and-swap`, `--free-disk`,
`--slot-lag-ceiling`, `--keep-old`, `--block-writes`, `--restart`), runs the
route's preflight under them, writes nothing, and ends in the verdict and
exit code the run would give, or in the plan, whose `apply:` line is the same
command without `--dry-run`. Without `--copy-and-swap` the dry run ends in the
run's own `copy-and-swap-refused` verdict, cause `copy-and-swap-not-enabled`;
live on a server without logical decoding, in cause
`copy-and-swap-logical-decoding-unavailable`; with a `--free-disk` the shadow
would not fit, or none, in cause `copy-and-swap-disk-headroom`. Each exits 2,
so a pipeline that gates on the dry run does not pass a change the run
refuses, and keeps one command line for both. The preflight checks the
privileges of the role the dry run connects as, so preview as the role that
runs the change. The dry run does not dial the route's lock session or check
the pool's size; the run does both before its preflight. `--force` and
`--accept-blocking` stay refused with `--dry-run`, which reports the plan
without the override. `migrate --desired --dry-run` takes `--copy-and-swap`,
`--free-disk`, `--slot-lag-ceiling`, `--cutover-attempts`, and `--keep-old` too, and
makes the check the run makes before any planned statement runs: the route's preflight,
once, against the live table, writing nothing. A refusal there ends the dry
run in the run's own whole-plan refusal, exit 2, with every shape cause listed.
The run reads the preflight again when it reaches each copy-and-swap
statement, against the table the statements planned before it leave; the dry
run cannot read that table, so the plan's note on such a statement says the
preflight is checked again at execution time. For a table a copy-and-swap run
is stopped on, the preflight reads the leftover shadow table's size, which
waits up to `--lock-timeout` for a session altering that shadow. Without
`--free-disk`, `migrate --desired --dry-run --copy-and-swap` on a plan that
copies ends in `copy-and-swap-disk-headroom`, exit 2, as the run does, so a
pipeline that gates on the dry run passes it the `--free-disk` the run takes.

```console
$ pg-sprite migrate --copy-and-swap --free-disk 10GiB --alter "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
executed via copy-and-swap
  table:     public.orders
  statement: ALTER TABLE public.orders ALTER COLUMN user_id TYPE bigint
  detail:    verified 5000 rows in 3 chunks; the retained source is dropped
```

Without `--copy-and-swap` the same command is refused with
`copy-and-swap-refused` and nothing runs. A table shape copy-and-swap does not
carry is refused the same way, with every shape the table has listed in one
refusal (`causes` in `--json`), each with the objects behind it and what to do
next; `migrate --desired --json` carries the same `causes` on a plan it refuses
whole for the table's shape. A live run refused for its shape, and a
`migrate --desired` plan refused for it, also list the server settings the run
would be refused for once the shape passes, such as `wal_level`, marked
`"advisory": true`
([copy-and-swap.md](copy-and-swap.md#what-each-run-needs)).
A live run needs `wal_level=logical`;
`--block-writes SCHEMA.TABLE` runs without it by blocking the table's writes
until the swap, and, if the run stops or is killed first, until it is finished
or discarded. A stopped run resumes when you run the same command again, in the
same mode: a run of the other mode, such as the stopped statement run without
`--block-writes` after a run that had it, is refused with cause
`resume-mode-mismatch` and told which flag to add or drop.
`--restart SCHEMA.TABLE` starts it over, and
[`discard SCHEMA.TABLE`](#abandon-a-stopped-copy-and-swap-run) abandons it
without running the change. A run whose table you changed by hand since it
started — a column or an index added, say — cannot resume: its cutover stops
with `cutover-schema-drift`, or running the same command again is refused with
`resume-source-changed` (exit 2), and the detail names the shadow, the slot or
fence, and the checkpoint row the run leaves, and both ways past them:

```console
$ pg-sprite migrate --copy-and-swap --free-disk 10GiB --alter "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
refused (copy-and-swap-refused)
  table:     public.orders
  class:     environmental
  statement: ALTER TABLE public.orders ALTER COLUMN user_id TYPE bigint
  detail:    public.orders changed since this run built its shadow (for example a column or index added by hand); the stopped run cannot resume, and it leaves shadow table public._pgsprite_c74da4a21f58f903_new, replication slot pgsprite_a725d037, which retains WAL on the server until it is dropped, publication pgsprite_a725d037, and the checkpoint row in phase verifying; start over by running the same pg-sprite migrate command with --restart public.orders, or abandon the run without running the change with pg-sprite discard public.orders
```

The swap never queues its lock behind a reader or writer: a transaction that
holds the table through the cutover stops the run
(`code: budget-lock-exceeded`, with `attempts` saying how many ran), with nothing swapped, after about
`--cutover-attempts` (5) times `--lock-timeout` (3s) plus a backoff between
attempts, 20s by default; `--cutover-attempts 2 --lock-timeout 1s` gives way
after 2.5s, and the largest budget allowed, 10 attempts with `--lock-timeout`
just under 15s, waits about 172s, with a `--block-writes` run's writes blocked
throughout ([cutover](copy-and-swap.md#cutover)). A cutover whose lock
requests time out behind a session it does not wait for, such as a `VACUUM`,
stops with the same code and `attempts`. Every other step of the
run that locks the table, the drop of the old table included, gives way after
`--lock-timeout` too, with the same code and no `attempts`
([lock budget](copy-and-swap.md#lock-budget)).
Choosing between live and offline, what a run needs, and how to stop one are
in [copy-and-swap.md](copy-and-swap.md).

`--keep-old` keeps the old table for a rollback window instead of dropping it. The
detail then names it and the statement that drops it once you no longer need it
(`--json` also carries the name as `retained_table`):

```console
$ pg-sprite migrate --copy-and-swap --free-disk 10GiB --keep-old --alter "ALTER TABLE orders ALTER COLUMN user_id TYPE bigint"
executed via copy-and-swap
  table:     public.orders
  statement: ALTER TABLE public.orders ALTER COLUMN user_id TYPE bigint
  detail:    verified 5000 rows in 3 chunks; the retained source is kept as "public"."_pgsprite_c74da4a21f58f903_old"; DROP TABLE "public"."_pgsprite_c74da4a21f58f903_old" removes it with its indexes once it is no longer needed, and a later copy-and-swap of this table is refused until then; the new table was analyzed before the swap, so the planner has its statistics
```

## Manage tables from schema files

Instead of writing `ALTER TABLE`, keep one `CREATE TABLE` file per table and
let pg-sprite work out the statements that make the live table match it.

### Export the live schema

```console
$ pg-sprite pull --out schema
PULLED  contacts -> /home/dev/shop/schema/contacts.sql
PULLED  orders -> /home/dev/shop/schema/orders.sql
PULLED  users -> /home/dev/shop/schema/users.sql
Summary: 3 pulled, 0 refused, 0 errors
```

```sql
CREATE TABLE "orders" (
    "id" bigint GENERATED BY DEFAULT AS IDENTITY NOT NULL,
    "user_id" bigint,
    "total" numeric(10,2),
    "note" text,
    CONSTRAINT "orders_pkey" PRIMARY KEY (id)
);

CREATE INDEX orders_total_idx ON orders USING btree (total);
```

`pull` never overwrites a file, and refuses a table it cannot render
faithfully. A `diff` against a freshly pulled file reports no changes, which
proves the baseline. [pull.md](pull.md) covers the refused shapes. `pull`
writes no file for a copy-and-swap run's own tables, such as the
`_pgsprite_<hash>_old` table `--keep-old` retains.
`pg-sprite fmt schema/orders.sql` prints a hand-edited file in canonical form,
without a database. `pg-sprite lint --desired schema/orders.sql` runs, also
without a database, the file admission `diff` and `migrate --desired` share: a
file it refuses, such as a domain or partitions file, prints the same refusal
verdict and exits 2. Passing it does not mean planning will succeed: `diff`
can still refuse a table shape or a difference from the live table that `lint`
does not inspect.

`pg-sprite lint --source-dir schema` checks a whole schema directory the same
way, still without a database:

```console
$ pg-sprite lint --source-dir schema --exclude seeds
desired file: /srv/app/schema/types/order_status.sql (enum_type)

lint:
  /srv/app/schema/types/order_status.sql — no findings

desired file: /srv/app/schema/tables/public/orders.sql (table)

lint:
  /srv/app/schema/tables/public/orders.sql — no findings

summary:
  2 files: 2 clean, 0 refused, 0 errors
```

- It takes every `*.sql` file under the directory and checks them in the load
  order `diff --desired DIR` uses: enum type files first, then sequence
  files, then table files, then partitions files, then each file pg-sprite
  does not admit. A file it refuses has its refusal as its section. A file
  it cannot read or parse has its error there instead, and counts as an
  error.
- `--exclude GLOB` leaves files out as it does for `diff`. A pattern that
  matches nothing fails the run.
- Two files that declare one object fail the run before any file is
  checked, as they fail `diff`, with an error naming every such file.
- The exit code is the worst file's: 1 when any file failed, else 2 when any
  file was refused, else 0. A directory with no `.sql` file left to check is
  an error.
- `--json` prints one document: `format_version` (`1`), `directory`, `files`
  in load order, and `summary` with the counts `files`, `clean`, `refused`, and
  `errors`. Each `files` entry has `path`, `kind`, `outcome` (`clean`,
  `refused`, or `error`), and either `result`, the document `lint --desired
  --json` prints for that file alone, or `error`.
- It cannot be combined with a file argument or with `--desired`, since it
  already checks each file as a desired file.

### Review the plan for an edited file

Add a column and an index to `schema/orders.sql`:

```sql
    "status" text NOT NULL DEFAULT 'new',
```

```sql
CREATE INDEX orders_user_id_idx ON orders USING btree (user_id);
```

Excerpt:

```console
$ pg-sprite diff --desired schema/orders.sql
statement 1:
  ALTER TABLE public.orders ADD COLUMN status text DEFAULT ('new'::text) NOT NULL;

note[fast-default]:
  ADD COLUMN status — the catalog stores the default (fast default); no
  table scan or rewrite

statement 2:
  CREATE INDEX orders_user_id_idx ON public.orders USING btree (user_id);

warning[safer-idiom]:
  CREATE INDEX orders_user_id_idx — holds a blocking lock on the table for
  the whole operation — writes (and for some forms reads) wait until it
  finishes

note:
  pg-sprite migrate will run a safer online sequence instead:
  1. CREATE INDEX CONCURRENTLY orders_user_id_idx ON public.orders USING btree (user_id);

warning[row-type-change]:
  column "status" is added by the plan, which changes the table's row
  type: a statement a session prepared before the change that returns the
  whole row, such as SELECT * or RETURNING *, fails with SQLSTATE 0A000
  ("cached plan must not change result type") until the session prepares
  it again — list the columns instead of *, or let the driver prepare
  again

docs:
  https://github.com/block/pg-sprite/blob/main/docs/cli.md#what-the-application-sees-after-a-column-change

plan:
  public.orders (PostgreSQL 16.15) — 2 statements, 2 steps to run, 0 refused

fingerprint:
  sha256:6f0c1d52e9b3a7a48d1e5c0b92f4a7d3e8c6b1a09d2f7e4c3b5a8d6e1f0c9b2a

diff:
  nothing was executed

sql:
  re-run with --sql to print the plan as an executable SQL script

apply:
  pg-sprite migrate --schema public --desired schema/orders.sql --expect-fingerprint sha256:6f0c1d52e9b3a7a48d1e5c0b92f4a7d3e8c6b1a09d2f7e4c3b5a8d6e1f0c9b2a
  runs the plan in order, refusing blocking forms and substituting safer
  online sequences, then plans again to confirm nothing is left; the pin
  refuses, executing nothing, a plan that changed since this review
```

`diff` changes nothing: it builds the file in a scratch schema inside a
transaction it always rolls back, and compares that with the live table.
`--sql` prints the plan as a SQL script for review.
[execute-and-introspect.md](execute-and-introspect.md) explains why it asks
PostgreSQL rather than parsing the file itself.

`migrate --desired schema/orders.sql --dry-run` prints the same report, closed
by `dry-run:` instead of `diff:`. The `apply:` line is the command that runs
the reviewed plan, with the file and schema flags you passed. It names the
file by its absolute path, so the line runs from any directory, and quotes
each word for a POSIX shell (sh, bash, zsh). It carries no connection flags,
so pass the ones you used again: `--url` and `--ca-cert`, unless they come
from `PGSPRITE_URL` and `PGSPRITE_CA_CERT`, and `--lock-timeout` and
`--statement-timeout`, which otherwise take their defaults. A plan that
drops something also needs `--allow-destructive`, and one that routes a
statement to copy-and-swap also needs `--copy-and-swap` and `--free-disk`;
the report names those flags rather than adding them to the command. A plan
that does both is refused by every run, so the report ends in that refusal
instead of a command: make the drop alone first, then the other change. A dry
run that already took `--copy-and-swap` and ran the route's preflight ends in
`re-run without --dry-run` instead, since its own command line is the run.

### Check a whole schema directory

Point `diff --desired` at a directory to check every desired file in it in
one run, over one connection pool:

```console
$ pg-sprite diff --desired schema --exclude seeds,schema.sql
desired file: /srv/app/schema/types/order_status.sql (enum_type)

plan:
  enum type public.order_status (PostgreSQL 16.15) — no changes; the live type carries every label the file lists

desired file: /srv/app/schema/tables/public/orders.sql (table)

plan:
  public.orders (PostgreSQL 16.15) — no changes; the live table matches the desired schema

summary:
  2 files: 0 with changes, 2 with no changes, 0 refused, 0 errors
```

- `diff` takes every file under the directory, in subdirectories too, whose
  name ends in `.sql` (lowercase), and prints each file's section, headed by
  its absolute path, in the format a single-file `diff` prints for it (text,
  `--sql`, or `--json`), then a summary line. It leaves out every file and
  directory whose name starts with a dot, such as `.git`. It follows a
  symbolic link to a file, wherever the link points, and does not follow one
  to a directory.
- Each file is checked against the live schema on its own, exactly as a
  single-file `diff` of it would be. A file that names a type or table only
  another file of the directory declares, such as a foreign key into a table
  the database does not have yet, fails or is refused as it would alone.
- Two files that declare one object, such as a copied `orders.sql` left in
  two folders, fail the run before it connects, with an error naming every
  such file. A table, a sequence, and a partition of one name count as one
  object, as they do in PostgreSQL, and so do two partitions files for one
  parent, since each reports the live partitions it does not declare, and
  two extension files for one extension.
- Files run in load order: extension files first, since a table may use a
  type an extension installs, then enum type files, then sequence files,
  then table files, then partitions files, each kind in path order. A file
  pg-sprite does not admit as a desired file, such as a seed file of
  `INSERT`s, has kind `unsupported`, comes last, and has its refusal as its
  section; the other files are still diffed.
- The run reports the files it finds. A table that is live but declared by
  no file, such as one whose file was deleted, is not mentioned; which
  tables a schema keeps is the schema owner's to decide
  ([Deliberately operator-owned](capabilities.md#deliberately-operator-owned)).
- `--exclude GLOB` leaves out each file or directory whose path relative to
  the directory matches the glob (`path.Match` syntax, `/`-separated), so
  `--exclude seeds` leaves out everything under `schema/seeds`. A pattern
  matches the whole relative path, and `*` does not cross `/`: `seeds/` and
  `*/legacy.sql` for `tables/public/legacy.sql` match nothing. A pattern
  that matches nothing fails the run before it connects. Repeat it or
  comma-separate for several. Without it, pass the subdirectory you want
  checked, such as `--desired schema/tables`.
- `--foreign-key-schema` applies to the table files; the extension, enum
  type, sequence, and partitions files beside them, which declare no foreign
  key, are diffed without it.
- The exit code is the worst file's: 1 when any file failed (a read or
  database error, or input that is not SQL), else 2 when any file was
  refused (a refused admission or a plan with a refused statement), else 0,
  with or without changes. A pool that cannot connect stops the run with
  exit 1. A directory with no `.sql` file left to check is an error.
- `--json` prints one document: `format_version` (this document's version,
  `1`), `directory`, `files` in load order, and `summary` with the counts
  `files`, `changes`, `no_changes`, `refused`, and `errors`. Each `files`
  entry has `path`, `kind` (`extension`, `enum_type`, `sequence`, `table`,
  `partitions`, or `unsupported`), `outcome` (`changes`, `no_changes`, `refused`, or
  `error`), and either `result`, the document `diff --json` prints for that
  file alone (a plan report or a refusal verdict), or `error`, the message of
  a file that failed.

Exit 0 means no file failed or was refused, not that the database matches the
directory. To fail a CI job on drift, read the summary:

```sh
pg-sprite diff --desired schema --exclude seeds --json > diff.json
jq -e '.summary.changes == 0' diff.json > /dev/null
```

`migrate --desired` still takes one file.

### Diff two schema directories without a database

To review what changes between two versions of a schema directory, such as
the one on `main` and the one in a pull request, without connecting to a
database that holds either, give `diff` both directories:

```console
$ pg-sprite diff --source-dir main/schema --target-dir schema --scratch-version 16
source directory: /srv/app/main/schema
  loaded into a scratch database, which each plan below reads as the live schema

desired file: /srv/app/schema/types/order_status.sql (enum_type)

statement 1:
  ALTER TYPE public.order_status ADD VALUE 'paid' BEFORE 'shipped';
...

desired file: /srv/app/schema/tables/public/orders.sql (table)

plan:
  public.orders (PostgreSQL 16.15) — no changes; the live table matches the desired schema

source only:
  table audit: no target file declares it, and diff plans no drop.

summary:
  2 files: 1 with changes, 1 with no changes, 0 refused, 0 errors
```

- pg-sprite starts a PostgreSQL server of its own on a free port of
  `127.0.0.1`, plans on it, and stops it when the run ends, removing its
  files. Docker is not needed. `--scratch-version` picks the major version,
  14 to 18. Use the one of the database the files describe, since the plan
  depends on it. Without it the run plans on 18 and says so on stderr.
- The server is a build of the [zonky embedded-postgres-binaries
  project](https://github.com/zonkyio/embedded-postgres-binaries), run
  through the `embedded-postgres` Go module. The first run of each version
  downloads it from Maven Central into `pg-sprite/embedded-postgres` under
  the user cache directory, such as `~/.cache` on Linux and
  `~/Library/Caches` on macOS. pg-sprite pins the SHA-256 of every build it
  runs, for macOS and glibc Linux on amd64 and arm64, and checks the file
  against it on every run, so a build that changed on Maven Central or in
  the cache is never run. On any other platform, pass `--scratch-url`.
- To plan on a server you run instead, such as one with the extensions the
  files use, pass `--scratch-url`, or set `PGSPRITE_SCRATCH_URL`, which
  `diff --desired` ignores. It cannot be combined with `--scratch-version`.
  Its role needs `CREATEDB`.
- Roles belong to the server, not to a database, so a source file whose
  policy names a role needs a `--scratch-url` server where that role exists.
- On that server, pg-sprite creates a database named `pg_sprite_scratch_` and
  a random suffix, loads the schema the `--source-dir` files declare into it,
  diffs every `--target-dir` file against it exactly as `diff --desired DIR`
  diffs against a live database, and drops it when the run ends, also when
  the run fails or is interrupted. It creates nothing else on the server and
  never connects to `--url`, which the run refuses, also from `PGSPRITE_URL`.
- Source files load with `--schema` first on the search path and `public`
  after it, as an apply runs them.
- The scratch tables hold no rows, so an add that PostgreSQL refuses only on
  a table with rows, a `NOT NULL` column with no default, plans as
  metadata-only. When the database the files describe holds rows, pass
  `--assume-tables-hold-rows`, or set `PGSPRITE_ASSUME_TABLES_HOLD_ROWS=1`,
  and the plan treats every table as one that holds rows and refuses the add
  with `not-null-without-default`. It is off by default.
- A source directory with no `.sql` file, or none left after `--exclude`, is
  an empty schema, so the first schema files of a project are planned as new.
- Every source file must be a desired file: one that is not fails the run
  before anything is created, since the plan would not describe the source.
  So do two files of one directory that declare one object. A file whose
  foreign key names a table a later file declares is loaded after it.
- `--exclude` applies to both directories, and each pattern has to match in
  one of them, since a file left out of one version of a schema is often
  absent from the other.
- What only the source declares is listed under `source only:`; `diff` plans
  no drop for it. `--json` lists it as `source_only` and names the source as
  `source_directory`; the rest of the document is the one `diff --desired DIR`
  prints, and the exit code follows the same rule.
- Each plan's fingerprint and `apply:` command are the ones `migrate` checks
  against the database it runs on: when that database's schema is not the
  source's, the plan differs and `migrate --expect-fingerprint` refuses,
  executing nothing.
- `--extension-schema` and `--foreign-key-schema` are refused, since the
  scratch database holds only what the source files declare.

### Keep foreign keys out of the schema

A project that does not use foreign keys can have pg-sprite refuse any plan
that adds one. Pass `--refuse-foreign-keys` to `diff` or `migrate`, or set
`PGSPRITE_REFUSE_FOREIGN_KEYS=1`. It is off by default.

```sh
pg-sprite diff --source-dir main --target-dir pr --refuse-foreign-keys
```

```text
desired file: pr/kids.sql (table)

statement 1:
  CREATE TABLE public.kids (id bigint PRIMARY KEY, parent_id bigint REFERENCES public.parents (id));

error[foreign-key-refused]:
  refused — this run refuses foreign keys (--refuse-foreign-keys), and
  this statement adds one. Remove the foreign key from the desired file

note:
  refusal class: project-rule
```

- An `ALTER TABLE ... ADD FOREIGN KEY`, and the `CREATE TABLE` of a new table
  that declares one, are refused with reason `foreign-key-refused` and class
  `project-rule`. The run exits 2 and executes nothing.
- A key the live table already has is left alone. Keeping it as it is plans
  nothing, and removing it from the file plans its drop as usual.
- Changing a key, or moving it to a new name, plans an added key, so it is
  refused too. A changed key's statement also drops the old one, so a
  `migrate` run without the destructive acknowledgement reports
  `destructive-change` first.
- A new table that the create path refuses for its shape reports that
  refusal, not `foreign-key-refused`, since removing the key would not let it
  run.
- A file with row security is refused whole when it declares a foreign key,
  even one the live table already has.
- In a `--source-dir` run the rule applies to the `--target-dir` files only.
- `migrate --alter` runs the reviewed statement as written, so it cannot be
  combined with the flag.

### Apply the file

```console
$ pg-sprite migrate --schema public --desired schema/orders.sql --expect-fingerprint sha256:6f0c1d52e9b3a7a48d1e5c0b92f4a7d3e8c6b1a09d2f7e4c3b5a8d6e1f0c9b2a
executed natively
  table:     public.orders
  statement: ALTER TABLE public.orders ADD COLUMN status text DEFAULT ('new'::text) NOT NULL
  detail:    committed within budgets (lock 3s, statement 30s): the change was effectively instant
executed natively
  table:     public.orders
  statement: CREATE INDEX orders_user_id_idx ON public.orders USING btree (user_id)
  detail:    the submitted form blocks; pg-sprite ran the safer native sequence instead — its 1 step committed
  executed as:
    1. CREATE INDEX CONCURRENTLY orders_user_id_idx ON public.orders USING btree (user_id)
executed-natively: converged: all 2 planned statements committed and a fresh plan is empty
```

Each planned statement takes the same route `--alter` would give it, and the
run ends by planning again to confirm nothing is left.

- A file that also declares the table's row security policies is covered in
  [declarative-row-security.md](declarative-row-security.md).
- A file can declare one enum type instead of a table. The type must already
  exist; `diff` plans an `ALTER TYPE ... ADD VALUE` for each label the file
  lists that the live type lacks, `BEFORE` the next live label when the file
  inserts it ahead of one, and `migrate --desired` runs them. A file that
  drops, renames, or reorders a live label is refused, since PostgreSQL cannot
  remove or move one.
- A file can instead declare the partitions of one partitioned table: only
  `CREATE TABLE name PARTITION OF parent FOR VALUES ...` statements, with
  unqualified names that resolve in `--schema`, and comments if you like.
  The parent must already exist, so apply the parent's own file first. `diff`
  plans a `create-partition` statement for each declared partition the parent
  lacks, and `migrate --desired` runs each as the online create `--alter`
  gives that statement, so the parent is never locked against reads or
  writes. The plan never drops, detaches, or re-bounds a partition, so a
  partition manager that adds partitions at runtime keeps working: a live
  partition the file does not declare, and a declared one the parent holds
  under another bound (such as a catch-all the manager moved), are printed as
  warnings and change nothing. A missing partition whose bound overlaps a
  live one, a parent with a `DEFAULT` partition, and a file with a `DEFAULT`
  or sub-partitioned partition are refused before anything runs.
- Extension types named without a schema, such as `citext` installed in
  `extensions`, need `--extension-schema extensions`.
- A foreign key into a table in another schema, such as `auth.users`, needs
  `--foreign-key-schema auth`. Without it the file is refused before
  anything is planned.

### Apply a reviewed drop

A plan that drops live structure (a column, a constraint, an index, or a
`NOT NULL`) is refused whole, and nothing runs, until you review it and say so
twice: pin the plan you reviewed, and name the table. Here the file no longer
has the `note` column or the `orders_user_id_idx` index.

```console
$ pg-sprite diff --desired schema/orders.sql
statement 1:
  DROP INDEX public.orders_user_id_idx;

warning[destructive]:
  this change discards live data or structure

note:
  pg-sprite migrate will run a safer online sequence instead:
  1. DROP INDEX CONCURRENTLY public.orders_user_id_idx;

statement 2:
  ALTER TABLE public.orders DROP note;

warning[destructive]:
  this change discards live data or structure

warning[row-type-change]:
  column "note" is dropped by the plan, which changes the table's row
  type: a statement a session prepared before the change that returns the
  whole row fails with SQLSTATE 0A000 ("cached plan must not change result
  type") until the session prepares it again, and one that names the
  column anywhere fails with SQLSTATE 42703 (undefined column) even when
  prepared again — deploy application code that stops naming the column
  before the plan runs

docs:
  https://github.com/block/pg-sprite/blob/main/docs/cli.md#what-the-application-sees-after-a-column-change

plan:
  public.orders (PostgreSQL 16.15) — 2 statements, 2 steps to run, 0 refused

fingerprint:
  sha256:6f50cb50959a807f68554bb5529b93b96c4a770fb5e5e5e62f61e024dbeade4f
```

`migrate --desired` without the flags refuses with `destructive-change` and
prints the two flags to add. Read the plan, then rerun with its fingerprint and
the table:

```console
$ pg-sprite migrate --desired schema/orders.sql \
    --expect-fingerprint sha256:6f50cb50959a807f68554bb5529b93b96c4a770fb5e5e5e62f61e024dbeade4f \
    --allow-destructive public.orders
executed natively
  table:     public.orders
  statement: DROP INDEX public.orders_user_id_idx
  detail:    dropped with DROP INDEX CONCURRENTLY in 0s: public.orders was not locked against reads or writes for the drop
  allowed:   the statement's data loss was acknowledged (allow-destructive)
  executed as:
    1. DROP INDEX CONCURRENTLY public.orders_user_id_idx
executed natively
  table:     public.orders
  statement: ALTER TABLE public.orders DROP note
  detail:    committed within budgets (lock 3s, statement 30s): the change was effectively instant
  allowed:   the statement's data loss was acknowledged (allow-destructive)
executed-natively: converged: all 2 planned statements committed and a fresh plan is empty
```

When another index or key keeps what a dropped index gave the table, the plan
names it under the destructive warning. Here the file replaces the index on
`orders(user_id)` with one on `(user_id, created_at)`, which pg-sprite builds
first:

```console
statement 2:
  DROP INDEX public.orders_user_id_idx;

warning[destructive]:
  this change discards live data or structure

note:
  orders_user_id_created_at_idx answers the same lookups, and is in place
  before this drop runs
```

A dry run checks the pin the same way, so a stale pin is caught before the
run. Here the `note` column was dropped and added back as `varchar(40)` after
the review. The name is the same, the definition is not, so the plan is a
different one:

```console
$ pg-sprite migrate --desired schema/orders.sql --dry-run \
    --expect-fingerprint sha256:6f50cb50959a807f68554bb5529b93b96c4a770fb5e5e5e62f61e024dbeade4f \
    --allow-destructive public.orders
refused (plan-fingerprint-mismatch)
  class:  environmental
  detail: the plan derived at execution time (fingerprint sha256:aba27004d3d8aa2a04b9dfa1141603305833dfdbda03ab9ba2c5a92c45c39a83) is not the pinned plan (fingerprint sha256:6f50cb50959a807f68554bb5529b93b96c4a770fb5e5e5e62f61e024dbeade4f); the live table or the desired schema changed since the plan was reviewed — re-review the new plan
```

- `--allow-destructive` is accepted with `--desired` only together with
  `--expect-fingerprint`; without it the command fails before it connects. The
  run refuses, and executes nothing, when the plan derived at run time has a
  different fingerprint (`plan-fingerprint-mismatch`): the table or the file
  changed since the review, so review the new plan.
- The acknowledgement lifts only the plan's destructive statements. Every
  statement except an index drop still takes the route, preflight, and budgets
  `--alter` would give it. A planned index drop runs as
  `DROP INDEX CONCURRENTLY` under its own gates instead: the pin, the
  acknowledgement, the audit, the verdict, and a re-read of the index's
  definition right before the drop. It skips `--alter`'s size guard, privilege
  preflight, and partition check.
- The fingerprint covers what each drop removes, not only its name, so a column
  dropped and added back with another type, or an index replaced under the same
  name, is a different plan and the run refuses with `plan-fingerprint-mismatch`.
- An index drop never blocks the table. Immediately before each drop, the run
  reads the live object again and refuses, dropping nothing, if it no longer
  matches the plan (`dropped-index-drift`, `dropped-object-drift`). The drop
  of a changed index's old definition also reads the index built to replace
  it and refuses if it is gone, invalid, or rebuilt with another definition
  (`replacement-index-drift`); see
  [execution-model.md](execution-model.md) for these codes and for
  `dropped-index-replaced`.
- A `--allow-destructive` table that is not the resolved table is a usage
  error in a dry run as well, whatever the plan holds, before the pin is
  compared or anything is printed.
- The plan runs in order, and a drop comes before an add. A change that
  replaces a unique constraint or index leaves a window without the old
  guarantee. To add first and drop after, run the add and the drop as two
  `--alter` statements.
- A plan that fails part-way keeps the statements that already committed. Run
  `diff --desired` again to review what is left.
- `--dry-run` prints the fingerprint to pin and executes nothing; with both
  flags it previews the plan the run would execute. Some plans stay refused
  with both flags, such as a drop beside a copy-and-swap statement, or a drop
  of a partitioned table's index, which a run also needs `--accept-blocking`
  for and a dry run cannot carry. For those, the dry run prints the refusal
  the pinned run gives instead of the flags. In `--json` output on a
  destructive plan, `fingerprint` covers the refused plan and cannot be
  pinned: pin `pinnable_fingerprint`, the same value the text output prints
  under `fingerprint:`. A run pinned to the refused plan's fingerprint refuses
  with `plan-fingerprint-mismatch` and cause `pinned-refused-preview`, and its
  detail names the fingerprint to pin instead of saying the table or the file
  changed.
  A dry run compares `--expect-fingerprint` as the run does and refuses with
  `plan-fingerprint-mismatch` on a difference, for a table, a row security
  file, an enum type file, and a non-destructive plan alike.
- A policy a row security file no longer lists is dropped without this
  acknowledgement, and that change takes neither flag. The flags apply to a
  change to the table definition alone
  ([declarative-row-security.md](declarative-row-security.md)). A file that
  declares an enum type takes `--expect-fingerprint` but not
  `--allow-destructive`, since a label cannot be dropped.

### Drop a table whose file was deleted

`migrate --desired` plans one file's table, so deleting a table's file gives it
nothing to plan, and `migrate --alter "DROP TABLE ..."` is refused. Deciding
that a table should go is yours (see
[Deliberately operator-owned](capabilities.md#deliberately-operator-owned)).
Once you have, `migrate --drop-table SCHEMA.TABLE` runs the reviewed drop of
that one table, with the same two acknowledgements as a reviewed desired-state
drop. Here a change deleted `schema/tables/public/old_widgets.sql`. The dry run
prints everything the drop removes, the fingerprint of that definition, and
the command that drops it:

```console
$ pg-sprite migrate --drop-table public.old_widgets --dry-run
statement:
  DROP TABLE public.old_widgets;

warning[destructive]:
  this change drops the table and every row in it; it cannot be undone

definition:
  table old_widgets
  column id: attnum 1: bigint NOT NULL
    with constraint old_widgets_pkey: PRIMARY KEY (id)
  column name: attnum 2: text NOT NULL
    with index old_widgets_name_idx: CREATE INDEX old_widgets_name_idx ON public.old_widgets USING btree (name)
  constraint old_widgets_pkey: PRIMARY KEY (id)
  index old_widgets_name_idx: CREATE INDEX old_widgets_name_idx ON old_widgets USING btree (name)

plan:
  public.old_widgets (PostgreSQL 16.16) — 1 table to drop, refused until the run pins it and names the table

fingerprint:
  sha256:beda6bab6edffd32d3d12ab195e6b1f24fb3e9436979eb52ddb06d33506ffa4a

dry-run:
  nothing was executed

apply:
  pg-sprite migrate --drop-table public.old_widgets --expect-fingerprint sha256:beda6bab6edffd32d3d12ab195e6b1f24fb3e9436979eb52ddb06d33506ffa4a --allow-destructive public.old_widgets
  drops the table only while it still has the definition above, read again
  under its lock; review the definition and back up the rows first
```

The dry run exits 2 until it carries both flags, as a run without them is
refused with `destructive-change` and drops nothing. Review the definition, then
run the command it printed:

```console
$ pg-sprite migrate --drop-table public.old_widgets \
    --expect-fingerprint sha256:beda6bab6edffd32d3d12ab195e6b1f24fb3e9436979eb52ddb06d33506ffa4a \
    --allow-destructive public.old_widgets
executed natively
  table:     public.old_widgets
  statement: DROP TABLE public.old_widgets
  detail:    dropped without CASCADE in one transaction within budgets (lock 3s, statement 30s), after reading the table again under its lock and finding the reviewed definition; its rows are gone
  allowed:   the statement's data loss was acknowledged (allow-destructive)
```

A table that something else depends on is never dropped. The dry run names the
dependents under the code the run fails with:

```console
$ pg-sprite migrate --drop-table public.legacy_orders --dry-run
...
error[dropped-table-has-dependents]:
  view public.order_totals depends on public.legacy_orders, and the drop
  never says CASCADE, so PostgreSQL refuses it; drop or change them first;
  nothing was dropped
...
```

- The fingerprint covers the table's name, its `oid`, and its definition: every
  column, constraint, index, trigger, rule, publication membership, row
  security setting, and policy, and the foreign keys of other tables that
  reference it. Rows are not part of it. A table that changed since the
  review, or was dropped and created again under the name, is refused with
  `plan-fingerprint-mismatch` (exit 2) before its lock is requested.
- The run locks the table (`ACCESS EXCLUSIVE`, under `--lock-timeout`), reads
  it again under the lock, and drops it without `CASCADE` in the same
  transaction, so it drops nothing if the table's definition changed after the
  run's first read (`dropped-object-drift`, exit 1). Before it requests the
  lock, it waits up to 30 seconds outside the lock queue for any session that
  holds the table. `--lock-timeout` does not shorten that wait, so allow for
  both in a CI step's timeout. A session still holding the table after the
  wait, or an exhausted lock budget, is refused
  (`not-native-safe-budget-exceeded`, exit 2).
- These tables are never dropped, whatever the flags. The dry run exits 2 and
  names the code, and the run fails with it (exit 1), dropping nothing:
  `dropped-object-has-descendants` (a partitioned table or an inheritance
  parent, whose drop would take the tables below it),
  `dropped-table-has-parent` (a partition or an inheritance child, whose rows
  the table above it holds), `dropped-table-has-dependents` (a view, another
  table's foreign key, or another object depends on it), and `table-not-found`.
  A role that cannot drop the table is refused with `insufficient-privileges`.
- A table with a stopped copy-and-swap run is refused with
  `copy-and-swap-refused`, cause `copy-and-swap-run-stopped` (exit 2), in the
  dry run and the run: dropping it would strand the run's shadow, write fence,
  and checkpoint row. Discard the stopped run first. The run's own
  `_pgsprite_<hash>_new` shadow or `_pgsprite_<hash>_old` retained source is
  refused the same way while its run's checkpoint row stands; a source
  retained after a finished run can be dropped.
- A table in the engine's own `pgsprite` schema, such as the checkpoint table
  that records every table's copy-and-swap run, is never dropped: it is
  refused with `unsupported-statement`, class `by-design` (exit 2).
- A rerun of a command whose drop committed fails with `table-not-found`
  (exit 1). After a lost response or `commit-outcome-unknown`, check whether
  the table still exists before treating the rerun's failure as a failed drop.
- `--allow-destructive` with `--drop-table` needs `--expect-fingerprint`, and
  one that names another table is a usage error. `--alter`, `--desired`,
  `--force`, `--accept-blocking`, `--restart`, `--block-writes`,
  `--accept-default-write-window`, `--copy-and-swap`, and `--keep-old` cannot be
  combined with it.
- `--dry-run --json` prints the preview: `definition`, `oid`, `fingerprint`,
  `disposition` (`execute` or `refuse`), and on a refusal the `reason` a gate
  refused with or the executor `code` the run fails with, and `dependents`. A
  run prints one verdict, as every `migrate` route does.
- The drop is not undone. Back up the rows first if they may be needed again.
  Before asking for the review, check whether anything still uses the table
  ([table usage evidence](table-usage.md)), and consider renaming it first and
  dropping it only once nothing broke.

In a pipeline, a dry run without both flags exits 2 whenever it prints a
preview, including for a table that can never be dropped, so do not let the
shell stop on that exit; exit 1 means the dry run itself failed. Then read the
preview: a `code` names a table that can never be dropped, and a `reason` other
than `destructive-change` names a refusal the review cannot lift. The preview
gives `schema` and `table` apart; the flags take them joined with a dot:

```sh
set +e
pg-sprite migrate --drop-table public.old_widgets --dry-run --json > preview.json
status=$?
set -e
[ "$status" -eq 2 ] || exit 1
jq -e '(.code // "") == "" and .reason == "destructive-change"' preview.json > /dev/null ||
  { jq -r '(.code // .reason) + ": " + .detail' preview.json; exit 1; }
jq -r '.schema + "." + .table, .fingerprint, .definition' preview.json
```

## Follow a running change

`migrate` prints its verdict on stdout when the change finishes. While it runs,
`--progress` controls a progress line on stderr showing the step, operation,
percent, and ETA:

| `--progress` | What stderr shows |
|---|---|
| `auto` (default) | The line, redrawn in place, only when stderr is a terminal (`TERM=dumb` turns it off) |
| `always` | The line on any stderr; when stderr is not a terminal, such as a log file, a plain line per change of step, operation, or ten-percent mark, and every tenth poll that moves a line with no percent, such as a copy of a table with no row count or a catch-up |
| `never` | No progress line |

`--progress=always` cannot be combined with `--json` or `--dry-run`: the
machine-readable run shows no progress line, and a dry run executes nothing.
stdout carries only the verdict in every mode.

To see what the sessions themselves are doing, open a second terminal against
the same database.

### See which sessions are working

Excerpt, during a copy-and-swap of a 6-million-row `events` table:

```console
$ pg-sprite status
active pg-sprite sessions:
  pid=135 state=active wait=- running_for=00:00:05.470427 query="START_REPLICATION SLOT pgsprite_b32f988b LOGICAL 0/8FEDE448 (proto_version '1', "
  pid=136 state=active wait=- running_for=00:00:00.479193 query="INSERT INTO \"public\".\"_pgsprite_fdf61dc1827319af_new\" (\"id\", \"account_id\", \"payl"
  pid=137 state=active wait=- running_for=00:00:00.389244 query="INSERT INTO \"public\".\"_pgsprite_fdf61dc1827319af_new\" (\"id\", \"account_id\", \"payl"
  pid=128 state=active wait=IO/DataFileWrite running_for=00:00:00.314954 query="INSERT INTO \"public\".\"_pgsprite_fdf61dc1827319af_new\" (\"id\", \"account_id\", \"payl"
```

`status` lists every pg-sprite session on the connected database, from
`pg_stat_activity`, with what each is running and waiting on. Here one session
streams the table's writes from its replication slot while the copy workers
insert into the shadow table. A session on a `Lock` wait event is waiting for
another transaction, for at most its lock budget (`--lock-timeout`) before that
attempt gives up. `status` changes nothing in the database.

### Find stopped copy-and-swap runs

A copy-and-swap run that stops before it finishes, whether killed, cut off,
or refused at its cutover, has no session left, but it still holds its shadow
table, its checkpoint row, and either a replication slot (a live run) or a
write fence (a `--block-writes` run). The slot keeps WAL on the server until
someone acts, and the fence refuses every write to the table until an
operator disables it. `status` lists every run with a checkpoint row in a
non-terminal phase after the sessions:

```console
$ pg-sprite status
no active pg-sprite sessions
copy-and-swap runs with a checkpoint row: 1
  public.orders: stopped in phase copying, last saved 2026-11-28T10:15:02Z
    statement: ALTER TABLE public.orders ALTER COLUMN qty TYPE bigint
    replication slot pgsprite_b32f988b: inactive, wal_status reserved, retaining 523.0 MiB of WAL
    next: re-run the same pg-sprite migrate --copy-and-swap command to resume, or abandon the change with: pg-sprite discard public.orders
```

Each run shows its phase, when it last saved its row, the statement, and what
it holds: the slot with its `wal_status` and the WAL it retains
(`pg_current_wal_lsn()` minus its `restart_lsn`), and the write fence when one
is installed. The resume line adds `--block-writes` when the run blocked the
table's writes, which its checkpoint row records by naming no slot or
publication: `migrate` reads the mode from the row and resumes such a run only
under `--block-writes`, even after its fence was dropped by hand. When that
fence no longer refuses writes, the line says the resume installs it again and
refuses every write to the table until the run finishes. A row neither kind of
run leaves, naming a slot and no publication or the reverse, or naming neither
in phase `catching_up` or `reconciling`, is refused by every resume, so its
line names only the discard. The fence
line says whether the fence refuses the table's writes: a fence trigger
disabled by hand, or enabled for replica sessions only, is still installed (a
discard takes it off) but lets writes through, as the `writes_blocked` of a
`migrate` verdict on the same table reports. For a run stopped in phase
`cutover`, whose swap may have committed and carried the fence to the retained
source, the fence on that copy counts too. A run a session holds the table's
lock for is shown as `running (pid N)` with no next step. A stopped run ends
with its two ways out: run the same statement again, which
[resumes](copy-and-swap.md#stop-resume-and-start-over) it, or [`discard`](#abandon-a-stopped-copy-and-swap-run) it. With nothing to show,
`status` prints `no pg-sprite sessions or stopped runs`, and points at
[`reap --dry-run`](#drop-orphan-slots) for a `pgsprite_` slot no checkpoint row
names, which is not a run but still keeps WAL.

Run `status` against the primary. A run's table lock and its replication slot
live only there, so on a standby every run would look stopped with its slot
gone; `status` on a server in recovery reports the runs as unknown instead.

A database where no copy-and-swap run ever ran has no checkpoint table, and
`status` reports no runs. A role that may not read
`pgsprite.pgsprite_checkpoint`, or a table an older pg-sprite created that no
run of this version has upgraded, makes the runs unknown: `status` says so in
place of the list, never that there are none. A role that may read the table
but has no `USAGE` on one run's schema still gets every run; that run's fence
line reads `write fence: unknown (permission denied on schema X)`, since
whether the fence refuses writes is read by the table's name.

`--json` prints the [status report](#status-report).

#### Status report

`status --json` prints one object, `format_version` 2. A consumer must reject a
version it does not know; the version is bumped whenever a field is added,
removed, or changes meaning. Releases before the report was versioned printed
the session list as a bare top-level array; that list is now the `sessions`
field, so a consumer that decoded the array decodes this object instead.

| Field | Meaning |
|---|---|
| `format_version` | The report's shape, 2 |
| `sessions` | The live pg-sprite sessions on the connected database: `pid`, `state`, `wait_event`, `running_for`, and the first 80 characters of `query` |
| `checkpoint_table` | `present` when the runs were read; `absent` when the database has no checkpoint table, so no run ever saved one; `permission-denied`, `older-engine`, or `standby` (the server is in recovery, so whether a run is going is known only on the primary) when the runs could not be read, and `stopped_runs` is empty without meaning there are none |
| `stopped_runs` | Every copy-and-swap run with a checkpoint row in a non-terminal phase, in table order, with the fields below; a run in progress is included with `running` true |
| `stopped_runs[].table` | The table, as `SCHEMA.TABLE` in the spelling `discard` and `--restart` take |
| `stopped_runs[].statement` | The statement the run carries out, `""` in a row an older pg-sprite wrote |
| `stopped_runs[].phase` | The row's phase: `copying`, `catching_up`, `reconciling`, `verifying`, `cutover`, or a phase a newer pg-sprite wrote |
| `stopped_runs[].updated_at` | When the run last saved its row, RFC 3339 |
| `stopped_runs[].running` | True while a session holds the table's lock, as a run in progress or a discard does |
| `stopped_runs[].running_pid` | That session's backend pid, `0` when `running` is false |
| `stopped_runs[].slot` | The replication slot the row names, `null` for a run that decodes no WAL: `name`; `exists`, false when no logical slot of the name is in this database, so a resume makes a new one and reconciles; `active`; `wal_status`; `retained_bytes`, the WAL it keeps, `null` when it does not exist or has no restart position, as a slot with `wal_status` `lost` does |
| `stopped_runs[].write_fence` | True when the table carries a trigger of the write fence's name, whatever its enablement: what `discard` takes off. It does not say the fence refuses writes; `write_fence_standing` does |
| `stopped_runs[].write_fence_standing` | The `writes_blocked` of a `migrate` verdict on the same table, under the name that pairs it with `write_fence` (`schemachange.WriteFenceStands`). True when the run's write fence refuses application writes: the fence is on the table, enabled `ALWAYS` as the run installed it or for origin sessions, and of the fence's shape. For a row in phase `cutover` the fence on the retained source counts too, so this can be true while `write_fence` is false; the table under the source's name is then the swapped-in one, which takes writes, and the fence refuses writes to the retained source only. `null` when it could not be read, and `write_fence_standing_unknown` then says why. Before version 2 the field was always a boolean |
| `stopped_runs[].write_fence_standing_unknown` | Why `write_fence_standing` is `null`, and `null` when it was read: `permission-denied` when the role has no `USAGE` on the table's schema, which reading the fence by the table's name needs. A later version may add reasons; treat one you do not recognize as unknown too |

`write_fence` is read from the system catalogs, which every role may read, so it is always known. `write_fence_standing` resolves the table by name, which needs `USAGE` on its schema: a role without it gets that run's `write_fence_standing` as `null` with `write_fence_standing_unknown` `permission-denied`, and the rest of the report as usual. A run with no fence trigger on the table, outside phase `cutover`, is known not to refuse writes from `write_fence` alone, so it reports `false` without that read. Any other fence state `status` cannot read fails the command with no report, so `false` in `write_fence` or `write_fence_standing` always means the fence was read and found absent or not refusing writes. Treat `null` as "writes may or may not be refused", never as `false`; `write_fence` still says whether a fence trigger is on the table. For a `cutover` row with `null` and `write_fence` false, the fence may stand on the retained source. The text report's resume line does not depend on either field: it names `--block-writes` from the run's checkpoint row, as `migrate` does.

Both lists are always arrays, never `null`.

### Watch a concurrent index build

PostgreSQL reports a concurrent build's own progress. Filter its view to
pg-sprite's sessions:

```sql
SELECT p.pid, p.phase, p.blocks_done, p.blocks_total, p.tuples_done, p.tuples_total
FROM pg_stat_progress_create_index p
JOIN pg_stat_activity a USING (pid)
WHERE a.application_name = 'pg-sprite';
```

Two readings of the same build of `events_account_id_idx`:

```console
 pid |                 phase                  | blocks_done | blocks_total | tuples_done | tuples_total
-----+----------------------------------------+-------------+--------------+-------------+--------------
  96 | building index: loading tuples in tree |             |              |     2912419 |      6000000

 pid |              phase               | blocks_done | blocks_total | tuples_done | tuples_total
-----+----------------------------------+-------------+--------------+-------------+--------------
 117 | index validation: scanning index |       71942 |        77187 |           0 |            0
```

Each phase counts either blocks or tuples, so read the pair the phase is
filling. A build passes through several phases, the last of them waiting for
older transactions to finish; the
[PostgreSQL documentation](https://www.postgresql.org/docs/current/progress-reporting.html#CREATE-INDEX-PROGRESS-REPORTING)
lists them.

### Check how far a live copy-and-swap is behind

A live run holds a replication slot, and the slot keeps every byte of WAL the
run has not yet confirmed. How far it is behind is the number to watch:

```sql
SELECT slot_name,
       active,
       pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), confirmed_flush_lsn)) AS behind
FROM pg_replication_slots
WHERE slot_name LIKE 'pgsprite_%';
```

```console
     slot_name     | active | behind
-------------------+--------+--------
 pgsprite_b32f988b | t      | 50 MB
```

`behind` grows while the copy runs and shrinks as the run catches up, before
it verifies and swaps. A slot with `active` false belongs to a stopped run: it
keeps WAL on the server until you resume the run or start it over, as
[copy-and-swap.md](copy-and-swap.md#stop-resume-and-start-over) describes.

When the slot holds more WAL than `--slot-lag-ceiling`, the run stops (exit 1,
`failed (slot-lag-exceeded)`) and keeps the slot and its progress. The detail's
first line names the slot, the WAL it holds, and the ceiling; the next gives the
command that resumes it, with a suggested ceiling:

```console
  detail:    stopped: slot pgsprite_9f3b2c71 holds 238.7 MiB of WAL, over the 64 MiB slot-lag ceiling; the checkpoint row and the slot stay.
             Rerun the same statement with --slot-lag-ceiling 512MiB to resume, or run pg-sprite discard public.c200 to drop the run and free the WAL.
```

The suggestion is twice the WAL the slot retained, never below twice the
ceiling, rounded up to a power of two. With `--json` the verdict's `slot_lag`
object carries `slot`, `retained_bytes`, `unconfirmed_bytes`, `ceiling_bytes`,
`suggested_ceiling_bytes`, and `resumable`, so a script resumes without reading
the detail. stderr gets one line pointing at the verdict. The full example is
in [cli-output-examples.md](cli-output-examples.md), and what each cause means
is in [replication-slots.md](replication-slots.md#the-slot-lag-ceiling).

### Drop orphan slots

A slot no checkpoint row in a non-terminal phase names is an orphan: a run
that ended before its row landed, or one whose cleanup did not finish. It
keeps WAL like any other slot. `reap` drops the orphans of the connected
database, publications included; `--dry-run` shows what it would drop first:

```console
$ pg-sprite reap --dry-run
would drop (orphans, with any publication of the engine's shape): 1
  pgsprite_deadbeef
live (kept: a checkpoint row in a non-terminal phase names it): 1
  pgsprite_cafebabe  run on public.orders; pg-sprite status shows whether it is running, and a stopped run resumes with the same migrate command or lets the slot go with: pg-sprite discard public.orders
active (kept: a process holds it): 0
foreign (kept: wears the pgsprite_ prefix without the engine's name shape or output plugin): 1
  pgsprite_backup
dry run: nothing was dropped
```

A live slot belongs to a stopped or running copy-and-swap run, which `reap`
names beside it. [`status`](#find-stopped-copy-and-swap-runs) shows whether
that run is running, how much WAL the slot retains, and, for a run past its
swap, that only the same statement finishes it. A stopped run is resumed by
running the same statement again, or its slot is let go with the
[`discard`](#abandon-a-stopped-copy-and-swap-run) `reap` prints, which drops
the run's shadow and checkpoint row with it; a discard of a running run is
refused on the table's lock. If `reap` cannot read which runs own the live
slots, it lists them without their tables, says so on stderr, and exits as the
pass did.

A slot a live row names, a slot a process holds, and a `pgsprite_` slot the
engine did not make (another name shape, or an output plugin other than
`pgoutput`) are kept; slots of other databases are never read. The pass is
safe while a schema change runs: it reads each orphan's row again right
before the drop, under the lock a run takes to claim its slot. A dry run that
would drop opens one replication connection, as each drop does, so a role
without the `REPLICATION` attribute or a URL that cannot open one fails the
dry run with exit 1, after the report.

The slot is dropped before its publication, so a slot whose same-named
publication `reap` will not drop (one that is not the single-table
publication pg-sprite makes, such as a `FOR ALL TABLES` one) is gone: the
pass stops there, lists it last under `dropped`, as `failed`, and under
`publication left` (`publication_left` in JSON), exits 1, and the error
says why the publication of that name was left in place for you to look
at. That includes a publication of pg-sprite's settings that publishes no
table: `DROP TABLE` leaves a run's publication so, but so does emptying it
by hand, and `reap` cannot tell the two apart. When the table was dropped,
[`pg-sprite discard SCHEMA.TABLE`](#abandon-a-stopped-copy-and-swap-run)
of that table drops the publication.

A drop is reported only once the catalog no longer shows the slot. When
the replication connection a drop ran on fails to close after the server
ran the drop, `reap` reads the catalog on its ordinary connection: a slot
no longer there is dropped like any other, its publication with it, and
the pass goes on, writing the close's failure to stderr as a warning; a
slot of the name still there stops the pass at it, publication kept. The
close's failure leaves nothing to clean up, so it does not change the exit
code, and the `--json` report lists the slot in `dropped` with no mark of
it: a script that alerts on a failed close reads stderr.

A database without the checkpoint table has no row that can show a slot is
an orphan, so `reap` examines no slot there, drops nothing, and exits 0. A
`pgsprite_` slot in such a database still keeps WAL; check
`pg_replication_slots` for one.

`--json` prints the [reap report](#reap-report).

#### Reap report

`reap --json` prints one object, `format_version` 3. A consumer must reject a
version it does not know; the version is bumped whenever a field is added,
removed, or changes meaning.

| Field | Meaning |
|---|---|
| `format_version` | The report's shape, 3 |
| `dry_run` | True for `--dry-run` |
| `checkpoint_table_exists` | False when the database has no checkpoint table: no slot was examined and every list is empty |
| `stopped` | True when the pass failed at a slot; the lists hold what was sorted before it, and the command exits 1 |
| `failed` | The slot the pass stopped at, `""` when it did not stop. A slot the drop reports gone with its publication left is also the last entry of `dropped` and the entry of `publication_left`. Any other `failed` slot may already be gone only when the drop's outcome never reached `reap`: the server's reply to the drop was lost, or both catalog reads that confirm it failed. A drop whose replication connection fails to close after the server ran it is judged by the catalog: a slot the catalog no longer shows is in `dropped`, with its publication dropped, and the close's failure is a warning on stderr |
| `dropped` | Orphans the run dropped, publications included except for a slot in `publication_left`; empty in a dry run |
| `publication_left` | The slot of `dropped` whose same-named publication the drop refused or failed to drop, left in place; at most the `failed` slot, empty in a dry run |
| `would_drop` | Orphans a real run would drop now; empty in a real run |
| `live` | Kept: a checkpoint row in a non-terminal phase names each |
| `live_runs` | For each slot of `live`, `slot` and the `table` whose run owns it, as `discard` takes it; read after the pass, so a slot whose row finished in between is left out |
| `active` | Kept: a process holds each |
| `foreign` | Kept: wears the `pgsprite_` prefix without the engine's name shape or output plugin |

Every list is always an array, never `null`. stdout is empty, with exit 1,
only when the pass failed before it reached any slot, such as a connection
or catalog read failure.

### Abandon a stopped copy-and-swap run

A stopped copy-and-swap run keeps its shadow table, its hold on the table (the
write fence of an offline run, or the replication slot and publication of a
live one, which keeps WAL), and its checkpoint row until you resume it or
start it over. When you decide not to make the change at all, or the volume
is filling and you cannot run it now, `discard` drops all of it without
running the change:

```console
$ pg-sprite discard public.orders
discarded the stopped copy-and-swap run on public.orders; its change was not run
  dropped shadow table public._pgsprite_c74da4a21f58f903_new
  dropped replication slot pgsprite_a725d037
  dropped publication pgsprite_a725d037
  deleted the checkpoint row (phase catching_up)
```

Name the table exactly as `--restart` does: schema-qualified, an unquoted
name in lower case. The table keeps its shape and its rows; an offline run's
table takes writes again. `discard` drops in the order a restart does (the
shadow, then the fence or the slot, then the row), so a discard that fails
partway leaves a row that still records what stands; it prints what it
dropped, exits 1, and a second `discard` finishes the job. One stop names a
leftover it could not drop: when no replication slot of the run's name
remains but the publication of that name was not dropped, the report names
it under `publication_left`. A second `discard` drops it if the first
failed for a passing reason. A publication that is not of the engine's shape
(it publishes other tables, say) is one `discard` never drops: a discard
that finds one before it drops anything is refused with
`resume-publication-foreign`, names it under `publication_refused`, and drops
nothing, and one altered after that
reading is the `publication_left` stop. Either way, check that nothing uses
it, drop it by hand with `DROP PUBLICATION`, and run `discard` again. A
table dropped and made again under its name after a live run stopped leaves
the run's publication publishing no table; `discard` takes it with the slot
when the run's own source, by the OID its checkpoint row records, no longer
exists, and says so with `source_replaced`. A run whose source was dropped
and made again has its shadow dropped like any other, and it may hold the
only copy of the old table's rows, so rename it first to keep them. Dropping a live
run's slot waits for a server process still holding it, such as the stream
of a run whose host died, which the server ends after `wal_sender_timeout`,
or, where that is `0`, only once the connection is found dead, which can take
hours; the whole discard gives up after five minutes, and a holder still
connected then is ended as
[Free the WAL](replication-slots.md#free-the-wal-resume-drop-the-slot-or-start-over) says.

Dropping the shadow and taking the fence off each take an `ACCESS EXCLUSIVE`
lock. `--lock-timeout` (3s) bounds each request, the shadow drop of a run whose table
is gone included, and must be shorter than the drops' 30s `statement_timeout`.
It is the same flag as a copy-and-swap run's
([lock budget](copy-and-swap.md#lock-budget)). Taking the fence off locks the
table itself, so, as the run's cutover does, the discard first waits outside
the lock queue, for up to `--lock-timeout`, while a reader or writer holds the
table, and requests the lock only once it has gone: the application's queries
do not queue behind a request waiting on a reader the wait saw, and a larger
`--lock-timeout` only lets the discard wait longer for it. The discard prints
nothing while it waits, so it can pause for up to `--lock-timeout` before it
reports. The wait does not cover a session holding a stronger lock, such as a
`VACUUM` or a concurrent index build, or a reader that arrives after its last
look: the fence's lock request then waits behind that session for up to
`--lock-timeout` and the discard stops on the server's lock-timeout error
(SQLSTATE `55P03`), the fence and the row standing. A reader or writer that
outlasts the wait stops the discard before the lock is requested, with the
fence and the row still standing, and the session named in `detail`. Every
such stop has `cause` `budget-lock-exceeded`, the code `migrate` reports for
a lock wait that ran out, and a library caller reads the same code through
`executor.OutcomeCode`: `stopped` with exit 1 when the discard dropped the
shadow before it, and `refused` with exit 2 when it had dropped nothing. The
first stop at the fence drops the shadow before it waits; a second one,
while the same reader still holds the table, finds no shadow, drops nothing,
and is refused. Dropping the shadow locks only the shadow, which no
application reads, so it requests its lock at once; a session still reading
the shadow past the budget stops the discard before anything was dropped,
so it is refused the same way. Either way, run `discard` again once the long
reader has finished.

It is refused, with exit 2 and nothing dropped, when:

- a run on the table is in progress (`table-lock-held`: the refusal's cause
  here, and the code on the failed verdict `migrate` reports when another
  session holds the table's lock): stop it with Ctrl-C or `SIGTERM` first;
- the connection logs in as one role and runs as another (the `role`
  connection parameter, or `SET ROLE`) that cannot read when its own session
  started, so the table lock cannot identify its session
  (`table-lock-unconfirmed`: the refusal's cause here, and the code on the
  failed verdict `migrate` reports for the same stop): connect as that role
  directly, or grant it `pg_read_all_stats`, which also lets it read every
  session's query text and statistics across the cluster, and run `discard`
  again;
- a session held the shadow or the table past `--lock-timeout` before
  anything was dropped (`budget-lock-exceeded`), as above: run `discard`
  again once it has finished;
- the run's swap already committed (`restart-swap-committed`): the change is
  live, so run the same `migrate` command again to finish it;
- the change completed (`resume-row-terminal`);
- the checkpoint row names a slot other than the table's own
  (`resume-row-mismatch`);
- the role lacks the copy-and-swap grants (`insufficient-privileges`),
  including replication access when the run holds a slot, or the table's
  owner lacks `USAGE` on the table's schema when a shadow stands, since the
  shadow is dropped as the owner: the `detail` names the grant that gives
  it, so grant it, or connect as the role that ran the change, and run
  `discard` again;
- the table no longer has a shape copy-and-swap takes (the preflight's own
  cause), such as a user trigger, a foreign key, or a dependent view added
  since the run stopped: `discard` proves the table's shape as a run does,
  so it cannot discard this run. Remove the run by hand instead, as the
  [integration guide](schemabot-integration.md#stopping-resuming-and-starting-over)
  describes under "Discarding without running the change": delete the
  table's checkpoint row, drop the shadow and any write fence, and then
  `reap` drops the slot no row names, or drop it by hand as
  [replication-slots.md](replication-slots.md#free-the-wal-resume-drop-the-slot-or-start-over)
  shows.

With no checkpoint row, `discard` still drops a shadow table, a write fence,
and a slot and publication under the table's derived names, the slot only as
`reap` would drop it: a slot another table's run owns (`resume-slot-foreign`)
and a slot a process holds (`slot-active`) are left. Both are judged before
anything is dropped, so such a discard is `refused` with exit 2 and the
shadow and the fence still stand. A run's row or holder that appears between
that check and the slot's drop is caught at the drop, after the shadow and
the fence are gone: the outcome is then `stopped` with that cause and exit 1.

A table dropped after its run stopped (`DROP TABLE ... CASCADE` takes an
offline run's write fence with it, but leaves the shadow, a live run's slot
and publication, and the checkpoint row) is discarded the same way, found by
its name: the shadow's name, the slot's name, and the row all derive from
the schema and table names. With the table gone there is no shape to prove:

- **Grants.** The role needs replication access when the run holds a slot,
  membership in the role the checkpoint row records as the shadow's owner
  (the shadow is dropped as that role), and ownership of the run's
  publication, which it has when it ran the change. A role that is not a
  member fails before anything is dropped, with exit 1 and no report; a
  publication it may not drop is the `publication_left` stop above.
- **The shadow may be the last copy.** For a row from `copying` to
  `verifying`, the shadow holds the rows the run copied, and with the table
  gone it may be the only copy left. `discard` cannot tell a table dropped
  on purpose from one dropped by mistake. If the drop was a mistake, rename
  the shadow to a name pg-sprite does not own before you run `discard`;
  the discard then finds no shadow to drop.
- **What is dropped.** The shadow, when it is the table the run built as the
  checkpoint row records it; then the slot and the publication, which
  `DROP TABLE` leaves publishing no table. This discard and the discard of
  a table dropped and made again under its name (`source_replaced` above)
  are the drops that take such a publication as pg-sprite's, since only
  they have proven the run's table gone; this one also clears one `reap`
  left. The report never names a write fence.
- **Refused, with exit 2 and nothing dropped:**
  - a relation of another kind under the table's name, such as a view
    (`relation-exists`): it is yours to rename or drop first. A table made
    under the name after `discard` proved it gone is met under the table's
    lock before anything is dropped, and `discard` proves the name once
    more and discards that table under its shape proof, as it discards a
    table dropped after it proved the shape as one since dropped; only a
    second such change within the same `discard` is refused this way (or,
    for a table dropped or replaced again, as `cutover-relation-replaced`),
    so run `discard` again. A table made under the name in the moment
    between `discard` looking the name up and proving it gone is refused
    this way too, with nothing dropped; run `discard` again;
  - the run's table renamed or moved to another schema rather than dropped
    (`resume-source-changed`): the table, and an offline run's write fence
    on it, still exist, so rename it back and run `discard` again;
  - a relation under the shadow's name that is not the table the run built
    (`shadow-foreign-relation`), or one with no checkpoint row at all
    (`shadow-unrecorded`): drop it by hand once you know it is not wanted;
  - a row in `cutover` (`cutover-outcome-ambiguous`): whether its swap
    committed is read from the table under the source's name, and there is
    none, so neither the shadow, a retained `_old` table, nor the row can be
    proven the run's to drop. An `_old` table next to a `cutover` row is the
    table as it was before the change, and when the swap committed it is
    the only copy of the rows left: keep it. Read the catalog to decide
    what to keep before removing anything by hand.
- **No report, exit 1.** A name no table bears and no run left anything
  under fails as no table, so a mistyped name is not reported as nothing to
  discard.

A discard that dropped everything it found and then failed to release the
table's lock reports its outcome as usual, with the release's error in
`detail`, and exits 0: nothing is left to discard, and the server frees the
lock when it ends the lock's session.

A table with no stopped run and nothing under its run's names reports
`nothing to discard` and exits 0. `discard` creates the checkpoint table if
the database lacks it, as a copy-and-swap run does. It has no `--dry-run`:
what it would drop depends on reads it makes under the table's lock, and the
report names everything it dropped. `--json` prints the
[discard report](#discard-report).

#### Discard report

`discard --json` prints one object, `format_version` 2. A consumer must reject
a version it does not know; the version is bumped whenever a field is added,
removed, or changes meaning.

| Field | Meaning |
|---|---|
| `format_version` | The report's shape, 2 |
| `table` | The table as given |
| `outcome` | `discarded`, `nothing-to-discard`, `refused` (exit 2, nothing dropped), or `stopped` (exit 1, the fields below name what was dropped before the failure) |
| `cause` | The refusal cause of a `refused` or `stopped` discard; `""` otherwise, and for a stop that was not a refusal. A stop on a lock wait that ran out carries `budget-lock-exceeded` whether it is `refused` or `stopped`: run `discard` again once the holding session has finished. Otherwise it is one of the causes the command names, `table-lock-held`, `table-lock-unconfirmed`, `slot-active`, `relation-exists`, and `insufficient-privileges`; a copy-and-swap shape cause from the preflight ([`CopySwapRefusalCause`](refusal-classes.md#copy-and-swap-refused-keyed-on-copyswaprefusalcause)); or a shadow operation cause from the engine ([`RefusalCause`](refusal-classes.md#shadow-operation-refusals-keyed-on-refusalcause)), of which a discard meets `restart-swap-committed`, `resume-row-terminal`, `resume-row-mismatch`, and `resume-slot-foreign` as above, `resume-publication-foreign` when the publication of the run's slot name is in a shape the slot's drop would refuse (nothing is dropped; drop the publication by hand, then run `discard` again), and, for a table dropped after its run stopped, `cutover-outcome-ambiguous`, `resume-source-changed`, and `shadow-unrecorded`; `cutover-relation-replaced` when the table was dropped or replaced after the discard proved it, and again after it proved it once more; `shadow-foreign-relation` and `shadow-owner-mismatch` when a relation under the shadow's name, or the table itself, is not the one the engine's run made or proved; and `shadow-lock-lost`, `shadow-lock-held-elsewhere`, and `shadow-lock-unconfirmed` when the table's lock is lost or cannot be confirmed mid-discard. A script that meets a cause it does not know treats it as a refusal to read by hand |
| `detail` | The error behind a `refused` or `stopped` discard, or the table lock's release error after a discard that completed; `""` otherwise |
| `row_phase` | The phase of the checkpoint row deleted, `""` when none was |
| `shadow` | The shadow table dropped, in the table's schema, `""` when none was |
| `slot` | The replication slot dropped, `""` when none was |
| `publication` | The publication dropped, `""` when none was |
| `write_fence` | True when the write fence was taken off the table |
| `publication_left` | On a `stopped` discard, the publication left in place after no replication slot of its name remained (the slot is gone, whether this discard dropped it or it was gone already); `""` otherwise |
| `publication_refused` | On a `refused` discard whose cause is `resume-publication-foreign`, the publication it would not drop, for `DROP PUBLICATION` by hand before running `discard` again; `""` otherwise |
| `source_replaced` | True when the stopped live run's source had been dropped and a table made under its name: no relation bears the source OID its checkpoint row records, so the publication the source's drop emptied is taken with the slot. The shadow this discard drops may have held the only copy of the old table's rows; false otherwise |

stdout is empty, with exit 1, when the command failed before it dropped
anything and was not refused:

- the connection or a catalog read failed;
- the name is not schema-qualified, or names a table at more than one of
  its dots;
- no table bears the name and no stopped run left anything under it;
- for a table dropped after its run stopped, the role is not a member of
  the role the checkpoint row records as the shadow's owner.

A program that embeds pg-sprite as a Go library can poll a run's phase, step,
and row, checksum, and catch-up counters directly; that snapshot is the
[progress report contract](progress-report.md).

## Use the CLI from scripts and agents

`migrate`, `diff`, `status`, `reap`, `discard`, `lint`, `suggest`, and
`capabilities` take `--json`. stdout carries only the report; diagnostics go to stderr, and
`--debug` adds statement-level tracing there.

```console
$ pg-sprite migrate --dry-run --json --alter "ALTER TABLE orders ADD COLUMN ref text UNIQUE" > plan.json; echo $?
2
$ jq -c '{format_version, table, disposition}' plan.json
{"format_version": 65,"table":"orders","disposition":"rewrite-required"}
```

The exit code answers the question a pipeline asks first, without parsing
anything:

| Exit | Meaning |
|---|---|
| 0 | Ran through an online-safe path, or a dry run, `diff`, or `pull` found nothing to refuse |
| 1 | Failed, or a usage or connection error; a safer sequence that stopped partway keeps its committed steps |
| 2 | Refused; nothing committed, except a `migrate --desired` plan refused partway, which keeps the statements before the refused one (their verdicts are in `verdicts`); plan again before retrying |
| 3 | Committed under `--accept-blocking`, without the online guarantee |

The full rules, including the one case where a commit's outcome is unknown,
are in the README's [exit codes](../README.md#exit-codes). Gate on non-zero.
Branch on the typed `reason`, `class`, and `code` fields, never on the text.
Exit 2 is not always final: a `discard` stopped by a lock wait that ran out
before it dropped anything exits 2 with `cause` `budget-lock-exceeded`, and
runs again once the holding session has finished, so a wrapper that retries
reads the `cause` rather than giving up on the exit code.
Each JSON shape is versioned:

- [plan-report.md](plan-report.md) for `migrate --dry-run` and `diff`
- [lint-report.md](lint-report.md) and [suggest-report.md](suggest-report.md)
- [capabilities-contract.md](capabilities-contract.md) for `capabilities`
- [Status report](#status-report) above for `status`
- [Reap report](#reap-report) above for `reap`
- [Discard report](#discard-report) above for `discard`

stderr is for the operator, not the script. A refusal prints its verdict and
no error line. A failure prints its verdict, or a stopped `discard` its report,
and one error line. When the printed detail already holds the error, that line
names the table and the outcome and points at stdout, such as
`pg-sprite: error: the schema change on public.orders failed (data-fault); the verdict on stdout says what happened and what to do next`;
when the detail leaves the error out, the line carries the full error. An
error before any verdict, such as a bad flag or an unreachable database,
prints only its full error line.

[cli-output-examples.md](cli-output-examples.md) has one captured example of
every output, and an orchestrator that embeds the engine as a Go library should
start at [schemabot-integration.md](schemabot-integration.md).
