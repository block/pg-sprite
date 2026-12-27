# Copy-and-swap: v1 design decisions

This page records the decided v1 shape of the copy-and-swap executor. The lifecycle narrative
remains in [low-level-design.md](low-level-design.md#copy-and-swap-executor-lifecycle), and runtime
rules remain in [invariants.md](invariants.md); when either disagrees with this page on a v1
detail, this page is authoritative.

## v1 scope

The reason strings below are the route's typed-refusal vocabulary. The
[capability matrix](capabilities.md) describes shipped behavior: the executor carries the
`ALTER COLUMN … TYPE` rewrites, while volatile-default `ADD COLUMN` and `STORED`
generated-column addition route to the backend and are refused `backend-unavailable`.

| Classification | v1 surface |
| --- | --- |
| Supported in v1 | Rewrite-requiring `ALTER COLUMN … TYPE`, initially `integer` → `bigint` identity primary keys, `text` → `varchar(n)`, and `numeric` precision/scale widening; volatile-default `ADD COLUMN`; and `STORED` generated-column addition. The table is permanent, has one `smallint`, `integer`, or `bigint` primary-key column (a usable primary key), and has a replica identity of `DEFAULT` or `FULL`; no incoming or outgoing foreign keys, triggers, partitioning/inheritance, or rules; no dependent views or materialized views; no publication other than the engine's own publishing it (explicit membership, `FOR ALL TABLES`, or `FOR TABLES IN SCHEMA`); no subscription applying into it; no other object depending on its OID or row type; and no `FORCE ROW LEVEL SECURITY`. Every name the route derives is a fixed width under PostgreSQL's 63-byte identifier limit (`NAMEDATALEN - 1`), so no source name can be refused for length. Foreign keys, triggers, dependent views, publications, subscriptions, and the remaining `pg_depend` dependents are what a rename swap strands (RF-2): they would follow the retained `_old` table, not the live one, or publish the shadow's copy writes. |
| Typed refusal | Unsupported key (`copy-and-swap-pk-unsupported`); replica identity `NOTHING` (`copy-and-swap-replica-identity`) or a named index (`copy-and-swap-replica-identity-index`); foreign keys (`copy-and-swap-foreign-keys`); triggers or rules (`copy-and-swap-triggers`); partitioned or inherited tables (`copy-and-swap-partitioned`), with a partition named as the target (`copy-and-swap-partition-target`), a foreign partition in the tree (`copy-and-swap-partition-foreign`), and a partition in another schema than the root's (`copy-and-swap-partition-schema`) beside it; unlogged tables (`copy-and-swap-unlogged`); forced row-level security (`copy-and-swap-force-rls`); dependent views or materialized views (`copy-and-swap-dependent-views`); a publication other than the engine's own (`copy-and-swap-publication-member`); a subscription applying into the table (`copy-and-swap-subscription-target`); any other OID- or row-type-bound dependent (`copy-and-swap-dependents`); unavailable logical decoding (`copy-and-swap-logical-decoding-unavailable`); insufficient replication-slot or WAL-sender capacity (`copy-and-swap-slot-headroom`); a same-named slot owned by another database or held as a physical slot (`copy-and-swap-slot-collision`); or insufficient disk (`copy-and-swap-disk-headroom`). Insufficient grants are refused as `*preflight.PrivilegeError` (reason `insufficient-privileges`), naming the exact `GRANT`: the engine role's by the tiered privilege check that runs first, and the table owner's `USAGE` and `CREATE` on the schema by the environment check, after the shape check (`USAGE` alone for a run that only finishes a committed swap, and for a discard that drops a shadow, since neither creates anything). Every refusal names its reason, and a shape refusal names every shape cause the table has, each with its objects and next step. |
| Out of scope | All other table shapes and operations, including primary-key changes, receive a typed refusal rather than an unsafe approximation. |

## Decisions

### D1 — No durable scratch database

**Decision.** Under `SET LOCAL ROLE <owner>`, the executor creates the shadow in the source schema with
`CREATE TABLE <shadow> (LIKE <source> INCLUDING ALL EXCLUDING IDENTITY)`, then executes the gated
user `ALTER TABLE` against that empty shadow. The server therefore applies and validates the DDL
without readers or a table-sized rewrite. The after-schema fingerprint used for checkpoint
compatibility comes from the existing transaction-scoped `pkg/schemadiff` scratch schema. This is
execute-and-introspect, not AST transformation. No durable scratch database or `CREATEDB` grant is
required.

The gated statement names the source table, so reaching the shadow needs exactly one edit at the
parse boundary: `pkg/statement` retargets the statement's relation to the shadow's name and
reprints it through the PostgreSQL deparser — the same single-field-and-deparse shape the
safer-sequence rewrite uses to add `CONCURRENTLY`. No other node changes; the semantics of the
DDL remain the server's. The executor re-verifies the retargeted statement before running it:
re-parsed, it must equal the gated statement in every respect except the target relation, which
must equal the shadow (the ST-7 check, with the shadow as the permitted target).

**`NOT VALID` constraints in a desired file.** `CREATE TABLE` accepts `NOT VALID` on a table
`CHECK` or `FOREIGN KEY` constraint and ignores it, so building the file as written would validate
a constraint the file leaves unvalidated. For such a file the scratch build runs
`DeferNotValidConstraints` instead: it removes those constraints from the parsed `CREATE TABLE`,
reprints the rest through the deparser, and adds each one after it with
`ALTER TABLE ... ADD CONSTRAINT ... NOT VALID`, in declared order. No other node changes, but every
other clause of that file then reaches the scratch table as the deparser prints it rather than byte
for byte as written. That deparse-fidelity risk is accepted for these files only; a file with no
`NOT VALID` constraint runs as written.

**Which columns are copied.** The copy list names a source column only when it is the same
column on the shadow after the statement, not merely a column of the same name. A column the
statement dropped and added again under one name is a new column: it takes its own default (or
NULL) on the shadow, as it would under a direct `ALTER TABLE`, and the dropped column's values are
not copied into it. The shadow is cloned with its columns numbered 1..n in the source's live column
order, a retype keeps a column's attribute number, and an added column is numbered past n, so a
source column at live position `i` is the same column exactly when the shadow's column of that
name has attribute number `i`. The build and a resume's inspection both read the numbers from the
catalog, so they derive the same list, and the copier, the checksum digest, and the live flusher
all take their columns from it (ST-11). A re-added column the copy cannot leave to its default —
the primary key, the replacement of a source identity column, or a column that refuses NULL with
no default of its own or its domain's — is refused inside the build's transaction
(`shadow-statement-readd`). Every other column the copy leaves out is checked the same way: a new
column that refuses NULL with nothing to fill it from, or a shadow whose kept columns no longer
include the source's primary key, is refused in the same transaction
(`shadow-statement-new-column`). Either way no shadow is committed for a copy that could not run.

**Comparison-only exception.** `RowSecurityChange.CanonicalSQLForNamespace` may erase
only the validated RLS operation target's schema on a fresh parsed tree. This supports
comparison across physical schemas when the key separately carries the canonical
namespace and table. It preserves policy names, roles, expressions, qualified helpers,
statement order, and duplicates. Its output is never executable SQL and never replaces
the executor's exact comparison of reviewed SQL under lock. Original statements and the
fully qualified canonical representation remain unchanged.
Validate the expected physical schema and table from the caller’s target configuration;
never derive those expected values from the SQL being checked. This exception does not apply
to shadow DDL generation or checkpoint fingerprints.

**Why.** The real server remains the semantic authority while the only durable temporary object is
the shadow needed by the operation itself.

**Alternative considered → deferred.** A separately provisioned durable scratch database adds
privilege and lifecycle requirements without strengthening the proof. Executing the statement
verbatim against a same-named shadow in an engine-owned schema reached through `search_path`
avoids the retarget but cannot handle a schema-qualified statement and would move the swap from
a rename to a `SET SCHEMA`; it was rejected for the two behaviours it would fork.

**Where enforced.** `pkg/schemachange` shadow builder and `pkg/schemadiff`; ST-2, ST-6, ST-7 (the
retarget re-verification, with the shadow as the sole permitted target), ST-11 (the copy list).

### D2 — Build indexes and constraints up front

**Decision.** `INCLUDING ALL` carries column defaults, constraints, indexes, per-column storage
settings (`SET STORAGE`), and the comments on columns, constraints, and indexes when the shadow
is created; identity is the D5 exception. It does not carry the table's owner, ACLs,
row-level-security setting and policies, storage parameters (`reloptions` such as
`fillfactor` and autovacuum settings), the table comment, or the replica identity
(`pg_class.relreplident`); the shadow builder replicates those explicitly — for replica
identity, `ALTER TABLE … REPLICA IDENTITY` on the shadow, so a source on `FULL` swaps in on
`FULL` (D6) — and the ST-5 fidelity checklist refuses to swap until they match. `INCLUDING ALL`
also copies a `CHECK … NOT VALID` constraint as a **validated** one, and the copier's insert
would then reject rows the source legally holds; for every source constraint with
`pg_constraint.convalidated = false` the shadow builder drops the copied constraint and re-adds
it `NOT VALID` on the still-empty shadow, so the shadow carries the source's actual semantics
and the swap never silently validates a constraint the user left unvalidated (ST-5 compares
`convalidated`). Bulk copy pays index maintenance as rows arrive.

**Why.** The shadow has its complete enforced shape throughout copy and reaches the fidelity gate
without a second long build phase.

**Alternative considered → deferred.** Building secondary indexes after copy may be faster, but
needs separate resumability, validity, uniqueness, and resource controls.

**Where enforced.** `pkg/schemachange` shadow builder and `pkg/preflight`; ST-5, ST-6.

### D3 — Store checkpoints in the target database

**Decision.** The engine role creates `pgsprite_checkpoint` in the target database on first use,
in an engine-owned `pgsprite` schema — the target's schemas are never written to, and `public`
is not assumed writable (PostgreSQL 15 revoked `CREATE` on it from `PUBLIC`). It contains one
row per `(schema, table)`, keyed on the row format version and the two model fingerprints
(ST-2); a write for a target whose row carries another statement's fingerprints or another
format is refused, typed, and a fresh start deletes the row explicitly first. A non-terminal
row carries the proof of the shadow the run built (`shadow_proof`), since after the swap the
catalog can no longer re-mint it from the shadow's name, and the text of the statement the
run was given (`statement`), written once with the row and never replaced, so a resume can
refuse a statement other than the one the shadow embodies before it writes anything. The row
is also shaped to hold a partition tree's progress, which no run writes yet: the route still
refuses a partitioned table, and the partitioned copier that lifts that refusal will keep its
frontiers per partition (`partition_progress`, each partition's landed key and whether its
checksum passed, `NULL` for a plain table) and leave the table-wide `watermark` `NULL`. A
partition is marked verified only once its whole key space has landed, and each write replaces
the progress, as it does the watermark. A resume
reads the row's proof, statement, and phase (`Store.Inspect`, guarded on the row format and the phase alone)
before it knows which statement it is resuming. The table's shape is derived from its columns, not recorded beside them: an
engine that finds a table an older engine created adds the columns it lacks, additively and
under the same advisory key as the create, and refuses — with no DDL — a table carrying
columns it does not know, which a newer engine shaped (ST-10); the proof, once a row holds
one, is write-once — a different shadow is a fresh start, not an overwrite. Creating the schema needs `CREATE` on
the database, the same privilege the scratch schema already needs.

**Why.** Ordinary table data follows the database through failover and gives each target one
atomic, local resume record.

**Alternative considered → deferred.** An external or append-only store introduces another
consistency boundary and unbounded history.

**Where enforced.** `pkg/checkpoint`; ST-1, ST-2, ST-10.

### D4 — Restrict the chunk key to one integer-family primary key

**Decision.** v1 accepts one non-deferrable `smallint`, `integer`, or `bigint` primary-key
column. It uses
monotonic PK-range chunks and may discard captured changes above the copier watermark under
CO-4, judged **per key**: an UPDATE that moved the primary key (`ChangeEvent.OldKey` set) is a
deletion of the old key and an image of the new one, each judged against the watermark on its
own, so the deletion below the watermark is applied even when the new key above it is discarded.
Composite, `uuid`, text, and `DEFERRABLE` keys return `copy-and-swap-pk-unsupported`.

**Why.** A totally ordered, compact key makes chunk boundaries, resume watermarks, and the
watermark-discard proof share one representation. A deferrable key is checked at the end of
each statement rather than per row, so one statement can move a row onto a key another row still
holds; the decoded stream then no longer has one row per key, which the CO-5 buffer's refusals
and its carry-forward of the old key's image both rest on, and the server declines to use such a
key as the DEFAULT replica identity, so every UPDATE on the published table would fail.

**Alternative considered → deferred.** Queue-mode apply for arbitrary keys remains a later
extension.

**Where enforced.** `pkg/preflight`, `pkg/copier`, and `pkg/applier`; CO-4, ST-6.

### D5 — Hand off sequences and identity explicitly

**Decision.** For `serial` and explicit `DEFAULT nextval(...)` columns, `INCLUDING DEFAULTS`
causes source and shadow to share the source sequence, which keeps its name; cutover runs
`ALTER SEQUENCE … OWNED BY <new-table>.<column>` so the sequence survives the D9 drop as the live
table's. Identity metadata is excluded from the shadow. The shadow instead receives
`DEFAULT nextval('<source-identity-sequence>')`. While writers are excluded by
`ACCESS EXCLUSIVE`, cutover renames the source identity sequence to its `_old` name (D8), drops
that default, recreates identity with
`ALTER TABLE … ALTER COLUMN … ADD GENERATED ALWAYS|BY DEFAULT AS IDENTITY` using the source
sequence's declared options — except that a bound the source left at its own integer type's
limit follows the column to the new type's limit when the gated statement widened the column
(`integer` → `bigint` moves a default `MAXVALUE 2147483647` to `9223372036854775807`; a bound
the user set explicitly inside the old range is kept), since replaying the old limit would
have the new sequence stop where the old type stopped — renames the server-named new identity
sequence to the name the source's held (freed by its `_old` rename, so a user-renamed identity
sequence keeps its name), re-grants on it every `USAGE`, `SELECT`, and `UPDATE` privilege the
source's sequence carried (the server creates the new sequence with the owner's default ACL,
and a role that called `nextval` through the source's grant would otherwise lose it at the
swap), and copies the source sequence's exact position with
`setval('<new-identity-sequence>', last_value, is_called)`, both values read in the same
transaction from the sequence relation itself (`SELECT last_value, is_called FROM <sequence>`)
— not from `pg_sequences.last_value` or `pg_sequence_last_value()`, which report NULL for a
never-advanced sequence and would turn the strict `setval` into a silent no-op. A never-advanced
source (`is_called = false`) therefore leaves the new sequence at the same not-yet-issued start
value rather than skipping it, and no sequence value is ever spliced into SQL text. Discovery
uses `pg_get_serial_sequence` and verifies the corresponding `pg_depend` ownership edge. The old
identity sequence is dropped with the old table. A change that drops an identity column removes
it from the handoff: the shadow has no column to carry the default, so the proof lists only the
identity columns the shadow kept, and that sequence too ends with the old table.

The shared counter puts a dependency edge in the direction an operator does not expect: the
shadow's default depends on the *source's* sequence. `DROP TABLE <source>` therefore fails
while a shadow exists, and the hint the server offers — `DROP TABLE <source> CASCADE` — drops
the shadow's identity default silently, leaving a shadow whose key column has no default at all.
Cleaning up after an aborted run drops the shadow **first**, never the source with `CASCADE`
(`DropShadow` drops exactly the shadow, without `CASCADE`, and `InspectShadow` refuses a shadow
whose identity default no longer points at the source's sequence); the same ordering governs
the D9 drop of the retained `_old` table, which by then owns nothing the live table depends on.

**Why.** Copy never advances an unrelated sequence, and the post-swap table preserves generation
kind, sequence name, and the source's exact issued-value state.

**Alternative considered → deferred.** Copying identity through `INCLUDING IDENTITY` creates an
independent sequence too early and obscures the state handoff.

**Where enforced.** `pkg/schemachange` shadow builder and cutover; ST-5.

### D6 — Preserve omitted TOAST values

**Decision.** v1 requires a table with a usable primary key whose replica identity is `DEFAULT`
or `FULL`, and never changes the user's replica identity: the shadow is set to the source's
(D2) and ST-5 refuses to swap if they differ. UPDATE apply is column-wise: only fields that
carry a value in the pgoutput new tuple are assigned, so an unchanged TOASTed field remains
untouched.

**Why.** Regardless of replica identity, pgoutput sends an unchanged out-of-line value in the new
tuple as an unchanged-TOAST marker (column type byte `u`) rather than its bytes: the column is
present in the tuple — the column count is always the full count — but carries no value.
`FULL` enlarges only the old tuple. Treating the marker as a value would corrupt the shadow.

**Alternative considered → rejected.** Requiring or setting `REPLICA IDENTITY FULL` does not
remove the marker; it only increases WAL and mutates user configuration.

**Where enforced.** `pkg/decode` and `pkg/applier`; CO-8, ST-6.

### D7 — Checksum through the destination types

**Decision.** Each chunk computes `sha256(string_agg(row_hash, ''::bytea ORDER BY pk))` on both sides,
where `row_hash` is `sha256(convert_to(row::text, getdatabaseencoding()))`; only the chunk's hash is rendered
as hex. Every compared source value is cast to the shadow column's type before its row hash is
formed; a column the statement retyped with `USING` is compared as that expression, cast to
the shadow column's type, so the source side hashes the value the copy put in the shadow rather
than what an explicit cast of the source column would make of it. SHA-256 rather than `md5`:
PostgreSQL built against OpenSSL routes `md5()` through it, and an OpenSSL in FIPS mode
refuses MD5, which would fail every pass on such a host; the digest
never leaves the process, so the hash has no compatibility surface.
The digest compares the copy list only: a generated column is absent from both the copy and the
comparison, since the shadow recomputes it on insert, and so are a dropped column and a column
the statement dropped and added again under the same name ([D1](#d1--no-durable-scratch-database)).

**Why.** One comparison shape proves the stored post-change representation for widening,
narrowing, and precision changes instead of comparing unlike textual representations.

**Alternative considered → deferred.** Operation-specific checksum SQL multiplies semantic edge
cases and test surfaces.

**Where enforced.** `pkg/checksum` — the `Verifier`'s digest statement casts every copy column
to the type the shadow declares on both sides, and on the source side carries the shadow
proof's `Conversions` in the converted columns' place (the generated-column half is planned);
CO-1, CO-2.

### D8 — Use deterministic bounded names

**Decision.** Shadow and retained-source names are `_pgsprite_<16-hex-hash-of-schema.table>_new`
and `_pgsprite_<16-hex-hash-of-schema.table>_old`. `LIKE` derives the shadow's index names — and
so the names of the primary-key, unique, and exclusion constraints those indexes back — from the
shadow's name, so cutover restores them: every index, extended-statistics object, and identity
sequence on the old table is renamed to `_pgsprite_<hash>_old_<16-hex-hash-of-dependent-name>`, and the shadow's
corresponding dependent is then renamed to the name the source dependent held
(`ALTER INDEX … RENAME` renames a constraint together with its index; `CHECK` constraints keep
their names under `LIKE` and need no rename). An extended-statistics object may live in another
schema than its table, and `LIKE` creates every copy in the shadow's schema, so each rename
happens in the schema the source's object lives in: the source's object takes its `_old` name
there, and the shadow's copy is moved there with `ALTER STATISTICS … SET SCHEMA` before it takes
the source's name; identity and owned sequences cannot leave their table's schema and need no
such move. `LIKE` keeps none of the source's index,
unique-constraint, or statistics names, so "corresponding" is established by **definition**, not
by name: indexed columns or expressions, access method, operator classes, uniqueness, and
predicate for an index; the column set and kinds for a statistics object. One difference is set
aside: PostgreSQL re-creates an index on a column the gated statement retypes for the new type,
re-deriving that type's default operator class and the column's own collation while keeping an
operator class or collation written in the index, so for a key column the statement retyped —
the same name on both sides, a different canonical type — the default operator class and the
column's own collation do not count, and everything else about the two definitions, a written
operator class or collation included, must still agree; an expression or a predicate over such
a column (the server may render either differently for the new type), and every column the
statement did not retype, is held to an exact match. Two source indexes with identical
definitions are interchangeable, so an arbitrary pairing between them restores an equivalent
catalog; two that are identical only once the set-aside facts are removed are not shown to be,
so the relaxed rule pairs neither and both stay unpaired. The post-swap catalog therefore
carries the user's names — `ON CONFLICT ON CONSTRAINT u_slot` keeps working and a later change
of the same table derives the same names — and only the old table's dependents wear the suffix.
A shared `serial`/`nextval` sequence is not a dependent of the old table and keeps its name (D5).
Every derived name is a fixed width — 30 bytes for the table names, 47 for a dependent's —
because both the table and the dependent enter the name as hashes, never as text; no source
name, however long, can push a derived name into the server's silent truncation at 63 bytes, so
the route has no name-length refusal. The hash has no inverse, but a derived relation always
lives in its source's schema, so `schemachange.SourceOfDerivedName` recovers the source by
recomputing each table's derived names in that one schema — the query an operator runs on
finding a `_pgsprite_…` relation they did not create. The lookup names every catalog relation,
function, and operator by schema, so its answer is the same on a caller-built pool whatever that
pool's `search_path` (CO-9).

**Why.** Stable names make catalog inspection and resume deterministic; restoring user names keeps
the swap invisible to code that names constraints; fixed-width hashed names make truncation, and
the collisions it would cause, unreachable.

**Alternative considered → deferred.** Random names simplify initial creation but make recovery
depend on extra durable mapping state.

**Where enforced.** `pkg/preflight` and `pkg/schemachange`; ST-2, ST-6.

### D9 — Drop the old table after commit by default

**Decision.** Cutover renames the source to the deterministic `_old` name. After commit, the
executor drops it in a separate bounded statement. `--keep-old` skips that drop.

**Why.** The default returns disk promptly without extending the atomic swap transaction. An
operator who needs an opt-in rollback window can retain the table.

**Alternative considered → deferred.** Retention by default doubles storage for an unbounded
period.

**Where enforced.** `pkg/schemachange`; LK-2, LK-4, ST-5.

### D10 — Cut over as soon as the gate passes

**Decision.** v1 has no `--defer-cutover`; successful fidelity and checksum gates proceed to a
bounded cutover attempt.

**Why.** A waiting state lengthens slot and disk exposure and adds control states without helping
the core online path.

**Alternative considered → deferred.** Operator-triggered deferred cutover remains a possible
later mode.

**Where enforced.** `pkg/schemachange`; CO-1, LK-2.

### D11 — Bound and reap logical-decoding state

**Decision.** Slot and single-table publication are both named `pgsprite_<8hex>`, where the hash
covers `database.schema.table`: a replication slot is cluster-wide while the checkpoint table
(D3) is per-database, so two databases holding a same-named table must not derive the same slot
name. If a slot of the derived name already exists for another database, or as a physical slot — a hash
collision or a foreign naming choice — preflight refuses (`copy-and-swap-slot-collision`) rather
than sharing or dropping it; a logical slot of the derived name in the current database is the
route's own earlier slot and is left to the reaper or the resume path. Preflight also sets the
engine's publication aside from the publication refusal by this exact derived name, so a
publication that merely wears the `pgsprite_` prefix is treated as somebody else's. The
slot is created and the checkpoint row that names it committed under the engine's advisory
lock on the slot's name (`checkpoint.Store.WithSlotLock`, transaction-scoped on a connection
dialled outside the pool and proven to be on the pool's cluster and database, so the claim's own work on the pool never waits on the seat the lock
sits in), which the reaper holds from its last read of the row to its drop, so a slot with no
row is an orphan and never a slot mid-claim. Preflight checks for a free slot under
`max_replication_slots` and two free senders under `max_wal_senders`. A run holds at most one
sender at a time: the slot is created on a replication connection that closes as soon as the
checkpoint row naming the slot commits, and the stream later decodes on a connection of its
own. The slot is created with an exported snapshot, but nothing imports it — the copy and the
stream meet at the slot's consistent point, which the row records as the applied position —
so the second free sender is a margin, not something the run uses.
Slot lag has a byte ceiling, default 1 GiB; crossing it aborts
fail closed. It is hard for the WAL the stream has yet to confirm; the WAL the slot retains may
stand over it for the server's release interval plus one cycle (the cycle capped at the release
interval), and a reading past three times the ceiling ends the run at once, grace or not. The
volume needs headroom of about the cluster's WAL rate (the copy's own writes and other databases
included) times that grace above the ceiling, and at most about two ceilings plus one cycle of
that rate, since the hard limit is judged on each cycle's reading; the slot keeps retaining WAL
after a stop until the run resumes or is abandoned (ST-3). The
ceiling itself must hold that grace's worth of the cluster's WAL too, with margin: while a
transaction is in progress at a running-transactions record, the server releases the slot only
to the record before, so on a busy source the slot keeps between one and two release intervals
of writes with the stream caught up, and a ceiling below one release interval and a cycle of them
stays crossed through every release. A slot sized that way peaks at about twice its ceiling just
before a release, so the hard limit sits a ceiling above that. The reaper, `checkpoint.Store.ReapOrphanSlots`, drops orphan `pgsprite_*` slots
that belong to the current database (`pg_replication_slots.database = current_database()`), decode
with `pgoutput`, are inactive (`active_pid IS NULL`), and whose checkpoint row is absent or terminal; slots of other
databases are never inspected, let alone dropped. Nothing runs it at startup in this build: an
operator runs it with `pg-sprite reap` (`--dry-run` lists what a pass would drop and drops nothing,
through the read-only `Store.PreviewOrphanSlots`, which sorts the slots with the same rule and
reports its orphans in `WouldDrop`), or
an orchestrator calls it as a library to reclaim orphans; failing that, PostgreSQL's own
`SELECT pg_drop_replication_slot('<name>')` on the slot's database drops the slot (the
publication of the same name is dropped separately with `DROP PUBLICATION`), after confirming
no checkpoint row in a non-terminal phase still names it. Slot inspection treats
`pg_replication_slots.wal_status = 'lost'` as lost state.

A host reaps with the connection config its runs use, on the database they run in. The pass is
safe to run at any time, including while a schema change is in flight: it keeps every slot a
live row names or a process holds, and waits on the slot's lock for a run that is claiming one.
It stops at the first drop that fails and returns the slots sorted so far, and the one it stopped
at in `Failed`, beside the error. The drop takes the slot before the publication of the same
name, so a slot whose publication is then refused as not the route's, or fails to drop, is gone
and in `Dropped` as well as `Failed`, and the error (`decode.ErrSlotDroppedPublicationLeft`,
joined with the publication's own error) names the publication left for the operator. A drop
the server ran whose replication connection then fails to close is judged by the catalog on the
store's pool, read once more if the first read fails: a slot no longer there is dropped like any
other, publication and all, in `Dropped` with the close's error on `Unclosed`
(`decode.ErrSlotDroppedConnectionNotClosed`), and the pass goes on; a slot of the name still
there stops the pass at it, in `Failed` alone, publication kept.

A host that calls `decode.DropSlot` or `decode.DropIdleSlot` itself reads the drop's outcome from
the error:

- `nil`: the slot and the publication of its name are gone.
- `decode.ErrSlotDroppedConnectionNotClosed`: both are gone; only the drop's replication
  connection failed to close, and the close's error is in the chain.
- `decode.ErrSlotDroppedPublicationLeft`: the slot is gone; the publication the error names is
  left.
- Any other error: the publication is left, and the slot may be too. It is gone only when the
  server ran the drop and its reply was lost, so a host that must know reads `decode.InspectSlot`.

```go
// reapOrphans drops the engine's orphan slots in the database cfg names.
func reapOrphans(ctx context.Context, cfg dbconn.Config) error {
	pool, err := dbconn.NewPool(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return err
	}
	reaped, err := store.ReapOrphanSlots(ctx, cfg)
	if errors.Is(err, checkpoint.ErrTableMissing) {
		return nil // no schema change has run in this database, so it has no engine slots
	}
	// A pass that stopped still dropped what it lists, so log the report before the error.
	for _, unclosed := range reaped.Unclosed {
		// Dropped, publication and all; only the drop's connection failed to close.
		slog.Warn("orphan slot dropped; its replication connection failed to close",
			"slot", unclosed.Slot, "error", unclosed.Err)
	}
	slog.Info("reaped orphan slots",
		"dropped", reaped.Dropped, "failed", reaped.Failed, "live", reaped.Live,
		"active", reaped.Active, "foreign", reaped.Foreign,
		"publication_left", errors.Is(err, decode.ErrSlotDroppedPublicationLeft))
	if err != nil {
		return fmt.Errorf("reap orphan slots: %w", err)
	}
	return nil
}
```

`Dropped` are the orphans it removed with their publications, except the last entry of a pass
that stopped with `decode.ErrSlotDroppedPublicationLeft`, whose publication the error names;
`Live` and `Active` are kept and left for a later pass; `Foreign` names wear the `pgsprite_`
prefix without the engine's shape and are never dropped.

**Why.** A slot is durable cluster state that can retain unbounded WAL unless ownership and a
hard limit are explicit — and because it is cluster state, ownership must be established per
database, or a reaper in one database would push another's in-flight change into ST-4 slot loss.

**Alternative considered → deferred.** Best-effort cleanup alone cannot cover process death.

**Where enforced.** `pkg/decode` (`CreateSlot` creates the publication and then the slot under the derived name, on a replication connection proven to be on the pool's own cluster and database; `DropSlot` drops only a logical slot of the pool's own database, over a connection proven the same way, and only a publication of the shape `CreateSlot` makes, treating any other slot or publication of the name as foreign; `InspectSlot` reads `wal_status` and two measures of WAL — retained, what the slot keeps on the volume, and unconfirmed, what its consumer has yet to confirm — both unknown rather than zero on a server in recovery, with the server's own account of a lost slot — `invalidation_reason`, `conflicting`, `inactive_since` — where the server version carries it; `SlotStatus.LostState` is the one reading of a status as lost and the `SlotLostError` it returns names the server's cause or says none was reported; `SlotLagWatch` judges successive readings of a slot against the ceiling — lost before any measure, unknown never read as nothing retained, unconfirmed WAL over the ceiling a typed `SlotLagExceededError` on one reading, retained WAL over it the same error once it has stayed there for a grace of the server's release interval plus the consumer's cycle, since the server releases confirmed WAL only at the running-transactions records it logs on that interval, or at once, grace or not, past three times the ceiling), `pkg/checkpoint` (`Store.ReapOrphanSlots` is the reaper: it lists the logical, engine-prefixed slots of `current_database()` and then reads the non-terminal checkpoint rows that name them, and re-reads each slot's row right before dropping it, under the engine's lock on the slot's name, which is the read that decides; a slot no live row names is dropped through `DropIdleSlot`, which refuses a held slot rather than wait for its holder, so whether a slot is held is judged at the drop; a slot a live row names, a slot a process holds, and a name wearing the prefix without the engine's shape are reported and left, and a database without the checkpoint table is refused rather than read as all orphans), `pkg/applier` (`Catchup` ends every cycle by inspecting the stream's slot and judging it against `CatchupOptions.SlotLagCeiling`, default `decode.DefaultSlotLagCeiling`, which cannot be set below one byte; a vanished slot is `SlotLostError`), `pkg/schemachange` (`InspectResume` reads a checkpoint row against the catalog and answers clean or reconcile; `Reconciler.Reconcile` is the ST-4 reconcile mode — row to `reconciling`, drop whatever bears the derived name, fresh slot, repair pass, row back to the phase the watermark says, the row and the slot under `WithSlotLock`; `Runner.Run` on a decoding target creates the slot and the row that names it under `WithSlotLock`, leaves a stopped run's slot under its row for the next `Run` to reopen the stream from — a lag-ceiling abort included, though a slot that already holds more unconfirmed WAL than the resume's ceiling is refused as `resume-slot-backlog` before the stream opens, since the first cycle's reading is expected to stop it — and drops the slot once the swap has committed), and `pkg/preflight` (`CopySwapDecodingName` derives the name; `CheckCopySwapEnvironment` refuses the collision); ST-3, ST-4, ST-6.

### D12 — Throttle by chunk time and slot lag

**Decision.** The copier adjusts chunk size toward a 500 ms target. A live run's copier also waits
before each chunk while the stream has more WAL unconfirmed than a quarter of D11's slot lag
ceiling, for at most a minute a chunk; the ceiling itself still ends a run that crosses it.

**Why.** Time-targeted chunks adapt to row width and server capacity while keeping feedback and
checkpoint intervals bounded.

The copy is the largest writer a live run adds to the source. Every chunk it inserts into the
shadow is WAL the slot's backend has to read past before it reaches the application's next
change, so a copy that writes faster than the stream is confirmed carries the slot to the ceiling
by itself, and the run ends on its own work. Holding the copy back keeps the ceiling for lag the
copy did not cause. The pace reads only the ceiling's unconfirmed measure, so it guards against a
`stream-behind` stop. Retained WAL, which the server releases only every
`RestartReleaseInterval` and on a busy source only up to the record before, is not part of the
reading: a copy that writes more than the ceiling's worth of WAL per release interval and cycle
can still end the run `wal-retained` with the stream caught up.

The mark is a quarter of the ceiling, not the ceiling, because a wait holds back only the next
chunk: the chunks every worker already has in flight still land, the source keeps taking writes,
and the reading is the catch-up's own, as old as the catch-up cycle in progress. The wait is a
brake and not a gate: a worker held for the full minute claims its chunk anyway. A wait that runs
out with the lag no lower than when it began also releases the pace until a reading is back
within the mark, because a minute in which the held worker wrote nothing and the lag did not fall
shows the copy is not its cause. Lag the copy did not cause therefore costs the copy one minute,
not one per chunk, and never stops it. Lag that fell during the wait is draining, which is the
copy's own lag being confirmed, so the pace stays armed and each worker claims one chunk a minute
until a reading is back within the mark. A waiting worker stops waiting once every chunk has been
claimed, so a copy that ends with the lag over the mark does not wait a minute after its last
chunk. Ending the run stays the ceiling's job (ST-3). The share and the wait are fixed, not options: the
ceiling is the one bound a host sets, and moving it moves the mark with it, so a host never has a
pace that waits on lag the ceiling allows or a mark above the point that ends the run. A worker
waits before it claims a chunk, never with one open, so a held-back copy keeps none of the keys
the applier is waiting to write.

**Alternative considered → deferred.** Replica-lag-based throttling needs topology-specific
observation and policy.

**Where enforced.** `pkg/copier` (`Chunker`: chunks are sized in rows and cut by keyset from the
live table, so sparse and dense key spaces yield equal work per chunk; each timing feedback scales
the measured chunk's own row count toward the target by at most a factor of two, within a configured
floor and ceiling, so concurrent workers' reports do not compound; `Copier` times each chunk from claim to commit on an injected clock and feeds it back; `Pace`: a worker waits before a chunk claim while the backlog its caller measures is over a mark, bounded per chunk, and `Paced` counts the waits), `pkg/schemachange` (`Runner` sets the pace on the live route alone, from its catch-up's per-cycle `Status().Lag()` against a quarter of the run's slot lag ceiling, refuses a pace the caller sets, and reports the waits on `Result.CopyPaced`, and on the `SlotLagExceededError` of a run the ceiling stopped), `pkg/decode` (`SlotLagWatch`), and `pkg/applier` (`Catchup` judges the slot every cycle); LK-3, ST-3.

### D13 — Recover unique-secondary-key moves batch-wide

**Decision.** A buffered flush applies the CO-5 buffer — one merged image or deletion per primary
key, with no statement order to preserve — in one transaction as key-targeted upserts and
column-wise updates (D6) plus deletes. Flush boundaries fall on source commit boundaries, so a
batch never holds half of a source transaction. On SQLSTATE `23505` the applier rolls back to the
flush's savepoint and reapplies the whole batch as delete-all-then-insert-all: it deletes every
key in the batch, then inserts every surviving image. CO-6's test obligation is that this
converges under test; its fixed vector is `seats(id int PRIMARY KEY, slot text UNIQUE)`
holding `(1,'A'),(2,'B')` with the batch `{1→'B', 2→'A'}`
(`TestFlushConvergesAUniqueExchange`).

The fallback inserts whole rows, so it needs complete images where the primary path needs only
present columns. Two rules supply them. First, the CO-5 buffer merges rather than replaces: a
newer UPDATE image overlays only its present columns onto the buffered image for that key, so an
unchanged-TOAST marker (`u`, D6) survives dedup only when no buffered image for the key ever
carried that column's value — that is, the value lives in a shadow row the batch did not
create: the row for the key itself, or, when the UPDATE moved the primary key
(`ChangeEvent.OldKey` set), the row for the old key, since a key-moving UPDATE emits a
marker-bearing image under a key the shadow has never held — and when the row moved more than
once inside the window, the old key is the one the row **started at**, the only key whose shadow
row can hold its pre-buffer version (CO-5). Second, before the fallback deletes
anything it completes every surviving image that still carries a marker by reading those columns
from the current shadow row — the row for `Key`, or for `OldKey` when the image carries one
(`SELECT … FOR UPDATE` on the affected keys, in the same transaction, after the savepoint
rollback; the old key's row is still present because completion runs before any delete); by
CO-8 the shadow's stored value is exactly the value the marker stands for. That read presumes
the shadow row is present, which holds only under one of the two chunk-overlap disciplines CO-4
admits: a key inside an in-flight chunk may have its flush **deferred** until the chunk lands, or may be
flushed now with a tombstone retained and re-applied afterwards
([low-level-design](low-level-design.md#copy-and-apply-ordering-the-core-correctness-subtlety)).
Under tombstone retention a marker-bearing UPDATE for such a key would flush while the copier
has not yet written the row, and the fallback would find no shadow row on a permitted
interleaving. D13 therefore fixes the applier's choice: a flush that touches any key inside an
in-flight chunk is deferred until that chunk lands (chunk copy and backlog flush mutually
excluded per overlapping key range); the tombstone-retention form is not available to the v1
applier. With that discipline, the row a marker-bearing image of a key that did not move stands
for pre-exists on the source under that key, so the key is either above the cut frontier
(discarded under CO-4 at drain) or inside an in-flight chunk (whose flush is deferred) — and the
shadow holds its row, unless the source deleted the row before the chunk covering the key read
it: that chunk never copied it, and the DELETE has not reached the stream yet. Absence is
therefore not by itself a protocol error. Before it writes, the flush checks that the shadow
holds a row for every such image, in one statement that also reads the server's
`pg_current_wal_insert_lsn()`. For an absent row it writes nothing and invents nothing: it
returns the image in `Result.Held` with that position and `Entry.AbsenceAwaited` set, and the
buffer takes it back (`Buffer.Hold`) and lets it in once the stream has delivered every change
committed at or below that position (`Buffer.Release`). The deletion that explains the absence
committed before the chunk's read, which came before the check, so by then the stream has
delivered it: a DELETE has replaced the image with a delete marker, and a later INSERT with a
whole image, each applied as any other entry. An image that comes back with the flag still set
— even if UPDATEs delivered meanwhile have filled in every marker — is one the stream still holds
live under a key whose shadow row is absent, which no ordering of source changes produces: the
applier aborts the change fail closed (CO-8). A moved image is different: its old key's shadow row
holds the row's pre-buffer version only if the chunk covering the old key was read **before** the
move. A move captured while the old key was uncut, or inside a chunk read after the move, leaves
no shadow row under either key, and the buffer cannot tell the two histories apart. And when the
source puts **another row** at the old key before the copier reads it — an INSERT, a different
row's move onto it, or an UPDATE of a key the buffer does not hold — the chunk the copier reads
copies that row, so the old key's shadow row is present but is not this row's; the buffer sees the
reuse when the event arrives, marks every buffered image that left the key (`Entry.OldKeyReused`,
inherited through a chain of moves; a row returning to the key it started at is not a reuse),
and a flagged image is never completed from the old key's shadow row. The flush therefore reads
a moved image's completion from the old key's shadow row when that row is present and the image
is not flagged, and otherwise from the **source** row under `Key`, in the flush's transaction.
Neither read is the value the marker stood for by construction: the shadow row under the old
key was copied live and the source row is live, so either can already hold a change the stream
has not delivered — most sharply, another row's value, when a later source transaction put a
different row at the key. The flush does not write a completion it read this way. It returns
the image with its completion and the server's `pg_current_wal_insert_lsn()` at the read, taken
in the same statement, as a `HeldImage`; the buffer takes it back (`Buffer.Hold`) with the
completion pending, and `Drain` keeps the image until the stream has delivered every change
committed at or below that position (`Buffer.Release`). A change that could have been what the
read saw arrives before then as an event for the key — an UPDATE keeps the completion pending
and overlays its own values, so a value the stream delivered is never replaced by a read; any
event that replaces the key's entry, or reuses the image's old key, drops the completion, since
the read may have seen that event's row. A completion that survives to its release was read
from a row no event has touched since, so the stream knows the same row under the key and the
value is the marker's own; the next drain flushes the whole image. An image neither row can
complete is a key the source no longer holds — a later event deletes or moves it again — and the
flush writes a delete marker at `Key` rather than invent a value or leave a row the batch did
not land. The buffer keeps the image and the old key's entry together across the drain (CO-4)
so the old key's row is neither deleted nor copied between the read and the apply, and the
drained `Batch` names the images to complete in `CompleteFirst`, as copies of its `Entries`:
`Entries` are in key order, which puts a moved image after or before the delete marker at its
old key as the keys happen to sort, so the flush reads every completion `CompleteFirst` names
before it writes anything, rather than reading the batch in slice order. The column-wise pass
writes every delete marker before any image, so a row that moved to a lower key while keeping a
unique value finds its old row gone before its upsert; a batch that moves a unique value
between rows still collides, and the fallback catches SQLSTATE `23P01` (an exclusion constraint)
as it does `23505`, since an exclusion over a moved value fails the same way. CO-6's second test
vector therefore moves the primary key of a row whose out-of-line column is untouched, and
asserts the image is held with the old key's value and flushes complete once released; a third
vector moves a row whose old key never landed and asserts the hold carries the source's value;
a fourth puts another row at the old key after the move and asserts the held image never takes
that row's value.

**Why.** PostgreSQL's targeted `ON CONFLICT` cannot by itself move one unique secondary value
between rows, and neither can per-key retry: for the cyclic exchange above, a delete-then-insert
pair collides in both orders, so a per-pair loop reaches no fixed point. Deleting every key in the
batch first leaves no row that can collide with the inserts, so the batch-wide form converges in
one pass — provided every inserted image is complete, which the two rules above guarantee
without inventing a value for an omitted column.

**Alternative considered → rejected.** Per-key delete-then-insert retry cannot converge on a
cyclic exchange. Ignoring secondary conflicts would leave convergence to the checksum rather
than the applier. Restricting the fallback to batches whose images are already complete would
leave a cyclic exchange that touches a TOASTed row with no converging path at all.

**Where enforced.** `pkg/applier`; CO-5, CO-6.

### D14 — Make divergence policy explicit

**Decision.** A run verifies under `abort`, and no flag or option selects another policy:
`Runner.Run` passes `DivergenceAbort` to its one pass, quiesced or live. `repair` is a
`pkg/checksum` policy a library caller of `Check` or `CheckLive` can choose, and the parser a
setting goes through (`ParseDivergencePolicy`) accepts `abort` and `repair` and refuses
`recopy`; no CLI flag reaches it yet. After slot loss, resume internally selects `recopy` — the
repair without its reread — for one pass at or below the watermark, and the run's next pass,
under `abort`, is the proof.

**Why.** Ordinary divergence indicates a correctness defect; slot-loss reconciliation is the one
mode where known missing changes require repair. The mode must not be inferred from wiring.

**Alternative considered → deferred.** A universal repair default can conceal executor defects.

**Where enforced.** `pkg/checksum` `Check` takes a `DivergencePolicy` on every pass and refuses
the zero value (`ErrNoDivergencePolicy`); `abort` returns a `DivergenceError` with the shadow
untouched, `repair` recopies every differing chunk with the copier's own statement in one
transaction and reads each again, `recopy` is the same recopy with no reread, and a pass that
recopied anything under either mints no proof. `pkg/schemachange` selects `recopy` in exactly one
place: `Reconciler.Reconcile`, the ST-4 reconcile mode, whose one pass runs at or below the
checkpointed watermark after a fresh slot is in place, so the only changes it can be recopying
are the ones the lost slot missed — and the source is live while it runs, so a reread would
refuse a chunk a write landed on after the recopy that the new slot already carries; every other
pass takes the caller's policy; CO-2, CO-3, ST-4. In the catch-up stage the caller's policy runs
through `CheckLive`, which settles every differing chunk against the catch-up's confirmed
position before it judges the chunk divergent, and which refuses `recopy`, so no live pass
ever recopies without reading again; it is the shape of Spirit's lockless checker (issue #1233,
the checksum no longer taking the table lock and instead rereading a differing chunk once the
replication client has applied past it), carried over as an idea, not as code. The compare and the recopy are separate
statements against a live source, so a source that moves a unique value from a row in a chunk
the compare read equal to a row in a differing chunk, in the window between them, makes the
recopy's insert collide with the shadow row the compare left alone (SQLSTATE `23505` or
`23P01`). Under `recopy` the one transaction rolls back and the pass compares again: both
chunks now differ, and the recopy cut from that comparison lands. The pass recopies up to
`Options.RecopyAttempts` times (`DefaultRecopyAttempts` when unset; the re-compare is the wait
between attempts, no backoff), counts every collision in `Outcome.Collisions`, reports the
comparison the last recopy was cut from as `Outcome.Report`, and ends in the last collision's
error, as the server raised it, when every attempt collides — the row then stays in
`reconciling` and the next attempt restarts the reconcile. Comparing again clears a collision
only when the colliding shadow row is inside the comparison, and a reconcile on resume compares
only through the row's watermark, so before its pass it clears the shadow above a partial
watermark through `copier.ClearAbove` — the same clear the copier that resumes from the
watermark runs first (CO-4) — leaving every shadow row inside the comparison. The clear runs
before the reconcile touches the slot, so a new slot retains WAL only while the pass runs.
Under `repair` the collision is the pass's error: a repair assumes the source rows it recopies
hold still.

### D15 — Capture changes with pgoutput

**Decision.** `pkg/decode` uses pinned `jackc/pglogrepl` with PostgreSQL's built-in `pgoutput`
plugin. Trigger capture remains the documented alternative in
[change-capture-tradeoff.md](change-capture-tradeoff.md), but is not built in v1.

**Why.** Logical decoding keeps synchronous work out of application writes, while pglogrepl owns
the load-bearing streaming-replication and pgoutput wire expertise.

**Alternative considered → deferred.** Trigger capture supports clusters without logical
decoding but adds write-path availability and amplification costs.

**Where enforced.** `pkg/decode` and `pkg/preflight`; ST-3, ST-4, ST-6.

### D16 — Wait outside the lock queue before the cutover lock

**Decision.** The swap requests `ACCESS EXCLUSIVE` only when no reader or writer is seen holding
the source or the shadow. It uses the native steps' wait (`executor.AwaitAccessExclusive`): two
reads of `pg_locks` 200 ms apart, and a transaction seen holding `ACCESS SHARE`, `ROW SHARE`, or
`ROW EXCLUSIVE` on either table in both is a holder to wait out. The wait runs in two places:

- **A live run, before its capture ends.** After the gate, the run waits while the capture still
  applies the stream, for at most the cutover's whole retry window, `LockAttempts` ×
  `lock_timeout` plus the backoffs between them (20 s at the defaults). The slot keeps confirming
  and its lag ceiling still stops the run for the whole wait, and the drain under the lock has
  only what arrives after the wait to apply. A holder that outlasts the window stops the run
  before its row says `cutover`, as `executor.LingeringHolderError` (code `budget-lock-exceeded`)
  naming the holder's backend, state, transaction age, application name, and query start, never
  its query text; the row stays in `verifying` and the slot stays, and the next run catches up,
  verifies, and cuts over.
- **Every swap attempt.** Each attempt waits for at most its own `lock_timeout`, the time it would
  otherwise spend in the queue. An attempt whose holder outlasts that begins no transaction and
  counts as a failed attempt, so the attempts and backoffs bound the cutover as before, and
  `ErrLockRetriesExhausted` (through `*LockRetriesExhaustedError`) wraps the last holder's error. This covers a quiesced run, a caller
  of `Cutover`, and a holder that arrives after a live run's capture ended.

`Runner.Discard` makes the same wait, as one attempt does, before it takes a quiesced run's write
fence off the source: `DROP TRIGGER` takes `ACCESS EXCLUSIVE` on the source, so the discard waits
for at most its `lock_timeout`, and a holder that outlasts that stops the discard with
`executor.LingeringHolderError` before the lock is requested, the shadow already dropped and the
fence and the row standing for a second discard. The discard's shadow drop does not wait: `DROP
TABLE` on the shadow locks the shadow, its indexes, and its TOAST table and nothing of the source's.

While a run waits, its tracker carries `detail.lock_holder_wait` naming the holder's backend.

**The budget is the operator's.** `LockAttempts` (1 to `schemachange.MaxLockAttempts`, 10;
default 5) and the cutover's `lock_timeout` (default 3 s, shorter than half the swap's
`statement_timeout`: the swap's one `LOCK TABLE` waits for the source and the shadow in turn,
each wait under `lock_timeout`, and two waits that reach the statement timeout end the attempts
unretried)
reach the swap from `migrate.CopySwapOptions.CutoverLockAttempts` and `LockTimeout`, and on
the CLI from `--cutover-attempts` and the shared `--lock-timeout`, the same lock budget every
native step runs under. They set both the live run's window and each attempt's wait, so one pair
of numbers says how long a reader-blocked cutover lasts: 2 × 1 s plus a 0.5 s backoff stops one in
2.5 s. The backoff stays the engine's: it only spaces the attempts, and the attempts and the lock
timeout already set the window. An exhausted swap returns `*LockRetriesExhaustedError`, which
names its attempts and matches `ErrLockRetriesExhausted`. The budget is not checkpointed: it is a
property of each run, and a resume may pass another.

**Why.** A `LOCK TABLE` behind a reader waits at the head of the lock queue, and every reader and
writer arriving after it waits behind the request, so each attempt stalled the application for
its whole `lock_timeout` even though no attempt could succeed. Waiting outside the queue costs the
application nothing, and the swap's own bound is unchanged.

**What the wait does not cover.** A reader that arrives between the last read of `pg_locks` and
the `LOCK TABLE` is still queued behind; the attempt's `lock_timeout` caps that stall, as it
capped every attempt before. A holder of a stronger mode (another schema change, `VACUUM`,
`CREATE INDEX CONCURRENTLY`) and a session queued with no lock granted are not waited on: waiting
cannot outlast maintenance, and autovacuum yields only to a lock request, so those are left to
the attempt's `lock_timeout` and retries. The live run's own flushes hold both tables briefly; one
seen in both reads extends the wait by a read, and the flush ends within its own budget.

**What the wait cannot pass.** The wait passes once two reads of `pg_locks`, 200 ms apart, share
no reader or writer of either table. A table whose transactions overlap without a break, each
shorter than the window but with the next already open when one ends, never gives two such
reads, so the run stops with `budget-lock-exceeded` every time, where a queued `LOCK TABLE`
would have been granted the moment the first of them finished. That stop is the intended trade:
a run that stops costs the application nothing, and a queued request stalls every session behind
it. Retrying does not help such a table; quiesce or shorten its transactions first, and then
resume.

**Alternative considered → rejected.** Waiting only inside `Cutover`, after the capture ends:
the stream would go unconfirmed for the whole wait and every change of it would be applied by the
drain under `ACCESS EXCLUSIVE`. Restarting the capture between attempts would keep it running but
reopens the stream per attempt for no gain over waiting before the capture ends.

**One lock timeout for the whole run.** `LockTimeout` is not the cutover's alone: `pkg/migrate`
hands the same value to every step of the run that locks the source, the shadow, or the retained
source — `RunOptions.Shadow` (the shadow build, the write fence's install and removal, the gate,
the inspections, and the old-table drop), `Copier` (unless the host set the copier's own),
`Checksum`, `Applier`, and `Cutover` — so a run told to give way after one second does so at the
old-table drop as at the swap, and each such stop leaves the row for the next run to resume. Zero
keeps every step's own default. The engine's own objects keep their bounds: the checkpoint table,
the advisory table lock, and the slot conflict with no application session, and `CREATE
PUBLICATION … FOR TABLE` takes `SHARE UPDATE EXCLUSIVE`, which no reader or writer conflicts
with, under the pool's session `lock_timeout`, which the CLI sets from the same flag.

**Where enforced.** `pkg/schemachange` (`awaitSwapLocks`, `Runner.awaitCutoverLocks`, and the
budget's bounds in `CutoverOptions.validate`) over `pkg/executor` (`AwaitAccessExclusive`); the
run-wide lock timeout in `pkg/migrate` (`CopySwapOptions.runOptions`, and its bounds in
`validateLockBudgets`); LK-2.

## Live verification

`Verifier.CheckLive` is the checksum pass for the catch-up stage: the source is written while
the pass runs and the stream, through `applier.Catchup`, is the shadow's only other writer. The
sweep is `Check`'s — every chunk cut and digested on both sides in one `REPEATABLE READ`
snapshot — but a chunk that differs in the sweep is not yet a finding, because the shadow may
simply not have received the source's latest writes. The pass settles each differing chunk
before it decides anything.

**Marking a read.** In the chunk's own transaction, after both digests, the pass writes a
marker to the WAL: `pg_logical_emit_message(false, 'pgsprite', '')`, a non-transactional
logical message with an empty payload, and keeps the position the server returns for it.
Every transaction the snapshot saw committed before the marker, so once the catch-up has
confirmed past the marker's position (`ConfirmedSource.Confirmed`, which `applier.Catchup`
satisfies, as it does `FlushGate`, the hold a live repair takes on its flushes), every source
change the read saw is in the shadow. The marker is used rather than
`pg_current_wal_insert_lsn()` because the walsender decodes only flushed WAL, and the insert
position can sit in a tail that nothing flushes while another session holds a transaction
open after its last write; a catch-up cannot confirm what the walsender cannot read, and the
pass would report a caught-up stream as lagging. The message is written at once and the
marking transaction's commit asks the WAL writer to flush through it, so the stream reads past
it whatever else is open. The message names no table and the stream does not ask for
messages, so the decoder skips it and nothing is written to the shadow.

**Reading the rows.** A chunk the sweep finds differing is judged key by key, not as a whole:
under sustained writes a chunk as a whole never holds still between two reads, yet every one
of its keys can be accounted for. So in the chunk's own transaction, after both digests have
disagreed, the pass reads every row of the chunk on both sides with the digest statement's
companion — the same per-row `sha256` over the same key range, returned with its key in key
order instead of aggregated (`rowsSQL`) — and derives each side's chunk digest from those
rows. A derived digest that does not equal the one the server aggregated in the same snapshot
is a pass whose two renderings of one chunk do not describe the same rows, and it fails closed
(CO-1, `ErrInvariantViolation`) rather than judge anything from them. Rereads read only the
rows; their digests are derived.

**Settling.** The pass waits for the catch-up to confirm past the marker — polled every
`LiveOptions.Poll`, for as many polls as fit in `LiveOptions.SettleWait` — reads the chunk's
rows again in a fresh snapshot, and judges every key either read holds on either side across
the two reads (a side holding no row for a key reads as the zero hash, so an insert on one
side compares unequal to an absence on the other):

| The reread finds, for one key | Verdict |
| --- | --- |
| both sides equal | settled |
| the shadow holding exactly what the earlier read saw on the source, the source having moved on | settled — the shadow caught up to a known source state and the newer change is still in the stream; a key inserted on the source since the earlier read is this case, the shadow holding the nothing the earlier read saw |
| the source or the shadow moved and the sides still differ | hot |
| neither side moved across a confirmed position and the sides still differ | diverged |

| The chunk's keys | Counts as |
| --- | --- |
| every key settled | clean (`Report.Settled`) |
| any key diverged | a confirmed divergence (`Report.Mismatches`), with the digests of the last read |
| no key diverged, some keys hot | another reread, judging only the keys still hot, up to `LiveOptions.Attempts` in all, then `*UnresolvedError` (cause `hot`, `Keys` the number still changing, `HotKeys` the lowest few of them, which the message names), or its keys left for the swap when the pass may leave them (see Outcomes) |
| the catch-up did not confirm past the marker within the wait | `*UnresolvedError` (cause `lagging`) |

A key settled at one reread is concluded as of that read, and the stream carries every write
to it since, so the rereads after the first judge only the keys the one before left hot. Every
differing chunk is settled, so one chunk that will not settle does not hide a divergence in
another; the `Report` counts the unsettled chunks (`Report.Unsettled`) beside the settled ones
and lists the confirmed divergences. The sweep holds the rows of a differing chunk in memory,
a key and a hash per row on each side, until the chunk settles, and it holds a few such chunks
at most (`heldChunks`): once it holds that many it settles them before it reads on, so the rows
a pass holds are bounded by the chunker's largest chunk, never by the table or by how much of it
differs, and the catch-up still confirms past the earlier held chunks' markers while the sweep
reads the later ones.

**Outcomes.** A pass whose every chunk is equal or settled mints the proofs as `Check` does,
and the `VerifiedShadow` records that a live pass minted it (`VerifiedShadow.Live`): the shadow
equals the source as of the positions the pass settled against, and every change since is
still in the stream. A pass with unsettled chunks and no divergence returns the first as an
`*UnresolvedError`: not a finding about the data, the shadow as the pass found it, for the
caller to run the pass again once the catch-up has confirmed further or the source is quieter.
A key written faster than the pass can read it twice never holds still, so no later pass
settles it either. A caller can let the pass leave such keys for the swap
(`LiveOptions.CarryKeys`, at most `MaxCarryKeys`): a pass through the complete watermark that
confirmed no divergence, left no chunk lagging, and left no more keys changing than that
returns no error and a live `VerifiedShadow` naming them (`VerifiedShadow.Carried`,
`Report.Carried`), with no `CleanWatermark`, the chunks still counted in `Report.Unsettled`.
Every other key of those chunks was judged equal or settled; the proof says nothing about the
named ones. More keys than the pass may leave, a lagging chunk, or a partial watermark keeps
the `*UnresolvedError`; the option is zero unless set, and then every chunk that will not
settle is one. `schemachange.Runner` sets it to `MaxCarryKeys` unless the caller names a
smaller bound (`RunOptions.Live.CarryKeys`), because its swap compares the keys the pass
leaves.
Under `abort` a confirmed divergence is a `*DivergenceError` with the shadow untouched, whether
or not other chunks were unsettled. Under `repair` every confirmed divergence is recopied in
one guarded transaction with the catch-up's flushes held off the shadow for as long as it
runs: the pass first takes the hold in Go (`LiveOptions.Flushes`, a `FlushGate`;
`applier.Catchup.Pause` returns once no flush is in flight and lets none start until its
resume), so no flush interleaves with the delete and the copy, no flush waits behind the
recopy's lock and runs out its `lock_timeout` however long the recopy takes, and the
catch-up keeps reading and confirming the stream under the hold — answering the
walsender's keepalives, buffering what the source writes, and confirming no further than
the oldest buffered change (ST-4) — so the first cycle after the resume flushes what the
hold buffered. The recopy transaction still takes `SHARE MODE` on the shadow, as the
guarantee against every other writer: a flush the gate does not hold, or a writer that is
not the stream's, waits until the recopy commits (the flushes that then land replay images
the recopy already holds, or changes committed after it); the pass marks the WAL after the
copy and before the commit, resumes the flushes once the recopy has committed, waits for the
catch-up to confirm past the marker, and settles each repaired chunk the same way — a
confirmed divergence after its repair is a `*RepairError` (CO-2), and a pass whose repairs
all took but which left other chunks unsettled returns the first of them as an
`*UnresolvedError` with the repairs committed and listed. A pass with repairs mints no proof.
`recopy` is refused for a live pass, since it reads nothing again and a live pass settles what
it recopies (CO-3). The hold lasts for the whole recopy, so a divergence that spans many
chunks buffers the stream's changes for as long as the copy takes, one buffer entry per
changed key, holding its full column values; no flush's `lock_timeout` ends the hold, and the
slot retains the WAL below the oldest buffered change until the resume lets it flush. Every
cycle under the hold still checks the slot, so a hold under which the stream's unconfirmed
WAL outgrows the slot's WAL ceiling ends the catch-up with `SlotLagExceededError` (ST-3, fail
closed) and the pass then reports the chunk `lagging`: under heavy writes that ceiling is the
bound that fires first. `applier.Status.FlushesHeld` reports the hold while it lasts, so a caller watching
`Lag` grow and `Applied` stand still can tell a repair holding the flushes from a stalled
catch-up.

**At the swap.** `GateCutover` accepts a live proof like a quiesced one. `Cutover` refuses a
live proof handed to it with no `DrainFunc` (`cutover-undrained`, CO-1): the proof covers the
shadow only up to the positions the pass settled against, and the drain is what applies the
rest of the stream under the swap's `ACCESS EXCLUSIVE` lock, after which no row can change
before the rename. A caller that stops the stream and re-verifies with a quiesced `Check`
holds a proof that needs no drain. A live proof that names keys left for the swap
(`VerifiedShadow.Carried`) passes the gate when it names at most `MaxCarryKeys`; more is
`cutover-unverified`. The swap finishes that proof itself. After the drain and the re-run
checklist, and before any name moves, it reads each named key on the source and on the shadow
inside the swap transaction (`checksum.CompareCarried`), with the row hash the pass's digests
use, the source side through the statement's `USING` expressions. The transaction holds
`ACCESS EXCLUSIVE` on both relations and the drain has applied every change the stream
carried, so nothing can change a key between the two reads, and the compare refuses a
transaction that does not hold both locks. Every key equal, present on both sides with the same
row or absent from both, lets the swap go on. A key that differs refuses the swap
(`cutover-carried-diverged`, CO-1): the transaction rolls back, the source stays live, and the
row stays in `cutover`. The rows are read by primary key, so the lock covers a read of at most
`MaxCarryKeys` rows on each side. The rule throughout stands on the stream being the shadow's
only other writer; a row whose key moved across a chunk boundary between the two reads is the
next pass's to catch.

### Evidence: key-by-key settling under the load proof's default load

Recorded 2026-11-22 on a laptop (16 CPUs, Docker VM with about 8 GiB of memory, the compose
database: PostgreSQL 16.16, `fsync=off`). Every run is the [load proof](testing.md#the-load-proof)
at its default load, 8 workers × 100 mutations a second spread over the whole table
(`LOAD_PROOF_HOT` unset), with the row count lowered to one the laptop carries:

```sh
make load-proof LOAD_PROOF_ROWS=50000 LOAD_PROOF_WORKERS=8 LOAD_PROOF_RATE=100 LOAD_PROOF_FREE_DISK=10GiB
make load-proof LOAD_PROOF_ROWS=100000 LOAD_PROOF_WORKERS=8 LOAD_PROOF_RATE=100 LOAD_PROOF_FREE_DISK=10GiB
```

The runs compare three commits. Before is `52a4097`, the load proof itself, which judged a
differing chunk as a whole. Settling is `beefc86`, the commit that added the key-by-key settling
above, four commits later and with no other change to the copy-and-swap route or the load
proof between them; its runs carry one test-helper change from a later commit, `a9f4f61`,
which leaves the `pg_attver` column option newer PostgreSQL images stamp on every column out of
the load proof's catalog comparison, since without it that comparison fails every run after the
swap. Main is `469f1b8`, 61 commits after
before, which adds the later engine changes that bear on these runs: slot lag judged by
unconfirmed WAL, keys left for the swap to compare under its lock, and the copy paced by slot
lag ([D12](#d12--throttle-by-chunk-time-and-slot-lag)). No run failed for an environmental
reason. The table lists every run but three: two started at once against the one compose
database by mistake, and one at `beefc86` without the test-helper change, which passed live
verify and the swap and then failed that catalog comparison.

| Code | Rows | Run | Result | Stopped in | Chunks compared | Settled key by key | Rereads | `hot` outcome |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| before | 50,000 | 1 | fail, `execution-failed` | live verify, after 31 s | — | — | 3, the bound | chunk [min, 1010]: source 978 rows, shadow 979; no keys named |
| before | 50,000 | 2 | fail, `execution-failed` | live verify, after 61 s | — | — | 3, the bound | chunk [1008, 3020]: source 1950 rows, shadow 1952; no keys named |
| before | 100,000 | 1 | fail, `execution-failed` as recorded; a slot-lag stop reports `slot-lag-exceeded` ([outcome codes](execution-model.md#outcome-codes)) | catch-up: slot over the 1 GiB ceiling | — | — | — | — |
| settling | 50,000 | 1 | pass | — | 26 | 25 | not recorded | none |
| settling | 50,000 | 2 | pass | — | 31 | 30 | not recorded | none |
| settling | 50,000 | 3 | pass | — | 36 | 36 | not recorded | none |
| main | 50,000 | 1 | pass | — | 42 | 42 | not recorded | none |
| main | 50,000 | 2 | pass | — | 26 | 25 | not recorded | none |
| main | 50,000 | 3 | pass | — | 24 | 23 | not recorded | none |
| main | 100,000 | 1 | pass | — | 49 | 46 | not recorded | none |
| main | 100,000 | 2 | pass | — | 74 | 70 | not recorded | none |

"Chunks compared" and "settled key by key" are the verdict's `verified N rows in C chunks
(S settled against the stream)`; every other chunk matched in the sweep or had keys left for
the swap. The engine reports a pass's rereads in the progress report while it runs
(`chunks_reread`, `settle_rows_read`), and keeps the keys it left for the swap on
`Report.Carried`. The load proof records the carried keys and the settled and unsettled chunk
counts under the verdict's `verification` object in `results.json`, as the library proof does in
`results-library.json`; neither records the pass's rereads as a total, since they are not on
`checksum.Report`. The runs above predate the `verification` object, so neither rereads nor
carried keys are shown; a carried key that differed would have refused the swap, and none did.
Every pass compared the retained and live tables row for row over 52,693 to 115,777 keys, with
55 to 304 excluded above the swap position and none ambiguous, and its only load failures were
the 8 to 24 `0A000` stale prepared statements the swap causes.

At 50,000 rows the settling alone changes the outcome: before, a chunk the default load writes
at every reread never reads equal as a whole, and the pass stops after its three rereads; from
`beefc86` on, the same load settles differing chunks key by key, no run ends `hot`, and the live
verify pass passes. At 100,000 rows the before run never reached the verify pass: it stopped in
the catch-up on the slot lag ceiling, which the later slot lag changes on main address, not the
settling, and the settling commit was not run at that size. The evidence is bounded by its size
and its host: a laptop at 50,000 and 100,000 rows (about 0.5 and 1 GiB a table) with `fsync=off`,
not the default 1,000,000 rows of about 10 GiB, which is a separate run on a host with the disk
and I/O for it.

## Package and proof-type map

| Package | Responsibility and proof types | Invariants |
| --- | --- | --- |
| `pkg/dbconn` | Produces `TableLock`, carried by `TableLockSession`; `Confirm` is the in-transaction check every writer runs from its own connection before its first write. | LK-1 |
| `pkg/preflight` | Produces `CopySwapShape` (the table facts `PreflightedTable` carries plus the v1 shape, replica identity, and dependent-object checks above, minted by `CheckCopySwapShape`) and from it `CopySwapTarget`, the copy-and-swap route's proof, minted only by `CheckCopySwapEnvironment` once the decoding and headroom facts are proven against that shape; `CheckCopySwap` runs the privilege, shape, statistics access, and environment checks as one call; owns Tier-3 refusals. | ST-6, RF-1..RF-3 |
| `pkg/copier` | Produces `Chunk` and `Watermark`; `Chunker` (built only from a `CopySwapTarget`) cuts consecutive chunks that tile the whole int64 key space — first open below, last open above — so every key a row can carry belongs to exactly one chunk and a watermark at the largest value means the copy is complete. `Copier` (built from a `CopySwapTarget`, a `Shadow` — the shape `schemachange.BuiltShadow` satisfies — and the table's `TableLockSession`), or, for a partition tree's root (`CopySwapTarget.Tree`), one per leaf partition, from a `Shadow` pairing that leaf with its shadow leaf, cutting its chunks from the source leaf and writing into the shadow leaf directly, so the resume clear touches that shadow leaf alone and the server's partition check refuses a row outside the shadow leaf's bound; every guarded write also confirms the source is still a leaf of the tree, the shadow a leaf of another tree (a shadow inside the source tree is `copy-shadow-mismatch`), and the two leaves bounded alike at every level up to their roots, so a mispaired shadow leaf is refused before the resume clear can empty it, while the root is held `ONLY` under its proven name and confirmed to be the proven root, since the table lock is keyed on that name, copies chunks with several workers, each in its own bounded transaction under the owner's role that takes `ACCESS SHARE` on the source and `ROW EXCLUSIVE` on the shadow, confirms the lock, and confirms both relation OIDs before one frozen never-overwriting insert — the chunk statement `pkg/internal/chunksql` holds for the copier and the verifier's repair alike, and so does its `search_path`: the catalog alone for a copy without conversions, and for a copy with them the shadow build's own path (catalog first, then the source schema, then `public`), so a USING expression resolves its unqualified names in the copy as it did when the statement ran on the shadow — and the guard recomputes the `Shadow` proof's `ConversionFingerprint` (`chunksql.ResolutionFingerprint`: what those names resolve to across that path, function bodies, strictness, settings, and argument defaults included) inside each chunk transaction, before the insert and again after it before the commit, and refuses as `copy-conversion-drift` when it differs, so under `READ COMMITTED`, which every chunk transaction pins whatever the session default, a chunk that a function or operator created on the path after the build changed rolls back unless the change was undone again before the second check, which the verifier then catches; the proof check refuses conversions without a fingerprint and a fingerprint without conversions — and the rendering settings a text conversion depends on (`chunksql.Rendering`: `extra_float_digits = 3`, `bytea_output = 'hex'`), pinned in every chunk transaction so a float or `bytea` converted to `text` lands as the flush and the digest render it; a resumed copy first deletes every shadow row above the watermark in batches of the same guarded shape — the whole shadow after a zero watermark — so the resumed cut frontier and the shadow agree on what is uncut, and its first batch's guard takes the shadow in `SHARE ROW EXCLUSIVE` as its one lock on it (two fences queue rather than deadlock), so a chunk transaction of the earlier run still committing into it, or paused before its insert after confirming the lock, ends before the clear reads; the proof check refuses a shadow that is the source by name or by OID, since the clear deletes from one and the copy reads the other; the copy selects each column the `Shadow` proof names in `Conversions` as that column's USING expression — read from the statement by `statement.ColumnConversions`, since the catalog keeps no record of a USING once `ALTER COLUMN TYPE` has run — and every other column bare, so a retyped column without USING takes the server's assignment cast, and the proof check refuses a conversion of a column the copy does not carry, with no expression, or of the primary key, whose values every chunk range, the watermark, the resume clear, and the conflict target are expressed in; `Position` snapshots the cut frontier and landed watermark as two `Watermark` values plus the in-flight chunks, and `Position.Classify` is the applier's uncut / in-flight / landed rule. While `Run` is in progress the `Copier` is the `progress.Tracker`'s `WorkSource` (`Options.Tracker`): `rows_copied` is the rows this run's committed chunks inserted, `rows_total` the source's catalog row count read once at the start of the run, and `bytes_copied` / `bytes_total` the shadow's and the source's `pg_table_size` measured at each poll — every counter measured, none projected; on a resumed run the row ratio is that run's share, not the copy's completion. Each measurement, and each chunk cut, runs in a read-only transaction of its own under the chunk budgets with the catalog alone on its `search_path`, so a poll or a cut on a caller-built pool is still bounded (LK-2) and still resolves to the real catalog (CO-9); the copier stops being the source before `Run` returns. Every refusal the copier returns is a `*copier.RefusalError` carrying a `copier.RefusalCause` from the closed set in [refusal-classes.md](refusal-classes.md#copier-refusals-keyed-on-copierrefusalcause), fail-closed under `ErrInvariantViolation`; a chunk whose insert collides with a shadow row on a unique index or exclusion constraint (SQLSTATE `23505` / `23P01`) — a value the catch-up has moved between rows and the flush has yet to rewrite — is committed around the colliding rows: a second pass inserts every row of the chunk the shadow admits and settles the chunk with the held-off keys pending (`Position.Pending`, which `Classify` reads as the only in-flight keys of that chunk), and each later pass, after a wait one `Options.CollisionBackoff` longer than the last, inserts only the keys still pending, never the range again, until they are gone and the chunk lands (`Options.CollisionAttempts` bounds the passes; `Collisions()` counts them) and, when the pending keys outlast every pass, the server's `*pgconn.PgError` is returned wrapped with the chunk still in flight; a pass the server rolls back with `deadlock_detected` (SQLSTATE `40P01`) takes the next pass from the same budget; any other chunk the shadow itself rejects is that error as it stands, and neither carries a cause. `Options.Pace` holds a worker back before a chunk claim, never with a chunk open, while a backlog the caller measures is over a mark, for at most `MaxWait` a chunk; `Paced()` counts the waits, and the copier knows nothing of what the backlog is. | CO-4, CO-9, LK-1, LK-2, LK-3 |
| `pkg/checksum` | `Verifier` (built from a `CopySwapTarget`, a `copier.Shadow`, and the table's `TableLockSession`) compares the source with its shadow up to the copier's landed watermark and returns a `Report` of the chunks that differ. It cuts its own chunks with a `copier.Chunker`, cutting and digesting each chunk in one read-only `REPEATABLE READ` transaction, so the cut and the chunk's two digests describe one snapshot, no snapshot outlives one chunk, and the cut's lock wait is bounded like the reads (LK-2); each transaction runs the copier's guard — owner role, the copy statement's `search_path` (the catalog alone, or the shadow build's path when the proof carries conversions, so a repair's recopy resolves a USING expression as the copy did, and the proof's conversion fingerprint recomputed and refused as CO-9 when it differs, and recomputed once more after a recopy before its commit, so the source side of a digest and a recopy run the resolution the build recorded), `ACCESS SHARE` on both relations taken before the snapshot, lock confirmation, relation-OID check — and pins the rendering settings the copy, the flush, and the digest share (`chunksql.Rendering`: `extra_float_digits = 3`, `bytea_output = 'hex'`), since the digest hashes each row's text rendering and a database or role configured otherwise would render two floats that differ only in their last digits the same, or a `bytea` converted to `text` in the escape form the copy never wrote. Both sides run the same frozen statement — row count plus hex `sha256` of the key-ordered concatenation of each row's `sha256(convert_to(ROW(col::shadow_type, …)::text, getdatabaseencoding()))` over `pk BETWEEN $1 AND $2` (SHA-256 so a FIPS-mode OpenSSL, which refuses `md5()`, does not fail the pass) — so only the data can differ, and the cast on every column is D7: a retyped column hashes as the value the shadow holds, and a column the statement retyped with `USING` hashes on the source side as that expression cast to the shadow's type, the one place the two statements differ. The digest statement has a companion that returns the same per-row hash with its key, in key order, instead of aggregating; a live pass runs it on both sides of a differing chunk, confirms the digest it derives from the rows against the one the server aggregated in the same snapshot (CO-1), and settles the chunk key by key from those rows. Only the copy columns are compared; generated columns present on both sides are not yet hashed. A `Report` proves nothing. `Check` runs the same pass under a `DivergencePolicy` the caller states every time (the zero value is refused): `abort` returns a `DivergenceError` carrying the report with the shadow untouched; `repair` replaces every differing chunk inside one guarded read-write transaction — delete the shadow's rows over every chunk's key range, then the copy statement itself for every chunk, so a unique value the source moved from one differing chunk to another lands instead of colliding with the stale row — and digests each chunk again in a fresh snapshot, returning a `RepairError` for the first that still differs alongside the `Outcome` listing every repair that committed. A repair pass assumes nothing else writes the shadow and the source rows it recopies hold still until the rereads; a write inside the pass reads as a `RepairError`, never as a second repair; `recopy` is the same recopy without the rereads, for a source that is written while the pass runs, and reports what it recopied the same way; a recopy that collides with a shadow row because the source moved a unique value from a chunk the comparison read equal into a differing chunk (SQLSTATE `23505` or `23P01`) is rolled back, the pass compares again, and the recopy cut from that comparison runs, up to `Options.RecopyAttempts` recopies, with every collision counted in `Outcome.Collisions` and the last one's error ending the pass when all collide. `ParseDivergencePolicy` lets a caller refuse a configured policy before any pass; it accepts `abort` and `repair` and refuses `recopy`, which no setting may name. `CheckLive` is the pass for the catch-up stage, where the source is written and the stream is the shadow's only other writer; it is described under [Live verification](#live-verification). Only a pass that found nothing and repaired nothing mints the proofs, whose constructors are private to the package: a `CleanWatermark` at the watermark it read through, and a `VerifiedShadow` only when that watermark is complete; `Outcome.Clean` is true only when the clean watermark was minted. The one proof a pass mints without being clean is a live `VerifiedShadow` naming the keys it left for the swap (`LiveOptions.CarryKeys`, `VerifiedShadow.Carried`), with no `CleanWatermark`; `CompareCarried` is what the swap finishes that proof with — inside the swap transaction, which must hold `ACCESS EXCLUSIVE` on both relations, it reads each named key on both sides with the digest's row hash and returns the keys whose rows differ. A pass with repairs returns its `Repair`s and no proof; the next pass mints. While `Verify` or `Check` runs — through the repair phase as well — the verifier is the tracker's `progress.WorkSource` (`Options.Tracker`): `chunks_compared` and `rows_hashed` count the comparison's two-sided digests that have committed and the source rows they covered (every comparison of the pass, so under `recopy` a collision's re-compare counts on top of the first), `chunks_mismatched` the chunks the comparison found differing, `chunks_repaired` the chunks whose one recopy transaction has committed, and `chunks_reread` the chunks digested again after the comparison — the repaired chunks under `Check`, every settling reread under `CheckLive` — every counter read from the pass's memory, none from the database, and all reset when a pass starts; a pass started while another runs on the same verifier is refused. | CO-1, CO-2, CO-3, CO-9, LK-1, LK-2 |
| `pkg/decode` | Creates, drops, and inspects the route's slot and publication under the derived name (`CreateSlot` with exported snapshot and consistent point; `DropSlot` waiting out a holder, idempotent, never crossing clusters or databases, dropping only the route's own publication; `InspectSlot` with `wal_status` and two measures of WAL — retained, what the slot keeps on the volume, and unconfirmed, what its consumer has yet to confirm — both unknown rather than zero on a server in recovery; `SlotLagWatch` judging successive readings of a slot against a ceiling in bytes — a `lost` slot is `SlotLostError` before any measure, an unknown measure is `ErrSlotLagUnknown` and never within the ceiling, unconfirmed WAL over the ceiling is `SlotLagExceededError` on one reading with cause `stream-behind`, and retained WAL over it is the same error with cause `wal-retained` once the readings have stayed over for a grace of `RestartReleaseInterval` plus the consumer's own cycle, since the server moves a slot's restart position only at the running-transactions records it logs on that interval and so releases confirmed WAL in steps; retained WAL past `RetainedWALHardMultiple` (three times) the ceiling is the same error on one reading, grace or not, with cause `wal-retained-hard-limit`, since a healthy slot sized with margin peaks at about twice the ceiling and more is a write rate the ceiling refuses anyway; the error carries both measures and the ceiling; `DefaultSlotLagCeiling` is one GiB; `IsEngineSlotName` tells the engine's name shape from a name merely wearing its prefix; `InspectSlot` also reads the server's account of a lost slot — `invalidation_reason`, `conflicting`, `inactive_since` — where the server version carries it, one statement across every supported major, and `SlotStatus.LostState` renders it into the `SlotLostError` so an operator reads *why* from the error). `OpenStream` decodes the slot with pgoutput from a position — the consistent point, or the applied position a resume checkpointed — on a dedicated replication connection proven to be a session of the pool's cluster on the target's database — the same table on another cluster derives the same slot name — into one `ChangeEvent` per committed row change: every column carried with its presence, so the unchanged-TOAST marker is an absent `Column` and NULL a present one — built by `PresentColumn` and `AbsentColumn`, read through `Get`, which returns the value together with its presence, so a reader takes the presence with the value — and `OldKey` for an UPDATE that moved the primary key under either admitted replica identity; every event also carries the xid of the transaction that committed it (`Xid`, taken from the transaction's BEGIN), which is how the applier tells a delivered commit the server has not yet made visible from one it has. For a partition tree's root (`CopySwapTarget.Tree`), the route's publication names the root, without `publish_via_partition_root`, so each change arrives under its leaf: the run reads the tree's leaf partitions once (`ReadTreeLeaves`) and opens every stream of the run with them (`OpenTreeStream`; `OpenStream` refuses a tree), which accepts each leaf's relation description and names on every `ChangeEvent` the leaf it was written to (`Partition`, empty for a plain table); an UPDATE that moves a row to another partition arrives as a delete in its old leaf and an insert in its new one. A stream that opens on a tree whose leaves are no longer the run's, such as one attached, detached, or renamed between two streams, or a partition of the run, leaf or sub-partitioned, detached and attached again, which its new `pg_inherits` row tells apart; a leaf read that finds a partition outside the root's schema; and a change to a relation that is not one of the run's leaves, stop it with `ErrSourceTreeChanged`. A root with no partitions yet opens a stream that decodes nothing until a partition is created under it. A TRUNCATE names each leaf it emptied. A relation other than the target — another name, or the target's name under an OID other than the one `CopySwapTarget` was proven for, which is a table dropped and recreated under that name — a tuple that does not line up with it, or a change outside a transaction fails closed; a table whose shape changed under the stream is `ErrSourceShapeChanged`, a TRUNCATE is `ErrUnsupportedChange`, and a warning the server sends in copy-both mode — the walsender saying it will withhold changes, as from a publication it skipped loading — stops the stream fail-closed before a keepalive can deliver a position past them; the replication connection asks for warnings itself (`SET client_min_messages = warning` on the open session, the last word on the setting), so no role, database, or server setting, login event trigger, URL parameter, or connection pooler can keep them from it. The stream keeps `Delivered` — moved by a commit or by a keepalive between transactions, never past a transaction not yet yielded in full — apart from `Confirmed`, the one position it reports to the server: `Confirm` refuses a regression or a position beyond `Delivered`, and a keepalive reply carries only what the caller confirmed, so the slot's resume point moves on the caller's word alone. A wait that runs out in `Next` sends the same report, so the stream is never silent for longer than the caller's wait (`Next`'s doc says why that matters to the walsender), and while the caller is away from `Next` — in a flush, waiting on a pool — the stream's own heartbeat sends it whenever none has left for a quarter of the server's `wal_sender_timeout`, carrying the confirmed position alone and taking turns on the connection with `Next`, `Confirm`, and `Close` under one lock, so the server does not end the stream for silence. Both positions order transactions by their commit, so a change's own LSN can lie below either; each `ChangeEvent` carries the `Delivered` it arrived with, which is what a caller may confirm while the change is unapplied, and the server replays by commit position, so a resume never skips a replayed change for lying below its checkpoint. `ServerWALEnd` is the walsender's send position from its last keepalive and never below `Delivered`; a change does not move it, since its message carries only the change's own position. `ServerWALEnd − Delivered` is a lower bound on lag — the walsender reports how far it has decoded, not how far the server has written — so lag against the server's WAL end is measured on the pool with `pg_current_wal_lsn()`. The server ending replication with the slot intact is `ErrStreamEnded`, the clean restart ST-4 keeps apart from slot loss. | ST-3, ST-4, CO-4, CO-8 |
| `pkg/applier` | `Buffer` merges events into one `Entry` per primary key — each carrying the xid of the latest event merged into it — and `Drain` judges every key against the copier's `Position` and a source `Snapshot` (`ReadSnapshot`, the server's `pg_current_snapshot()`): an entry whose transaction the snapshot does not yet show as committed — the server makes a commit visible only after its WAL flush and any synchronous-standby wait, while the walsender delivers it as soon as the WAL is flushed — is treated as in flight and stays buffered (`Batch.Invisible`), so no chunk read or completion read that cannot see the change decides its fate; the zero `Snapshot` shows nothing visible, `AllVisible` is for a drain under a lock every writer has already released. `Drain` returns a `Batch` whose `CompleteFirst` names the moved, marker-bearing images the flush must complete before it writes. `Flusher` (built from a `CopySwapTarget`, a `copier.Shadow`, and the table's `TableLockSession`) applies one batch in one guarded read-write transaction — owner role, the copy statement's `search_path` (the catalog alone, or the shadow build's path when the proof carries conversions, with the proof's conversion fingerprint recomputed and refused as CO-9 when it differs, before the writes and again after them before the commit, so a USING expression in a flush resolves as the copy's did), `ACCESS SHARE` on both relations, lock confirmation, relation-OID check, the copier's guard — bound to the lock session's context so a lost lock cancels the flush in flight. A column the statement retyped with `USING` is written through that expression (D7): the flush reads the column's source type from the catalog inside its transaction and binds the decoded value as `(SELECT <expr> FROM (SELECT $n::<source type> AS "col") AS "source")`, so the value lands as the copy would have landed it, while a completion read from the shadow is already in the shadow's form and is bound bare; the flusher refuses, as ST-6, a proof whose conversions name the primary key, a column the copy does not carry, or an empty expression, and a converted column the source no longer carries. It first reads a completion for every `CompleteFirst` image: from the old key's shadow row, read `FOR UPDATE` so the batch's own delete of that key cannot race the read; from the source row under `Key` when `OldKeyReused` or when the old key's shadow row is absent (a move captured while the old key was uncut left no shadow row). Neither row is known to be the stream's, so the image is not written: it returns in `Result.Held` as a `HeldImage` with its completion and the `pg_current_wal_insert_lsn()` the read took in the same statement, and `Buffer.Hold` takes it back with the completion pending — an event that replaces the key's entry or reuses its old key drops the completion, an UPDATE keeps it pending behind its own values, and `Buffer.Release(passed)` fills the markers still left once the stream has delivered every change committed through the read's position, so the next `Drain` flushes the whole image (D13). An image neither row can complete is written as a delete marker at `Key`, since the source holds no row there, and its key named in `Result.Skipped`. A marker-bearing image of a row that did not move whose shadow row is absent — the source deleted the row before its chunk was read and the DELETE is still on its way — is held the same way, with no completion and `Entry.AbsenceAwaited` set, and flushed once the stream has passed the position of the check that found the row absent; an image that comes back flagged for a row still absent is a CO-8 `ErrInvariantViolation` (D13). The primary path then applies the batch column-wise inside a savepoint, every delete marker before any image: a delete marker is a `DELETE`, a whole image an `INSERT … ON CONFLICT (pk) DO UPDATE`, and a marker-bearing image of a row that did not move an `UPDATE` of only its present columns — zero rows updated is a CO-8 `ErrInvariantViolation`, never an insert that invents the omitted value. On SQLSTATE `23505` or `23P01` (a unique index or an exclusion constraint) the flush rolls back to the savepoint and reapplies the batch whole-row (D13): every remaining marker is completed from the shadow row under its own key `FOR UPDATE` (absent is a CO-8 refusal), every key in the batch is deleted in one statement, and every surviving image is inserted plain; a second collision is `ErrBatchDeferred`, and `Buffer.Requeue` puts the batch back — refusing with a CO-5 `ErrInvariantViolation` if any of its keys is held, since nothing may `Add` between `Drain` and the flush's outcome — so the caller drains again once the copier has landed the chunk the rows wait on. `Result` counts the images and deletes written and the completions, carries the held images and the skipped keys, and says whether the fallback ran. The flush pins the same rendering settings as the copy and the digest (`chunksql.Rendering`: `extra_float_digits = 3`, `bytea_output = 'hex'`) so a float or a `bytea` the decoder rendered lands, through a `USING` conversion to `text`, as the text the copy wrote and the verifier will hash, and the completion reads carry the same pin so a held value lands as the shadow renders it. `Catchup` owns the loop: it gathers the stream into the buffer, `Release`s held images at the delivered position, drains against the copier's `Position` read *after* the last `Add` (so a key the copier cuts between the read and the drain is judged in flight, never discarded), flushes, and on `ErrBatchDeferred` requeues the batch for the next pass while a chunk is in flight — once the copy has landed every key, a refusal is one no chunk can resolve, and `Run` ends with `ErrBatchDeferred` rather than requeue it forever. A flush the server rolls back as a deadlock victim (SQLSTATE `40P01`: the flush and a copier pass each waiting on a unique value the other holds) returns `ErrBatchDeadlocked` with the shadow unchanged, and `Catchup` requeues the batch whole (`Status.BatchesDeadlocked`) and flushes it again once `CatchupOptions.DeadlockBackoff` has passed, each deadlock in a row waiting one backoff longer while the cycles keep reading and confirming the stream, and a retry that waits on the other writer past `lock_timeout` ends `Run` with the server's lock-timeout error; a flush picked as the victim `CatchupOptions.DeadlockAttempts` times in a row ends `Run` with that error, and a slot lag ceiling stop that lands first, during the run of deadlocks, carries it on `decode.SlotLagExceededError.Deadlocks` (the count in a row, and whether the batch was waiting out its backoff). It confirms the lesser of the delivered position and `Buffer.OldestPending` — each keyed on the `Delivered` the event arrived with, never the event's own LSN — so the slot never advances past a change that is still buffered, held, or deferred, and never falls below what the stream had already confirmed (ST-4); the confirmation follows the requeue or hold, so it never reads a buffer emptier than the one the next drain sees. The whole loop runs under the lock session's `Bind` context, so a lost lock ends a quiet wait on the stream as it ends a flush, reported as `ErrInvariantViolation` wrapping `dbconn.ErrTableLockLost`. `Run` never returns nil: it runs once and, when its owner stops it, returns the context's cause wrapped together with the cancellation — a stop with a cause of the owner's own still answers `errors.Is` for `context.Canceled` — carrying any cycle error that is not the stop itself alongside. It is the `progress.WorkSource` of a catch-up step: `changes_applied`, `changes_buffered`, and `lag_bytes` measured against `pg_current_wal_lsn()` read on the pool as each cycle ends, never against the walsender's send position. Each cycle then inspects the stream's slot on the pool and judges it, through one `decode.SlotLagWatch` for the run, against `CatchupOptions.SlotLagCeiling` (zero takes `decode.DefaultSlotLagCeiling`; below one byte is refused, so the ceiling is always in force): a slot that vanished or that the server reports `lost` ends `Run` with `decode.SlotLostError`; a stream with more WAL unconfirmed than the ceiling ends it at once with `decode.SlotLagExceededError` (cause `stream-behind`, the engine's own lag); a slot retaining more WAL than the ceiling while the stream is within it ends `Run` with the same error (cause `wal-retained`) only once the readings have stayed over for `decode.RestartReleaseInterval` plus the cycle's `Interval`, the time the server needs to release WAL the stream already confirmed, so a slot that is only waiting on the server's next release is not read as left behind; the grace is bounded in bytes too, so a slot retaining past three times the ceiling ends `Run` at once (cause `wal-retained-hard-limit`), and in time, since `Interval` cannot be set above `MaxCatchupInterval`, the release interval — the table lock stays held and the slot stays in place, so the operator reads which measure crossed and the resume path decides what follows (D11, ST-3). | CO-4, CO-5, CO-6, CO-8, LK-1, LK-2, LK-3, ST-3 |
| `pkg/checkpoint` | Produces `Checkpoint` and persists it: `Store` (over a `pkg/dbconn` pool) creates `pgsprite.pgsprite_checkpoint` on first use (`Ensure`, serialized under the engine's advisory key so concurrent first users never race the create; it creates only what is absent, so a pre-provisioned schema and table the engine owns need no database `CREATE`, refuses with `ErrForeignObject` a schema or table another role owns, brings a table an older engine created up to this engine's shape by adding the columns it lacks — the shape is derived from the table's columns, and every column added after the first shape is nullable so rows survive — and refuses with `*TableNewerError` — `ErrTableNewer` to `errors.Is`, naming the columns — running no DDL, a table carrying columns this engine does not know; a read or write that reaches an older table before `Ensure` has evolved it is the typed `ErrTableBehind`, the server's undefined-column error wrapped), `Save` takes the target's `TableLockSession`, confirms it from the write's own transaction, and writes the target's one row in one `INSERT … ON CONFLICT DO UPDATE` whose update is guarded on the row's format version and fingerprints and on a phase this engine knows — zero rows updated is an `IncompatibleError`, never a silent overwrite — and treats the shadow proof as write-once: a `Save` without a proof keeps the one the row holds, the same proof is accepted, and a different proof is `ErrInvariantViolation` that changes nothing, since a different shadow is a fresh start and goes through `Delete`; `Load` returns the row for a run with the same `Fingerprints`, `ErrNotFound` for no row, `ErrTableMissing` when `Ensure` never ran, an `IncompatibleError` naming the first disagreeing field (format, then source, then target fingerprint) and carrying the row's whole `Identity`, or, after bounded retries through transient errors (`dbconn.Retryable` plus a session the server ended from outside it, `57P01`/`57P02`/`57P03`) with an injected sleep, an error that is none of those; `Delete`, under the same lock, is the explicit fresh start and removes only the row whose `Identity` the caller was shown; `Inspect` is the resume's first read, before the run knows which statement it is resuming — the same outcomes as `Load`, guarded on the row format and the phase alone — a row in a phase this engine does not know is an `IncompatibleError` on `MismatchPhase`, since the phase set grows within a format without a version bump — so the row's fingerprints, phase, and shadow proof come back for the caller to judge, while every write stays guarded on the whole identity. The watermark column is `NULL` while nothing has landed, the LSN is a `pg_lsn`, the phase is stored by its stable name, and `shadow_proof` is the JSON proof of the shadow the run built (`Checkpoint.ShadowProof`, `NULL` until there is one), which a resume after the swap needs because `InspectShadow` cannot re-mint it once the shadow no longer bears its name; `PhaseReconciling`, between `catching_up` and `verifying`, is the ST-4 marker a reconcile writes before it touches the slot, so a reconcile that dies restarts as one. `ReapOrphanSlots` is the ST-3 reaper, placed here because the checkpoint row is what makes a slot owned: it lists the logical, engine-prefixed slots of `current_database()` and then reads the non-terminal rows that name them — a run makes its slot and commits the row that names it under `WithSlotLock`, the engine's advisory lock on the slot's name, transaction-scoped on a connection dialled outside the store's pool so the holder's own work on the pool never waits on the seat the lock sits in, so a slot with no row was left by a run that ended without dropping it, and a slot a done or failed row names by one whose cleanup did not finish — and re-reads each orphan's row right before dropping it, both under the same lock, so a run that claimed the slot since the pass began keeps it and one claiming it now waits for the drop and creates afresh; the pass drops each orphan through `decode.DropIdleSlot`, publication and all, reporting it in `Reaped.Dropped`; a slot a live row names (`Live`), a slot a walsender or backend holds when the drop comes round (`Active`), and a name wearing the prefix without the engine's shape (`Foreign`) are reported and left as found; slots of other databases are never read; the drops stop at the first failure, reporting what was dropped before it; a database where `Ensure` never ran is refused with `ErrTableMissing` rather than read as all orphans; and two reapers over one database take turns at each slot, the one that waited finding the slot gone. `PreviewOrphanSlots` is the same listing and live-row read sorted by the same rule, with no slot lock and no write, its orphans reported in `Dropped` as the ones a pass would drop (`pg-sprite reap --dry-run`). | ST-1, ST-2, ST-3, ST-4, LK-1 |
| `pkg/schemachange` | Shadow builder (`BuildShadow` produces `BuiltShadow`: source and shadow OIDs, fingerprints, identity handoff, copy columns, the statement's `USING` conversions, the conversion fingerprint (`chunksql.ResolutionFingerprint` over the conversions' unqualified names on the build's `search_path`, read in the build's own transaction and empty when the statement converts nothing), fidelity snapshot; before the retargeted statement runs it tries each conversion as a stored generated column's expression on the empty shadow — the one server-side check that admits only an immutable expression — in a save point it always rolls back, and refuses a non-immutable one as `shadow-statement-conversion` wrapping `ErrConversionNotImmutable`, since the copy, the recopy, and the catch-up evaluate the expression again at other times and must get the same answer; `SourceOfDerivedName` maps a derived name back to its table), orchestrator, and cutover. `BuildShadow`, `DropShadow`, and `InspectShadow` each take the `*dbconn.TableLockSession` for the table — a dedicated direct server session, distinct from the working pool, that `dbconn.AcquireTableLock` refuses to open through a transaction-pooling proxy: the operation runs under the session's `Bind` context so a lost lock cancels the statement in flight, and its transaction re-asserts from its own connection that the session's backend holds the lock before the first write, since the lock and the work are deliberately on different sessions. `InspectShadow` is the resume path `ErrShadowExists` points at: it re-derives the `BuiltShadow` proof from the catalog for the caller to compare with its checkpoint — `BuiltShadow.Proof()` is the plain, JSON-encodable view of that proof (`BuiltShadow` marshals as it), and nothing decodes back into a `BuiltShadow`, so only the builder and the inspection mint one; `DropShadow` is the D5 cleanup, dropping only a plain table the source's owner owns, without `CASCADE`. `GateCutover` is the ST-5 fidelity gate: handed a `BuiltShadow` and a `checksum.VerifiedShadow` for the same table, it re-reads both relations under the lock, refuses on a moved OID, a fingerprint or fidelity snapshot that drifted from the build's record, an invalid shadow index, or a swap name already taken, and otherwise mints `CutoverReady` — the pairing of every source index and extended statistics object with its shadow counterpart by catalog definition (not by name, since `LIKE` renames them; the default operator class and the column's own collation of a key column the statement retyped are set aside, since the server re-derives them for the new type; a written operator class or collation still has to agree, and a relaxed definition two indexes share pairs neither), and the sequences the swap must re-own; the swap itself consumes that proof. `Cutover` is the swap: after a wait outside the lock queue while a reader or writer holds either table ([D16](#d16--wait-outside-the-lock-queue-before-the-cutover-lock)), one transaction under the lock session that takes `ACCESS EXCLUSIVE` on the source and the shadow under `lock_timeout` with bounded retry and backoff, runs the caller's `DrainFunc` (nil for a quiesced table) once per attempt once writers are excluded — a rolled-back attempt takes the drain's work with it, so the next attempt drains again from the same state — re-runs the copy-and-swap shape check (RF-2) and the gate's checklist at `READ COMMITTED`, whatever the session default, so the pairing it renames by is as fresh as the lock, performs the D8 renames (every source dependent to its derived `_old` name, the source to `_old`, the shadow to the source's name, each paired shadow dependent to its partner's name), completes the D5 handoff (re-owning shared sequences; recreating each identity column with the source sequence's declared options — bounds following a widened column's type — under the source sequence's name, carrying the source sequence's grants, and `setval` to its `(last_value, is_called)`), re-reads the catalog to confirm every rename and handoff before committing, and mints `SwappedTable`; an attempt whose connection broke or whose context ended is resolved by following its backend to its exit and then reading from a fresh connection which OID bears the source name, never assumed (LK-4), and every attempt the catalog shows rolled back is reported wrapping `ErrCutoverRolledBack`. `DropOldTable` is the D9 drop: a separate bounded transaction that drops only the relation whose OID the `SwappedTable` recorded as the source, without `CASCADE`. `InspectSwapped` is the resume path between `Cutover` and `DropOldTable`, and the one home of LK-4's committed branch: handed the `Proof` the caller checkpointed before the cutover, it re-derives the `SwappedTable` from the catalog in one bounded read transaction under the lock session — the source's name must be borne by the proof's shadow OID and the derived `_old` name by the proof's source OID (ST-6), the dependent pairing is re-derived from the names the swap gave (a live dependent pairs with the old-table dependent under its derived name, so the re-derived pairs carry no shadow names), and every identity column the proof handed off must be an identity on the live table drawing from the sequence recreated under the source sequence's name; `SwappedTable.Proof()` is the plain, JSON-encodable `SwapProof` view of it (`SwappedTable` marshals as it), and nothing decodes back into a `SwappedTable`, so only the cutover and the inspection mint one. Both relations must still be owned by the role the build recorded, since the drop runs as it. The catalog states the proof does not describe each get their own answer: the source still live is `ErrNotSwapped` (run `Cutover`), the `_old` name borne by nothing while the source's OID is gone from the catalog is `ErrOldTableNotFound` (the drop already committed; the change is complete), the `_old` name borne by another relation — or by nothing while the retained source still exists under another name — is refused as `cutover-relation-replaced`, a live or old table owned by another role is refused as `cutover-swap-mismatch`, the source's name borne by neither relation is refused as `cutover-outcome-ambiguous` (LK-4), and so is a read while another backend holds either relation exclusively, since a swap whose `COMMIT` is still deciding holds both until its outcome is visible and the same call answers once it has let go. `SwapProof.SameSwap` is the resume's comparison: the two relations by OID and name, the owner, the re-owned sequences, and the identity columns, leaving out the dependent pairing and the attempt count a re-derived proof cannot carry. `DropOldTable` locks whatever bears the `_old` name before it reads the OID it compares, so the relation it proves is the relation it drops. `InspectResume` is the resume path's first read: handed a non-terminal checkpoint row for the target, it refuses one it cannot act on before any slot is touched — a terminal phase (`resume-row-terminal`), a row in `cutover`, which only `InspectSwapped` can answer (`resume-row-cutover`), another table or another slot name (`resume-row-mismatch`) — and otherwise answers `ResumeClean` when the slot is present, the server still serves it, and nothing holds it, or `ResumeReconcile` when the row names no slot, the slot is gone, the server reports it lost (with the server's cause on the `decode.SlotLostError` it carries), or the row is already in `reconciling`; a slot of the derived name that is physical or another database's is refused as `resume-slot-foreign` in every phase (it also answers `errors.Is` for `decode.ErrForeignDecodingState`), and the engine's own slot while another backend holds it as `resume-slot-held`, to be inspected again once the holder lets go; a target proven without logical decoding is always clean, having no slot to lose. `Reconciler.Reconcile` is the ST-4 reconcile mode (D11, D14), run whole under the lock session's `Bind` context so a lost lock cancels the slot command in flight — a drop still waiting out a holder included — and a session that has lost the table never drops or makes a slot a run holding the lock since may own: it applies `InspectResume`'s row checks, refuses a row whose shadow name or fingerprints are not the `BuiltShadow`'s, confirms from a transaction of its own that the source and the shadow are still the relations the build recorded (`cutover-relation-replaced` otherwise, before anything is written), writes the row to `reconciling` naming the derived slot and publication so the slot it is about to make is the row's from the moment it exists, replaces whatever slot bears the derived name with a fresh one through `decode.ReplaceSlot`, keeping the publication in place for the live source's writers, and when anything landed clears the shadow above the watermark through `copier.ClearAbove` (CO-4), so no shadow row lies outside the pass, then runs one `checksum` pass at or below the watermark under `recopy` — recopying only the chunks the gap touched, with no reread, since the new slot carries every write that lands after the recopy — and writes the row back to `copying` or `catching_up` by the watermark, naming the new slot and its consistent point as the applied position the stream reopens from; the shadow is kept and the watermark never moves, and the open slot is returned for the caller to decode from or close. `Runner.Run` is the orchestrator, routed by the target's proof — a quiesced run for a target proven without logical decoding, a live run for one proven for it: it acquires the table lock session itself, makes sure the checkpoint table exists, reads the target's row through `Store.Inspect`, and dispatches on it — no row builds the shadow, fences the source, and writes `copying` with the statement's text (a relation already under the shadow's name with no row is refused as `shadow-unrecorded`; a first save whose row does not land drops the shadow and the fence again, so nothing unrecorded is left); a `copying` or `verifying` row is held against the statement it records — compared as parsed, the same operations on the same table, so spelling and schema qualification do not matter (`resume-row-mismatch` otherwise, and a row without a statement, or one whose statement names another table, likewise) — and against the shadow `InspectShadow` re-derives, names, fingerprints, and JSON-encoded proof alike (`resume-row-mismatch` otherwise, except a proof that carries a conversion fingerprint and differs in that alone, which is `copy-conversion-drift`, and a row whose shadow fingerprint matches while its source fingerprint or source fidelity snapshot alone differs, which is `resume-source-changed`, wrapping a `StandingRunError` that names what the stopped run leaves), and installs over the fence the stopped run left; a row whose swap has not committed — a `cutover` row whose swap rolled back included — and whose shadow no relation bears is refused as `resume-shadow-gone`, the counterpart of `shadow-unrecorded`, writing nothing, so the row and the slot a live row names are left for the operator to drop and delete; a `cutover` row is answered by `InspectSwapped`, a committed swap continuing at the old table drop and `ErrNotSwapped` back through verify and gate; a terminal row is refused as `resume-row-terminal` and left for the caller to delete; each kind of run refuses the other kind's row as `resume-mode-mismatch`, an environmental refusal the operator answers by running the statement in the stopped run's mode or by discarding the run (the quiesced run a live run's row, which names a slot and a publication, since it has no slot to continue it with; the live run a quiesced run's row, which names neither, since the source behind it was fenced, not captured), and a row neither kind writes — a slot without a publication or the reverse, or no slot in `catching_up` or `reconciling` — as `resume-row-decoding` — then runs the phases in order. The quiesced run: the copier from the row's watermark, the landed watermark saved as soon as the copy first lands past the row's, every `CheckpointInterval` after that, and once more when the copy ends, `verifying` with the complete watermark, one `checksum` pass under `DivergenceAbort`, `GateCutover`, a whole-table `ANALYZE` of the shadow under the shadow budgets, so the table the swap moves in has planner statistics the moment it commits (an `ANALYZE` that runs out of its budgets or that the server rejects stops nothing and is reported on `Result.Statistics`; a lost lock, a refusal, or an ended context stops the run; a run that only finishes an earlier swap reports a swapped-in table never analyzed), the row to `cutover` before `Cutover` is called with no drain, `DropOldTable` unless `KeepOld` — under which the fence, which rode the rename to `_old`, is taken off the retained table — and the row to `done`. The live run: no row creates the slot and writes `copying` naming it, with the slot's consistent point as the applied position, under `Store.WithSlotLock` so the reaper never meets the slot before its row (a first save that does not land drops the slot and the shadow again; a slot of the derived name the run did not make is reported as the `*decode.SlotExistsError` it is and left as found); a resumed row is read through `InspectResume` right before the stream opens, and a slot that is gone or lost is replaced by `Reconciler.Reconcile`, whose outcome `Result.Reconciled` and `Result.Reconciliation` report (a `cutover` row whose swap `InspectSwapped` shows rolled back is written back to `catching_up` first, since the inspection reads a `cutover` row as a swap still deciding); the stream is then opened at the row's position and applied to the shadow by a capture (`applier.Catchup` over a `Flusher`) that runs beside the fill — the copier while the row is in `copying`, its chunk positions handed to the capture so the stream's changes to a chunk land only once the chunk has; `catching_up` until the stream has confirmed past a marker written after the copy (a resumed `verifying` row catches up again before its pass); then `verifying`, one `checksum.CheckLive` pass under `DivergenceAbort` with the capture's `Catchup` as its confirmed source, allowed to leave up to `checksum.MaxCarryKeys` keys that never held still for the swap to compare — then `GateCutover` and the shadow's `ANALYZE` as for the quiesced run, while the capture still applies the stream, then the capture is ended, the row goes to `cutover` recording the position the capture confirmed through, and `Cutover` with a drain that under the swap's lock writes a marker, reopens the stream from the row's position, gathers until the marker is delivered, closes the stream, waits for the slot to go idle — all on one connection dialled outside the pool for the attempt, since the swap holds a pool connection and a drain waiting on the pool for a second would wait on every other swap doing the same — and flushes everything gathered through the same `Flusher` (a batch the flusher defers is refused as `cutover-drain-deferred`; images the flusher held back are released and flushed once more, and a hold that persists, or anything left unapplied, is `ErrInvariantViolation`, since no writer can change the shadow under the swap's lock), after which the swap compares the keys the pass left and refuses with `cutover-carried-diverged` if one differs; the slot is dropped once the swap has committed, before `DropOldTable` or the `KeepOld` settle, and the row goes to `done`. The fence is the quiescence: a statement-level `BEFORE INSERT / UPDATE / DELETE / TRUNCATE` trigger on the source, created as the engine role, enabled `ALWAYS` so a session in `session_replication_role = replica` is refused too, and calling a function in the engine's schema, that refuses every write with SQLSTATE `55006` while the run is in progress or stopped between two saves (a resumed run installs over it, which enables it `ALWAYS` again); the quiesced `Runner`'s swap re-reads the fence under its `ACCESS EXCLUSIVE` lock and refuses as `cutover-unfenced` (CO-1) when the engine's trigger is not on the source, enabled `ALWAYS`, leaving the row in `cutover` for the next `Run` to install again and verify again (a live run installs no fence, so its swap does not check one); abandoning a stopped run without running the change is `Runner.Discard`, handed the `preflight.CopySwapShape` rather than a target, since it grows nothing and must not be refused for the disk or slot headroom the stopped run itself holds: it takes the table lock as `Run` does, so a run in progress makes it refuse at once with `*dbconn.TableLockHeldError` and touch nothing, then reads the row and drops what the run left in the restart's order — the shadow, the hold (`DropWriteFence` for a quiesced row, `decode.DropSlot` for a live one), the row — refusing a `cutover` row whose swap committed as `restart-swap-committed` and a done row as `resume-row-terminal`, and discarding a `failed` row like any other stopped run; with no row it drops a shadow or a fence under the table's names and a slot and publication of its derived name, the slot as the reaper drops an orphan (under `WithSlotLock`, every table's rows read again by slot name through `Store.LiveRowNamesSlot`, `decode.DropIdleSlot`), refusing as `resume-slot-foreign` a slot another table's live row names, since two tables can derive the same name, and with an error wrapping `decode.ErrSlotActive` a slot a process holds — both judged first before the shadow or the fence is dropped, from the leftover reading and `Store.LiveRowNamesSlot`, so a refusal the catalog already shows drops nothing, and judged again at the slot, under its lock and at the drop, for a row or a holder that arrived in between; `Discarded` names what it dropped, a table lock release that fails after a discard that completed is `ErrLockReleaseFailed` beside the full `Discarded`, and `Nothing()` reports a call that found nothing, so a discard called again after a crash is answered, not refused. `Runner.DiscardGone` is the same discard for a table dropped after its run stopped, handed a `preflight.GoneTable` (`CheckTableGone`: no relation bears the name, replication access verified when asked) since no shape can be proven: the lock, the shadow's name, the slot's name, and the row are all keyed on the table's names, and the source's name is read again under the lock; a row before cutover has its shadow dropped only when the relation under the shadow's name is a plain table owned by the role the row's proof records and is the relation the proof records by OID (otherwise `shadow-foreign-relation`), then the slot the row names, then the row, and no fence, which went with the table; a `cutover` row is refused as `cutover-outcome-ambiguous`, since no relation bears the source's name to read the swap from; with no row, a slot and publication of the derived name are dropped as the reaper drops them; both the row's slot and an unrecorded one go through `decode.DropSlotOfGoneTable` or `decode.DropIdleSlotOfGoneTable`, which alone take the publication `DROP TABLE` left publishing no table as the route's, on the `GoneTable`'s proof that the table is gone, where every other drop, the reaper's included, refuses it; and a relation under the shadow's name is refused as `shadow-unrecorded`, since nothing says whose it is. By hand the same discard is `DropShadow`, `DropWriteFence` (quiesced) or `decode.DropSlot` (live), and `Store.Delete` under the table lock. `PhaseFailed` is never written: a run that stops leaves the row at its last save and the next `Run` resumes from it. Every refusal these operations return is a `*RefusalError` carrying a `RefusalCause` from the closed set in [refusal-classes.md](refusal-classes.md#shadow-operation-refusals-keyed-on-refusalcause), so an importer routes on the cause rather than on message text; `Runner.Run` re-mints every `copier.RefusalCause` as a shadow cause too, wrapping the copier's refusal, so a caller reads one vocabulary whether the refusal came from a shadow operation or from the copy; the conversion drift the verifier's reads and the flusher's writes refuse on (CO-9), a bare `ErrInvariantViolation` wrapping `chunksql.ErrConversionDrift`, is re-minted as `copy-conversion-drift` the same way, so the one event reads as one cause from the copy, the verification, and the catch-up alike. A live run paces its copy by the WAL its catch-up has yet to confirm, at a quarter of the run's slot lag ceiling ([D12](#d12--throttle-by-chunk-time-and-slot-lag)); `RunOptions.Copier.Pace` is the Runner's to set and a caller's value is `ErrInvalidOptions`; `Result.CopyPaced` reports how far the copy was held back. | LK-1, LK-2, LK-4, CO-1, ST-4, ST-5, ST-6, ST-7 |
| `pkg/refusal` | `Class`, the routing class a typed refusal cause names — `capability-boundary`, `by-design`, `environmental`, or `invariant-violation`, the classes the cause tables of [refusal-classes.md](refusal-classes.md) use — answered by `copier.RefusalCause.Class()`, `schemachange.RefusalCause.Class()`, `preflight.PartitionRefusalCause.Class()`, `preflight.CopySwapRefusalCause.Class()`, and `executor.CreateShapeCause.Class()` from each cause's `class` cell, so an importer triages on the class without reading the cause's text; the per-cause row still decides the action, and a class never licenses a retry on its own. `verdict.Class` declares its tokens from this package, so the periphery converts with a plain conversion and the core never imports the verdict renderer. | — |

Each producing package owns its types. `pkg/schemachange` imports every producer; no producer
imports `pkg/schemachange`.

## Cutover transaction, step by step

1. Wait outside the lock queue while a reader or writer holds the source or the shadow, for at
   most the attempt's `lock_timeout` ([D16](#d16--wait-outside-the-lock-queue-before-the-cutover-lock));
   a holder that outlasts it ends the attempt with no transaction begun. Then begin a bounded
   transaction, set `lock_timeout`, and acquire `ACCESS EXCLUSIVE` on the source
   and the shadow in one statement (the shadow lock excludes a straggling copier or applier
   connection); on a lingering holder or `lock_timeout` roll back and retry with bounded backoff,
   never queue behind readers (LK-2).
2. Drain captured changes through the final WAL position — once per attempt, since a
   rolled-back attempt takes the drain's rows with it — then re-check the copy-and-swap shape
   (RF-2) and re-verify the `VerifiedShadow` and fidelity proofs already minted before the lock
   was taken. No checksum pass runs under the lock; the one comparison it covers is of the
   keys a live pass left for the swap, at most `MaxCarryKeys`, read by primary key on both
   sides, and a key that differs refuses the swap (CO-1, ST-5).
3. Rename the source's indexes, extended-statistics objects, and identity sequence to their
   deterministic `_old` names, the source to `_old`, and the shadow to the source name; then
   rename the shadow's indexes and statistics objects — paired with the source's by definition —
   to the names the source's held, restoring the constraint names with them; a statistics object
   keeps its own schema on both tables, the shadow's copy moved into it first (D8).
4. Complete the D5 sequence handoff: re-own a shared `serial`/`nextval` sequence to the live
   table; for identity, drop the shadow's `nextval` default, add identity with the source
   sequence's options, rename the new sequence to the name the source's identity sequence held,
   and `setval` it to the source's `(last_value, is_called)` read from the sequence relation.
5. Recheck catalog identities — live name, dependent names, sequence ownership — and commit. A
   lost connection is resolved by catalog inspection, never assumption (LK-4).
6. In separate bounded statements, remove the slot/publication and, unless `--keep-old` was set,
   drop the old table and, with it, the old identity sequence (D9).

## Deferred alternatives

| Alternative | Why deferred |
| --- | --- |
| Durable scratch database | Adds provisioning and privilege state without improving server-authoritative validation. |
| Post-copy index build | Needs its own resumable uniqueness, validity, and resource-control protocol. |
| Composite-key queue mode | Arbitrary-key ordering and watermark semantics require a separate applier design. |
| Deferred cutover | Adds a long-lived waiting state and extends slot/disk exposure. |
| Replica-lag throttle | Replica discovery and acceptable-lag policy are topology-specific. |
| Trigger-based capture | Adds synchronous write amplification and availability coupling; logical decoding is the v1 path. |
| Resume drains an inherited slot backlog | Proposed, not built: it relaxes the one-reading `stream-behind` rule while a resumed copy reads through its slot's backlog, and holds the copy until the server's next release. A resume whose slot holds more unconfirmed WAL than the ceiling is refused (`resume-slot-backlog`) instead; see [below](#resume-drains-an-inherited-slot-backlog). |

### Resume drains an inherited slot backlog

**Status.** Proposed, not built. This note records what letting a resumed copy read through
its slot's backlog would take, and what it would change in the `resume-slot-backlog` refusal
that answers such a resume today.

**Today.** A clean live resume reads its slot once, through `InspectResume` in the Runner's
`liveReady`, and `checkResumeBacklog` refuses it as `resume-slot-backlog` when that reading
shows more unconfirmed WAL than the run's slot lag ceiling. The check:

- reads the unconfirmed measure alone, not the WAL the slot retains, and judges it against one
  ceiling, whatever phase the row resumes in;
- runs before the stream opens or the copy restarts, so a refused resume clears and copies no
  shadow row and its slot confirms nothing; a `cutover` row whose swap rolled back has already
  been written back to `catching_up`, the phase the resume would write anyway;
- passes an unconfirmed measure the server could not take, on a server in recovery, which the
  first cycle's reading then fails closed on, and never checks a reconcile's fresh slot, which
  holds none;
- judges the slot as it stands at the resume, not the first cycle: the cluster's writes during
  that cycle add to the measure, so a resume admitted just under the ceiling still clears the
  shadow, starts its copy, and can stop `stream-behind`.

The refusal is class `environmental` under ST-3, wraps a `*SlotBacklogError` with the slot,
its `Unconfirmed` WAL, and the `Ceiling` ([refusal-classes.md](refusal-classes.md#shadow-operation-refusals-keyed-on-refusalcause)),
and its remedy is a higher ceiling or a restart.

**Problem.** A live run killed mid-copy before its first watermark save leaves its slot holding
a large backlog of unconfirmed WAL, most of it the stopped copy's own inserts into the shadow.
The shadow is not in the single-table publication, so the stream has nothing to apply from it,
but it still has to read past it. The refusal hands that backlog to the operator, who raises the
ceiling or starts over, for WAL the stream reads past in under a second. The refusal is there
because a resume opened over the backlog under the same ceiling stops again at once, as measured
with the check bypassed on PostgreSQL 14, 16, and 18:

- The first catch-up cycle gathers for one `Interval` (250 ms) and then judges the slot.
  `SlotLagWatch` stops on one reading of unconfirmed WAL over the ceiling, as `stream-behind`.
- The stream confirms past WAL it has nothing to apply only through the position a keepalive
  carries when the walsender reaches the end of WAL. The stream answers every wait that runs
  out, so the server never needs a timed keepalive. Unconfirmed WAL stays flat while the
  walsender reads, then the catch-up's `Delivered` position jumps by 211 MB in one step at
  about 450–480 ms, after the first judgement.
- The copy's pace (D12) reads zero until the capture's first cycle, so the resume clears the
  shadow and recopies unpaced, adding WAL on top of the backlog. That holds today for every
  resume the refusal admits.
- A read-through that succeeds still leaves the WAL retained until the server's next
  running-transactions record, about 15 s, so a recopy that starts at once can push retained
  WAL past three times the ceiling. Two prototypes at a 128 MiB ceiling — one that skipped
  `stream-behind` until the stream passed the WAL end read at open, one that read through the
  backlog before the copy restarted but did not wait for a release — both read through and then
  stopped `wal-retained-hard-limit` once the recopy's WAL stacked on the unreleased backlog, at
  397 MiB and at 410 MiB of retained WAL with nothing unconfirmed, against a 384 MiB limit.

**Proposal.** For a resumed row in `copying`:

1. *Admission.* The reading the refusal already takes, `InspectResume`'s in `liveReady`, is the
   reading "at open" means throughout: the resume goes ahead when that reading shows at most
   twice the ceiling of unconfirmed WAL and at most twice the ceiling of retained WAL.
2. *Read-through.* When the stream opens, the run reads the server's WAL end. Until the
   catch-up has delivered past that position, the stream's unconfirmed WAL is judged against an
   allowance of the unconfirmed WAL read at admission plus one ceiling, instead of against the
   ceiling.
3. *Hold.* The copy, and the clear of the shadow above the watermark that is its first step,
   wait until the stream has delivered past that position and a reading shows the slot
   retaining no more than the ceiling, which is a wait for the server's next release. After
   that the run is judged and paced exactly as today.

A row past its copy, in `catching_up` or `verifying`, keeps today's refusal over one ceiling:
it has no copy for the hold to gate, and its backlog is changes to the source table the applier
must flush, not WAL the stream reads past. A copying row's backlog can hold such changes too,
written while the run was stopped; the applier handles them as today, discarding changes for
keys above the cut frontier (every key, with an empty watermark) and flushing the rest.

**Bounds.** Every bound falls back to a refusal or a stop. The refusal ships today with a bound
of one ceiling on unconfirmed WAL; this change widens that bound for a copying row and adds the
retained reading to it. The stops ship today, with one cause added:

- *Bytes at open.* At most twice the ceiling of unconfirmed and of retained WAL, read once at
  admission. Anything larger, and a backlog over one ceiling under a row past its copy, is
  refused as `resume-slot-backlog` with nothing written. Two ceilings of retained WAL leave one
  below the hard limit for the cluster's writes while the run waits on a release, the same
  headroom D11 sizes for.
- *Bytes while reading through.* Unconfirmed WAL over the allowance on any reading stops the run
  as `backlog-unread` (below). The allowance is at most three ceilings, and retained WAL past
  three ceilings is `wal-retained-hard-limit` on any reading, as today. The allowance counts from
  the admission reading, so the cluster's writes between that reading and the stream opening
  count against its extra ceiling, and a backlog admitted at the edge of the bound still has a
  ceiling of room on its first reading.
- *Time.* No bound of its own, like the catch-up's wait for its marker today: a read-through
  that cannot stay ahead of the source's writes is ended by the bytes bound, and one against a
  quiet source costs time only, bounded by the caller's context. The hold that follows is bounded
  by the existing `wal-retained` grace: retained WAL still over the ceiling after the release
  interval plus one cycle stops the run as today.

**A stop that names its own remedy.** A read-through that crosses its allowance stops with a new
`decode.SlotLagCause`, `backlog-unread`, whose `RetainsWAL` is false. It is not `stream-behind`,
whose remedy, a resume with a higher ceiling, does not help here: the stream did not read
through the backlog before the cluster's writes filled a ceiling, and a resume would start the
same read again. Its remedy is to drop only the slot, which keeps the shadow and the row so the
next run reconciles with a fresh slot (recopying nothing when the watermark is empty), or to
restart. Hosts already switch on `SlotLagCause` with a default branch, since the set can grow.

**Interaction with D12.** The pace reads only unconfirmed WAL, and only once the capture has run
a cycle. The hold covers both gaps for a resumed copy: the copy does not start before the capture
has read through the backlog, so the zero reading never lets it recopy unpaced, and it does not
start before a release, so the recopy's WAL lands on a slot retaining at most one ceiling. That
last figure is derived, not measured: the prototype that read through and recopied at once
stopped at 410 MiB, which is about the 211 MB backlog the server had not yet released plus the
recopy's own WAL, and the hold removes the first term. The hold itself was not prototyped. It is
a gate checked once before the copy starts, not a second pace measure. Once the copy starts, D12
is unchanged, and retained WAL is still guarded by the ceiling alone.

**Interaction with CO-4, ST-3, ST-4, and LK-1.**

- [CO-4](invariants.md#co-4--the-copyapply-ordering-invariants): the order is unchanged, only
  delayed. The hold is a gate in `pkg/copier`'s options beside `Pace`, which `Copier.Run` waits
  on before it clears above the watermark, so the Runner still starts the copier beside the
  capture and the clear still comes before the first chunk is cut. The stale shadow rows above
  the watermark stay in place through the hold, and the applier keeps discarding changes for
  keys above the cut frontier until the clear and the copy run.
- [ST-3](invariants.md#st-3--slot-cleanup-is-guaranteed-on-success-failure-and-crash): the hard
  limit of three ceilings is judged on every reading throughout, so the volume headroom ST-3
  states does not change, nor does the margin to a server `max_slot_wal_keep_size` set above the
  run's hard limit ([replication-slots.md](replication-slots.md#your-controls)). The resumed run
  spends more of that margin, for longer, than a run that never stopped.
- [ST-4](invariants.md#st-4--slot-loss-is-a-modeled-state-transition-not-a-crash): the stream
  confirms only through the catch-up's own confirmation. A slot the server invalidates during
  the read-through or the hold is `SlotLostError` at the end of the catch-up's cycle, as today,
  and the next resume reconciles with a fresh slot; with nothing written during the hold, that
  is the cheaper outcome.
- [LK-1](invariants.md#lk-1--at-most-one-schema-change-runs-per-table): a resume racing a live
  driver needs no new rule. The table lock and `resume-slot-held` exclude it, and the run holds
  its lock session throughout the hold.

**What a host sees.** Through the read-through and the hold the run reports the `catch-up`
progress operation (`progress.OperationCatchUp`) with its catch-up as the work source, as it
does while catching up to its marker, and starts the `copy` operation when the hold lifts, so a
host that renders progress sees the catch-up move rather than a copy standing at zero rows.
There is no option to refuse instead of waiting: the wait is the price of not handing every
inherited backlog to the operator. A host with a deadline bounds `Run` with its context; a host
that wants to know in advance reads the slot's two measures with `decode.InspectSlot` and
compares them with the admission bound. The refusal's `*SlotBacklogError` gains the retained
measure and names which measure was over its bound, so a host still builds its remedy with
`errors.As`.

**Why the refusal stays.** It is the answer for every backlog past the admission bound and for
every row past its copy. Refusing before anything is written is cheaper than a stop after a
recopy, and its advice, raise `--slot-lag-ceiling` or use `--restart`, is still right for those
cases.

**Cost.** Every resumed copy waits for the stream to deliver past the WAL end read at open and
for a reading that shows the slot retaining no more than the ceiling. When the slot retains more
than the ceiling at open, that is at least one release interval, about 15 s, plus the time the
walsender takes to read the backlog (about half a second for 211 MB in the runs above; a backlog
read cold from disk takes longer). A resumed copy whose slot holds little and retains no more
than the ceiling passes the hold on its first cycle. A copy resumed after a `wal-retained` stop
waits for the release before it recopies, where today it starts at once under the same grace.

**Still not covered.**

- A slot that retains more than twice the ceiling at open. Today the refusal does not read
  retained WAL, so such a resume is admitted when its unconfirmed WAL is within one ceiling, and
  its first reading either stops it `wal-retained-hard-limit` or leaves it to the `wal-retained`
  grace, with the clear and the copy already under way. Reading through would confirm that WAL,
  but the server frees it only at its next release, and the writes in between can carry it past
  three times the ceiling. This proposal refuses it at admission, which is new work in the
  refusal.
- A source that writes more than the ceiling holds per release interval. The read-through ends,
  but retained WAL never comes back under the ceiling, and the run stops `wal-retained` as
  today. So does a long transaction that pins the slot.
- A backlog over one ceiling under a row past its copy, refused as today.

**Wording that would change.**

- ST-3, now: "The ceiling is hard for the WAL the stream has yet to confirm, judged on one
  reading;". Proposed: "The ceiling is hard for the WAL the stream has yet to confirm, judged
  on one reading, except while a resumed copy's stream reads through the backlog its slot held
  at the resume: until the stream has delivered past the WAL end it read on opening, that
  measure is judged against the backlog plus one ceiling, at most three ceilings;".
- ST-3, now: "the next `Run` reopens the stream from the row's position — a retained-WAL ceiling
  abort included, whose backlog a resume drains, while after a `stream-behind` abort a resume
  under the same ceiling is refused as `resume-slot-backlog` before it opens the stream, judged
  on the slot as it stands at the resume, so it needs a ceiling above the slot's unconfirmed WAL
  —". Proposed: "the next `Run` reopens the stream from the row's position — a ceiling abort
  included: a resumed copy whose slot holds at most twice the ceiling of unconfirmed and of
  retained WAL reads through that backlog before its copy continues, while a larger backlog, or
  more unconfirmed WAL than the ceiling under a row past its copy, is refused as
  `resume-slot-backlog` before the stream opens, judged on the slot as it stands at the resume
  —".
- D11, now: "It is hard for the WAL the stream has yet to confirm; the WAL the slot retains may
  stand over it for the server's release interval plus one cycle". Proposed: "It is hard for
  the WAL the stream has yet to confirm, except that a resumed copy may read through an
  inherited backlog of up to twice the ceiling, judged against that backlog plus one ceiling
  until it has, before the ceiling applies; the WAL the slot retains may stand over it for the
  server's release interval plus one cycle".
- D12, now: "A live run's copier also waits before each chunk while the stream has more WAL
  unconfirmed than a quarter of D11's slot lag ceiling, for at most a minute a chunk; the
  ceiling itself still ends a run that crosses it." Proposed, appended: "A resumed live run's
  copier, and the clear of the shadow that precedes it, start only once the capture has read
  through the backlog the slot held at open and a reading shows the slot retaining no more than
  the ceiling."
- The same behavior is stated in more places, each of which changes with it:
  - ST-3's *Enforced:* text for `SlotLagWatch` ("unconfirmed WAL over the ceiling a typed
    `SlotLagExceededError` on one reading"), for `Catchup` ("the stream's unconfirmed WAL over
    the ceiling ends `Run` at once"), and for the Runner's `resume-slot-backlog` clause; D11's
    *Where enforced* paragraph, which carries the same three clauses; and this document's
    module table rows for `pkg/applier` ("ends it at once") and `pkg/schemachange`.
  - The refusal's own text, which names a bound of one ceiling on unconfirmed WAL alone:
    `CauseResumeSlotBacklog`'s doc comment and `checkResumeBacklog` in `pkg/schemachange`, the
    `resume-slot-backlog` row in
    [refusal-classes.md](refusal-classes.md#shadow-operation-refusals-keyed-on-refusalcause),
    and the same row in [schemabot-integration.md](schemabot-integration.md).
  - schemabot-integration.md's `*decode.SlotLagExceededError` row (the new cause and its
    remedy) and its resume row.
  - [replication-slots.md](replication-slots.md#the-run-stopped-at-the-ceiling): the cause
    table, the controls row for running the same command again, the `stream-behind` resume
    advice, and the library-host bullets; and copy-and-swap.md's resume paragraph.
  - The CLI help for `--slot-lag-ceiling`, and the stop and refusal details `pkg/migrate`
    writes for `stream-behind` and `resume-slot-backlog`.
  - The resume's disk check, which discounts the WAL the slot already holds, re-read against a
    slot admitted with up to twice the ceiling retained.

**Alternatives considered → not now.**

- *Refuse up front.* Taken: it ships today and stays the answer past the admission bound. On
  its own it hands every inherited backlog to the operator, who raises the ceiling or starts
  over.
- *Let the read-through run, but do not hold the copy.* Judging `stream-behind` only once the
  stream has passed the open-time WAL end lets the read-through finish, but the recopy that
  starts at once stacks its WAL on the retained backlog before the server's next release.
  Prototyped at a 128 MiB ceiling, it read through and then stopped `wal-retained-hard-limit`
  at 397 MiB against a 384 MiB limit; holding the copy is what this proposal adds.
- *Replace the slot when the watermark is empty, as reconcile does.* Nothing landed is worth
  keeping, so a fresh slot drops the backlog and the retained WAL at once. It would make
  reconcile, which ST-4 keeps for a lost slot, also answer a healthy one, and it covers only an
  empty watermark, while a stop after the first watermark save leaves the same backlog under a
  watermark worth keeping.
- *Give `stream-behind` a time grace on every reading, as `wal-retained` has.* It would weaken
  the one-reading bound for a stream that is really falling behind, on every run, to fix a case
  that only a resume meets, and it does nothing for the retained WAL a recopy stacks before the
  next release.

**Test obligations.** An implementation lands with:

- Unit tests on an injected clock for the watch: unconfirmed WAL judged against the allowance
  only until the stream passes the open-time WAL end, against the ceiling after it;
  `backlog-unread` when a reading crosses the allowance; retained WAL past three ceilings
  `wal-retained-hard-limit` throughout.
- Unit tests for admission: a copying row within twice the ceiling on both measures admitted;
  either measure over it refused, naming the measure; a `catching_up` or `verifying` row refused
  over one ceiling; an unknown measure not refused.
- Real-PostgreSQL tests on every major from 14 to 18, at a ceiling the backlog lies between one
  and two of (the 400,000-row table at a 128 MiB ceiling leaves about 201 MiB unconfirmed; the
  default 1 GiB ceiling would hold that backlog and prove nothing): a run killed mid-copy before
  its first watermark save resumes under the same ceiling and finishes and verifies with no
  operator step, where today's code refuses it as `resume-slot-backlog`; nothing is written to
  the shadow before the read-through and the release (its row count and size are unchanged
  through the hold); the run reports `catch-up` through the hold and `copy` after it; the peak
  retained WAL after the hold is recorded against the hard limit; a backlog past the admission
  bound, on either measure, is refused with nothing written; a read-through that crosses its
  allowance stops `backlog-unread`; and a source that keeps retained WAL over the ceiling stops
  `wal-retained` after the grace.

**Where it would be enforced.** `pkg/decode` (`SlotLagWatch` takes the allowance and the
position it ends at, and the `backlog-unread` cause), `pkg/applier` (`Catchup` reports when the
stream has delivered past the WAL end read at open), `pkg/copier` (a gate beside `Pace` that
`Copier.Run` waits on before it clears above the watermark), and `pkg/schemachange`
(`checkResumeBacklog` judges the row's phase and both measures, `*SlotBacklogError` carries the
retained measure, and the Runner sets the allowance, the gate, and the progress operation);
ST-3, CO-4, D11, D12.

**Open questions, left to the implementation.**

- The admission bound of twice the ceiling and the claim that the recopy lands on at most one
  ceiling are derived from the prototypes, not measured with the hold. If the measured peak
  after the hold leaves less than a ceiling below the hard limit, the admission bound tightens.
- Whether the WAL end is read on the stream's own connection or on the pool, so long as it is
  read after the admission reading and before the first cycle's judgement.
