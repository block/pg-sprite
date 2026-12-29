# The plan report contract

The plan report is the machine-readable dry-run plan both front doors emit — `migrate
--dry-run --json` (imperative) and `diff --json` (declarative). It is the one JSON shape an
operator or orchestrator consumes to decide whether and how a change would execute. This
document is the contract: the fields, the closed vocabularies, the identity rules, and the
behavior required of a consumer. The Go source of truth is `pkg/plan`; tests in `pkg/plan`,
`pkg/planner`, `pkg/router`, and `pkg/schemadiff` pin everything documented here, including
the examples at the end of this page.

`migrate --dry-run --json` emits a refusal verdict instead of a report when the apply would
refuse the statement before planning it, or refuse its routed steps from their shape alone:
an unsupported statement kind, an unnamed or `IF NOT EXISTS` index build, a `DETACH
PARTITION` from a table with a `DEFAULT` partition, a statement routed to copy-and-swap without
`--copy-and-swap`, which keeps the preview route closed (cause `copy-and-swap-not-enabled`), or
one routed there, with the route opened, that the route's preflight refuses under the dry run's
own `--block-writes`, `--free-disk`, `--slot-lag-ceiling`, and `--restart`, which take the
values the run with the same command line takes: a partitioned parent, a partition, or a
member of an inheritance tree (cause
`copy-and-swap-partitioned`, or `copy-and-swap-unlogged` or `copy-and-swap-force-rls` when the
table or a partition of it is also UNLOGGED or forces row security), any other table shape the route does not
carry, a role without the route's privileges, a live run on a server without logical decoding
(cause `copy-and-swap-logical-decoding-unavailable`), or a shadow that would not fit the
declared free disk (cause `copy-and-swap-disk-headroom`). So the run's command line with
`--dry-run` added previews that run, including the two refusals the run makes from the table's checkpoint row: `restart-swap-committed`, when `--restart` names a run whose swap already committed (rerun without `--restart` to finish it), and `resume-row-terminal`, when a finished `--keep-old` run's retained source still stands (end the rollback window first); the dry run reads that row and the catalog without the table's lock, and the run reads them again under it; the rarer `--restart` refusals from the row (a slot that is not the table's own, a swap the catalog cannot call) are left to the run; the preflight writes nothing. The JSON report does not echo the copy-and-swap flags the preflight ran under; the text output names them, and a consumer that records the checked run keeps its command line beside the report. `diff --json` and `migrate --desired --dry-run --json` do the same when the desired
file itself is refused before a plan exists: a statement the file may not hold (a type, a data
change), a second table, partitions beside their parent's `CREATE TABLE`, a partitions file statement the partitions door refuses, a table shape the planner cannot build, or a
difference the diff does not converge (storage parameters, persistence, a collation, an identity,
a generated column, a serial column). That verdict exits 2 and carries no `format_version`, `fingerprint`, or `exec_sql`; a consumer
branches on the exit code and on whether `format_version` is present before reading the output
as a report. `migrate --dry-run` can also print the run's failed verdict, exit 1, with no
`format_version`: a `DETACH PARTITION` while another partition of the table is detach-pending
ends with code `partition-detach-pending`, as the apply does. ([CLI output examples](cli-output-examples.md) shows
both shapes.) `migrate --desired --dry-run --json` also ends, exit 2, in the run's whole-plan
refusal result instead of a report when a planned statement routes to copy-and-swap without
`--copy-and-swap` (cause `copy-and-swap-not-enabled`), or, with the route opened, when the
route's preflight, which the run reads once against the live table before any planned statement
runs and the dry run reads the same way under the run's `--free-disk` and `--slot-lag-ceiling`,
refuses it: a table shape the route does not carry, such as a partitioned parent, a partition,
or a member of an inheritance tree (cause `copy-and-swap-partitioned`) or a trigger (cause
`copy-and-swap-triggers`), every shape cause listed under `causes`; a role without the route's
privileges; a server without logical decoding; or a shadow that would not fit the declared free
disk (cause `copy-and-swap-disk-headroom`). That result embeds this report under `plan`, while
`diff --json` reads no preflight and prints the report with the statement's `execute`
disposition. The run reads the preflight again when it reaches each copy-and-swap statement,
against the table the statements planned before it leave, which no dry run can read; the text
report says so on such a statement.

## Versioning: `format_version`

Every report carries `format_version`. A consumer that does not recognize the version must
**reject the report** — never guess at field semantics. The version covers more than the
field shape: the closed vocabularies below (sources, routes, backends, dispositions,
kinds, guidance, causes, classes, owners, advisory kinds) and the fingerprint serialization are all pinned to it. Adding a vocabulary value or
changing the fingerprint definition is a contract change and bumps `format_version`, even if
no field is added or renamed.

The current version is **65**: version 65 added the `rename` column change, which a `migrate --dry-run` plan's `row-type-change` advisory carries for a submitted `RENAME COLUMN`, naming the column by its new name, and the advisory-level `previous_column` field, which names its old name there; the fingerprint covers neither; version 64 added the `partitioned-retype` execution contract, which an `ALTER TABLE` whose every subcommand is an `ALTER COLUMN TYPE` carries in a `migrate --dry-run` or `diff` plan on a partitioned table, with the `native` route and backend in place of `copy-and-swap`, when the run executes it as the online partitioned retype, and which the fingerprint covers; version 63 added the `foreign-key-refused` reason and the `project-rule` class, which a plan carries on a statement that adds a foreign key, an `add-foreign-key` statement or the `create-table` of a new table that declares one, when the run refuses foreign keys (`--refuse-foreign-keys`); a key the live table already has is not refused; version 62 carries the report-level `advisories` field on an `alter`-source plan too, which a `migrate --dry-run` plan for an existing table carries with a `row-type-change` advisory, with its `column` and `change`, for each operation of the submitted statement that adds, drops, or retypes a column, and which the fingerprint does not cover; no field or vocabulary value was added, but a consumer that read the field's documented presence as `diff`-source only must now read it on both sources; version 61 added the `row-type-change` advisory kind and the advisory-level `column` and `change` fields, which a `diff` plan for an existing table carries for each column it adds, drops, or retypes and does not refuse, and which the fingerprint does not cover; version 60 added the `create-extension` kind and the report-level `extension` field, which a plan for a desired extension file carries in place of `table`: the kind when the database lacks the extension, and the fingerprint covers it like every statement; version 59 added the `create-partition` kind, which a `diff` plan for a desired partitions file carries for each declared partition the live parent lacks, with the `online-create-partition` execution, and which the fingerprint covers like every statement, and the `partition-undeclared` and `partition-bound-differs` advisory kinds with the advisory-level `partition`, `bound`, and `desired_bound` fields, which such a plan carries for a live partition the file does not declare and for a declared partition the parent has under another bound; version 58 added the report-level `comments_removed` field, which a `migrate --dry-run` plan carries when the submitted statement's comments were removed before it was planned, and which the fingerprint does not cover; version 57 added the `create-sequence` kind and the report-level `sequence` field, which a plan for a desired sequence file carries in place of `table`: the kind when the schema lacks the sequence, and the fingerprint covers it like every statement; version 56 added the `no-online-form` reason, which a refused `drop-index` of a partitioned table's index carries on its decision in place of `safer-idiom` or `online-idiom`, since PostgreSQL has no concurrent drop for that index; version 55 added the `set-identity` kind, which a `diff` plan carries for an identity column that switches between `GENERATED ALWAYS` and `GENERATED BY DEFAULT`, and which the fingerprint covers like every statement; version 54 added the statement-level `accepts_default_write_window` field, which an `online-attach` statement in a `migrate --dry-run` plan carries when the parent has a `DEFAULT` partition and `--accept-default-write-window` accepts the write window the attach opens on it, and which the fingerprint does not cover; version 53 added the `online-create-partition` execution contract, which a `CREATE TABLE ... PARTITION OF ... FOR VALUES` carries in a `migrate --dry-run` plan on the partitioned parent, and which the fingerprint covers; version 52 added the statement-level `drop_and_add` field, which a `diff`-source `set-generated-expression` statement planned against a server older than PostgreSQL 17 carries with the drop and re-add of the column that replaces its expression there, and which the fingerprint does not cover; version 51 added the statement-level `rule_kept_by` field, which names the check or foreign key constraint that keeps the rule a dropped constraint enforced, and which the fingerprint does not cover; version 50 added the `unfinished-partitioned-index-drop` execution contract, which a `diff`-source `drop-index` of a partitioned table's invalid index — an unfinished partitioned index build's leftover that the desired file no longer declares — carries with its plain `DROP INDEX` as `exec_sql` and the `execute` disposition, in place of the refused `blocking-index-drop`, and which the fingerprint covers; version 49 added the `tablespace-not-found` and `tablespace-create-denied` reasons, which refuse a `SET TABLESPACE` on a partitioned parent naming a tablespace the server does not have or the role holds no `CREATE` on, and keys a planner-level refusal's `reason` and `class` on the refused decision's reason: those two refuse `environmental`, with `reason` `unsupported-statement` and `insufficient-privileges`; version 48 added the `live_type` decision field, which an `alter-column-type` decision carries with the column's type before the change, and the `column` decision field, which a `not-null-without-default` decision carries with the column it adds; the fingerprint covers neither; version 47 added the `enum-label-kept` advisory kind and the advisory-level `label` field, which a plan for a desired enum type file carries for each live label the file no longer lists, in place of the `enum-value-removed` refusal, and made the advisory-level `index` field present only on the invalid-index kinds; version 46 added the statement-level `resumes` field, with its `phase`, `mode`, and `last_saved`, which the statement of a copy-and-swap run stopped on the table carries in a `migrate --dry-run` plan, with the `copy-and-swap` route and backend in place of the route against the table's current shape, and which the fingerprint does not cover (the route and backend it sets it does); version 45 added the `dependent-rule` reason and the `dependent_rules` decision field, which name the rewrite rules that read a column the change retypes or drops; version 44 added the `create-enum-type` kind, which a plan for a desired enum type file carries when the schema lacks the type, in place of the `enum-type-missing` refusal, and which the fingerprint covers like every statement; version 43 added the `online-attach` execution contract, which an `ALTER TABLE ... ATTACH PARTITION ... FOR VALUES` carries in a `migrate --dry-run` plan in place of `rewrite-required` and which the fingerprint covers; version 42 added the `catalog_only_steps` decision field, which lists the steps of a safer sequence that change only the catalog, and widened `proven_catalog_only` to every shape the server proves, such as a stored built-in default, a `SET DEFAULT`, a `NOT VALID` constraint, an unread binary-coercible type change, and a `SET NOT NULL` over a validated check; neither is covered by the fingerprint; version 41 added the `trigger_reads` and `unchecked_triggers` decision fields, which name the triggers whose function reads the column a retype or drop changes, a read PostgreSQL records no dependency for, and the triggers whose function cannot be checked for one; version 40 added the `replicating_publications` and `replication_slots` decision fields, which name the publications that send an added column or a new table to logical replication and the `pgoutput` slots that may be reading them, and which the fingerprint does not cover; version 39 added the `stops_subscriptions` and `may_stall_subscriptions` decision fields, which name the logical replication subscriptions writing the table whose replication the change stops or a later row can stall, leave the route unchanged, and which the fingerprint does not cover; version 38 added the statement-level `lookups_kept_by` field, which names the index or key that answers every lookup a dropped index or unique constraint answers, and which the fingerprint does not cover; version 37 added the `published-without-key` create-shape cause, which refuses the `CREATE TABLE` of a new permanent table that declares no primary key while a publication publishes the updates or deletes of every new table in its schema, and the statement-level `publications` field, which names those publications and which the fingerprint does not cover; version 36 added the statement-level `refusal_cause` field, which a refusal whose reason has a narrower cause carries, such as which kind of foreign-key drop a `declarative-foreign-key` refusal is, and which the fingerprint does not cover; version 35 added the statement-level `uniqueness_kept_by` field, which the fingerprint does not cover; version 34 added the `column-limit` reason and the `column_limit` decision field, which the fingerprint does not cover; version 33 added the `not_null_from_type` and `constrained_type` decision fields; version 32 added the `dependent-publication` reason and the `dependent_publications` decision field; version 31 also carries `replaced_by` on the drop of the old object when a unique constraint and a unique index of the same name swap kinds, a `drop-constraint` whose replacement is a standalone index or a `drop-index` whose replacement a constraint takes over; version 30 runs the `drop-foreign-key` kind instead of refusing it, and narrows the `declarative-foreign-key` reason to the drop of a foreign key a desired file cannot declare, or changes under the same name on a partitioned table or in a plan that also drops or retypes a column; version 29 added the `rename-index` kind and the statement-level `replaced_by` field, which a changed index the diff replaces carries on the drop of the old index, and which the fingerprint does not cover, and a `rename-index` decision carries `proven_catalog_only: true`; version 28 added the `partitioned-foreign-key-build` execution contract, which an `ALTER TABLE ... ADD FOREIGN KEY` on a partitioned table carries in a `migrate --dry-run` or `diff` plan on PostgreSQL 14–17 in place of its refusal and which the fingerprint covers; version 27 added the `partitioned-key-build` execution contract, which an `ALTER TABLE ... ADD PRIMARY KEY` or `ADD UNIQUE` on a partitioned table carries in a `migrate --dry-run` plan, and a key a desired file adds carries in a `diff` plan, in place of its refusal and which the fingerprint covers; version 26 runs the `add-foreign-key` and `validate-foreign-key` kinds instead of refusing them, so `declarative-foreign-key` now refuses only `drop-foreign-key`, and retires the `foreign-key` cause, since the create path creates a table with its foreign keys; version 25 added the `proven_catalog_only` decision field, which marks an operation PostgreSQL runs on the catalog alone and which the fingerprint does not cover; version 24 added the `blocking-index-drop` execution contract, which a refused `drop-index` of a partitioned table's index carries with its plain `DROP INDEX` as `exec_sql`, and which the fingerprint covers; version 23 added the `partitioned-index-build` execution contract, which a `CREATE INDEX` on a partitioned table carries in place of its refusal and which the fingerprint covers; version 22 added the statement-level `drops` field, with its `dependents`, which the fingerprint covers when it is present, and the report-level `pinnable_fingerprint` field; version 21 added the `add-integer-primary-key` guidance code (carried by a `copy-and-swap-pk-unsupported` refusal verdict for a table with no primary key, never by a report statement; no field changed, so a consumer that pins the version only moves its pin); version 20 added the `add-enum-value` kind and the report-level `type` field, which a plan for a desired enum type file carries in place of `table`; version 19 added the report-level `extension_schemas` field, which the fingerprint covers when it is present; version 18 added the `dependent-trigger`, `dependent-generated-column`, and `partition-key` reasons and the `dependent_triggers`, `dependent_generated_columns`, and `partition_key_tables` decision fields, and made each `dependent_*` field present whenever its dependents block the change, whatever the decision's reason; version 17 added the `not-null-without-default` reason; version 16 added the `dependent-policy` reason and the `dependent_policies` decision field; version 15 added the report-level `advisories` field and its

closed kind vocabulary — the invalid indexes a `diff` observed and declined to drop; version 14 added the `alter-column-type-in-place` guidance code (carried by a `destructive-change` refusal verdict, never by a report statement); version 13 added the `coordinated-constraint-rename` guidance code and classifies the rename of an index that backs a primary-key, unique, or exclusion constraint as `app-breaking-rename`; version 12 added the `expand-contract-column` and `coordinated-table-rename` guidance codes and made `app-breaking-rename` decisions yield the `rewrite-required` disposition; version 11 added the `cascading-drop` reason; version 10 added the `dependent-view` reason and the `dependent_views` decision field; version 9 added the `validate-constraint` and `validate-foreign-key` kinds; version 8 added the `replica-identity` reason; version 7 added the `set-generated-expression` kind; version 6 added the `add-foreign-key` and `drop-foreign-key`
kinds, the `foreign-key` cause, and the `declarative-foreign-key` reason; version 5 added `blocking_passthrough_eligible` to every refused
statement; version 4 added the `class` and `owner` fields on the report
and on refused statements, each drawn from a closed vocabulary (see Classes and Owners);
version 3 added the statement-level `cause` field on greenfield statements the create path
refuses by shape; version 2 added the statement-level `guidance` field on `rewrite-required`
statements. The fingerprint definition is unchanged from version 1 for a plan without `extension_schemas` and without a statement that carries `drops`.

The [lint report](lint-report.md) is a separate contract with its own `format_version`; the
two version independently. Lint findings embed this contract's Reasons vocabulary — the lint
`format_version` pins the reason set for lint consumers, as this one does for plan consumers.

## Consumer behavior for unknown values

Except for target-dependent refusal `reason` fields, every enum field in the report draws
from a closed vocabulary listed here. Refusal reasons are open and owned by `pkg/verdict`.
A consumer that meets any value it does not recognize must **treat the statement as unknown
and refuse it** — never ignore it and proceed. This is the same fail-closed posture the
engine itself takes with SQL it does not fully understand.

The typed codes are also the only strings safe to render verbatim into a shared surface
(a PR comment, a chat notification): they come from the closed sets below. `sql` is the
submitter's statement and `decisions[].operation` interpolates catalog identifiers, so a
consumer rendering either into a shared surface must clamp and escape them.

## Report fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `format_version` | int | always | Contract version; reject unknown versions. |
| `source` | string | always | Front door that derived the plan (see Sources). |
| `schema` | string | when resolved | Target schema. The **resolved** name the engine planned against — an unqualified alter reports the schema the session `search_path` resolves its table to, the one execution acts on (`public` when the `search_path` shows no such table), never an empty echo of the submitted text. Absent only when the statement has no single table target. |
| `table` | string | when targeted | Target table; absent for statements with no single table target (index maintenance) and for a desired enum type file. |
| `type` | string | `diff` source, enum type file | The enum type a desired enum type file declares, unqualified; `schema` names where it lives. Present exactly when the plan is for an enum type, and then `table` is absent. Not covered by the fingerprint. |
| `extension` | string | `diff` source, extension file | The extension a desired extension file declares; `schema` is the target schema the plan was derived for. Present exactly when the plan is for an extension, and then `table` is absent. Not covered by the fingerprint. |
| `sequence` | string | `diff` source, sequence file | The sequence a desired sequence file declares, unqualified; `schema` names where it lives. Present exactly when the plan is for a sequence, and then `table` is absent. Not covered by the fingerprint. |
| `server_version` | string | when connected | The PostgreSQL `server_version` the plan was derived against. Classification is version-sensitive; a stored or forwarded report names the server whose rules produced it. |
| `table_exists` | bool | when introspected | Whether the live table was found. Set by both sources that introspect the target (diff, and the alter dry run); absent means the plan has no single table target to introspect. For diff, `false` means the plan is the full desired schema; for an alter dry run, `false` means the plan was classified from zero facts, executing it would fail, and the dry run exits with the refusal code. |
| `disposition` | string | always | Aggregate disposition across all statements (see Dispositions). |
| `reason` | string | target-dependent refusal only | Aggregate typed refusal cause when target facts override an otherwise executable route. |
| `class` | string | target-dependent refusal only | Aggregate refusal class (see Classes): how a consumer routes the refusal. Present exactly when `reason` is; a planner-level refusal carries its class on the refused statement instead. |
| `owner` | string | `no-online-safety-problem` refusals only | Who owns the aggregate work pg-sprite has no online-safety reason to run (see Owners). Present exactly when `class` is `no-online-safety-problem`. |
| `fingerprint` | string | always | The plan's stable identity (see Fingerprint). |
| `pinnable_fingerprint` | string | desired-state preview refused for being destructive | The fingerprint of the plan before the destructive statements were refused: the value `--expect-fingerprint` pins and a run with `--allow-destructive` accepts. `fingerprint` on that report covers the refused plan and cannot be pinned. Excluded from the fingerprint. |
| `extension_schemas` | array | `diff` source, when the desired file named extension schemas | The schemas the desired file's unqualified names also resolved against, in search order (`--extension-schema` or `WithExtensionSchemas`). A table that does not exist yet is created from the file's own statements under them. Covered by the fingerprint (see Fingerprint). |
| `comments_removed` | bool | `alter` source, when the submitted statement had comments | `true` when `migrate --alter` removed the submitted statement's `--` and `/* */` comments before planning it (`statement.ParseOneRemovingComments` as a library caller): each comment is blanked to spaces, and the text without them must parse to exactly the submitted text's parse tree, so the plan is the one the statement without comments gets. The run's verdict carries the same field. Excluded from the fingerprint: `sql` is the deparser's rendering, which carries no comment either way, so the fingerprint is the uncommented statement's. Never on a `diff`-source plan. |
| `statements` | array | always | The ordered plan; `[]` (never `null`) means nothing to do. |
| `advisories` | array | existing table or enum type, when non-empty | Typed observations about the live table or enum type that the plan's statements do not carry (see Advisory fields): on a `diff`-source plan, the invalid indexes the diff saw and declined to drop, the enum labels the file no longer lists, which PostgreSQL cannot drop, the live partitions a desired partitions file does not match, which the plan never drops or re-bounds, and the columns the plan adds, drops, or retypes, which fail the application's prepared statements whose result type they change; on an `alter`-source plan, only the columns it adds, drops, retypes, or renames, a renamed column by its new name, for the operations of the submitted statement that change the live table, whatever its disposition. Advisory only — the statements and the `destructive` gate are unaffected, and nothing in it executes. Read it alongside `statements`: an empty plan with an advisory present means there is nothing to run **and** the table is not clean. Absent when there is nothing to report. Also absent for a desired file that declares row security: that review path collects no advisories, so there an absent field does not mean the table has no invalid index. Explanatory: excluded from the fingerprint. |

## Advisory fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `kind` | string | always | What the diff observed and what completes the plan (see Advisory kinds). Automation branches on this, never on prose. |
| `index` | string | `invalid-index-rebuild`, `invalid-index-undeclared` | The live index the observation is about. A catalog identifier — clamp and escape it before rendering into a shared surface. |
| `label` | string | `enum-label-kept`, even when the label is empty | The live enum label the observation is about, as stored. A label is any text up to 63 bytes — clamp and escape it before rendering into a shared surface. |
| `partition` | string | `partition-undeclared`, `partition-bound-differs` | The live partition the observation is about: its name, schema-qualified when it lives outside the report's schema. A catalog identifier — clamp and escape it before rendering into a shared surface. |
| `bound` | string | `partition-undeclared`, `partition-bound-differs` | The live partition's bound as the server prints it (`FOR VALUES ...`). |
| `desired_bound` | string | `partition-bound-differs` | The bound the desired file declares for the partition, as the server prints it, so it compares with `bound` as text. |
| `column` | string | `row-type-change` | The column the plan adds, drops, or retypes, or, for a submitted `RENAME COLUMN`, the column's new name. An `alter`-source plan carries one advisory per operation that names it, so a statement that drops and re-adds a column carries both. A catalog identifier — clamp and escape it before rendering into a shared surface. |
| `previous_column` | string | `row-type-change` with `change` `rename` | The renamed column's old name: the name a statement that fails with `42703` after the rename still uses. A catalog identifier — clamp and escape it before rendering into a shared surface. |
| `change` | string | `row-type-change` | How the plan changes the column: `add`, `drop`, `retype`, or `rename` (see Column changes). Automation branches on this, never on prose. |

## Statement fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `sql` | string | always | The statement in the engine's **canonical rendering**: parsed and reprinted through the PostgreSQL deparser, whichever front door derived it. Never a verbatim echo of submitted text — the same change carries the same string through either door. A desired file with comments is refused by `fmt` rather than silently stripped, and a `migrate --alter` statement with comments is planned without them, which the report's `comments_removed` says; optional noise words follow the grammar's canonical spelling. |
| `kind` | string | diff source only | Classifies a diff-derived statement (see Kinds) so a consumer can gate whole classes of change. Absent for the alter source: a submitted statement may carry several operations and has no single kind. |
| `destructive` | bool | always | Marks statements that discard live structure — a dropped column, constraint, index, or `NOT NULL`. Derived from the classifier's decisions, so both sources report it identically by construction. Always emitted, never omitted: a safety flag a consumer gates on must be explicit even when false. |
| `route` | string | always | The planner's aggregate route for the statement (see Routes); `copy-and-swap` for a statement that `resumes` a stopped run. |
| `backend` | string | except refusals | The assigned execution strategy (see Backends); absent for refusals. |
| `disposition` | string | always | What execution would do with this statement now (see Dispositions). |
| `reason` | string | refusals only | Typed refusal cause for this statement: `unsupported-statement` for a planner-level refusal (`insufficient-privileges` when its decision reason is `tablespace-create-denied`) or, on a greenfield plan, a create shape the create path refuses (`cause` names which); `declarative-foreign-key` for the drop of a foreign key a desired file cannot declare, or changes under the same name on a partitioned table or in a plan that also retypes a column or drops one beside an added column that may rewrite the table; `unsupported-partitioned-parent` when target facts refuse it. An unknown value must be treated as refused. |
| `cause` | string | greenfield create-shape refusals only | The create path's typed shape refusal (see Causes): why a table born in the run cannot carry this statement. Present exactly when the create path refused the statement — on a `diff`-source report with `table_exists: false`, that is every statement whose `disposition` is `refuse` and `reason` is `unsupported-statement`. Absent for every other refusal, including an `alter`-source refusal against a table that does not exist. Explanatory: excluded from the fingerprint. |
| `class` | string | refusals only | This statement's refusal class (see Classes): how a consumer routes it — wait for a capability, hand to an owner, use a safer idiom, fix the environment, or report a bug. Present exactly when `disposition` is `refuse`. Explanatory: excluded from the fingerprint. |
| `owner` | string | `no-online-safety-problem` refusals only | Who owns the work (see Owners). Present exactly when `class` is `no-online-safety-problem`. Explanatory: excluded from the fingerprint. |
| `blocking_passthrough_eligible` | bool | refusals only | Whether this typed refusal is in the closed accepted-blocking registry. Independent of flags and catalog lookups; explanatory and excluded from the fingerprint. |
| `decisions` | array | always | The planner's per-operation classifications (below). |
| `drops` | object | `diff` source, statements that drop an index, constraint, column, or `NOT NULL` | The live object the statement removes, read when the plan was made: `kind` (`index`, `constraint`, `column`, or `not-null`), `name`, and `definition` (an index's or constraint's catalog definition; a column's attribute number, type, collation, generation, default, and nullability; for `not-null`, the attribute number and `NOT NULL`), and for a column drop `dependents`: the objects the drop also removes when it runs, each as `kind name` with its definition when it has one (`index`, `constraint`, `owned sequence` and `identity sequence` with the sequence's options, or `other`). The fingerprint covers all of it, so a pin binds what the drop removes and not only its name, and a run re-reads it under the statement's own lock and refuses with `dropped-object-drift`, or `dropped-index-drift` for an index, dropping nothing, if the live definition differs or the column has a dependent the plan did not list. An index or constraint an earlier statement of the plan drops or replaces is not listed, since it no longer depends on the column when the drop runs. A dependent the plan listed that an earlier statement of the plan or another session has since removed does not refuse. A `NOT NULL` drop is planned with the drops, after the column drops and before any statement that alters or adds, so a table rewrite later in the plan cannot renumber the column it names. When the plan replaces the table's primary key in place, the `NOT NULL` drop comes after the swap instead, since the old key owns its columns' `NOT NULL` until the swap drops it. |
| `replaced_by` | string | `diff` source, a `drop-index` of a changed index, or the `drop-index` or `drop-constraint` of a same-name kind swap | The index an earlier statement of the plan built under the desired definition, under its temporary name. The drop reads it again on the session that drops the old object, and refuses with `replacement-index-drift`, dropping nothing, when it is gone, invalid, or no longer has the definition the plan built it with. The `rename-index` after the drop gives it the dropped object's name, so the table has an index with the desired definition before the old one goes; when a unique index becomes a unique constraint of the same name, the `ADD CONSTRAINT ... USING INDEX` after the drop takes it over instead, and when a unique constraint becomes a unique index, the drop is a `drop-constraint`. A unique index whose rule is unchanged or wider keeps rejecting duplicates throughout. The drop still removes whatever the desired definition no longer asks for, such as uniqueness, or the rows a narrower predicate leaves out, so it stays destructive. The fingerprint covers the statements that build and rename the replacement, not this field. The definition the drop checks travels in the statement's `Replacement`, which the JSON leaves out, so a plan rebuilt from this report has no replacement to check, and a drop that names `replaced_by` without one is refused as an invariant violation rather than run unchecked. |
| `refusal_cause` | string | refusals whose reason has a narrower cause | The refusal's own cause where its `reason` spans more than one meaning, so a consumer can name the one remedy that applies. For `declarative-foreign-key`: `changed-foreign-key`, the file changes the key under the same name on a partitioned table, so declare it under a new name; `column-first-foreign-key`, the plan also changes a column and drops the key before adding the new one, so apply the column change on its own first, then the foreign key change; `undeclarable-foreign-key`, a desired file cannot declare the key, so remove it with `migrate --alter`. For `unsupported-partitioned-parent`, the partitioned-parent operation refused, such as `parent-index-adoption`. Absent for a refusal with no narrower cause. The fingerprint does not cover it. Route on `reason` and `class`; an unknown cause names no remedy. |
| `publications` | array of strings | a `CREATE TABLE` refused with cause `published-without-key` | The publications, sorted by name, that publish the updates or deletes of every new table in the target schema, `FOR ALL TABLES` or `FOR TABLES IN SCHEMA`, and so would publish this table with no key to decode them by. They are the target's own, so a database without them plans the same file. The fingerprint does not cover it. |
| `uniqueness_kept_by` | string | `diff` source, a `drop-index` of a unique index or a `drop-constraint` of a unique constraint | Another unique index or unique or primary key of the desired table that rejects every duplicate the dropped object rejects, and is in place when the drop runs: the live table already has it as the file declares it, or the plan builds it before the drop. Its key is plain columns that the dropped key also compares, with the same collation and operator class; it covers at least the rows the dropped object covers; it treats NULLs as equal wherever the dropped object does; and it is checked no later: it is deferrable only where the dropped key is, and `INITIALLY DEFERRED` only where the dropped key is. So no row written after the drop repeats the values the dropped object kept unique. A key on a column the plan retypes is never named, since the new type decides what counts as equal, and neither is a key pg-sprite cannot read, such as a temporal `WITHOUT OVERLAPS` key; the field is then absent. The drop still removes an object, so it stays destructive. The fingerprint covers the statements that build the object it names, not this field. |
| `lookups_kept_by` | string | `diff` source, a `drop-index`, or a `drop-constraint` of a unique constraint | Another index or unique or primary key of the desired table that answers every lookup the dropped index, or the dropped constraint's index, answers, and is in place when the drop runs: the live table already has it as the file declares it, or the plan builds it before the drop, and the drop waits for that build. Both are btree indexes; the dropped key is plain columns that lead the other key in the same order, each with the same collation, operator class, and ordering; the other covers at least the rows the dropped index covers; and the dropped index carries no `INCLUDE` columns. So a query planned on the dropped index has an index to use the moment it goes. A unique index or constraint the file relaxes to a plain index waits for that build too, and its `uniqueness_kept_by` stays absent, since the plain index keeps no rule. An index on a column the plan retypes is never named, and the field is then absent. The drop still removes an index, so it stays destructive. The fingerprint covers the statements that build the object it names, not this field. |
| `rule_kept_by` | string | `diff` source, a `drop-constraint` of a check or foreign key constraint | Another check or foreign key constraint of the desired table with the same definition under another name, in place when the drop runs: the live table already has it as the file declares it, or the plan adds it before the drop, and the drop waits for it. So every row stays checked against the same rule after the old name goes. A constraint whose definition differs in any way is never named. Explanatory: the fingerprint covers the statements that add the constraint it names, not this field. |
| `drop_and_add` | string | `diff` source, a `set-generated-expression` on a server older than PostgreSQL 17 | The one statement that replaces the column's generation expression on that server, which has no `SET EXPRESSION`: `ALTER TABLE ... DROP COLUMN ..., ADD COLUMN ...` with the desired definition. It holds an `ACCESS EXCLUSIVE` lock on the table, blocking every read and write, while it computes the column for every existing row. It also drops the column's indexes and constraints, fails while anything outside the table depends on the column, such as a view, policy, trigger, rule, or another table's foreign key, since it does not cascade, and moves the column to the end of the table. A consumer shows it for review in place of the `sql` the server cannot run. It is never executed: the statement it stands for is refused. Explanatory: excluded from the fingerprint. |
| `exec_sql` | array | native route; a refused `drop-index` of a partitioned table's index, and an executable one with `execution` `unfinished-partitioned-index-drop` | The ordered SQL the native backend would run — the safer sequence when the planner constructed one, or the statement as written for a table that does not exist yet (the greenfield create path runs plain builds; see Fingerprint). A `DETACH PARTITION` of a partition an earlier concurrent detach left detach-pending carries the `ALTER TABLE ... DETACH PARTITION ... FINALIZE` that finishes it in place of the concurrent detach, read from the catalog when the plan is made; the run reads the partition again and decides from that reading. That `FINALIZE` runs in autocommit, as the statement's `execution` says, and is not a statement to hand back to pg-sprite: `migrate` refuses it as submitted, and `executor.RunSequence` refuses a sequence that carries it with `ErrUnsupportedSequenceStep` before any of its steps runs. A consumer that hands the work back submits the original `DETACH PARTITION`, which finishes the pending detach. A refused statement carries it only as the plain `DROP INDEX` of a partitioned table's index, with `execution` `blocking-index-drop`: the one form a run that accepts the blocking lock executes. The drop of a partitioned table's invalid index, an unfinished partitioned index build's leftover, carries the same plain `DROP INDEX` with `execution` `unfinished-partitioned-index-drop` and executes. Absent for non-native routes: an `execute` statement whose `backend` is `copy-and-swap` runs no literal SQL a consumer could replay — the shadow-table change is one engine step — so a consumer that runs statements itself must hand such a statement back to pg-sprite rather than treat the absence as "nothing to run". |
| `execution` | string | with `exec_sql` | The typed execution contract for `exec_sql` (see Execution contracts). A consumer that runs the statements itself branches on this — it is what says the steps must not be wrapped in a transaction block. Present exactly when `exec_sql` is. |
| `guidance` | string | `rewrite-required` only | The typed manual path for a rewrite-required refusal, drawn from the [suggest report's Guidance vocabulary](suggest-report.md#guidance-guidance). The engine will not run the statement; this names what to do instead (`split-statement`, `add-column-then-constraint`, …). Present exactly when `disposition` is `rewrite-required`. Explanatory: excluded from the fingerprint. |
| `accepts_default_write_window` | bool | `alter` source, an `online-attach` or `online-create-partition` statement whose parent has a `DEFAULT` partition, when the run accepts its write window | `true` when `--accept-default-write-window` (`Options.AcceptDefaultWriteWindow`) names the parent and the attach opens the write window on its `DEFAULT` partition: from when the attach adds the `DEFAULT` partition's `CHECK` excluding the new bound until the `ATTACH` commits, a write the parent routes to the `DEFAULT` partition inside that bound fails with SQLSTATE `23514` (`check_violation`). A run killed after adding that `CHECK` leaves it, so when the plan is made before the same statement runs again, the window may already be open. Without the acknowledgement the run refuses such an attach before it adds anything, and so does its dry run, which prints that refusal instead of a plan; so a saved plan that carries the field is one the run takes only under the acknowledgement, and an attach statement without it opened no window when the plan was made. Absent for a parent with no `DEFAULT` partition and for a table already attached under the statement's bound, whose run opens no window, whether or not the acknowledgement is given. Excluded from the fingerprint, as every acknowledgement is (`--allow-destructive` and `--accept-blocking` are not hashed either): the fingerprint commits to the statements and steps that execute, and the run reads the window from the catalog and refuses it without its own acknowledgement whatever plan was pinned. The catalog is read without the attach's lock, and the run reads it again. |
| `resumes` | object | `migrate --dry-run`: an `alter` source's statement, or a desired-state plan's first statement, when a stopped copy-and-swap run records it | The copy-and-swap run stopped on the table whose recorded statement this is, which the run resumes rather than route the statement against the table's current shape: `phase`, the phase the run stopped in (`copying`, `catching_up`, `reconciling`, `verifying`, or `cutover`); `mode`, how the run handled the table's writes, which a resume must match (`offline`, blocking them under `--block-writes`, or `live`, streaming them through a replication slot), absent when the row records neither; and `last_saved`, when the run last saved its row (RFC 3339), which says how long ago it stopped. The statement then carries the `copy-and-swap` route and backend and `execute`, with no `exec_sql`, `execution`, or refusal fields, whatever the planner's `decisions` say of the current shape — a run stopped after its swap committed has already put the statement's shape live. The row is read without the table's lock; the run reads it again under the lock and carries on from the phase it finds then. Absent under `--restart`, which discards the stopped run and starts over; the plan then shows the statement against the table's current shape, and is not a forecast for a run stopped in `cutover` whose swap committed, which the run refuses with `restart-swap-committed`. `migrate.ResumesStoppedRun` is the library's read of it, and `plan.ResumeStoppedRun` marks a report with it. Explanatory: excluded from the fingerprint, which covers the route and backend it sets; a desired-state dry run keeps the derived plan's `fingerprint`, the one a run recomputes and pins. A desired-state plan never carries `mode` `offline`: desired-state execution takes no `--block-writes`, so its dry run refuses that resume as the run does, with `resume-mode-mismatch`. |

## Decision fields

| Field | Type | Presence | Meaning |
|---|---|---|---|
| `operation` | string | always | Operator-facing label (`DROP COLUMN legacy_status`). Display only — never branch on it. |
| `destructive` | bool | always | Whether this operation discards live structure. Always emitted, never omitted. |
| `route` | string | always | Where the operation goes (see Routes). |
| `reason` | string | always | The typed cause of the routing decision (see Reasons). Automation branches on this, never on prose. |
| `unverified` | bool | when true | The planner failed closed to this route for lack of live facts — the route is what the engine would do, not a proven property of the change. With facts (a live introspection or a supplied column type) the same operation may classify as native. Absent means the decision is proven. |
| `probe_locked` | bool | when true | Set beside `unverified` on an `ADD COLUMN` whose catalog-only proof met a lock another session held, which the probe does not wait for. Planning again once the lock is released can prove the add runs in place; an add that is `unverified` for any other reason does not carry it. |
| `proven_catalog_only` | bool | when true | PostgreSQL runs this operation on the catalog alone: it never rewrites or reads the table's rows, so it costs the same on a table of any size. Set for `DROP COLUMN`, `DROP DEFAULT`, `DROP NOT NULL`, `DROP CONSTRAINT`, and `ALTER INDEX ... RENAME TO`, and for each shape the server proves changes only the catalog: an `ADD COLUMN` that adds in place, scans nothing, and runs no user code; a `SET DEFAULT` or `NOT VALID` `CHECK` whose expression runs no user code; a `NOT VALID` foreign key; a binary-coercible type change no index, key, `CHECK`, or generated column reads; and a `SET NOT NULL` that is its statement's only operation and that a validated `CHECK (column IS NOT NULL)` already proves, or whose column is already `NOT NULL` on the table and every table below it (classified `metadata-only`, with no `safer_sql`). See [who gets size-checked](optimistic-attempt.md#who-gets-size-checked). Absent means not established, not that the operation reads rows. A statement whose decisions all carry it is exempt from the [size guard](optimistic-attempt.md#who-gets-size-checked). The proof is of the operation as submitted, which a forced run executes, and says nothing of `safer_sql`: a `SET NOT NULL` over a validated check carries it, yet its sequence validates a helper check, adding it first when it is absent, which reads every row. A consumer that runs `safer_sql` reads which steps are catalog-only from `catalog_only_steps` alone. |
| `catalog_only_steps` | array | when present | The steps of `safer_sql` that change only the catalog, by the rule of `proven_catalog_only`, for a decision whose sequence also reads the table, whether or not `proven_catalog_only` proves the operation as submitted: every step of a `SET NOT NULL` sequence but its `VALIDATE`, and the `NOT VALID` add of a `CHECK` whose expression runs no user code or of a foreign key. A consumer that limits table size can let these steps through while it holds the validation to its limit. |
| `safer_sql` | array | safer-idiom only | The ordered safer native sequence, when the planner could construct it. A safer form of the submitted operation, not a semantic equivalent: it converges on the same declared end state with different locking, transactionality, and failure modes. It stands for the whole statement: the planner builds one for a single-operation statement, and for a live check constraint dropped and added again under its own name, on the `ADD`'s decision, where the sequence carries the drop too. A consumer that shows what runs renders the statement's `exec_sql`; a decision's `safer_sql` is the reason for it, and for that compound statement repeats the drop beside it. |
| `safer_sql_execution` | string | with `safer_sql` | The typed execution contract for `safer_sql` (see Execution contracts). Present exactly when `safer_sql` is. |
| `dependent_views` | array | when a view blocks the change | The views and materialized views that read the column, each schema-qualified with every identifier quoted, sorted. Present whenever one blocks the change, which makes `reason` `dependent-view`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `dependent_policies` | array | when a policy blocks the change | The row-level security policies that read the column, each rendered `"policy" ON "schema"."table"` with every identifier quoted, sorted by schema, table, then policy. Present whenever one blocks the change, whatever the decision's `reason`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `dependent_triggers` | array | when a trigger blocks the change | The triggers whose `UPDATE OF` list or `WHEN` condition names the column, each rendered `"trigger" ON "schema"."table"` with every identifier quoted, sorted by schema, table, then trigger. A partition's clone of its parent's trigger is named only as the parent's. Present whenever one blocks the change, whatever the decision's `reason`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `trigger_reads` | array | when a trigger function reads the column | The triggers whose PL/pgSQL function reads the column the operation retypes or drops as `NEW.column` or `OLD.column`, or as a field of a record the body assigns or declares with `NEW` or `OLD`, or of an `ALIAS FOR` either, on a table the change reaches (judged as for `dependent-view`), each rendered `"trigger" ON "schema"."table" (function "schema"."function"() line N)` with the body lines PostgreSQL names in an error, sorted. PostgreSQL records no dependency for such a read, so it lets the change run, and the trigger then fails on every row it fires on. The body is read with the PL/pgSQL and SQL parsers, so a comment, a string literal, or a local variable of the same name is never counted. Advisory: it does not change the route or the disposition, and a consumer that runs the change decides whether to require the trigger be changed first. Explanatory: excluded from the fingerprint. A read through SQL is named in neither field: a query in the body, or in a function the body calls, that reads the table by name or through a transition table (`REFERENCING NEW TABLE`) is not checked. |
| `unchecked_triggers` | array | when a trigger function cannot be checked | The triggers on a table the change reaches whose function may read the column without the read being visible: a function in a language other than PL/pgSQL, or a PL/pgSQL body that runs dynamic SQL, passes a whole row to anything but a comparison, an `IS NULL` test, a `RETURN`, or an assignment to a record, or gives a whole row to a variable that is not a record, or a body that does not parse, which names the parser's error. Each is rendered `"trigger" ON "schema"."table" (function "schema"."function"() <why>)`, sorted. Advisory and explanatory, as `trigger_reads`. |
| `dependent_publications` | array | when a publication blocks the change | The publications whose column list or row filter for the table names the column, each rendered `"publication"` with its identifier quoted, sorted. A publication that publishes the table without a column list or row filter is not named. Present whenever one blocks the change, whatever the decision's `reason`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `stops_subscriptions` | array | when the change stops a subscription | The logical replication subscriptions in the database that write the table, or under a recursive change a table below it, each rendered `"subscription"` with its identifier quoted, sorted, when the operation leaves the table unable to take a change the publisher still sends: `drop-column`, `rename-column`, `rename-table`, `set-schema`, `alter-column-type`, `set-not-null`, an `add-constraint` of `NOT NULL`, an `add-column` that declares `NOT NULL` or an inline `PRIMARY KEY` with no `DEFAULT`, or the drop of the index the apply worker finds rows by, or of the primary key or unique constraint that owns it. A subscription that writes a partitioned table above this one counts too, since it routes its rows into the partitions. A binary-coercible `alter-column-type`, such as widening a `varchar`, names none, since the column takes every value it took before. The apply worker matches the table by name and its columns by name, so it fails on the first such change and retries it in a loop, and the publisher's slot keeps WAL until it catches up. Advisory: the route is unchanged, because the subscriber cannot see whether the publisher has already made the change. A consumer that gates changes decides whether to hold it. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `may_stall_subscriptions` | array | when a later row can stall a subscription | The subscriptions named as for `stops_subscriptions`, when the operation adds a rule a row the publisher sends later can break: a primary key, unique, `CHECK`, or exclusion constraint, or a unique index. A foreign key does not count, since a subscriber's apply worker runs as a replica and fires no foreign key's triggers, and neither does `ADD CONSTRAINT ... USING INDEX`, whose index already holds the rule. Advisory, like `stops_subscriptions`. |
| `dependent_generated_columns` | array | when a generated column blocks the change | The generated columns whose expression reads the column, each rendered `"schema"."table"."column"` with every identifier quoted, sorted. A copy that dropping the table's own generated column removes is left out. Present whenever one blocks the change, whatever the decision's `reason`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `not_null_from_type` | string | `not-null-without-default` only, when the column's type makes it `NOT NULL` | The added column's type, schema-qualified when the statement qualifies it, with every identifier quoted, when the column is `NOT NULL` only because that type, a domain, makes it so, by declaring it or by being defined over a domain that does: the statement spells neither `NOT NULL` nor an inline `PRIMARY KEY`. Neither manual path of a spelled `NOT NULL` exists for such a column, since adding it with a constant default still rewrites the table to check every row against the domain, and the column cannot be added without the type's `NOT NULL`. The text output's help, and a `migrate` refusal's detail, say to add the column with the type the domain chain ends in and put the chain's constraints on the column: `NOT NULL` with a constant `DEFAULT`, and each `CHECK` as `NOT VALID` followed by `VALIDATE CONSTRAINT`. A `migrate` refusal's verdict carries the same value in `not_null_from_type`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `column` | string | `not-null-without-default` only | The column the operation adds, as the statement names it, unquoted. Catalog identifier: a consumer rendering it into a shared surface must quote, clamp, and escape it. |
| `constrained_type` | string | `type-rewrite` of an added column only | The added column's type, schema-qualified when the statement qualifies it, with every identifier quoted, when that type is a domain with constraints, which PostgreSQL checks against every existing row by rewriting the table whatever default the column is given. The text output's help, and a `migrate` refusal's detail, say to add the column with the type the domain chain ends in and put the chain's constraints on the column: `NOT NULL` with a constant `DEFAULT`, and each `CHECK` as `NOT VALID` followed by `VALIDATE CONSTRAINT`. A `migrate` refusal's verdict carries the same value in `constrained_type`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `live_type` | string | `alter-column-type` only, when the live schema has the column | The column's type before the change, as PostgreSQL's `format_type` renders it: `character varying(32)`, `numeric(12,2)`, `integer`. `statement.StepTypeFit` reads it with the statement to report a type-fit rule and a query that lists the live values the new type cannot hold. |
| `replicating_publications` | array | `add-column` and `create-table`, when a `pgoutput` slot may read a publication that sends it | The publications that send the change on to logical replication, each rendered `"publication"` with its identifier quoted, sorted: for an added column, every publication that publishes any change of the table, or of a permanent table above or below it, without a column list, and for a stored generated column only those that send generated columns (`publish_generated_columns = stored`, PostgreSQL 18); for a new permanent table, every publication `FOR ALL TABLES` or `FOR TABLES IN SCHEMA` that lists its schema and publishes any change. A publication that publishes only deletes or truncates counts, since every change `pgoutput` sends is preceded by the table's columns; an unlogged or temporary table is never published. A native subscriber stops at the first change that carries a column, or names a table, it does not have, which halts every table in its subscription. Advisory: the route is unchanged, since the publisher cannot see whether each subscriber is ready, and a change-data-capture consumer may take the change as it comes. The text output warns and gives the order of work: for a column, add it on each subscriber first; for a table, create it on each subscriber first, run the change, then run `ALTER SUBSCRIPTION ... REFRESH PUBLICATION` on each subscriber. The engine's own copy-and-swap publications are never named. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `replication_slots` | array | exactly when `replicating_publications` is present | The logical replication slots in the database that decode with `pgoutput`, each rendered `"slot"` with its identifier quoted, sorted. A slot does not record which publications its consumer asks for, so every such slot is named. The engine's own copy-and-swap slots are never named. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `partition_key_tables` | array | partition-key only | The partitioned tables whose partition key includes the column, each schema-qualified with every identifier quoted, sorted. Present exactly when `reason` is `partition-key`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |
| `column_limit` | object | column-limit only | How many column numbers the table had free before the change, as `numbers_left`, and the tables that have used the most numbers, as `full_tables`. Each entry of `full_tables` has `name` (schema-qualified, every identifier quoted), `altered_table` (true for the table the statement alters, false for a partition or inheritance child it reaches), and `partition` (true for a partition). The altered table comes first when it is one of them, then the rest by name. Present exactly when `reason` is `column-limit`. A `migrate` refusal's verdict carries the same value in `column_limit`. Catalog identifiers: a consumer rendering them into a shared surface must clamp and escape them. |

## Closed vocabularies

### Sources (`source`)

| Value | Meaning |
|---|---|
| `alter` | Derived from a submitted DDL statement (`migrate --dry-run`). |
| `diff` | Derived from a desired-state schema diff (`diff --desired`). |

### Routes (`route`)

| Value | Meaning |
|---|---|
| `native` | PostgreSQL runs it online natively — directly or via the safer idiom in `exec_sql`. |
| `copy-and-swap` | Needs a table rewrite; only the engine's shadow copy + cutover can do it online. |
| `refuse` | No known safe path; not executed. |

### Planner decision reasons (`decisions[].reason`)

| Value | Meaning |
|---|---|
| `metadata-only` | A brief ACCESS EXCLUSIVE catalog change, no scan and no rewrite. Also the classification of every executable build on a table that does not exist yet (a `diff` greenfield plan): each create step commits in its own transaction under the brief `lock_timeout` / `statement_timeout` budget, so `CREATE TABLE` is visible before its indexes build and a concurrent writer that already knows the name makes the step fail fast rather than block. The classification is `metadata-only` because the cost is bounded by that budget on a table born in the run; a `safer-idiom` decision is reclassified here and `exec_sql` is the statement as written. |
| `online-idiom` | Already the safe native form (CONCURRENTLY, NOT VALID, VALIDATE, USING INDEX). |
| `fast-default` | ADD COLUMN whose default the catalog stores, so no row is rewritten: a constant, or an expression the server proved it stores, such as `now()`. |
| `binary-coercible` | A type change PostgreSQL relabels without a rewrite (widen varchar, varchar to text, widen numeric precision, raise or remove a timestamp, timestamptz, time, or timetz precision, widen varbit, cidr to inet, timestamp to or from timestamptz in a UTC session for a column no index or foreign key reads). |
| `safer-idiom` | Native, but the submitted form blocks; `safer_sql` carries the online rewrite when one can be constructed. Never appears on an executable statement of a greenfield plan — see `metadata-only`. |
| `no-online-form` | Native, the submitted form blocks, and PostgreSQL has no online form of it on this table. A refused `drop-index` of a partitioned table's index (`refusal_cause` `parent-concurrent-index-drop`) carries it in place of `safer-idiom` or `online-idiom`, since `DROP INDEX CONCURRENTLY` refuses that index: no `safer_sql` is offered, and the plain drop runs only under the accepted blocking lock. |
| `app-breaking-rename` | A column or table rename, or (live plans only) the rename of an index that backs a primary-key, unique, or exclusion constraint, which renames the constraint — metadata-only for PostgreSQL, but running application code still referencing the old name breaks the instant it commits. The statement's disposition is `rewrite-required` with guidance `expand-contract-column`, `coordinated-table-rename`, or `coordinated-constraint-rename`; `migrate` runs a column or table rename as written only when `--force` names the table, and never forces an index rename. For a column the safe sequence is expand/contract: add the new column, dual-write and backfill, switch reads, then drop the old column as its own reviewed change. For a table, coordinate the rename with the application deploy that adopts the new name. The rename of a plain index stays `metadata-only`: ordinary SQL names tables and columns, not indexes. An offline plan (`lint`, `suggest`) has no catalog to tell which index backs a constraint, so it routes every index rename `metadata-only`; a live plan reads the catalog and classifies the constraint-backed case here. |
| `volatile-default` | ADD COLUMN whose default PostgreSQL computes for every row, rewriting the table. Proven by the server, or, with `unverified`, assumed for an expression default nothing proved. |
| `generated-stored` | Adding a stored generated column computes every row — a full rewrite. |
| `type-rewrite` | A type PostgreSQL must convert or check row by row: a type change it cannot relabel (rewrite plus reindex), a type change that moves the column's collation (every index on it rebuilt, no heap rewrite), or an added column of a domain with constraints. With `unverified`, assumed for an added column the server could not prove. |
| `relocation` | SET TABLESPACE moves the heap — a rewrite-scale copy. A partitioned parent has no heap to move, so a live plan classifies SET TABLESPACE on one as `metadata-only`, or as `tablespace-not-found` or `tablespace-create-denied` when PostgreSQL would refuse the tablespace it names; an offline plan (`lint`, `suggest`) has no catalog to tell, and keeps `relocation` as `unverified`. |
| `partition-parent-lock` | Creating a partition (`CREATE TABLE … PARTITION OF`): a brief `ACCESS EXCLUSIVE` on the parent, no scan. |
| `replica-identity` | The operation drops what a replica identity index of the table, or of a partition or inheritance child below it, is built on: the index, the constraint that owns it, or one of its columns, `INCLUDE` columns too. The index is the one `REPLICA IDENTITY USING INDEX` selects, or the primary key under `REPLICA IDENTITY DEFAULT` while a publication publishes the table's updates or deletes. The setting outlives the index, so every `UPDATE` and `DELETE` on the table fails while a publication publishes them. Refused; move the identity first (`ALTER TABLE … REPLICA IDENTITY`), then re-plan. |
| `dependent-view` | The operation retypes or drops a column that a view or materialized view reads, on the table or, without `ONLY`, on a partition or inheritance child below it whose copy of the column the change reaches: every copy for a type change, and for a drop only the copies the server drops, which leaves out a child that declares the column itself or also inherits it from a table outside the drop. PostgreSQL refuses this while the view exists, even for a type change it would relabel. Refused; `dependent_views` names the views. The text output's help names a materialized view by its kind and gives the manual path, chosen as for `dependent-policy`. `DROP COLUMN … CASCADE`, which would drop the views with the column, is refused as `cascading-drop`. |
| `dependent-policy` | The operation retypes or drops a column that a row-level security policy reads in its `USING` or `WITH CHECK` expression, wherever the policy is defined: on the table, on a partition or inheritance child the change reaches (judged as for `dependent-view`), or on another table whose policy reads the column through a subquery. PostgreSQL refuses this while the policy exists, even for a type change it would relabel. Refused; `dependent_policies` names the policies. The text output's help gives the manual path: rewrite the policies before a drop, recreate them around an in-place type change in one transaction, or move them to a new column for a type change that rewrites the table. A column that a view also reads is refused as `dependent-view` first, with `dependent_policies` still set. |
| `dependent-trigger` | The operation retypes or drops a column that a trigger's `UPDATE OF` list or `WHEN` condition names, on a table the change reaches (judged as for `dependent-view`). PostgreSQL refuses this while the trigger exists, even for a type change it would relabel; a trigger whose function reads the column does not count, and is named in `trigger_reads` instead. Refused; `dependent_triggers` names the triggers. The text output's help gives the manual path, chosen as for `dependent-policy`. A column that a view or a policy also reads is refused for those first, with `dependent_triggers` still set. |
| `dependent-rule` | The operation retypes or drops a column that a rewrite rule reads in its condition or actions, on a table the change reaches (judged as for `dependent-view`), wherever the rule is defined. PostgreSQL refuses this while the rule exists, even for a type change it would relabel. Refused; `dependent_rules` names the rules. The text output's help gives the manual path, chosen as for `dependent-policy`. A column that a view, a policy, or a trigger also depends on is refused for those first, with `dependent_rules` still set. |
| `dependent-publication` | The operation retypes or drops a column that a publication's column list or row filter for the table names, on a table the change reaches (judged as for `dependent-view`). PostgreSQL refuses this while the publication names the column. Refused; `dependent_publications` names the publications. The text output's help gives the manual path: remove the column from the publications with `ALTER PUBLICATION ... SET TABLE` first. A column that a view, a policy, or a trigger also depends on is refused for those first, with `dependent_publications` still set. |
| `dependent-generated-column` | The operation retypes or drops a column that a generated column's expression reads, on a table the change reaches. PostgreSQL refuses this while the generated column exists, even for a type change it would relabel, except that PostgreSQL 14 drops the generated column along with a dropped column. Refused; `dependent_generated_columns` names the generated columns. A column that a view, a policy, or a trigger also depends on is refused for those first, with `dependent_generated_columns` still set. |
| `partition-key` | The operation retypes or drops a column in the partition key of the table or of a partitioned table below it that the change reaches (judged as for `dependent-view`). PostgreSQL never does either. Refused; `partition_key_tables` names the partitioned tables. Judged before every other dependent, since no object can be moved aside to let the change run. |
| `not-null-without-default` | The operation adds a `NOT NULL` column that nothing fills (no default, identity, or generation expression of its own, and no `DEFAULT` on its domain) to a table that holds rows. The column is `NOT NULL` whether the statement spells it or it comes from the column's domain or an inline `PRIMARY KEY`. The rows counted are the table's and those of its partitions and inheritance children that store rows locally; a foreign table's rows are not read, since PostgreSQL does not check them. Every existing row would hold `NULL` in the new column, so PostgreSQL refuses the statement (SQLSTATE `23502`) after taking the table's exclusive lock. Refused. The text output's help gives the manual path: a constant default, which PostgreSQL stores without a rewrite, or adding the column without `NOT NULL`, backfilling it, and then setting `NOT NULL`. When the `NOT NULL` comes from the column's domain, `not_null_from_type` names the domain and the help says to add the column with its base type instead, since neither of those paths exists for it. An empty table, or a column the table already has and the statement does not drop first, is not refused. |
| `column-limit` | The operation adds a column to a table, or to one of its partitions or inheritance children, that has used all 1,600 of PostgreSQL's column numbers. A dropped column keeps its number until the table is rebuilt, so the limit can be reached with far fewer live columns. PostgreSQL refuses the add (SQLSTATE `54011`) after taking the table's exclusive lock. Refused. In a statement that adds several columns, only the adds past the last number left are refused. `column_limit` names the tables at the limit and the numbers free. The text output's help gives the remedy: copy the table at the limit into a new one (`VACUUM FULL` keeps the numbers), which for a partition means detaching it and attaching the copy, or, when the table has numbers free, add at most that many columns. |
| `tablespace-not-found` | `SET TABLESPACE` on a partitioned parent names a tablespace the server does not have. PostgreSQL refuses the statement (SQLSTATE `42704`) before it changes anything. Refused, with statement `reason` `unsupported-statement` and `class` `environmental`: the same statement runs once the tablespace exists. A live plan reads `pg_tablespace` for it; an offline plan does not, and a `SET TABLESPACE` on a table with storage is `relocation` whatever it names. |
| `tablespace-create-denied` | `SET TABLESPACE` on a partitioned parent names a tablespace, other than the database's default, that the connected role holds no `CREATE` privilege on, directly, through a role it inherits, or as a superuser. PostgreSQL refuses the statement (SQLSTATE `42501`) before it changes anything, and never asks for the privilege on the database's default tablespace, so that is never refused. Refused, with statement `reason` `insufficient-privileges` and `class` `environmental`: the same statement runs once the role holds `CREATE` on the tablespace. |
| `cascading-drop` | A `DROP COLUMN`, `DROP CONSTRAINT`, or `DROP INDEX` with `CASCADE`, which also drops whatever depends on the target, such as a view that reads the column or another table's foreign key on the constraint. Those objects are outside the statement, so the plan cannot show them. Refused; drop each dependent object as its own change, then resubmit without `CASCADE`. |
| `unsupported-operation` | The planner does not recognize the operation or knows no safe path for it. |

### Target-dependent refusal reasons (`reason`, `statements[].reason`)

This vocabulary is owned by `pkg/verdict` and is open: new values may appear without changing
the meaning of existing values. A consumer that sees an unknown reason must fail closed and
treat the statement and report as refused.

| Value | Meaning |
|---|---|
| `insufficient-privileges` | A planner-level refusal of a `SET TABLESPACE` on a partitioned parent whose decision reason is `tablespace-create-denied`: the connected role may not use the tablespace. The same token the run path's refusal verdict carries. |
| `unsupported-statement` | The planner knows no safe path for the statement (planner-level refusal; a `tablespace-not-found` decision refuses with this token too, as `environmental`), or — on a greenfield plan, where the table does not exist — the create path refuses the statement's shape, in which case `cause` names which shape (see Causes). The same token the run path's refusal verdict carries, so a dry-run report and a run receipt for the same statement match on the typed field alone. |
| `unsupported-partitioned-parent` | Target facts show that the statement cannot run safely on a partitioned parent. The report carries no partition cause: a `drop-index` statement with this reason is a drop PostgreSQL cannot run concurrently, whose plain form a `diff`-source statement carries as `exec_sql` with `execution` `blocking-index-drop`, and which `migrate --desired` runs from the pinned plan, and `migrate --alter` as submitted, under `--accept-blocking` and `--allow-destructive` (`blocking_passthrough_eligible` is true), and any other `kind` is an index build or a constraint the parent cannot take online. |
| `declarative-foreign-key` | The statement drops a live foreign key the desired file changes under the same name on a partitioned table or in a plan that also retypes a column or drops one beside an added column that may rewrite the table, which would leave writes checked against no key until the new key is added; declaring the changed key under a new name adds it first. Or it drops a live foreign key into a schema `ForeignKeySchemas` does not list, or a key from a table to itself whose referenced columns are unique only through a standalone unique index. A desired file cannot declare such a key, so the diff plans its drop whatever the file says; the plan still shows the statement so the diff is reviewable, and `migrate --alter` runs the drop. Every other foreign-key drop executes. |

On the apply path, refusal checks have deterministic precedence: table size, then partition
support, then privileges.
On the greenfield create path, a decidable shape refusal takes precedence over the table-absence
and privilege checks because it needs no connection.

### Backends (`backend`)

| Value | Meaning |
|---|---|
| `native` | Direct PostgreSQL DDL (the safer sequence when one exists). |
| `copy-and-swap` | Shadow-table copy with checksum-gated cutover. |

### Execution contracts (`execution`, `safer_sql_execution`)

| Value | Meaning |
|---|---|
| `autocommit-each-step` | The steps run one at a time, in order, each in its own implicit transaction — never inside an enclosing transaction block. The CONCURRENTLY forms refuse an enclosing block outright, and a multi-step sequence inside one block holds every earlier step's locks across the steps designed to avoid them. A failed step leaves partial state the runner must detect and recover before retrying (a failed CONCURRENTLY build leaves an invalid index, `pg_index.indisvalid = false`). |
| `partitioned-index-build` | The one step is a `CREATE INDEX` on a partitioned table, and the executor runs it as the partition-aware index build, never as the statement: the parent's index is created with `ONLY`, each partition's index is built concurrently and attached, and the parent's index turns valid with the last attach. The partitions are listed when the build runs, not when the plan is made, so they are not in `exec_sql`. The statement must not be run as written, which would build every partition's index under a lock that blocks writes to the whole tree. A failed or interrupted run leaves an invalid parent index and the partition indexes built so far; running the same statement again resumes from them. |
| `partitioned-foreign-key-build` | The one step is an `ALTER TABLE ... ADD FOREIGN KEY` on a partitioned table on PostgreSQL 14–17, and the executor runs it as the partitioned foreign key build, never as the statement: each partition is given the foreign key `NOT VALID` and validated while writes continue, then the parent's `ADD FOREIGN KEY` adopts every partition's in one brief transaction that validates nothing and holds `ACCESS EXCLUSIVE` on the referenced table. The partitions are listed when the build runs, not when the plan is made, so they are not in `exec_sql`. The statement must not be run as written, which would validate every partition while it blocks writes to the whole tree. A failed or interrupted run leaves the partition foreign keys finished so far; running the same statement again resumes from them. A `migrate --dry-run` plan carries it for a submitted statement, and a `diff` plan for a foreign key a desired file adds, whose `exec_sql` is the planned `add-foreign-key` statement, its referenced table qualified with the target schema; on PostgreSQL 18 the same statement plans as `autocommit-each-step` (`NOT VALID`, then `VALIDATE`). |
| `blocking-index-drop` | Only on a refused `drop-index` statement whose table is partitioned: the one step is the plain `DROP INDEX` of the parent's index, which PostgreSQL cannot drop concurrently (`DROP INDEX CONCURRENTLY` fails with SQLSTATE `0A000`). It takes `ACCESS EXCLUSIVE` on the parent, every partition, and every partition's index for as long as it runs, so the statement stays `refuse` and the report's disposition with it. `migrate --desired` runs it only when the run pins this plan's fingerprint and names the table in `--allow-destructive` and `--accept-blocking`, with an explicit `--statement-timeout` longer than `--lock-timeout`: in one engine-owned transaction it requests the parent's lock under `lock_timeout`, reads the index again (still the parent's partitioned index, with the `drops` definition), drops it under `statement_timeout`, and reads back that the parent's index and every attached partition index are gone before it commits. It is never run `CONCURRENTLY` and never falls back to another form. A consumer that runs statements itself must not run it as an online step. |
| `unfinished-partitioned-index-drop` | On a `diff`-source `drop-index` statement whose table is partitioned and whose index the diff read as invalid: an unfinished partitioned index build's leftover, which PostgreSQL clones onto every partition created later as a valid index, and which the desired file no longer declares. Also on the one statement of an `alter`-source plan (`migrate --alter --dry-run`) that is the plain `DROP INDEX` of a partitioned table's index the dry run read as invalid, with `report.table` the partitioned table; that statement has no `kind` and no `drops`, since the run reads the definition just before it drops, and the dry run reports it only under `--allow-destructive` naming the table, ending in the `destructive-change` refusal verdict without it. The one step is the plain `DROP INDEX` of the parent's index, and the statement's disposition is `execute`; it is still `destructive`, since the drop also removes every partition index attached under the leftover, and `migrate --desired` runs it only when the run pins this plan's fingerprint and names the table in `--allow-destructive`, `migrate --alter` only when `--allow-destructive` names the table. The executor runs it as the proven drop, never as the statement, dropping nothing until it has proven no build of the index is still running ([how](partitioned-index-build-design.md#rolling-back-an-unfinished-build)). A consumer that runs statements itself must hand it back to pg-sprite rather than run it, since the statement as written skips the proof that no build is still running. Its run ends `executed`, exit 0, with `blocking_passthrough` false; a refused `blocking-index-drop` that a run accepts ends `executed-without-online-safety`, exit 3. A drop of a valid partitioned index, of an invalid one the plan replaces, and of an invalid one the desired file redefines under the same name stays `blocking-index-drop`. |
| `partitioned-key-build` | The one step is an `ALTER TABLE ... ADD PRIMARY KEY` or `ADD UNIQUE` on a partitioned table, and the executor runs it as the partitioned key build, never as the statement: each partition's unique index is built concurrently and given the constraint with `ADD CONSTRAINT ... USING INDEX`, then the parent's `ADD CONSTRAINT` adopts every partition's constraint in one brief transaction that builds nothing. The partitions are listed when the build runs, not when the plan is made, so they are not in `exec_sql`. The statement must not be run as written, which would build every partition's index under `ACCESS EXCLUSIVE` on the whole tree. A failed or interrupted run leaves the partition constraints finished so far; running the same statement again resumes from them. A `migrate --dry-run` plan carries it, and so does a `diff` plan for a key a desired file adds whose shape the build accepts; a desired key the build cannot carry, such as a `DEFERRABLE` one, is refused with `unsupported-partitioned-parent`. |
| `online-attach` | The one step is an `ALTER TABLE ... ATTACH PARTITION ... FOR VALUES` or `... DEFAULT`, and the executor runs it as the online attach, never as the statement: under the parent's advisory lock the new table is given a validated `CHECK` that implies the bound (for `DEFAULT`, that it holds no row of any other partition's bound), the parent's `CHECK`s and `NOT NULL`s, its indexes built concurrently and its keys, and its enforced foreign keys validated, all while writes go on; the parent's `DEFAULT` partition, if any, is given a validated `CHECK` that excludes the bound, though unless `--accept-default-write-window` names the parent, `migrate` refuses a parent with a `DEFAULT` partition before that step, and so does its dry run, which then prints the refusal instead of this plan, and with it the statement carries `accepts_default_write_window`; then the `ATTACH` runs as a catalog-only change and drops both proof `CHECK`s in its transaction. The statement must not be run as written, which scans the new table and the `DEFAULT` partition and builds the parent's indexes under `ACCESS EXCLUSIVE`. A failed or interrupted run leaves what earlier steps gave the new table; running the same statement again resumes from it. Only in a `migrate --dry-run` plan; `diff` never produces an attach |
| `online-create-partition` | The one step is a `CREATE TABLE ... PARTITION OF ... FOR VALUES` or `... DEFAULT`, and the executor runs it as the online create of a partition, never as the statement: under the parent's advisory lock the table is created standalone with `LIKE` the parent (its columns, defaults, generation expressions, storage, compression, and `CHECK`s), which does not lock the parent against reads or writes, and is then attached by the online attach (`online-attach`) with the statement's own bound. The report's `table` is the partitioned parent. The statement must not be run as written, which takes `ACCESS EXCLUSIVE` on the parent. A failed or interrupted run leaves the table and what the attach finished on it; running the same statement again resumes from it, and a table of that name that holds rows, or is a partitioned table, is refused. Its `exec_sql` is the one statement as submitted. Unlike `online-attach`'s dry run, this plan reads nothing the attach decides under its lock, such as a `DEFAULT` partition, and none of the run's privilege and connection checks; the run refuses those ([limitations](limitations.md) lists them). In a `migrate --dry-run` plan, and on each `create-partition` statement of a `diff` or `migrate --desired --dry-run` plan for a desired partitions file, which refuses a parent with a `DEFAULT` partition at planning instead |
| `partitioned-retype` | The one step is an `ALTER TABLE` on a partitioned table whose every subcommand is an `ALTER COLUMN TYPE` PostgreSQL relabels in place on a plain table, retyping columns that plain or unique partitioned indexes read, and the executor runs it as the online partitioned retype, never as the statement: under the table's advisory lock it builds a copy of each partition's index that reads a retyped column with `CREATE INDEX CONCURRENTLY` while writes continue, then, in one brief transaction under `ACCESS EXCLUSIVE` on the tree that builds no index, retypes the columns and attaches the copies in place of the partitioned indexes under their names. The statement carries the `native` route and backend, since no shadow table is built, while its decisions keep the `copy-and-swap` route the planner classified the change with. The statement must not be run as written, which rebuilds every partition's index under `ACCESS EXCLUSIVE` on the whole tree. A run that stops before its swap commits, including on an index shape that appears while the copies build, changes nothing but the copies it built, and running the same statement again reuses them. When the swap's `COMMIT` does not return success (`commit-outcome-unknown`) or the table's lock is lost, the run's failed verdict says the outcome is unknown: inspect the column's type and the indexes of the table and its partitions before running the statement again. Its `exec_sql` is the one statement as submitted. The plan itself reads none of the run's checks: the table and privilege preflight, the connection the index builds dial, and the shapes of the partitions' indexes, which the run refuses with cause `partitioned-index-rebuild` and nothing built when it cannot carry one, such as a partition's index with its own storage parameters. `migrate --dry-run` and a `migrate --desired` dry run read those shapes from the live catalog as the run does before it builds, and end in the run's refusal instead of the plan; `diff` does not. A `migrate --dry-run` plan carries it, and a `diff` plan, and so a `migrate --desired` dry run, carries it for a desired file whose retype the online retype takes; `pg-sprite diff --sql` comments it out, since run as written it takes the tree-wide lock |

### Dispositions (`disposition`)

| Value | Meaning |
|---|---|
| `execute` | The engine would run it now — natively, or through the copy-and-swap backend when that is the statement's `backend`. The disposition is decided from the statement and the table's shape as planned; it does not run the copy-and-swap preflight (free disk, logical decoding, triggers, dependent views, publication membership), which execution reads before any statement of the plan runs and which can refuse the whole plan with `copy-and-swap-refused` and nothing executed. (A `migrate --alter` dry run runs that preflight under its own copy-and-swap flags and ends in the refusal instead of a report; see the top of this page.) Nor does a `diff` report say whether a run will open the route: copy-and-swap is in preview, and a run without `--copy-and-swap` (`CopySwapOptions.Enabled`) refuses the plan the same way with cause `copy-and-swap-not-enabled`. A `migrate` dry run takes `--copy-and-swap` as its run does and, without it, ends in that refusal instead of a report, so a report it prints with this disposition is one whose run opens the route. |
| `rewrite-required` | Native but not executable as submitted — it blocks the table, or it is a rename that breaks every running application instance still using the old name — and no safer sequence could be constructed; `guidance` names the manual path. `migrate` runs it as written only when `--force` names the table. |
| `unavailable` | Routed to copy-and-swap for an operation the engine does not carry yet; nothing executes. |
| `refuse` | The planner refused the statement; no backend is assigned. |

### Guidance (`guidance`, rewrite-required statements only)

The typed manual path for a statement the engine refuses to rewrite. The vocabulary is
owned by the [suggest report](suggest-report.md#guidance-guidance), which documents each
code's full manual path; this contract embeds it, so a new guidance code bumps this
`format_version` too.

| Value | Meaning |
|---|---|
| `split-statement` | Split the multi-operation statement into one operation per statement, then plan again. |
| `add-column-then-constraint` | Add the plain column first, then build the inline constraint as a separate, named ADD CONSTRAINT with its online pattern. |
| `pre-add-validated-check` | Pre-add a validated CHECK matching the partition bound on the child, and one excluding it on the `DEFAULT` partition, and build the parent's indexes on the child concurrently (a unique one backing its constraint through `USING INDEX`); attach, then drop the CHECKs. |
| `not-null-scaffold` | Prove the invariant with a NOT VALID CHECK plus online VALIDATE, then flip NOT NULL. |
| `name-constraint-then-validate` | Name the constraint, add it NOT VALID, then VALIDATE it online. |
| `unique-index-then-constraint` | Build the unique index with CREATE UNIQUE INDEX CONCURRENTLY, then attach it with ADD CONSTRAINT … USING INDEX. |
| `expand-contract-column` | Add the new column, dual-write and backfill it, switch reads, then drop the old column as its own change — instead of renaming the column under running application code. |
| `coordinated-table-rename` | Coordinate the table rename with the application deploy that adopts the new name, then run it with `--force` naming the table. |
| `coordinated-constraint-rename` | The renamed index backs a constraint, which the rename renames: coordinate the rename with the application deploy that stops naming the old constraint (`ON CONFLICT ON CONSTRAINT`, error handling). |
| `alter-column-type-in-place` | Never on a report statement: a `migrate` refusal verdict with reason `destructive-change` carries it when one ALTER TABLE drops a column and adds it back under the same name. Change the column in place with ALTER COLUMN ... TYPE ... USING ..., which keeps its values. |
| `add-integer-primary-key` | Never on a report statement: a `migrate` refusal verdict with reason `copy-and-swap-refused` and cause `copy-and-swap-pk-unsupported` carries it when the table has no primary key. Add a single-column integer primary key online, as [primary-keys.md](primary-keys.md#add-a-primary-key-online) shows, then run the change again, which checks the table's other shape facts, such as its replica identity and foreign keys. |

### Causes (`cause`, greenfield create-shape refusals only)

The create path's typed reason for refusing a statement by shape on a plan whose table does
not exist. The vocabulary is owned by `pkg/executor` (`executor.CreateShapeCauses()`) and
documented in full in the [execution model](execution-model.md#create-shape-causes); this
contract embeds it, so a new cause bumps this `format_version` too. A renderer prints the
cause's description instead of recomputing the shape check; `migrate.RunDesired`'s refusal
detail and the text diff both read this field.

| Value | Meaning |
|---|---|
| `partition-of` | Attaching a partition locks a parent the absence proof does not cover. |
| `inherits` | `INHERITS` binds to an existing parent the absence proof does not cover. |
| `like` | `LIKE` reads an existing source table the absence proof does not cover. |
| `of-type` | `OF` binds to an existing composite type the absence proof does not cover. |
| `if-not-exists` | A name-only no-op cannot prove the existing relation has the requested shape or is valid. |
| `concurrently` | A table born this run needs no concurrent index build. |
| `duplicate-name` | The desired set claims the same relation name twice. |
| `multiple-operations` | The statement and operation parse boundaries disagree about the operation count. |
| `unsupported-kind` | The statement is not a create kind the create path can run. |
| `published-without-key` | The table declares no primary key while a publication publishes the updates or deletes of every new table in its schema, so every `UPDATE` and `DELETE` on it would fail. |

`concurrently`, `multiple-operations`, and `unsupported-kind` re-verify preconditions
`statement.ParseDesired` enforces before a report exists — a desired file that passed
admission cannot produce them. They are published so the vocabulary is closed, not because a
consumer should branch on them; one appearing in a report means the desired schema bypassed
admission.

### Classes (`class`, `statements[].class`)

This vocabulary is owned by `pkg/verdict` and closed: a new class is a contract change that
bumps `format_version`. [docs/refusal-classes.md](refusal-classes.md) is the authoritative
statement of each class and its consumer action; this table is a copy of its rows.

| Value | Meaning |
|---|---|
| `capability-boundary` | The engine cannot do this yet, or has no implemented safe route. Wait for the capability or escalate. |
| `no-online-safety-problem` | There is nothing for an online schema-change engine to make safe; another tool class owns the work, or the operator runs it directly. Hand the statement to the named `owner`. |
| `by-design` | pg-sprite permanently refuses this form — PostgreSQL offers no online mechanism in any supported version, or a safer idiom exists and the verdict names it. Use the safer idiom; for a single-relation plain `DROP INDEX` (not `CASCADE`), `REINDEX INDEX`, or `REINDEX TABLE`, `migrate --accept-blocking SCHEMA.TABLE` runs the blocking form under bounded budgets and exits 3; otherwise run it outside pg-sprite in a maintenance window. |
| `environmental` | The change is supportable, but not here, now, or as this role: a size policy, exhausted budget, privilege, server version, stale plan, or catalog collision stopped it. Retry, provision, upgrade, re-plan, or escalate. |
| `invariant-violation` | pg-sprite refused because its own input or state is incoherent — a report this build cannot have produced. Report it with the verdict; do not retry, wait, or route elsewhere. |
| `project-rule` | A rule the caller turned on for its project refused the work, such as `--refuse-foreign-keys`. Change the schema to follow the rule, or turn the rule off for this run. |

### Owners (`owner`, `statements[].owner`)

This vocabulary is owned by `pkg/verdict` and closed: a new owner is a contract change that
bumps `format_version`. Present exactly when `class` is `no-online-safety-problem`.

| Value | Meaning |
|---|---|
| `data-change-runner` | Data changes and backfills owned by the application's data change runner (the tool that runs its versioned SQL or ORM changes). |
| `declarative-front-door` | Catalog bootstrap and convergence from a desired `CREATE TABLE`; `CREATE TABLE` keeps its pointer to `diff`. |
| `direct-operator` | Nobody else's tool: the statement has no online-safety problem, so whoever operates the table runs it directly, through whatever review the object warrants. |
| `provisioning` | Access control and replication provisioning — grants, roles, row-level-security policies, publications, subscriptions — owned by infrastructure-as-code. |

### Kinds (`kind`, diff source only)

| Value | Meaning |
|---|---|
| `create-table` | Creates the table (missing-table plans only). |
| `drop-index` | Drops an index. One that carries `replaced_by` drops a changed index the plan replaces, or a unique index a unique constraint of the same name replaces, after the replacement is built. |
| `drop-constraint` | Drops a table constraint other than a foreign key. One that carries `replaced_by` drops a unique constraint a unique index of the same name replaces, after the index is built. |
| `drop-foreign-key` | Drops a foreign-key constraint. Destructive; it runs under the brief lock budget and takes `ACCESS EXCLUSIVE` on both the table and the referenced table. A key the file moves to a new name is dropped after the new key is added and validated. A key changed under the same name is dropped by the `add-foreign-key` statement that adds its new definition `NOT VALID`. The drop of a key a desired file cannot declare, or of one changed under the same name on a partitioned table or in a plan that also retypes a column or drops one beside an added column that may rewrite the table, is refused (`declarative-foreign-key`). |
| `drop-column` | Drops a column. |
| `add-column` | Adds a column. |
| `alter-type` | Changes a column's type. |
| `set-generated-expression` | Replaces a stored generated column's expression. Always refused for execution (`unsupported-statement`): it recomputes every row under an exclusive lock, and no online path exists. The statement needs PostgreSQL 17 or later. |
| `set-default` | Sets or replaces a column default. |
| `drop-default` | Drops a column default. |
| `set-identity` | Switches an identity column between `GENERATED ALWAYS` and `GENERATED BY DEFAULT` (`ALTER COLUMN ... SET GENERATED`), a catalog-only change under a brief `ACCESS EXCLUSIVE` lock. Not destructive. |
| `set-not-null` | Adds the NOT NULL attribute. |
| `drop-not-null` | Removes the NOT NULL attribute. |
| `add-constraint` | Adds a table constraint other than a foreign key. |
| `add-foreign-key` | Adds a foreign-key constraint. Runs as `ADD CONSTRAINT ... NOT VALID`, then `VALIDATE CONSTRAINT`, which checks the existing rows while reads and writes continue. |
| `validate-constraint` | Validates a live check constraint left `NOT VALID` whose definition otherwise matches the desired one, the state an interrupted online add leaves behind. Not destructive. |
| `validate-foreign-key` | Validates a live foreign key left `NOT VALID` whose definition otherwise matches the desired one. Runs as written; the scan takes `SHARE UPDATE EXCLUSIVE`, so reads and writes continue. |
| `create-index` | Creates an index. A changed index the plan replaces is built under its temporary name, `<name>_new`. |
| `rename-index` | Renames an index (`ALTER INDEX ... RENAME TO`): a replacement index from its temporary name to the name of the index or unique constraint it replaced, after the old one is dropped, or a live index the desired table declares under another name with an otherwise identical definition. Not destructive. Execution reads the index again under the table's lock and refuses with `renamed-index-drift`, renaming nothing, if it is invalid, backs a constraint, or no longer has the definition the plan carried. |
| `add-enum-value` | Adds a label to an enum type (`ALTER TYPE ... ADD VALUE`), placed `BEFORE` the next label the type already carries when the file lists it ahead of one. A desired enum type file plans it for a type the schema holds. Not destructive. |
| `create-enum-type` | Creates an enum type with the file's labels in their declared order (`CREATE TYPE ... AS ENUM`). A desired enum type file plans exactly this one statement for a type the schema lacks. Not destructive. |
| `create-extension` | Installs an extension (`CREATE EXTENSION ... SCHEMA ...`, with `VERSION` when the file declares one). A desired extension file plans exactly this one statement for an extension the database lacks; an installed extension in another schema or at another version than the file declares is refused, since a plan never moves or updates one. Not destructive. |
| `create-partition` | Creates a partition of the live partitioned table (`CREATE TABLE ... PARTITION OF ... FOR VALUES`, schema-qualified). A desired partitions file plans one for each declared partition the parent lacks, in file order, with the `online-create-partition` execution, so it runs as the online create of a partition and never as written. The report's `table` is the parent. Not destructive. |
| `create-sequence` | Creates a sequence with every parameter spelled out (`CREATE SEQUENCE ... AS ... INCREMENT BY ... MINVALUE ... MAXVALUE ... START WITH ... CACHE ...`). A desired sequence file plans exactly this one statement for a sequence the schema lacks; a live sequence whose parameters differ from the file is refused, since a plan never alters one. Not destructive. |

### Advisory kinds (`advisories[].kind`)

The two invalid-index kinds describe an invalid index on a plain table — a concurrent
build that did not finish, abandoned or still running — which the diff never drops: a
`DROP INDEX` by name cannot tell the two apart ([OC-2, LK-5](invariants.md)). A partitioned
parent's invalid index means unattached partition indexes, not an unfinished build, and is
never advised. `enum-label-kept` describes an enum label the plan of a desired enum type
file leaves on the type. The two partition kinds describe a live partition the plan of a
desired partitions file leaves alone: the plan never drops, detaches, or re-bounds a
partition, so a partition manager that adds partitions or moves a catch-all at runtime
leaves a plan with nothing to run. `row-type-change` describes what a planned column change does to
the application's prepared statements on the table, and is the one kind an `alter`-source
plan carries: one per operation of the submitted statement that adds, drops, retypes, or
renames a column (by its new name), in statement order, including a copy-and-swap retype and a statement whose safer
form cannot be built. A consumer that meets a kind it does not recognize must surface it,
never discard it.

| Value | Meaning |
|---|---|
| `invalid-index-rebuild` | The desired schema names the index (same or redefined definition), so the plan carries its `create-index`. That create cannot run as-is against the occupied name; the plan completes only through the proven-removal path — `executor.RebuildAbandonedIndex` or the [invalid-index runbook](invalid-index-recovery.md) — which drops the entry after proving it abandoned. |
| `invalid-index-undeclared` | The desired schema does not name the index. The diff plans no drop for it, so no statement touches it: an empty plan is not evidence the table is clean. Clear an abandoned entry per the [runbook](invalid-index-recovery.md), or wait for a build still running to finish. |
| `enum-label-kept` | The live enum type carries a label the desired file no longer lists, with no new label in its place. PostgreSQL cannot drop an enum label, so the label stays on the type, no statement touches it, and rows can still hold it: an empty plan with this advisory is a type that carries more than the file lists. A file that reverts a label addition plans this way. Stop writing the label from the code that does. A file that lists a new label in the dropped one's place is refused instead (`enum-value-removed`), since that may be a rename an added label would not perform. |
| `partition-undeclared` | The live parent has a partition the desired partitions file does not declare, such as a monthly a partition manager added. The plan never drops or detaches a partition, so it stays and no statement touches it. `partition` names it (schema-qualified when it lives outside the report's schema) and `bound` carries its live bound. |
| `partition-bound-differs` | The live parent has a partition of a name the file declares, with another bound, such as a catch-all a partition manager moved. The plan never re-bounds a partition, so the live bound stays and no statement touches it. `bound` is the live bound and `desired_bound` the declared one, both as the server prints them. |
| `row-type-change` | The plan adds, drops, or retypes the column, or, on an `alter`-source plan, renames a column to it, which changes the table's row type; `change` says which. PostgreSQL re-analyzes a prepared statement after the change and refuses to run one whose result type changed, with SQLSTATE `0A000` (`cached plan must not change result type`), until the session prepares it again. A copy-and-swap retype counts too, since the swap points the name at the new table and the statement is analyzed again against it. A change a `diff` plan refuses runs nothing and gets no advisory; an `alter`-source plan advises whatever its disposition, so a refused `RENAME COLUMN` (`app-breaking-rename`) still names the column. The plan, its disposition, and the exit code are unchanged ([what the application sees](cli.md#what-the-application-sees-after-a-column-change)). |

### Column changes (`advisories[].change`)

A closed set, like the kinds: it changes only with a `format_version` bump.

| Value | Meaning |
|---|---|
| `add` | The plan adds the column. A statement prepared before the change that returns the whole row (`SELECT *`, `RETURNING *`) fails with `0A000` until the session prepares it again; listing the columns avoids it. |
| `drop` | The plan drops the column. A statement that returns the whole row fails with `0A000` until prepared again, and one that names the column anywhere fails with `42703` (undefined column) even when prepared again. Deploy application code that stops naming the column before the plan runs. |
| `retype` | The plan retypes the column, in place or by copy-and-swap. A statement whose result includes the column, by name, in an expression, or through `*`, fails with `0A000` until prepared again; listing the columns does not avoid it. |
| `rename` | A submitted `RENAME COLUMN` gives the column this name; `column` is the new name and `previous_column` the old one. A statement that returns the whole row fails with `0A000` until prepared again, and one that names the old name fails with `42703` even when prepared again. Run with `--force`, the rename breaks every application instance still using the old name the moment it commits, so prefer adding the new column and dropping the old one as separate steps, as its `app-breaking-rename` refusal says. Only an `alter`-source plan carries it: a desired file cannot express a rename, so a `diff` plan drops the old column (`drop`) and adds the new one (`add`). |

## Fingerprint

`fingerprint` is the plan's stable identity: `sha256:` plus the hex digest over what would
execute. It exists for one consumer protocol: an approver pins it when the plan is
reviewed, and an executor recomputes it at apply time and refuses on mismatch — that is how
"the plan a reviewer approves is the plan that executes" survives storage and forwarding.
The engine computes and reports the fingerprint on every plan; enforcing the pin at apply
time is the consumer's side of the contract. A desired-state dry run that marks the resume
of a stopped run ([`resumes`](#statement-fields)) reports the derived plan's fingerprint,
which the run recomputes and pins, and refuses to report a resume whose marking would make
the statements hash to anything else, so the digest a consumer recomputes from the
statements it received is the reported one.

The serialization is exact and pinned by test: for each statement in plan order, hash the
canonical `sql`, `route`, `backend`, and `disposition`, then each `exec_sql` entry, then — only
for a statement whose `execution` is `partitioned-index-build`, `partitioned-key-build`,
`partitioned-foreign-key-build`, `online-attach`, `online-create-partition`, `partitioned-retype`, `blocking-index-drop`, or `unfinished-partitioned-index-drop` — that `execution` value. Every field is
followed by a unit separator (`0x1F`), and each statement closes with a record separator
(`0x1E`). The `execution` is hashed for those eight values because their `exec_sql` is the
statement as written: each flow's statement run literally (a `CREATE INDEX CONCURRENTLY` or an
`ALTER TABLE ... ADD PRIMARY KEY` on a plain table, an `ALTER TABLE ... ADD FOREIGN KEY` that
validates every partition under the tree's lock, an `ATTACH PARTITION` that scans the new table
under `ACCESS EXCLUSIVE`, a `CREATE TABLE ... PARTITION OF` that locks the parent `ACCESS EXCLUSIVE`, an `ALTER COLUMN TYPE` that rebuilds every partition's index under the tree's lock) is a different plan, and
a reviewed drop of a partitioned table's index pins the form it runs as, the blocking drop a
run that accepts it executes or the proven drop of an unfinished build's leftover, so the plan
cannot switch drop forms unnoticed; a statement with any other
`execution` hashes as it did before. Explanatory fields (`decisions`, `kind`, `destructive`, `reason`, `cause`,
`guidance`, and the report-level `advisories`) are excluded: a reworded reason does not
change identity, but a rerouted, resequenced, or rewritten plan does. An empty plan has a
defined identity (the digest of no input) — with or without advisories, since nothing in
an advisory executes.

When the report carries `extension_schemas`, a group separator (`0x1D`) follows the last
statement, then each schema in order, each followed by a unit separator. A plan without
them hashes exactly as before. A table that does not exist yet is created from the desired
file's own statements, whose unqualified type and function names resolve through those
schemas at apply time, so the same SQL resolved against other schemas is a different plan.

A statement that carries `drops` adds a file separator (`0x1C`) after its `exec_sql`, then
the dropped object's `kind`, `name`, and `definition`, each followed by a unit separator,
then each of its `dependents` in order, each followed by a unit separator, before its record
separator. A drop with no dependents adds nothing for them. The same SQL that drops a different live object, such as an
index of the same name with another definition, is a different plan.

For a table that does not exist yet, `exec_sql` is the plain canonical build that the
greenfield create path runs. It never substitutes `CONCURRENTLY` for an index on a table
born in that run, and the fingerprint therefore commits to the plain build.

Upgrade caveat: earlier `format_version` 2 reports disclosed the planner's online rewrite
(`CREATE INDEX CONCURRENTLY …`) as the greenfield `exec_sql` — a form the create path
refuses and never ran. Correcting the disclosure changed the greenfield fingerprint's
*value* without changing its *definition* (the serialization above is unchanged, so the
version is not bumped): the fingerprint now commits to what actually runs. A consumer
holding a greenfield fingerprint from an earlier report gets one
`plan-fingerprint-mismatch` on its next apply; re-plan and pin the new value. Fingerprints
for tables that already exist are unaffected.

This is a **plan identity, not a schema fingerprint**. The engine's schema-state comparisons
only ever compare server-decompiled output against server-decompiled output (see
`pkg/statement`); the plan fingerprint never participates in them.

## Examples

All three examples are generated by the real classify-and-route pipeline and pinned by a test
in `pkg/plan` — if the code drifts from this page, CI fails.

### `source: alter` — `migrate --dry-run --json`

`ALTER TABLE app.orders DROP COLUMN legacy_status` against a live table:

```json
{
  "format_version": 65,
  "source": "alter",
  "schema": "app",
  "table": "orders",
  "server_version": "16.4",
  "table_exists": true,
  "disposition": "execute",
  "fingerprint": "sha256:acca39fb0630089005cb0ce6519406b1c1cfa8e122aeef044f5502a6b16accbc",
  "statements": [
    {
      "sql": "ALTER TABLE app.orders DROP legacy_status",
      "destructive": true,
      "route": "native",
      "backend": "native",
      "disposition": "execute",
      "decisions": [
        {
          "operation": "DROP COLUMN legacy_status",
          "destructive": true,
          "route": "native",
          "reason": "metadata-only",
          "proven_catalog_only": true
        }
      ],
      "exec_sql": [
        "ALTER TABLE app.orders DROP legacy_status"
      ],
      "execution": "autocommit-each-step"
    }
  ],
  "advisories": [
    {
      "kind": "row-type-change",
      "column": "legacy_status",
      "change": "drop"
    }
  ]
}
```

The dropped column carries a `row-type-change` advisory, which the fingerprint does not
cover. Note the canonical rendering: the deparser spells `DROP legacy_status` (the grammar treats
`COLUMN` as optional noise). `table_exists: true` records that the dry run introspected the
live table; had it been missing, the report would carry `false` and the dry run would exit
with the refusal code.

### `source: diff` — `diff --json`

A desired state that drops an index and adds a column with a constant default:

```json
{
  "format_version": 65,
  "source": "diff",
  "schema": "app",
  "table": "orders",
  "server_version": "16.4",
  "table_exists": true,
  "disposition": "execute",
  "fingerprint": "sha256:cb7ec645948ff1d239ba4ce3f0e051e4e2bcebec799fdd6f8401399d4a246f53",
  "statements": [
    {
      "sql": "DROP INDEX app.orders_legacy_idx",
      "kind": "drop-index",
      "destructive": true,
      "route": "native",
      "backend": "native",
      "disposition": "execute",
      "decisions": [
        {
          "operation": "DROP INDEX app.orders_legacy_idx",
          "destructive": true,
          "route": "native",
          "reason": "safer-idiom",
          "safer_sql": [
            "DROP INDEX CONCURRENTLY app.orders_legacy_idx"
          ],
          "safer_sql_execution": "autocommit-each-step"
        }
      ],
      "exec_sql": [
        "DROP INDEX CONCURRENTLY app.orders_legacy_idx"
      ],
      "execution": "autocommit-each-step"
    },
    {
      "sql": "ALTER TABLE app.orders ADD COLUMN region text DEFAULT 'emea'",
      "kind": "add-column",
      "destructive": false,
      "route": "native",
      "backend": "native",
      "disposition": "execute",
      "decisions": [
        {
          "operation": "ADD COLUMN region",
          "destructive": false,
          "route": "native",
          "reason": "fast-default",
          "proven_catalog_only": true
        }
      ],
      "exec_sql": [
        "ALTER TABLE app.orders ADD COLUMN region text DEFAULT 'emea'"
      ],
      "execution": "autocommit-each-step"
    }
  ],
  "advisories": [
    {
      "kind": "row-type-change",
      "column": "region",
      "change": "add"
    }
  ]
}
```

Note `kind` on each statement (diff source only), the blocking `DROP INDEX` replaced by its
CONCURRENTLY form in `exec_sql`, `table_exists: true`, and the `row-type-change` advisory
for the added column (`change: add`), which the fingerprint does not cover.

### `source: diff`, greenfield — `diff --json` with a create-shape refusal

A desired state for a table that does not exist yet, whose `CREATE TABLE` carries
`IF NOT EXISTS`:

```json
{
  "format_version": 65,
  "source": "diff",
  "schema": "app",
  "table": "gadgets",
  "server_version": "16.4",
  "table_exists": false,
  "disposition": "refuse",
  "reason": "unsupported-statement",
  "class": "by-design",
  "fingerprint": "sha256:342c51305b0be702f1fdcb879a7e43f81748639011b8e6782538dea1c5a2e8e6",
  "statements": [
    {
      "sql": "CREATE TABLE IF NOT EXISTS app.gadgets (id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, name text NOT NULL)",
      "kind": "create-table",
      "destructive": false,
      "route": "native",
      "disposition": "refuse",
      "reason": "unsupported-statement",
      "class": "by-design",
      "blocking_passthrough_eligible": false,
      "cause": "if-not-exists",
      "decisions": [
        {
          "operation": "CREATE TABLE",
          "destructive": false,
          "route": "native",
          "reason": "metadata-only"
        }
      ]
    },
    {
      "sql": "CREATE INDEX gadgets_name_idx ON app.gadgets USING btree (name)",
      "kind": "create-index",
      "destructive": false,
      "route": "native",
      "backend": "native",
      "disposition": "execute",
      "decisions": [
        {
          "operation": "CREATE INDEX gadgets_name_idx",
          "destructive": false,
          "route": "native",
          "reason": "metadata-only"
        }
      ],
      "exec_sql": [
        "CREATE INDEX gadgets_name_idx ON app.gadgets USING btree (name)"
      ],
      "execution": "autocommit-each-step"
    }
  ]
}
```

Note `table_exists: false`, the refused `CREATE TABLE` carrying `reason` and `cause` with its
`backend` and `exec_sql` withdrawn, and the admitted `CREATE INDEX` disclosing the plain build
the create path would run. The report-level `disposition` is `refuse`: one refused statement
refuses the plan, and nothing runs until the desired file drops `IF NOT EXISTS`.
