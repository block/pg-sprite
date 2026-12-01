# Export a declarative baseline with `pull`

`pg-sprite pull` reads every ordinary, non-partition-child table in one live
schema and creates a desired-state SQL file for each table. Use it to put an
existing database under declarative management, then use `diff` to prove that
the exported files describe the same schema.

```sh
pg-sprite pull --url "$PG_DSN" --schema public --out schema
```

`--url` accepts a PostgreSQL URL or key/value DSN and can instead be supplied
as `PGSPRITE_URL`. `--schema` defaults to `public`; `--out` (short form `-o`)
defaults to `schema`. The shared database flags also provide TLS, timeout, and
debug controls; run `pg-sprite pull --help` for the complete list.

## Output and exit status

For a schema containing `accounts` and `events`, the output directory is:

```text
schema/
├── accounts.sql
└── events.sql
```

Each file contains one canonical `CREATE TABLE`, followed by that table's
`CREATE INDEX` statements. Tables with RLS settings or policies also include
[their access rules](declarative-row-security.md#export-and-compare); ordinary tables
get no extra RLS SQL. Export is create-only: `pull` creates the output
directory when necessary but never overwrites a file. Move or delete an old
baseline before refreshing it.
A partitioned parent is exported without its partitions, so its file creates
an empty parent; create and attach the partitions outside pg-sprite.
An invalid index on a plain table, a concurrent build that did not finish, is
left out of its table's file, since the table does not deliver it. The report
names each one under its table's `PULLED` line with the fix for its state:

- an abandoned build: drop it with `DROP INDEX CONCURRENTLY`, or rebuild it
  with `REINDEX INDEX CONCURRENTLY`;
- a build still running: wait for it to finish, then remove the file and pull
  again, since a file without the index would drop it once it is built;
- a build this role cannot see: check `pg_stat_progress_create_index` as a
  role with `pg_read_all_stats`, then wait or drop as above.

An entry pg-sprite's own recovery has set aside (`pgsprite_abandoned_*`) is
left out of the file and the report, since the recovery drops it.

Tables are processed independently rather than fail-fast. The text report has
one `PULLED`, `REFUSED`, or `ERROR` result per table and a final count. A fully
successful export exits 0; one or more model refusals exit 2; an operational
error (including an existing output file, unsafe or case-colliding file names,
a missing schema, or a failed read of the schema's invalid indexes) exits 1. If both refusals and operational errors occur,
the operational error takes precedence. `pull` does not currently have JSON
output.

## Baseline export and zero-diff verification

Start with a destination directory that does not exist yet (`pull` never
overwrites an existing file), export the live schema, and verify every file
against the same database before committing the baseline:

```sh
export PGSPRITE_URL='postgres://user:password@localhost/database?sslmode=disable'
# (with PGSPRITE_CA_CERT or --ca-cert set, drop sslmode=disable: a CA bundle requires TLS)

pg-sprite pull --schema public --out schema

divergent=0
for desired in schema/*.sql; do
  pg-sprite diff --schema public --desired "$desired" --json |
    jq -e '.disposition == "execute" and (.statements | length == 0)' >/dev/null ||
    { echo "$desired does not round-trip"; divergent=1; }
done
test "$divergent" -eq 0
```

The check exits non-zero, and names each offending file, if any exported table
produces a schema change plan — the result of the loop alone would only reflect
the last file, so the loop records every divergence and the final `test` reports
it. Commit the baseline only after the check exits 0:

```sh
git add schema
git commit -m 'Add declarative schema baseline'
```

Run the check against the same database and schema used by `pull`; each desired
file is single-table scoped, while `--schema` tells `diff` where to find that
live table. The per-table `diff` reports are JSON; `pull` itself has no JSON
output yet, so a CI consumer that wants a machine-readable per-table pull result
runs this loop rather than parsing `pull`'s text report.

This is the command-level form of `schemadiff.Render`'s round-trip guarantee:
**introspect → render → parse → diff = zero changes**. `pull` calls
`schemadiff.Introspect` and `schemadiff.Render` for each table, with
`RenderWithRowSecurity` for RLS-bearing tables; each renderer parses
its own output as a desired file, and integration tests materialize that output
and prove that its diff from the source model is empty.

A table carrying an invalid index still round-trips to zero, because `pull`
leaves the entry out. `diff` then names the live entry in an
`invalid-index-undeclared` advisory (`advisories[]` in `diff --json`, a
`warning[invalid-index-undeclared]` line in the text output; see
[plan-report.md](plan-report.md#advisory-kinds-advisorieskind-diff-source-only)),
so the unfinished build stays visible after the baseline is recorded. Clear an
abandoned entry per the [invalid-index runbook](invalid-index-recovery.md), or
wait for a build still running to finish. Declaring the index in the file
afterwards plans its build like any new index.

## Refused table shapes

Export fails closed when the declarative model cannot represent a table
without losing meaning. Current refusals include:

- a partitioned parent with an index, or a primary key, unique, or exclusion
  constraint, whose index is not attached on every partition, or with row
  security (a parent otherwise exports as `CREATE TABLE ... PARTITION BY` with
  its indexes on the whole table; its partitions are not exported);
- either side of classic `INHERITS` relationships;
- either side of a foreign-key relationship;
- policies that read a table unqualified, or read their own table (qualified helpers such as `auth.uid()` and schema-qualified tables such as `public.team_members` are supported);
- unlogged tables;
- two `PRIMARY KEY`, `UNIQUE`, or `EXCLUDE` constraints declared the same way,
  which one `CREATE TABLE` would build as one; and
- a serial whose sequence is declared away from the defaults.

A sequence-backed default that is not an owned `serial` form, such as one on a
sequence several tables share, or on the sequence of a table renamed after it
was created, is exported as the server prints it:
`DEFAULT nextval('orders_old_id_seq'::regclass)`. The file names the live
sequence, so it re-diffs to no change and never creates one.

Extension-owned tables are excluded from enumeration, and so are the copy-and-swap
route's own tables — a stopped run's `_pgsprite_<hash>_new` shadow and a table
`--keep-old` retains as `_pgsprite_<hash>_old` (see
[copy-and-swap.md](copy-and-swap.md)). Storage parameters are
exported as a `WITH (...)` clause on the `CREATE TABLE`. Table/column comments and
non-table objects are outside the declarative model and are not exported; manage
them separately. See the complete
[declarative model boundaries](limitations.md#declarative-model-boundaries)
and [support matrix](capabilities.md#the-declarative-model-desired-files-diff-pull).
