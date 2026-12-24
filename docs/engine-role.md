# The engine role: what access schema changes actually need

This is the provisioning contract for the PostgreSQL role pg-sprite connects as — the
**engine role**. It answers one question precisely: *what is the minimum access a database
user needs to run schema changes against tables it does not own?* Every requirement here is
mechanically checkable, and the engine's preflight refuses with the exact missing `GRANT`
rather than failing mid-change, except the database identity read below, which no default
server restricts.

The contract is deliberately tiered: a team that only ever needs in-place `ALTER TABLE` and
online index builds should not be asked to provision replication access it will never use.

## Why ownership, not privileges

PostgreSQL has no grantable "ALTER" privilege. `ALTER TABLE`, `CREATE INDEX` against a
table, and the rename-swap of copy-and-swap are all **owner-gated**: they require the
current role to *be* the table's owner — or to be a **member of the owning role**, because
ownership checks pass through role membership. Membership is therefore the mechanism this
contract is built on:

```sql
GRANT app_owner TO pgsprite_engine;
```

is the entire trick. The engine role never logs in as the application's user, never needs
the owner's password, and losing the membership fails closed — the next owner-gated
statement is refused by the server with `must be owner of table ...`.

Two facts about created objects complete the picture (both verified against a live server;
the version matrix in [postgresql-version-support.md](postgresql-version-support.md)
applies):

- **An index belongs to the table's owner**, regardless of which member role created it —
  the native index path is ownership-correct automatically.
- **A new table belongs to the role that created it.** The copy-and-swap shadow builder
  therefore runs `SET LOCAL ROLE <owner>` before creating shadow objects so they are born with
  the correct owner rather than repaired afterward; greenfield creation with a create owner
  (below) does the same.

## The tiers

Each tier includes everything above it. A schema change is admitted at the tier its plan
requires — nothing higher.

Before it classifies an `ADD COLUMN`, the engine adds each column to an empty temporary table
with no columns (`CREATE TEMPORARY TABLE ... ()`) inside a transaction it always rolls back, to
learn from the server whether the addition rewrites the table. Whether it does depends only on
the added column's type and default, so the probe itself never opens the live table: it takes
no lock on it and needs no privilege on it. The probe first stores the default on the column
without evaluating it and reads from the catalog what the default calls. Storing it runs nothing:
not the default, not the default of a domain the column's own default replaces, and not the input
function of any string literal in it, which for an array of a domain would run that domain's
checks. It adds the column as
written, which evaluates the default and its domain's checks once as the real `ALTER TABLE`
would, only when the default calls nothing able to read data: nothing user-defined other than an
enum, no type an extension defines (converting to one runs the extension's input function), and no `STABLE` built-in other than date and time arithmetic such as `now()`. A user-defined
default btree or hash operator class for an enum or a built-in type, whose functions array and
row comparisons call without naming them, keeps the probe from evaluating any default. A default
that calls something else, such as a user function or a function that reads a table, is never
evaluated while planning. The probe adds the column with its type alone instead, and plans the
column as an `unverified` copy-and-swap, since whether its default rewrites the table is not
proven. A domain check may still read a table another session has locked; the probe never waits
for such a lock, and plans the column as an `unverified` rewrite instead. A column that rewrites
is added again with its type alone, which tells whether its type or its default is what
rewrites, and the plan's reason names that cause. An `ADD COLUMN IF NOT EXISTS` for a column the table already has is
read from the catalog and not probed, since the server skips it. The probe does need `TEMPORARY` on the database and a server that
accepts writes, so an `ADD COLUMN` cannot be planned on a hot standby or by a role whose
`TEMPORARY` was revoked from `PUBLIC` and not granted back. The plan fails with
`preflight.ErrAddColumnProbeUnavailable` rather than guessing, naming which of the two to fix.

Planning a desired partitions file reads each declared bound by creating the partition on an
empty temporary copy of the parent (`CREATE TABLE pg_temp.<parent> (LIKE <parent>) PARTITION BY
...`) inside a transaction it always rolls back. That copy needs the same `TEMPORARY` on the
database and a server that accepts writes, and `SELECT` on the parent, which `LIKE` reads, so a
partitions file cannot be planned on a hot standby or by a role without them, a rerun that plans
nothing included. The plan fails with `schemadiff.ErrPartitionScratchUnavailable`, naming which
to fix.

The per-table session lock uses `pg_try_advisory_lock`, which is available to every role and
requires no additional grant in any tier. Naming the holder of a contended lock reads
`pg_stat_activity`; a role that cannot see other sessions still gets the holder's backend PID.

Before a copy-and-swap run takes that lock, it proves the pool and the lock connection reach
the same database by reading `pg_control_system()` on both. The partitioned index, key, and
foreign key builds and the row security route make the same check before they take the lock,
and a live copy-and-swap's slot lock and replication stream read it too. PostgreSQL 14 to 18
let `PUBLIC` execute it, so no tier needs a grant for it, `pg_monitor` included.

This is the one requirement with no preflight check. A server that revokes the function from
`PUBLIC` stops the run before anything executes, with no verdict and the server's
`permission denied` (SQLSTATE `42501`) in the returned error. The fix is run by the function's
owner (a superuser on a self-managed server) or a role holding the privilege with grant
option; from any other session the `GRANT` changes nothing and PostgreSQL only warns:

```sql
GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO pgsprite_engine;
```

| Tier | Capability | Required access | Preflight check |
| --- | --- | --- | --- |
| 0 | Connect and resolve the target | `LOGIN`; `CONNECT` on the database; `USAGE` on the target schema (directly or via membership) | `has_database_privilege`, `has_schema_privilege(..., 'USAGE')` |
| Plan | Every declarative plan (`diff`, `migrate --desired`), for its scratch schema | Tier 0 + **`CREATE` on the database** | `has_database_privilege(..., 'CREATE')` (`preflight.CheckPlanPrivileges`) |
| 1 | In-place `ALTER TABLE` (the instant and fast native paths), `ALTER INDEX ... RENAME TO`, `ALTER TYPE ... ADD VALUE`, and a reviewed `DROP TABLE` | Inheritable **membership in the owning role** — the table's, or for `ADD VALUE` the enum type's; an `ADD COLUMN` also needs `TEMPORARY` on the database, which PostgreSQL grants to `PUBLIC` by default | `pg_has_role(current_user, <owner>, 'USAGE')` |
| 2 | Index builds: `CREATE INDEX [CONCURRENTLY]`, and the `ALTER TABLE` shapes that build one — `ADD CONSTRAINT UNIQUE` / `PRIMARY KEY` / `EXCLUDE` without `USING INDEX`, or `ADD COLUMN` with an inline `UNIQUE` / `PRIMARY KEY` | Tier 1 + **`CREATE` on the target schema** — table ownership alone is refused with `permission denied for schema` | `has_schema_privilege(..., 'CREATE')` |
| 3 | Copy-and-swap | Tier 2 + membership usable with `SET ROLE` (for owner-correct shadow objects) + **`USAGE` and `CREATE` on the target schema for the owning role itself**, since the shadow is built as the owner (`USAGE` alone for a discard and for a resume that only finishes a committed swap, which drop relations as the owner and create nothing); for logical-decoding CDC: `rds_replication` membership (Aurora/RDS) or the `REPLICATION` attribute (self-managed); for the swap's statistics renames, the owning role owns every extended-statistics object on the table, and holds `USAGE` and `CREATE` on the schema of each one outside the table's schema | `pg_has_role(..., 'SET')` (16+; on 14–15 the Tier 1 `USAGE` check already proves `SET ROLE` access — membership options arrive in 16); `has_schema_privilege(<owner>, <schema>, 'USAGE')` and `'CREATE'`; `pg_has_role(current_user, 'rds_replication', 'MEMBER')`; `pg_has_role(<owner>, <statistics owner>, 'USAGE')` and `has_schema_privilege(<owner>, <statistics schema>, 'USAGE' / 'CREATE')` (`preflight.CheckCopySwapStatisticsAccess`) |

Every check above but the owner's schema access is about the engine role, which runs the
native paths: a
`CREATE INDEX [CONCURRENTLY]` runs as the engine role, so Tier 2's `CREATE` may be the
engine role's own or inherited from the owner. Copy-and-swap's writing steps instead run
`SET LOCAL ROLE <owner>`, and a role that has switched to the owner holds only the owner's
privileges, so `CREATE TABLE ... (LIKE ...)` for the shadow needs `USAGE` and `CREATE` on
the schema granted to the owner (or to a role the owner inherits from). An engine role
that holds them directly while the owner does not passes Tier 2 and would fail at the
shadow build; `preflight.CheckCopySwapEnvironment` refuses it first, as
`insufficient-privileges` naming the owner and the exact `GRANT ... ON SCHEMA ... TO
<owner>`. `preflight.CheckPrivileges` does not prove the owner's schema access, so a
`PrivilegedRole` for Tier 3 does not mean the route will run: a caller that gates on the ladder
alone, such as an onboarding check, also runs `CheckCopySwapEnvironment` or grants the owner
`USAGE` and `CREATE` up front. The check covers the schema only: the build also needs, as the
owner, `CREATE` on the source's tablespace when it is not the default, and `USAGE` on the column
types and collations the shadow copies, and a missing one fails at the build with permission
denied.

Each door asks the owner for what its writing steps need on the schema, whether the run
comes from `migrate`, a statement of a desired-state plan, or the library:

- a fresh run, a restart (`--restart`), and a resume of a run whose swap has not committed:
  `USAGE` and `CREATE`, since each may build the shadow;
- a resume that only finishes a swap that already committed (the catalog shows the shadow
  under the table's name): `USAGE` alone, since it creates nothing and drops the retained
  source as the owner;
- a discard (`pg-sprite discard`, `Runner.Discard`) that finds a shadow: `USAGE` alone,
  since it drops the shadow as the owner and builds nothing. `Runner.Discard` checks it
  (`preflight.CheckCopySwapOwnerUsage`) before it drops anything, so the shadow, the
  slot or fence, and the row all stand after the refusal. A discard of a table since
  dropped (`Runner.DiscardGone`) drops the shadow as the owner its checkpoint row
  records, and asks that role for `USAGE` the same way
  (`preflight.CheckShadowOwnerUsage`). A discard that finds no shadow asks the owner for
  nothing.

Copy-and-swap uses the empty shadow plus the transaction-scoped `pkg/schemadiff` scratch schema
for execute-and-introspect; it does not add a higher privilege tier or require `CREATEDB`. See
[the D1 decision](copy-and-swap-design.md#d1--no-durable-scratch-database). The scratch schema
does need `CREATE` **on the database** (`CREATE SCHEMA` is a database-level privilege), a
requirement of every declarative plan, not only copy-and-swap. `preflight.CheckPlanPrivileges`
checks it in the session that builds the scratch schema, before `CREATE SCHEMA` runs, after
Tier 0's `USAGE` on the target schema. A role without it gets a `*preflight.PrivilegeError` at
the off-ladder `TierPlan`, whose `Grant` is `GRANT CREATE ON DATABASE <database> TO <role>`,
and `migrate.RunDesired` returns it as an `insufficient-privileges` refusal. The
checkpoint table ([D3](copy-and-swap-design.md#d3--store-checkpoints-in-the-target-database))
lives in an engine-owned `pgsprite` schema created on first use, so a copy-and-swap run needs
the same database-level `CREATE` once, and `pkg/checkpoint` reports the server's refusal as is
when the engine lacks it. A deployment that keeps database-level `CREATE` away from the engine
role can pre-provision instead: have a role that holds `CREATE` run the engine's first use
once, which creates the `pgsprite` schema and the `pgsprite.pgsprite_checkpoint` table, then
`ALTER SCHEMA pgsprite OWNER TO <engine>` and `ALTER TABLE pgsprite.pgsprite_checkpoint OWNER TO
<engine>`. `Ensure` creates only what is absent, so it issues no `CREATE` against objects that
already exist, and it refuses — rather than adopts — a schema or table that another role still
owns, because anything that role hangs off them would run with the engine's privileges on every
checkpoint write. The one DDL `Ensure` does issue against an existing object is on its own
table: after an engine upgrade that added a checkpoint column, the first `Ensure` runs
`ALTER TABLE pgsprite.pgsprite_checkpoint ADD COLUMN …` for each column the table lacks, which
is why the engine role must keep owning the table rather than merely writing to it. That
`ALTER TABLE` takes `ACCESS EXCLUSIVE` on the checkpoint table — no other table — for the
duration of the add, bounded by the session's `lock_timeout`; a run of another engine instance
reading or writing its row at that moment waits or times out, and a timed-out `Ensure` has
committed nothing and is safe to run again. The window is the first start after an upgrade,
not every start.

### Extended statistics at the swap

The swap runs as the table's owner (the engine's `SET ROLE`) and renames every extended-statistics
object on the table. `CREATE STATISTICS` without a schema puts the object in the first schema on the
`search_path`, which need not be the table's; the swap then also moves the new table's copy, which
`LIKE ... INCLUDING ALL` creates in the table's schema, into that schema with `ALTER STATISTICS ...
SET SCHEMA` before renaming it. PostgreSQL lets only the object's owner rename or move it, needs
`CREATE` on the schema the object ends up in for both, and `USAGE` there to name it, unless the role
is a superuser. And the role that runs `CREATE STATISTICS` owns the object, so one created by a
member of the owning role is not the owner's. `preflight.CheckCopySwapStatisticsAccess`, part of the
copy-and-swap preflight, checks each object before anything is written and refuses
`insufficient-privileges` naming the object, its schema, and the statement to run: `GRANT USAGE` or
`GRANT CREATE ON SCHEMA <schema> TO <owner>` for an object's schema, and
`ALTER STATISTICS <schema>.<name> OWNER TO <owner>` for an object the owner does not own. Without
the check the swap would roll back after the whole copy. The schema grants are checked for the
owner on every object's schema, the table's own included, since a Tier 2 grant made to the engine
role directly does not reach the owner the swap runs as. The check reports one object at a time,
in name order, so a table with several objects to fix takes one run per grant. A run that only
finishes a swap that already committed renames nothing and is not checked.

### The write fence

A copy-and-swap run that blocks writes (`--block-writes`; a quiesced target to
`pkg/schemachange.Runner`) does not take the caller's word that nothing writes the table: it
installs a statement-level `BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE` trigger,
`pgsprite_write_fence`, on the source before its first checkpoint save, and
every write the trigger sees is refused with SQLSTATE `55006` (`object_in_use`), a message
naming the table, and a hint naming the two ways to lift the fence of a run that has stopped:
the same `pg-sprite migrate` again with `--block-writes SCHEMA.TABLE`, or
`pg-sprite discard SCHEMA.TABLE`. Every fenced run replaces the function, so the hint a database
shows follows the engine version of its latest fenced run. The trigger is enabled `ALWAYS`, so
it fires for a session running under `session_replication_role = replica` as well. The writers that run in that role are the apply
worker of a logical-replication subscription that writes into the source, and a bulk restore
run with triggers disabled; a fence enabled for origin sessions only would let their writes
through to be lost with the old table at the swap. For a subscription apply worker the
refusal means a worker that errors and retries until the run completes or is abandoned, with
the publisher retaining WAL for the subscription's slot meanwhile. The trigger calls a
function of the same name in the engine's own `pgsprite` schema, created once per database as
the engine role and owned by it, so the table's owner needs no access to that schema for the
fence to fire. The fence stays on a stopped run's source until the run is resumed or
abandoned (`DropWriteFence`); a completed run carries it to the retained `_old` table with
the swap, where it is dropped with the table or, under `KeepOld`, taken off so the retained
table can be renamed back and take writes at once.

What this needs: `CREATE TRIGGER` and `ALTER TABLE … ENABLE ALWAYS TRIGGER` on a table require
ownership, which the Tier 1 membership in the owning role already gives; the function needs
`CREATE` on the `pgsprite` schema, which the engine owns. A pre-provisioned deployment that
created the schema for the engine needs nothing further once the schema is owned by the engine
role. The fence does not stop a role that owns the table, which can disable, drop, or replace
it. The swap refuses (`cutover-unfenced`) a fence found under its lock disabled, dropped, or
replaced by a trigger of another shape, but a role that disables the fence, writes, and
restores it between the verification pass and the swap is not seen. A deployment whose
writers can hold table ownership has to quiesce the table by its own means, and a difference
the verification pass finds is reported, never repaired. Before `Run`, quiesce the table as
far as the application allows — stop or pause its writers, or route them around it — so the
fence refuses nothing in practice; the fence is the proof, not the plan.

Two cluster-level *facts* — settings, not grants — accompany Tier 3 and are checked by
`preflight.CheckCopySwapEnvironment` once the privilege check has passed and the shape check
has minted its `CopySwapShape`; the environment check is what mints the `CopySwapTarget`
every writing step requires: `wal_level = logical` (`rds.logical_replication = 1` on Aurora/RDS, a
static parameter requiring a reboot), one free slot under `max_replication_slots` (none for a resume whose own slot still stands), and two free
senders under `max_wal_senders` (the run holds one at a time;
[D11](copy-and-swap-design.md#d11--bound-and-reap-logical-decoding-state) says why the second
is headroom). Both apply only to a run
that decodes WAL; a run that blocks writes skips them. The same check compares the free disk the
caller measured on the database volume — PostgreSQL has no function that reports it —
against the shadow copy's headroom, less what a stopped run being resumed already holds on
the volume, read from the server, and
refuses an unmeasured volume rather than assuming it is large enough. The figure is the
bytes the volume can still absorb before writes fail: on a fixed-size volume, the free
space the host reports for the data directory; on a managed volume that grows on demand
(an Aurora cluster volume), the distance to the service's storage limit or to the quota
the operator set — the shadow copy and the WAL a replication slot pins both land there.
Never pass a sentinel such as the largest integer; that disables the only check that stands
between the copy and a full volume. Each refusal carries its own cause
([refusal-classes.md](refusal-classes.md#copy-and-swap-refused-keyed-on-copyswaprefusalcause)).

### Off-ladder: greenfield `CREATE TABLE`

Creating a new table sits outside the ladder. By default the engine role creates and owns it;
this owner-less mode deliberately preserves the original behavior. When the embedding caller
names a create owner (`migrate.Options.CreateOwner`; the CLI has no flag for it), each
bounded create step runs `SET LOCAL ROLE <owner>` before its SQL. Preflight proves the
engine can assume that role — membership (`pg_has_role(..., 'MEMBER')`, which is what `SET ROLE`
consults; a `NOINHERIT` member qualifies), plus the `SET` membership option on PostgreSQL 16+ —
that the owner has `USAGE` and `CREATE` on the schema, and that the engine has `CONNECT`.
Tables, serial sequences, and indexes are consequently born under the owner, so that owner's
default privileges apply. Missing access is refused with the exact `GRANT` (`GRANT <owner> TO
<engine>`, `WITH SET TRUE` on 16+); a named owner that is not a role on the server is refused
before anything runs. After the `CREATE TABLE` commits, the executor reads the table's catalog
owner back and fails closed (`create-owner-mismatch`, or `create-owner-unverified` when the
read does not complete) if it is not the named owner; it never repairs ownership with
`ALTER TABLE ... OWNER TO`.

One owner per target, not per schema, is deliberate: a per-schema map would mirror
schema_overrides in orchestrators and is left until a target with differently-owned schemas
needs it.

## Provisioning

For a target whose tables are owned by `app_owner` in schema `app`, in database `appdb`:

```sql
-- Every declarative plan builds a transaction-scoped scratch schema, and
-- CREATE SCHEMA needs CREATE on the database
GRANT CREATE ON DATABASE appdb TO pgsprite_engine;

-- Tier 1: owner-gated DDL through membership
GRANT app_owner TO pgsprite_engine;

-- Tier 2: index builds and shadow objects live in the schema. Grant it to
-- the owner, not the engine role: the engine inherits it through the Tier 1
-- membership, and copy-and-swap builds its shadow as the owner, which a
-- grant to the engine role does not cover
GRANT USAGE, CREATE ON SCHEMA app TO app_owner;  -- if the owner lacks it

-- Tier 3: shadow objects are created under the owner, so the membership
-- must be usable with SET ROLE. The Tier 1 grant above already is: SET is
-- the default. On PostgreSQL 16+ only, a grant can be made WITH SET FALSE,
-- which fails this tier; the 16+ spelling of the default is
--   GRANT app_owner TO pgsprite_engine WITH SET TRUE;
-- and is a syntax error on 14 and 15.

-- Tier 3, only for a table with an extended-statistics object outside its
-- schema, here stats.orders_stats on app.orders: the swap renames it, and
-- moves the new table's copy into stats, as the owner
GRANT USAGE, CREATE ON SCHEMA stats TO app_owner;
-- and for any statistics object on the table another role owns
ALTER STATISTICS stats.orders_stats OWNER TO app_owner;

-- Tier 3, only when copy-and-swap decodes WAL: one of
GRANT rds_replication TO pgsprite_engine;          -- Aurora/RDS
ALTER ROLE pgsprite_engine WITH REPLICATION;       -- self-managed
-- The slot's inspection, and its drop, which judges the slot by that
-- inspection, run pg_is_in_recovery(), pg_current_wal_lsn() and
-- pg_wal_lsn_diff(). PUBLIC may execute them by default; a server that
-- revokes that must grant EXECUTE on them to the role.

-- Not grants, but checked alongside them for a run that decodes WAL:
--   wal_level = logical          (rds.logical_replication = 1 on Aurora/RDS; both need a restart;
--                                 another managed service's own switch for it is not detected)
--   no slot of the name derived for the table held by another database or as a physical slot
--   one free slot under max_replication_slots and two free senders under max_wal_senders
--                                 (one in use at a time; the second is headroom)
```

The contract covers the target table's own access. An online `ATTACH PARTITION` has two
targets: the partitioned table and the table it attaches, and the preflight checks the
index-build tier (membership in the owner, `CREATE` on the schema) on both. A
`FOREIGN KEY` that references a table owned by a *different* role additionally needs
`REFERENCES` on the referenced table (`GRANT REFERENCES ON <referenced> TO <owning role>`),
which the preflight does not check — where every table shares one owning role, the owner
already holds it.

One membership grant per owning role: a database where every schema is owned by one
application role needs exactly one `GRANT`. This contract relies on the membership being
inheritable and `SET ROLE`-capable; grants issued `WITH SET FALSE` or to a `NOINHERIT`
engine role break Tiers 1 and 3, and the preflight refuses them naming the statement that
actually repairs the option — `GRANT ... WITH INHERIT TRUE` / `WITH SET TRUE` on
PostgreSQL 16+, `ALTER ROLE ... INHERIT` on 14–15, where inheritance is a role attribute
that `GRANT` cannot change.

A refusal for a missing membership asks for no more than the run needs. On 16+ it grants
`WITH INHERIT TRUE, SET FALSE`, since only copy-and-swap runs `SET ROLE`. A run that
needs copy-and-swap is told `WITH INHERIT TRUE, SET TRUE` instead. So is a role that can
already `SET ROLE` to the owner: re-granting a membership updates the options it names, and
`SET FALSE` would take away a `SET` the role already had.

A refusal never advises membership in an owner that holds power beyond its objects, and
never advises `SET` on one. That covers an owner that is a superuser or has `CREATEROLE`,
`REPLICATION`, or `BYPASSRLS`. It also covers an owner that is a member, at any depth, of
a role that has them, of `rds_replication`, or of a predefined `pg_*` role other than
`pg_database_owner`. Such a grant would hand the engine role that power, so the refusal
names only the ownership transfer (`ALTER TABLE ... OWNER TO <role>`, to an ordinary role
the engine is then made a member of). A create owner with that power gets the same answer:
name an ordinary role as the create owner instead.

The check reads role attributes and memberships only. An owner that also owns the database
is not flagged, though membership in it carries the database owner's rights, `DROP
DATABASE` among them. In the common layout the application role owns both the database and
its tables, and flagging it would send every such operator to transfer every table. If the
engine role must not hold the database owner's rights, transfer the tables to a role that
does not own the database before granting membership.

Log in as the engine role itself. A connection that logs in as one role and switches to
the engine role (the `role` connection parameter, or `SET ROLE` in a login hook) cannot
read its own session's start time from `pg_stat_activity`, which PostgreSQL shows only to
a role with the privileges of the login role or of `pg_read_all_stats`. The table lock a
copy-and-swap run, `discard`, and a partitioned build take identifies its session by that
start time, and a copy-and-swap swap identifies its own session on the pool the same way,
so such a connection, or a pool whose sessions switch role, is refused
(`table-lock-unconfirmed`) before the lock is taken. Connect as the engine role directly.
Only where the switch cannot be avoided, `GRANT pg_read_all_stats TO <engine role>`, which
also lets the role read every session's query text and statistics across the cluster.

## What the engine role must not have

The contract is as much about what is absent:

- **No superuser.** Aurora does not offer it, and nothing here needs it.
- **No `rds_superuser`.** It does not bypass ownership checks and adds unrelated power.
- **No application login.** The engine role is its own identity; audit logs distinguish
  engine DDL from application traffic.
- **No ownership transfer.** The application role keeps owning its objects before, during,
  and after every schema change; the engine borrows owner rights through membership and
  `SET ROLE`, both revocable with one statement.
- **No `GRANT OPTION` / no `CREATEROLE`.** The engine never grants anything to anyone.
- **No `pg_read_all_stats`.** A connection that logs in as the engine role reads its own
  session's start without it; the grant would let the role read every session's query
  text and statistics across the cluster, so keep it for a connection that cannot avoid
  switching role (above).

## How the engine enforces this

Preflight resolves the target table's owner from the catalog (`pg_class.relowner`), then
evaluates the tier checks for the change's planned strategy. A missing requirement is a
typed refusal naming the exact `GRANT` statement that would satisfy it — the same
fail-closed posture as every other refusal in the engine, and the reason this page exists:
the refusal points here, and this page says what to provision and why it is safe.

Preflight also records the target's relation kind. Leaf partitions are ordinary tables and
use the same paths as any other table. A partitioned parent may run supported in-place changes;
the parent-specific refusal boundaries and their rationale are documented in
[current limitations](limitations.md).
