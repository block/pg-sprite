// Package planner classifies schema-change statements: for each operation
// it decides whether PostgreSQL can run it online natively (possibly via a
// safer idiom it suggests), whether it needs the engine's copy-and-swap
// path, or whether it is refused. The mapping is the "Needs copy-and-swap?"
// column of docs/postgres-online-ddl-reference.md, applied conservatively:
// anything the planner cannot prove safe routes to copy-and-swap or refuse.
// Classification predicts; executors keep their own protections regardless.
//
// In MySQL terms, the planner is PostgreSQL's missing ALGORITHM= / LOCK=
// declaration: MySQL lets authors assert the cost bracket
// (INSTANT/INPLACE/COPY) and the lock impact (NONE/SHARED/EXCLUSIVE) and
// fails closed; PostgreSQL has no such clause, so the planner proves both
// dimensions before execution and routes to the safest sequence that exists.
//
// The rules assume PostgreSQL 14, the oldest major the test matrix runs;
// every rule holds unconditionally across the supported range (14–18).
// Rules that were version-dependent below that floor — fast default
// (PG 11+), SET NOT NULL proven by a validated CHECK (PG 12+), DETACH
// PARTITION CONCURRENTLY (PG 14+) — carry no version annotation because
// the floor makes them unconditional. A rule that varies within the
// supported range must carry an explicit version fact before it lands.
package planner

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// RulesPostgresVersions is the inclusive PostgreSQL major-version range
// the classification rules are derived for (see the package comment and
// docs/postgresql-version-support.md). Offline consumers such as the
// linter stamp it into their reports so a stored result names the
// assumptions behind it.
const RulesPostgresVersions = "14-18"

// Route is where an operation is sent.
type Route string

// The three routes.
const (
	// RouteNative: PostgreSQL runs it online natively — directly or via
	// the safer idiom in Decision.SaferSQL.
	RouteNative Route = "native"
	// RouteCopyAndSwap: needs a table rewrite; only the engine's shadow
	// copy + cutover can do it online.
	RouteCopyAndSwap Route = "copy-and-swap"
	// RouteRefuse: no known safe path; not executed.
	RouteRefuse Route = "refuse"
)

// Routes returns the closed set of Route values, in severity order. It is
// part of the plan-report contract (docs/plan-report.md): the set changes
// only with a format_version bump, and a consumer that meets an
// unrecognized value must treat the statement as unknown and refuse it.
func Routes() []Route {
	return []Route{RouteNative, RouteCopyAndSwap, RouteRefuse}
}

// Reasons returns the closed set of Reason values. It is part of the
// plan-report contract (docs/plan-report.md): the set changes only with a
// format_version bump, and a consumer that meets an unrecognized value must
// treat the decision as unknown and refuse it.
func Reasons() []Reason {
	return []Reason{
		ReasonMetadataOnly,
		ReasonOnlineIdiom,
		ReasonFastDefault,
		ReasonBinaryCoercible,
		ReasonSaferIdiom,
		ReasonNoOnlineForm,
		ReasonAppBreakingRename,
		ReasonVolatileDefault,
		ReasonGeneratedStored,
		ReasonTypeRewrite,
		ReasonRelocation,
		ReasonPartitionParentLock,
		ReasonReplicaIdentity,
		ReasonDependentView,
		ReasonDependentPolicy,
		ReasonDependentTrigger,
		ReasonDependentRule,
		ReasonDependentPublication,
		ReasonDependentGeneratedColumn,
		ReasonPartitionKey,
		ReasonNotNullWithoutDefault,
		ReasonColumnLimit,
		ReasonTablespaceNotFound,
		ReasonTablespaceCreateDenied,
		ReasonCascadingDrop,
		ReasonUnsupportedOperation,
	}
}

// worse orders routes for aggregation: refuse > copy-and-swap > native.
func worse(a, b Route) Route {
	rank := map[Route]int{RouteNative: 0, RouteCopyAndSwap: 1, RouteRefuse: 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// Reason is the typed cause of a routing decision; automation branches on
// it, never on prose.
type Reason string

// The reasons a decision can carry.
const (
	// ReasonMetadataOnly: a brief ACCESS EXCLUSIVE catalog change, no scan
	// and no rewrite.
	ReasonMetadataOnly Reason = "metadata-only"
	// ReasonOnlineIdiom: already the safe native form (CONCURRENTLY,
	// NOT VALID, VALIDATE, USING INDEX).
	ReasonOnlineIdiom Reason = "online-idiom"
	// ReasonFastDefault: ADD COLUMN with a default the catalog stores, so
	// no row is rewritten (PG 11+): a constant, or any default the server
	// proved does not rewrite (a non-volatile expression such as now()).
	ReasonFastDefault Reason = "fast-default"
	// ReasonBinaryCoercible: a type change PostgreSQL relabels without a
	// rewrite (widen varchar, varchar to text, widen numeric precision).
	ReasonBinaryCoercible Reason = "binary-coercible"
	// ReasonSaferIdiom: native, but the submitted form blocks; SaferSQL
	// carries the online rewrite when one can be constructed.
	ReasonSaferIdiom Reason = "safer-idiom"
	// ReasonNoOnlineForm: native, the submitted form blocks, and PostgreSQL
	// has no online form of it on this table: a drop of a partitioned table's
	// index, which DROP INDEX CONCURRENTLY refuses. The plan reports it in
	// place of safer-idiom or online-idiom once the partitioned-parent policy
	// refuses the statement, so no safe form is implied where none exists.
	ReasonNoOnlineForm Reason = "no-online-form"
	// ReasonAppBreakingRename: PostgreSQL executes the rename as a brief
	// metadata-only catalog flip, but it cannot land atomically across
	// running application instances — code still referencing the old
	// column, table, or constraint name starts erroring the instant it
	// commits. For a column the safe sequence is expand/contract: add the
	// new column, dual-write and backfill, switch reads, then drop the old
	// column as its own reviewed change. For a table, coordinate the
	// rename with the application deploy that adopts the new name. For an
	// index that backs a constraint, the rename renames the constraint,
	// so coordinate it with the deploy that adopts the new constraint
	// name. No sequence can be constructed from the statement, so the
	// rename is rewrite-required.
	ReasonAppBreakingRename Reason = "app-breaking-rename"
	// ReasonVolatileDefault: ADD COLUMN whose default PostgreSQL computes
	// for every row, rewriting the table — proven by the server, or assumed
	// (Unverified) when the default is not a constant and nothing proved
	// it, or when the proof would not evaluate the default because it can
	// read data (statement.AddColumnDefaultNotProbed).
	ReasonVolatileDefault Reason = "volatile-default"
	// ReasonGeneratedStored: adding a stored generated column computes
	// every row — a full rewrite.
	ReasonGeneratedStored Reason = "generated-stored"
	// ReasonTypeRewrite: a type PostgreSQL must check or convert row by
	// row — a type conversion it cannot relabel (rewrite plus reindex), a
	// type change that moves the column's collation or retypes a column a
	// partitioned parent's index reads (reindex alone), or an added column
	// of a domain type with constraints.
	ReasonTypeRewrite Reason = "type-rewrite"
	// ReasonRelocation: SET TABLESPACE moves the heap — a rewrite-scale
	// copy.
	ReasonRelocation Reason = "relocation"
	// ReasonPartitionParentLock: creating a partition takes a brief ACCESS
	// EXCLUSIVE on the partitioned parent — no scan, but it queues behind
	// and then blocks every query on the parent while held.
	ReasonPartitionParentLock Reason = "partition-parent-lock"
	// ReasonReplicaIdentity: the operation drops what the table's replica
	// identity index keys on — the index itself, the constraint that owns
	// it, or one of its columns. The index is the one REPLICA IDENTITY
	// USING INDEX selects, or the primary key under REPLICA IDENTITY
	// DEFAULT while a publication publishes the table's updates or
	// deletes. The setting outlives the index, so the table is left with
	// no usable identity, and every UPDATE and DELETE on it fails while a
	// publication publishes them. Move the identity first (ALTER TABLE ...
	// REPLICA IDENTITY), then re-plan.
	ReasonReplicaIdentity Reason = "replica-identity"
	// ReasonDependentView: the operation changes the type of, or drops, a
	// column that a view or materialized view reads. PostgreSQL refuses
	// both while the view exists, even a type change that rewrites
	// nothing, so the statement could only fail. The decision names the
	// views; change or drop them first, then re-plan.
	ReasonDependentView Reason = "dependent-view"
	// ReasonDependentPolicy: the operation changes the type of, or drops,
	// a column that a row-level security policy reads, in its USING or
	// WITH CHECK expression, on this table or on another table that reads
	// the column through a subquery. PostgreSQL refuses both while the
	// policy exists, even a type change that rewrites nothing, so the
	// statement could only fail. The decision names the policies; drop
	// them first and recreate them after the change, then re-plan.
	ReasonDependentPolicy Reason = "dependent-policy"
	// ReasonDependentTrigger: the operation changes the type of, or drops,
	// a column that a trigger's UPDATE OF list or WHEN condition names.
	// PostgreSQL refuses both while the trigger exists, even a type change
	// that rewrites nothing, so the statement could only fail. The
	// decision names the triggers; a trigger whose function reads the
	// column does not count, since the server records no dependency for
	// it.
	ReasonDependentTrigger Reason = "dependent-trigger"
	// ReasonDependentRule: the operation changes the type of, or drops, a
	// column that a rewrite rule reads in its condition or
	// actions. PostgreSQL refuses both while the rule exists, even a type
	// change that rewrites nothing, so the statement could only fail. The
	// decision names the rules; drop them first and recreate them after
	// the change, then re-plan.
	ReasonDependentRule Reason = "dependent-rule"
	// ReasonDependentPublication: the operation changes the type of, or
	// drops, a column that a publication's column list or row filter for
	// the table names. PostgreSQL refuses both while the publication
	// names it, so the statement could only fail, and a desired-state run
	// would stop part-way with the steps before it committed. The decision
	// names the publications; a publication that publishes the table
	// without a column list or row filter does not count.
	ReasonDependentPublication Reason = "dependent-publication"
	// ReasonDependentGeneratedColumn: the operation changes the type of,
	// or drops, a column that a generated column's expression reads.
	// PostgreSQL refuses both while the generated column exists, so the
	// statement could only fail, except that PostgreSQL 14 drops the
	// generated column along with a dropped column, so there the refusal
	// is what keeps it. The decision names the generated columns.
	ReasonDependentGeneratedColumn Reason = "dependent-generated-column"
	// ReasonPartitionKey: the operation changes the type of, or drops, a
	// column in the partition key of the table or of a partitioned table
	// below it that the change reaches. PostgreSQL never changes or drops
	// a partition key column, so the statement could only fail; the only
	// path is a new partitioned table with the new key, the rows moved
	// into it. The decision names the partitioned tables.
	ReasonPartitionKey Reason = "partition-key"
	// ReasonNotNullWithoutDefault: the operation adds a NOT NULL column
	// with no default to a table that holds rows. Every existing row would
	// hold NULL in the new column, so PostgreSQL refuses the statement
	// (SQLSTATE 23502) after taking the table's exclusive lock; it could
	// only fail. A default, identity, or generated column fills the rows,
	// and an empty table has none to fill, so neither is refused.
	ReasonNotNullWithoutDefault Reason = "not-null-without-default"
	// ReasonColumnLimit: the operation adds a column to a table that has
	// used every column number PostgreSQL gives a table, or that a table
	// inheriting from it has. A dropped column keeps its number until the
	// table is rebuilt, so PostgreSQL refuses the statement (SQLSTATE
	// 54011) however few live columns the table has; it could only fail.
	ReasonColumnLimit Reason = "column-limit"
	// ReasonTablespaceNotFound: SET TABLESPACE on a partitioned parent
	// names a tablespace the server does not have. PostgreSQL refuses the
	// statement (SQLSTATE 42704), so it could only fail. Create the
	// tablespace, or name one that exists, then re-plan.
	ReasonTablespaceNotFound Reason = "tablespace-not-found"
	// ReasonTablespaceCreateDenied: SET TABLESPACE on a partitioned parent
	// names a tablespace, other than the database's default, that the
	// connected role holds no CREATE privilege on. PostgreSQL refuses the
	// statement (SQLSTATE 42501), so it could only fail. Grant CREATE on
	// the tablespace to the role, then re-plan.
	ReasonTablespaceCreateDenied Reason = "tablespace-create-denied"
	// ReasonCascadingDrop: a drop with CASCADE, which also drops whatever
	// depends on what it drops: a view or policy that reads a dropped
	// column, or another table's foreign key on a dropped key. Those
	// objects are not in the statement, so neither the plan nor the
	// table's lock covers them. Drop each dependent object as its own
	// change, then resubmit without CASCADE, which PostgreSQL refuses
	// while anything still depends on the target.
	ReasonCascadingDrop Reason = "cascading-drop"
	// ReasonUnsupportedOperation: the planner does not recognize the
	// operation or knows no safe path for it.
	ReasonUnsupportedOperation Reason = "unsupported-operation"
)

// Execution is the typed execution contract for a planner-produced SQL
// sequence; automation branches on it, never on prose. It tells a consumer
// how the steps must run and that a failed step can leave partial state
// the runner owns detecting and recovering.
type Execution string

// The execution contracts a sequence can carry.
const (
	// ExecutionAutocommit: the steps run one at a time, in order, each in
	// its own implicit transaction — never inside an enclosing transaction
	// block. The CONCURRENTLY forms refuse an enclosing block outright,
	// and a multi-step sequence inside one block holds every earlier
	// step's locks across the steps designed to avoid them. A failed step
	// leaves partial state the runner must detect and recover before
	// retrying (a failed CONCURRENTLY build leaves an invalid index,
	// pg_index.indisvalid = false).
	ExecutionAutocommit Execution = "autocommit-each-step"
	// ExecutionPartitionedIndexBuild: the one step is a CREATE INDEX on a
	// partitioned table, and it runs as the partition-aware index build, not
	// as the statement: the parent's index is created with ONLY, each
	// partition's index is built concurrently and attached, and the parent's
	// index turns valid with the last attach. The partitions are listed when
	// the build runs, not when the plan is made. The statement must not be
	// run as written, which would build every partition's index under a lock
	// that blocks writes to the whole tree. A failed or interrupted run
	// leaves an invalid parent index and the partition indexes built so far;
	// running the same statement again resumes from them.
	ExecutionPartitionedIndexBuild Execution = "partitioned-index-build"
	// ExecutionPartitionedForeignKeyBuild: the one step is an ALTER TABLE
	// ... ADD FOREIGN KEY on a partitioned table, on a server before
	// PostgreSQL 18, and it runs as the partitioned foreign key build, not as
	// the statement: each partition is given the foreign key NOT VALID and
	// then validated while writes continue, and the parent's ADD FOREIGN KEY
	// then adopts every partition's in one brief transaction that validates
	// nothing. The partitions are listed when the build runs, not when the
	// plan is made. The statement must not be run as written, which would
	// validate every partition while it blocks writes to the whole tree. A
	// failed or interrupted run leaves the partition foreign keys finished
	// so far; running the same statement again resumes from them.
	ExecutionPartitionedForeignKeyBuild Execution = "partitioned-foreign-key-build"
	// ExecutionBlockingIndexDrop: the one step is the plain DROP INDEX of a
	// partitioned table's index, which PostgreSQL cannot drop concurrently.
	// It takes ACCESS EXCLUSIVE on the parent, every partition, and every
	// partition's index for as long as it runs, so the statement stays
	// refused and runs only when the operator accepts that lock, in one
	// engine-owned transaction under explicit lock and statement budgets.
	ExecutionBlockingIndexDrop Execution = "blocking-index-drop"
	// ExecutionUnfinishedPartitionedIndexDrop: the one step is the plain
	// DROP INDEX of a partitioned table's invalid index, the leftover of a
	// partitioned index build that did not finish, which a desired file no
	// longer declares or migrate --alter names in a plain DROP INDEX. It
	// runs as the engine's proven drop, not as the
	// statement: under the table's advisory lock, which refuses the drop
	// while a pg-sprite run holds it, after the progress view shows no
	// index build on the table or any partition, and in one engine-owned
	// transaction under the run's brief lock and statement budgets that
	// reads the index again by OID, still invalid with the planned
	// definition, before it drops it. The drop takes ACCESS EXCLUSIVE on
	// the parent and every partition for the catalog change only, and also
	// removes every partition index attached under the leftover. The
	// statement must not be run as written, which skips the proof that no
	// build is still running.
	ExecutionUnfinishedPartitionedIndexDrop Execution = "unfinished-partitioned-index-drop"
	// ExecutionPartitionedKeyBuild: the one step is an ALTER TABLE ... ADD
	// PRIMARY KEY or ADD UNIQUE on a partitioned table, and it runs as the
	// partitioned key build, not as the statement: each partition's unique
	// index is built concurrently and given the constraint with ADD
	// CONSTRAINT ... USING INDEX, then the parent's ADD CONSTRAINT adopts
	// them in one brief transaction that builds nothing. The partitions are
	// listed when the build runs, not when the plan is made. The statement
	// must not be run as written, which would build every partition's index
	// under ACCESS EXCLUSIVE on the whole tree. A failed or interrupted run
	// leaves the partition constraints finished so far; running the same
	// statement again resumes from them.
	ExecutionPartitionedKeyBuild Execution = "partitioned-key-build"
	// ExecutionOnlineAttach: the one step is an ALTER TABLE ... ATTACH
	// PARTITION ... FOR VALUES, and it runs as the online attach, not as the
	// statement: the new table is given a validated CHECK that implies the
	// bound, the parent's CHECKs and NOT NULLs, its indexes built
	// concurrently, and its foreign keys validated, all while writes go on,
	// and the ATTACH then changes only the catalog. The statement must not be
	// run as written, which would scan the new table and build its indexes
	// under ACCESS EXCLUSIVE. A failed or interrupted run leaves what the
	// earlier steps finished on the new table; running the same statement
	// again resumes from it.
	ExecutionOnlineAttach Execution = "online-attach"
	// ExecutionOnlineCreatePartition: the one step is a CREATE TABLE ...
	// PARTITION OF ... FOR VALUES or ... DEFAULT, and it runs as the online
	// create of a partition, not as the statement: the table is created
	// standalone with the parent's columns, which does not lock the parent
	// against reads or writes, and then attached by the online attach
	// (ExecutionOnlineAttach) with the statement's own bound. The statement
	// must not be run as written, which would take ACCESS EXCLUSIVE on the
	// parent. A failed or interrupted run leaves the table and what the
	// attach finished on it; running the same statement again resumes from
	// it.
	ExecutionOnlineCreatePartition Execution = "online-create-partition"
	// ExecutionPartitionedRetype: the one step is an ALTER TABLE whose every
	// subcommand is an ALTER COLUMN TYPE on a partitioned table, retyping
	// columns a plain or unique partitioned index reads, and it runs as the
	// online partitioned retype, not as the statement: a copy of each
	// partition's index is built concurrently while writes continue, then
	// one brief transaction that builds no index retypes the columns and
	// attaches the copies in place of the partitioned indexes, under their
	// names. The statement must not be run as written, which would rebuild
	// every partition's index under ACCESS EXCLUSIVE on the whole tree. A
	// run that stops before its swap commits leaves the column and the
	// indexes as they were, and the copies it built; running the same
	// statement again reuses them. A swap whose COMMIT or table lock was
	// lost has an unknown outcome, which the caller establishes from the
	// catalog before running the statement again.
	ExecutionPartitionedRetype Execution = "partitioned-retype"
)

// Executions returns the closed set of Execution values. It is part of the
// plan-report contract (docs/plan-report.md): the set changes only with a
// format_version bump, and a consumer that meets an unrecognized value must
// treat the sequence as unknown and refuse to run it.
func Executions() []Execution {
	return []Execution{ExecutionAutocommit, ExecutionPartitionedIndexBuild, ExecutionBlockingIndexDrop, ExecutionPartitionedKeyBuild, ExecutionPartitionedForeignKeyBuild, ExecutionOnlineAttach, ExecutionOnlineCreatePartition, ExecutionUnfinishedPartitionedIndexDrop, ExecutionPartitionedRetype}
}

// Decision is the classification of one operation.
type Decision struct {
	// Operation is the operator-facing label (display only).
	Operation string `json:"operation"`
	// Kind is the operation's parsed shape. The router's availability
	// policy branches on it together with Reason: whether a backend
	// carries a rewrite depends on what the operation does to the table,
	// not only on why PostgreSQL would rewrite it. It is not part of the
	// plan-report contract; a consumer branches on Reason.
	Kind statement.OpKind `json:"-"`
	// Destructive marks operations that discard live structure — a dropped
	// column, constraint, index, or NOT NULL. It is derived from the operation shape
	// here, in the one place every front door shares, so a plan reports the
	// same statement as destructive no matter how it was submitted. It is
	// always emitted, never omitted: a safety flag a consumer gates on must
	// be explicit even when false.
	Destructive bool `json:"destructive"`
	// Route is where the operation goes.
	Route Route `json:"route"`
	// Reason is why.
	Reason Reason `json:"reason"`
	// Unverified marks a decision the planner took without the live facts
	// needed to prove a cheaper one — it failed closed to the heavier
	// route. The route is what the engine would do, not a proven property
	// of the change: with facts (a live introspection or a supplied
	// column type) the same operation may classify as native.
	Unverified bool `json:"unverified,omitempty"`
	// ProbeLocked marks a column add whose catalog-only proof needed a
	// lock another session held: the planner routed it as Unverified, and
	// planning again once that lock is released can prove it in place. An
	// add that is Unverified for any other reason, such as a proof that was
	// never run, does not carry it.
	ProbeLocked bool `json:"probe_locked,omitempty"`
	// ProvenCatalogOnly marks an operation PostgreSQL runs on the catalog
	// alone, never rewriting or reading the table's rows and running no
	// code a user defined, so its cost does not grow with the table.
	// Unlike Reason metadata-only, which is the planner's classification,
	// it is set only where that is certain:
	//   - DROP COLUMN, DROP DEFAULT, DROP NOT NULL, DROP CONSTRAINT, and a
	//     rename of an index, which PostgreSQL defines that way;
	//   - ADD CONSTRAINT ... FOREIGN KEY ... NOT VALID, which checks no row;
	//   - an ADD COLUMN the server's probe proved adds in place without a
	//     scan, evaluating nothing a user defined;
	//   - a SET DEFAULT, or an ADD CONSTRAINT ... CHECK ... NOT VALID, whose
	//     expression the server proved refers to nothing a user defined
	//     (Facts.DefaultsRunNoUserCode, Facts.ChecksRunNoUserCode);
	//   - a SET NOT NULL a validated CHECK (column IS NOT NULL) already
	//     proves (Facts.ValidatedNotNull), or on a column already NOT NULL
	//     (NotNullAlreadyHeld);
	//   - a binary-coercible type change on a column no index, foreign key,
	//     CHECK, or generated column reads, all of which PostgreSQL would
	//     rebuild or check again.
	// Absent means not established, not that the operation reads rows. An
	// event trigger is outside the proof: its code runs under the
	// statement's lock whatever the table's size, bounded by the attempt's
	// budget like any other statement. The operation still takes its lock,
	// and runs under the executor's lock_timeout like any other.
	//
	// The proof is of the operation as submitted, which a forced run
	// executes. It says nothing of SaferSQL: a SET NOT NULL over a validated
	// check is proven, yet its sequence validates a helper check, adding it
	// first when it is absent, which reads every row. A caller that runs SaferSQL reads which of
	// its steps are catalog-only from CatalogOnlySteps alone.
	ProvenCatalogOnly bool `json:"proven_catalog_only,omitempty"`
	// CatalogOnlySteps lists the steps of SaferSQL that change only the
	// catalog, by the same rule as ProvenCatalogOnly: the NOT VALID step of
	// an added CHECK or foreign key, and every step of the SET NOT NULL
	// sequence but its VALIDATE, since its SET NOT NULL runs once the
	// VALIDATE before it has proven the column holds no NULL, and the
	// column step of an ADD COLUMN split from its inline CHECKs when the
	// column is proven to add on the catalog alone. It is set
	// whether or not ProvenCatalogOnly proves the operation as submitted. A
	// step absent from the list is not proven. Each entry is spelled exactly
	// as it is in SaferSQL.
	CatalogOnlySteps []string `json:"catalog_only_steps,omitempty"`
	// SaferSQL is the ordered safer native sequence, present only for
	// safer-idiom decisions where the planner could construct it. It is a
	// safer form of the submitted statement, not a semantic equivalent: it
	// converges on the same declared end state with different locking,
	// transactionality, and failure modes. It stands for the whole
	// statement: the planner constructs one for a single-operation
	// statement, and for a CHECK replaced under its own name, on the ADD's
	// decision (withCheckReplacement). SaferSQLExecution carries the
	// execution contract: the steps run one at a time, in order, each in
	// its own implicit transaction — never inside an enclosing transaction
	// block, which the CONCURRENTLY forms refuse. Each sequence constructor
	// documents what a failed step leaves behind and how a retry resumes
	// (a failed CONCURRENTLY build leaves an invalid index the runner must
	// detect via pg_index.indisvalid and rebuild).
	SaferSQL []string `json:"safer_sql,omitempty"`
	// SaferSQLExecution is the typed execution contract for SaferSQL,
	// present exactly when SaferSQL is. Automation branches on it instead
	// of prose — it is what tells a consumer the sequence must not be
	// wrapped in a transaction block.
	SaferSQLExecution Execution `json:"safer_sql_execution,omitempty"`
	// DependentViews names the views and materialized views that read the
	// column, each schema-qualified with every identifier quoted, present
	// whenever one blocks the change, whatever the decision's reason.
	DependentViews []string `json:"dependent_views,omitempty"`
	// DependentMaterializedViews names the materialized views among
	// DependentViews and DependentViewDropOrder, rendered the same way, so
	// the help can call each by its kind; recreating one runs its query to
	// fill it again. Like DependentFix, it is not part of the plan-report
	// contract.
	DependentMaterializedViews []string `json:"-"`
	// DependentViewDropOrder names every view the manual path drops to
	// change DependentViews: those views and the views that read them,
	// directly or through other views, deepest first, so each comes before
	// every view it reads. PostgreSQL refuses to drop a view another view
	// reads, so they are dropped in this order and recreated in reverse.
	// It is nil when no view reads another, where any order works. Like
	// DependentFix, it is not part of the plan-report contract.
	DependentViewDropOrder []string `json:"-"`
	// DependentPolicies names the row-level security policies that read
	// the column, each rendered "policy" ON "schema"."table" with every
	// identifier quoted, present whenever one blocks the change, whatever
	// the decision's reason.
	DependentPolicies []string `json:"dependent_policies,omitempty"`
	// DependentTriggers names the triggers whose UPDATE OF list or WHEN
	// condition names the column, each rendered "trigger" ON
	// "schema"."table" with every identifier quoted, present whenever one
	// blocks the change, whatever the decision's reason.
	DependentTriggers []string `json:"dependent_triggers,omitempty"`
	// DependentRules names the rewrite rules that read the column,
	// each rendered "rule" ON "schema"."table" with every identifier
	// quoted, present whenever one blocks the change, whatever the
	// decision's reason.
	DependentRules []string `json:"dependent_rules,omitempty"`
	// TriggerReads names the triggers whose PL/pgSQL function reads the
	// column as NEW.column or OLD.column, each rendered "trigger" ON
	// "schema"."table" (function "schema"."function"() line N), present
	// whenever one does. PostgreSQL records no dependency for such a read,
	// so it lets the change run, and the trigger then fails on every row
	// it fires on. It does not change the route: a consumer that runs the
	// change decides whether to require the trigger be changed first.
	TriggerReads []string `json:"trigger_reads,omitempty"`
	// UncheckedTriggers names the triggers on the table whose function may
	// read the column without the read being visible to the planner: a
	// function in a language other than PL/pgSQL, or a PL/pgSQL body that
	// runs dynamic SQL or passes the whole row to an expression. Each is
	// rendered "trigger" ON "schema"."table" (function
	// "schema"."function"() <why>), present whenever one exists. It does
	// not change the route.
	UncheckedTriggers []string `json:"unchecked_triggers,omitempty"`
	// DependentPublications names the publications whose column list or
	// row filter for the table names the column, each rendered
	// "publication" with its identifier quoted, present whenever one
	// blocks the change, whatever the decision's reason.
	DependentPublications []string `json:"dependent_publications,omitempty"`
	// StopsSubscriptions names the logical replication subscriptions that
	// write the table, each rendered "subscription" with its identifier
	// quoted, when the operation leaves the table unable to take a change
	// the publisher still sends: it drops a column or changes its type, or
	// makes a column NOT NULL that the publisher may send NULL or not send
	// at all. The subscription's apply worker then fails on the first such
	// change and retries it in a loop, and the publisher's slot keeps WAL
	// until the subscriber catches up. The field is advisory and leaves the
	// route unchanged: the subscriber cannot see whether the publisher has
	// already made the change, which is what makes it safe.
	StopsSubscriptions []string `json:"stops_subscriptions,omitempty"`
	// MayStallSubscriptions names the logical replication subscriptions
	// that write the table when the operation adds a uniqueness or CHECK
	// rule that a row the publisher sends later can break, which stops
	// the subscription's replication at that row. Advisory, like
	// StopsSubscriptions.
	MayStallSubscriptions []string `json:"may_stall_subscriptions,omitempty"`
	// DependentGeneratedColumns names the generated columns whose
	// expression reads the column, each rendered "schema"."table"."column"
	// with every identifier quoted, present whenever one blocks the change,
	// whatever the decision's reason. A copy that dropping the table's own
	// generated column removes is left out, since PostgreSQL refuses to
	// drop it on its own.
	DependentGeneratedColumns []string `json:"dependent_generated_columns,omitempty"`
	// PartitionKeyTables names the partitioned tables whose partition key
	// includes the column, each schema-qualified with every identifier
	// quoted, present exactly for partition-key decisions.
	PartitionKeyTables []string `json:"partition_key_tables,omitempty"`
	// ColumnLimit is how many column numbers the table had left before the
	// change, and which of it and its partitions or inheritance children
	// have used the most, present exactly for column-limit decisions.
	ColumnLimit *preflight.ColumnNumbers `json:"column_limit,omitempty"`
	// NotNullFromType is the added column's type, as the statement spells
	// it with every identifier quoted, when that type is what makes the column NOT NULL: a domain that
	// declares NOT NULL, on a column that spells neither NOT NULL nor
	// PRIMARY KEY. Present only for not-null-without-default decisions.
	// Adding a nullable column of that type is impossible, so the manual
	// path is the type's base type instead (see NotNullFromTypeHelp).
	NotNullFromType string `json:"not_null_from_type,omitempty"`
	// Column is the column the operation adds, as the statement names it,
	// unquoted. Present only for not-null-without-default decisions, so a
	// consumer can name the column the refusal is about.
	Column string `json:"column,omitempty"`
	// ConstrainedType is the added column's type, as the statement spells
	// it with every identifier quoted, when that type is a domain with constraints, which PostgreSQL
	// checks against every row by rewriting the table whatever default the
	// column is given. Present only for type-rewrite decisions. The manual
	// path is the domain's base type with its constraints on the column
	// instead (see ConstrainedTypeHelp).
	ConstrainedType string `json:"constrained_type,omitempty"`
	// LiveType is the column's type before an ALTER COLUMN TYPE, as
	// format_type renders it, when the live schema has the column. Present
	// only for alter-column-type decisions. statement.StepTypeFit reads it to
	// list the live values the new type cannot hold.
	LiveType string `json:"live_type,omitempty"`
	// RebuildsPartitionedIndexes is set on an ALTER COLUMN TYPE on a
	// partitioned parent that PostgreSQL would relabel in place on a plain
	// table and that the planner routes to the rewrite only because a
	// partitioned index reads the column, so the change would rebuild every
	// partition's attached index under ACCESS EXCLUSIVE on the whole tree,
	// and names those indexes, in name order. The change runs once no
	// partitioned index reads the column, so a front door's refusal can
	// name dropping each index first when every one is droppable
	// (preflight.PartitionedIndex.Droppable). It is in-process only and not
	// part of the plan-report contract: a decoded plan reads nil, and its
	// refusal names the route instead.
	RebuildsPartitionedIndexes []preflight.PartitionedIndex `json:"-"`
	// ReplicatingPublications names the publications that send the change
	// on to logical replication, each rendered "publication" with its
	// identifier quoted, when the operation adds a column they send or
	// creates a table they publish and a pgoutput slot may be reading them
	// (ReplicationSlots). A native subscriber stops at the first change
	// that carries a column, or names a table, it does not have, and that
	// halts every table in its subscription. The field is advisory and
	// leaves the route unchanged: the publisher cannot see whether each
	// subscriber is ready, and a change-data-capture consumer reading the
	// same plugin may take the change as it comes.
	ReplicatingPublications []string `json:"replicating_publications,omitempty"`
	// ReplicationSlots names the pgoutput slots in the database, each
	// rendered "slot" with its identifier quoted, that may be reading
	// ReplicatingPublications; present exactly when they are.
	ReplicationSlots []string `json:"replication_slots,omitempty"`
	// DependentFix is the manual path for the views, policies, and
	// triggers that block the change, which depends on what the change
	// would do with those dependents out of the way. Like Kind, it is not part
	// of the plan-report contract: it selects the help the engine's own
	// text renders.
	DependentFix DependentFix `json:"-"`
	// ReadsInTimeZone names the session time zone a change between
	// timestamp and timestamptz reads every stored value in, so the
	// engine's text can say which instant each value becomes. Empty for
	// any other operation, or when the zone was not read. Like Kind, it is
	// not part of the plan-report contract.
	ReadsInTimeZone string `json:"-"`
	// PartitionDefaultTablespace is the tablespace a SET TABLESPACE on a
	// partitioned parent names, as the statement names it, unquoted, when
	// the planner routes it native. The server records it on the parent as
	// the default for partitions created later and moves no existing
	// partition or index, so the engine's verdict can say the existing
	// partitions stay where they are. Empty for any other operation,
	// including a SET TABLESPACE on a table with a heap of its own, which
	// moves it. Like Kind, it is not part of the plan-report contract.
	PartitionDefaultTablespace string `json:"-"`
}

// DependentFix is the manual path for a change PostgreSQL refuses while a
// view, a row-level security policy, or a trigger reads the column:
// objects that can be dropped and recreated around the change.
type DependentFix string

const (
	// DependentFixRewriteDependents is for a column drop. The dependents
	// have to stop reading the column before it can go, and the drop then
	// plans on its own.
	DependentFixRewriteDependents DependentFix = "rewrite-dependents"
	// DependentFixRecreateAroundChange is for a type change PostgreSQL runs
	// in place. Dropping the dependents, running the change, and
	// recreating them in one transaction holds the table's exclusive lock
	// only briefly, and no session sees the table without them; a
	// materialized view holds it while its query fills it again.
	DependentFixRecreateAroundChange DependentFix = "recreate-around-change"
	// DependentFixExpandContract is for a type change that rewrites the
	// table. Recreating the dependents around it would hold the exclusive
	// lock for the whole rewrite, and copy-and-swap rebuilds the table's
	// policies before it retypes the column, so it meets the same refusal
	// (it refuses a table with triggers outright). A new column of the
	// target type takes the dependents over instead.
	DependentFixExpandContract DependentFix = "expand-contract"
)

// GeneratedColumnHelp is the operator-facing manual path for a
// dependent-generated-column decision, phrased as sentences that follow
// one naming the generated columns.
const GeneratedColumnHelp = "Drop those generated columns first, then re-plan. " +
	"Adding a stored one back afterwards, or changing a stored one's expression instead, rewrites the table"

// PublicationHelp is the operator-facing manual path for a
// dependent-publication decision on an operation of kind, phrased as
// sentences that follow one naming the publications.
func PublicationHelp(kind statement.OpKind) string {
	if kind == statement.OpDropColumn {
		return "Remove the column from those publications' column lists and row filters with ALTER PUBLICATION ... SET TABLE, then re-plan the drop"
	}
	return "Remove the column from those publications' column lists and row filters with ALTER PUBLICATION ... SET TABLE, run the change, then add it back. " +
		"Until it is back, subscribers do not receive the column, or receive rows the row filter would have held back"
}

// SubscriptionHelp is the operator-facing manual path for an operation of
// kind that stops the replication of the subscriptions writing the table
// (Decision.StopsSubscriptions), phrased to follow a sentence that names
// them. The publisher has to stop sending what the table would refuse
// before the table refuses it, except for an added column, which the
// publisher cannot send until the subscriber has it.
func SubscriptionHelp(kind statement.OpKind) string {
	switch kind {
	case statement.OpDropColumn:
		return "drop the column on the publisher first, or take it out of the publication, then run the change here"
	case statement.OpAlterColumnType:
		return "run the change here first only if the new type accepts every value the publisher sends, as a wider type does; otherwise change the type on the publisher first, so it sends only values the new type accepts"
	case statement.OpDropConstraint, statement.OpDropIndex:
		return "point REPLICA IDENTITY at another unique index first, unless the publisher sends whole rows (REPLICA IDENTITY FULL), then run the change here"
	case statement.OpRenameColumn, statement.OpRenameTable, statement.OpSetSchema:
		return "pause writes to the table on the publisher until the subscription has caught up, then make the same change on both sides before writes resume"
	case statement.OpAddColumn:
		return "give the column a DEFAULT, or add it without NOT NULL and set NOT NULL once the publisher sends it"
	}
	return "make the column NOT NULL on the publisher first, so it never sends NULL in it, then run the change here"
}

// MayStallSubscriptionHelp is the operator-facing check for an operation
// that adds a rule a row the publisher sends later can break
// (Decision.MayStallSubscriptions), phrased to follow a sentence that names
// the subscriptions.
const MayStallSubscriptionHelp = "add the same rule on the publisher first, so it never sends a row that breaks it"

// PartitionKeyHelp is the operator-facing manual path for a partition-key
// decision, phrased as a sentence of its own.
const PartitionKeyHelp = "Create a new partitioned table with the new column definition and move the rows into it"

// TablespaceNotFoundHelp is the operator-facing manual path for a
// tablespace-not-found decision.
const TablespaceNotFoundHelp = "Create the tablespace, or name one that exists, then re-plan"

// TablespaceCreateDeniedHelp is the operator-facing manual path for a
// tablespace-create-denied decision.
const TablespaceCreateDeniedHelp = "Grant CREATE on the tablespace to the role, or name the database's default tablespace, which needs no grant, then re-plan"

// PublishingHelp is the operator-facing order of work for a change that
// sends subscribers a column or a table they do not have yet, for the
// operation's kind.
func PublishingHelp(kind statement.OpKind) string {
	if kind == statement.OpCreateTable {
		// A refresh registers only the tables the publisher already
		// has, so it comes after the change, not before.
		return "create the table on each subscriber first, run the change here, then run ALTER SUBSCRIPTION ... REFRESH PUBLICATION on each subscriber"
	}
	return "add the column on each subscriber first, then run the change here"
}

// publishingReached returns the publications and slots a change sends a
// new column or a new table to: an added column, by every publication
// that publishes the table or, for a stored generated column, by those
// that send generated columns, or a created table. The facts already hold
// only what reaches the table.
func publishingReached(op statement.Op, publishing preflight.Publishing) (publications, slots []string) {
	switch {
	case len(publishing.Publications) == 0:
		return nil, nil
	case op.Kind == statement.OpAddColumn && op.GeneratedStored:
		if len(publishing.GeneratedPublications) == 0 {
			return nil, nil
		}
		return publishing.GeneratedPublications, publishing.Slots
	case op.Kind == statement.OpAddColumn:
		// Every change to a row then carries the column.
		return publishing.Publications, publishing.Slots
	case op.Kind == statement.OpCreateTable:
		// Every change to the table then names it.
		return publishing.Publications, publishing.Slots
	}
	return nil, nil
}

// DependentsPhrase names dependents after "read by": the singular noun
// before one name and the plural before several, joined with commas.
func DependentsPhrase(singular, plural string, names []string) string {
	noun := singular
	if len(names) > 1 {
		noun = plural
	}
	return noun + " " + strings.Join(names, ", ")
}

// Help is the operator-facing manual path, phrased as sentences that
// follow one naming the dependents. plural is their noun, such as
// "policies".
func (f DependentFix) Help(plural string) string {
	switch f {
	case DependentFixRewriteDependents:
		return "Change those " + plural + " so they no longer read the column, then re-plan the drop"
	case DependentFixRecreateAroundChange:
		return "This type change runs in place, without rewriting the table. In one transaction, drop those " + plural + ", run the change, and recreate them"
	case DependentFixExpandContract:
		return "This type change rewrites the table, so recreating the " + plural + " around it would block the table for the whole rewrite. " +
			"Add a column of the new type instead, have the application write to both and backfill it, point those " + plural +
			" at it and switch reads to it, then drop the old column once nothing uses it"
	}
	return string(f)
}

// ViewsPhrase names the views that block the change after "read by", each
// by its kind: view "a"."v", materialized view "a"."m", or views "a"."v",
// "a"."w" and materialized view "a"."m". It is "" when no view blocks it.
func (d Decision) ViewsPhrase() string {
	var plain, materialized []string
	for _, name := range d.DependentViews {
		if slices.Contains(d.DependentMaterializedViews, name) {
			materialized = append(materialized, name)
		} else {
			plain = append(plain, name)
		}
	}
	var parts []string
	if len(plain) > 0 {
		parts = append(parts, DependentsPhrase("view", "views", plain))
	}
	if len(materialized) > 0 {
		parts = append(parts, DependentsPhrase("materialized view", "materialized views", materialized))
	}
	return strings.Join(parts, " and ")
}

// ViewsNoun is the plural noun for the views that block the change, for
// DependentFix.Help: "views", "materialized views", or "views and
// materialized views".
func (d Decision) ViewsNoun() string {
	materialized := 0
	for _, name := range d.DependentViews {
		if slices.Contains(d.DependentMaterializedViews, name) {
			materialized++
		}
	}
	switch materialized {
	case 0:
		return "views"
	case len(d.DependentViews):
		return "materialized views"
	}
	return "views and materialized views"
}

// ViewsHelp is the manual path for the views that block the change,
// phrased as sentences that follow one naming them: the dependent fix every
// recreatable dependent shares, or, on a decision that carries none,
// redefining the views before planning again. PostgreSQL changes a view's
// columns only by dropping and recreating it, so the help says when that
// happens, gives the order to drop the views in when one reads another,
// and names what a dropped view takes with it so the reader recreates it
// too.
func (d Decision) ViewsHelp() string {
	noun := d.ViewsNoun()
	help := "Drop or redefine those " + noun + " first, then re-plan"
	if d.DependentFix != "" {
		help = d.DependentFix.Help(noun)
	}
	if d.DependentFix == DependentFixRecreateAroundChange && len(d.DependentMaterializedViews) > 0 {
		help += ". Recreating a materialized view runs its query to fill it again while the transaction blocks the table"
	}
	if swap := d.viewSwap(); swap != "" {
		help += ". " + swap
	}
	losses := viewLossPhrases(ViewLosses())
	help += ". A dropped view loses its " + strings.Join(losses[:len(losses)-1], ", ") + " and " + losses[len(losses)-1]
	if len(d.DependentMaterializedViews) > 0 {
		help += ", and a materialized view its " + strings.Join(viewLossPhrases(MaterializedViewLosses()), " and ") + " too"
	}
	return help + ", so recreate those with each view"
}

// ViewLoss names something PostgreSQL discards with a dropped view and
// does not bring back with CREATE VIEW. A path that drops and recreates a
// view restores every one of them: a view recreated without its options
// can stop applying row security to its callers, and an updatable view
// without its INSTEAD OF triggers refuses writes. A consumer that names
// the path in its own words maps each token; Phrase is how pg-sprite's
// own text names it.
type ViewLoss string

const (
	// ViewLossGrants is the privileges granted on the view.
	ViewLossGrants ViewLoss = "grants"
	// ViewLossComment is the COMMENT ON the view.
	ViewLossComment ViewLoss = "comment"
	// ViewLossOwner is the view's owner, which a recreated view takes from
	// the role that creates it.
	ViewLossOwner ViewLoss = "owner"
	// ViewLossOptions is the view's reloptions, such as security_barrier
	// and security_invoker.
	ViewLossOptions ViewLoss = "options"
	// ViewLossRules is the rules defined on the view.
	ViewLossRules ViewLoss = "rules"
	// ViewLossInsteadOfTriggers is the INSTEAD OF triggers that make the
	// view writable.
	ViewLossInsteadOfTriggers ViewLoss = "instead-of-triggers"
	// ViewLossColumnDefaults is the defaults set on the view's columns.
	ViewLossColumnDefaults ViewLoss = "column-defaults"
	// ViewLossIndexes is a materialized view's indexes.
	ViewLossIndexes ViewLoss = "indexes"
)

// Phrase is how pg-sprite's own text names the loss.
func (l ViewLoss) Phrase() string {
	switch l {
	case ViewLossOptions:
		return "options such as security_barrier"
	case ViewLossInsteadOfTriggers:
		return "INSTEAD OF triggers"
	case ViewLossColumnDefaults:
		return "column defaults"
	}
	return string(l)
}

// ViewLosses lists what a dropped view loses, in the order pg-sprite's
// text names them. Each call returns a fresh slice.
func ViewLosses() []ViewLoss {
	return []ViewLoss{ViewLossGrants, ViewLossComment, ViewLossOwner, ViewLossOptions, ViewLossRules, ViewLossInsteadOfTriggers, ViewLossColumnDefaults}
}

// MaterializedViewLosses lists what a dropped materialized view loses
// beyond what ViewLosses lists for a view. Each call returns a fresh
// slice.
func MaterializedViewLosses() []ViewLoss {
	return []ViewLoss{ViewLossIndexes}
}

// viewLossPhrases renders each loss as its phrase.
func viewLossPhrases(losses []ViewLoss) []string {
	phrases := make([]string, len(losses))
	for i, loss := range losses {
		phrases[i] = loss.Phrase()
	}
	return phrases
}

// viewSwap says how the views change: by dropping and recreating them, in
// one transaction at the step that changes them, and in the order
// DependentViewDropOrder gives when one view reads another. A fix that
// already drops and recreates the views around the change needs only the
// order.
func (d Decision) viewSwap() string {
	const inPlace = "since CREATE OR REPLACE VIEW cannot remove or retype a column"
	var parts []string
	switch d.DependentFix {
	case DependentFixRecreateAroundChange:
	case DependentFixExpandContract:
		parts = append(parts, "Pointing a view at the new column means dropping and recreating it, "+inPlace+", so do that in one transaction at that step")
	default:
		parts = append(parts, "Changing a view means dropping and recreating it in one transaction, "+inPlace)
	}
	if len(d.DependentViewDropOrder) > 0 {
		parts = append(parts, "Drop the views in this order: "+d.viewDropOrderPhrase()+", and recreate them in reverse")
	}
	return strings.Join(parts, ". ")
}

// viewDropOrderPhrase names DependentViewDropOrder in order, each by its
// kind: view "a"."top", then materialized view "a"."sum".
func (d Decision) viewDropOrderPhrase() string {
	names := make([]string, len(d.DependentViewDropOrder))
	for i, name := range d.DependentViewDropOrder {
		names[i] = "view " + name
		if slices.Contains(d.DependentMaterializedViews, name) {
			names[i] = "materialized view " + name
		}
	}
	return strings.Join(names, ", then ")
}

// viewDropOrder orders views and the views that read them, directly or
// through other views, deepest first and then by name, or returns nil when
// no view reads another. Each view's depth is its longest chain from any
// of views, and a view in views that nothing among them reaches has depth
// zero, so a view always sorts ahead of every view it reads, including
// when one view in views reads another.
func viewDropOrder(views []string, readers map[string]map[string]int) []string {
	depths := map[string]int{}
	for _, view := range views {
		depths[view] = 0
	}
	ordered := false
	for _, view := range views {
		for reader, depth := range readers[view] {
			depths[reader] = max(depths[reader], depth)
			ordered = true
		}
	}
	if !ordered {
		return nil
	}
	return slices.SortedFunc(maps.Keys(depths), func(a, b string) int {
		return cmp.Or(cmp.Compare(depths[b], depths[a]), cmp.Compare(a, b))
	})
}

// OtherDependents phrases the dependents that block the change besides
// the kind its reason names, such as the triggers on a dependent-policy
// decision, or returns "" when there are none. PostgreSQL refuses the
// change until every one of them is out of the way.
func (d Decision) OtherDependents() string {
	var others []string
	add := func(reason Reason, singular, plural string, names []string) {
		if d.Reason != reason && len(names) > 0 {
			others = append(others, DependentsPhrase(singular, plural, names))
		}
	}
	if d.Reason != ReasonDependentView && len(d.DependentViews) > 0 {
		others = append(others, d.ViewsPhrase())
	}
	add(ReasonDependentPolicy, "policy", "policies", d.DependentPolicies)
	add(ReasonDependentTrigger, "trigger", "triggers", d.DependentTriggers)
	add(ReasonDependentRule, "rule", "rules", d.DependentRules)
	add(ReasonDependentPublication, "publication", "publications", d.DependentPublications)
	add(ReasonDependentGeneratedColumn, "generated column", "generated columns", d.DependentGeneratedColumns)
	return strings.Join(others, " and ")
}

// ExecutableAsSubmitted reports whether the operation's submitted form is
// itself safe to run. It is false for the decisions whose submitted form
// must be replaced by a safer sequence, whether or not one was
// constructed: a safer-idiom decision, whose submitted form blocks the
// table, and an app-breaking rename, whose submitted form breaks every
// running application instance that still uses the old name. It is false
// too for a no-online-form decision, whose submitted form blocks the table
// and has no replacement, so it runs only when the run accepts the blocking
// lock. Routing fails closed on the combination of a false
// ExecutableAsSubmitted and an empty SaferSQL.
func (d Decision) ExecutableAsSubmitted() bool {
	switch d.Reason {
	case ReasonSaferIdiom, ReasonNoOnlineForm, ReasonAppBreakingRename:
		return false
	default:
		return true
	}
}

// Plan is the classification of one statement: one decision per operation
// and the aggregate route (the worst of its decisions — one rewrite makes
// the whole statement a copy, one refusal refuses it).
type Plan struct {
	// Statement is the submitted SQL.
	Statement string `json:"statement"`
	// Route is the aggregate route.
	Route Route `json:"route"`
	// Decisions are the per-operation classifications, in statement order.
	Decisions []Decision `json:"decisions"`
}

// Facts are properties of the live table that sharpen classification, and
// they are trusted as stated: the CLI fills them by introspecting the
// target database, and a library caller may supply facts it already holds —
// but they must describe the database the change will run on, because a
// wrong fact can upgrade a rewrite to native. Missing facts never let an
// unsafe change succeed: the zero value is valid, routes every type change
// to copy-and-swap, and only defers some refusals, such as a column a view
// or a policy reads, to the server's own refusal at execution.
type Facts struct {
	// ColumnTypes maps a column name to its live type as rendered by
	// PostgreSQL's format_type (e.g. "character varying(50)").
	ColumnTypes map[string]string
	// ColumnCollations maps each live column whose collation is not its
	// type's default to that collation, as schemadiff renders it. A column
	// absent from the map has the default collation. Retyping a column
	// without a COLLATE clause resets it to the new type's default, so a
	// column present here loses its collation and every index on it is
	// rebuilt: never a relabel, unless the clause names this collation.
	ColumnCollations map[string]string
	// ReplicaIdentity is what the replica identity indexes of the table and
	// the tables below it key on; the zero value when none has one to
	// protect.
	ReplicaIdentity schemadiff.ReplicaIdentityKeys
	// AddColumnProofs maps a column the change adds to what the server
	// proved about adding it (preflight.AddColumnRewrites). A column absent
	// from the map is unproven and classifies by the statement's shape
	// alone, which assumes the worst of any default it cannot read as a
	// constant; the proof leaves out only an ADD COLUMN IF NOT EXISTS for a
	// column the table already has, which the server skips.
	AddColumnProofs map[string]statement.AddColumnProof
	// DependentViews maps a column to the views and materialized views that
	// read it, on the table or on any table below it, which is what a
	// recursive ALTER COLUMN TYPE changes
	// (preflight.ReadColumnDependents). A column absent from the map has
	// none, or the facts were not read, as in an offline lint; either way
	// the server's own refusal at execution remains the backstop.
	DependentViews map[string][]string
	// DropDependentViews is DependentViews for the tables whose copy of
	// the column a recursive DROP COLUMN drops: a child that declares the
	// column itself or also inherits it from a table outside the drop
	// keeps its copy.
	DropDependentViews map[string][]string
	// OwnDependentViews is DependentViews for the table alone, which is
	// all an ALTER TABLE ONLY changes.
	OwnDependentViews map[string][]string
	// MaterializedViews names the materialized views among the dependent
	// views and their readers, rendered as they are
	// (preflight.ColumnDependents).
	MaterializedViews []string
	// ViewReaders maps each dependent view to the views that read it,
	// directly or through other views, each to its longest chain of views
	// from the dependent view (preflight.ColumnDependents).
	ViewReaders map[string]map[string]int
	// DependentPolicies maps a column to the row-level security policies
	// that read it, wherever they are defined, on the table or on any
	// table below it (preflight.ReadColumnDependents), each rendered
	// "policy" ON "schema"."table". A column absent from the map has none,
	// or the facts were not read; either way the server's own refusal at
	// execution remains the backstop.
	DependentPolicies map[string][]string
	// DropDependentPolicies is DependentPolicies for the tables whose copy
	// of the column a recursive DROP COLUMN drops.
	DropDependentPolicies map[string][]string
	// OwnDependentPolicies is DependentPolicies for the table alone.
	OwnDependentPolicies map[string][]string
	// DependentTriggers maps a column to the triggers whose UPDATE OF list
	// or WHEN condition names it (preflight.ReadColumnDependents), each
	// rendered "trigger" ON "schema"."table". A trigger whose function
	// reads the column is not one: the server records no dependency for
	// it and lets the change run.
	DependentTriggers ColumnDependents
	// DependentRules maps a column to the rewrite rules that read it
	// (preflight.ReadColumnDependents), each rendered "rule" ON
	// "schema"."table".
	DependentRules ColumnDependents
	// TriggerReads maps a column to the triggers whose PL/pgSQL function
	// reads it as NEW.column or OLD.column (preflight.ColumnDependents).
	TriggerReads ColumnDependents
	// UncheckedTriggers maps a column to the triggers whose function the
	// planner cannot check for reads of it (preflight.ColumnDependents).
	UncheckedTriggers ColumnDependents
	// DependentPublications maps a column to the publications whose column
	// list or row filter for the table names it
	// (preflight.ReadColumnDependents), each rendered "publication".
	DependentPublications ColumnDependents
	// Subscriptions names the logical replication subscriptions that write
	// the table or a table below it (preflight.ReadSubscriptions). The zero
	// value names none, as when the fact was not read in an offline lint.
	Subscriptions preflight.Subscriptions
	// GeneratedColumnCopies maps each generated column to its own copies,
	// named as DependentGeneratedColumns names them, so a statement that
	// drops a generated column stops it blocking a change to the columns
	// it reads (preflight.ReadColumnDependents).
	GeneratedColumnCopies ColumnDependents
	// DependentGeneratedColumns maps a column to the generated columns
	// whose expression reads it, each rendered "schema"."table"."column".
	DependentGeneratedColumns ColumnDependents
	// PartitionKeys maps a column to the partitioned tables whose
	// partition key includes it, each schema-qualified.
	PartitionKeys ColumnDependents
	// NullFilledColumns are the columns the statement adds NOT NULL, as
	// spelled or through the column's domain or an inline PRIMARY KEY,
	// that PostgreSQL would refuse to add because the table, or a
	// partition or inheritance child below it with storage of its own,
	// holds a row the column would be NULL in
	// (preflight.NullFilledColumns). It is read only for the columns
	// NullFillCandidates names. A column absent from the map gets a value
	// in every row, the table holds none, or the fact was not read, as in
	// an offline lint; without it the server's own refusal at execution
	// remains the backstop.
	NullFilledColumns map[string]bool
	// ColumnLimitReached are the columns the statement adds once the table,
	// or a table that inherits from it, has no column number left
	// (ColumnsPastLimit over preflight.ColumnNumbersLeft).
	ColumnLimitReached map[string]bool
	// ColumnNumbers is the read ColumnLimitReached was judged from, which
	// names the tables at the limit for the refusal's help.
	ColumnNumbers preflight.ColumnNumbers
	// ConstraintNames are the names of the constraints already in the
	// table's schema, which the server passes over when it names an
	// unnamed CHECK or FOREIGN KEY. Without them the safer sequence states
	// the server's first choice, and if the table already uses that name
	// its NOT VALID step fails before anything is added.
	ConstraintNames map[string]bool
	// CheckConstraints names the CHECK constraints the table declares
	// itself, read from the live table (FactsFrom). A statement that drops
	// one and adds a CHECK under its name takes the replacement sequence
	// (checkReplacementSequence). A name absent from the map is no such
	// CHECK, or the fact was not read, as in an offline lint; either way
	// the statement keeps the refusal of any other multi-operation
	// statement that validates on add.
	CheckConstraints map[string]bool
	// RenamedIndexConstraint is the name of the primary-key, unique, or
	// exclusion constraint the index an ALTER INDEX ... RENAME TO renames
	// backs, which the rename renames with it; empty when the index backs
	// none, or when the fact was not read, as in an offline lint.
	RenamedIndexConstraint string
	// NotNullHelpers are the columns whose SET NOT NULL helper is already on
	// the live table: a CHECK (column IS NOT NULL) under the name
	// NotNullHelperName gives it, left by an earlier run of the online
	// sequence that stopped before its last step dropped it. The sequence
	// resumes at the helper's validation instead of adding it again. A
	// column absent from the map has no such helper, or the fact was not
	// read, as in an offline lint.
	NotNullHelpers map[string]bool
	// Storage reports whether the table has storage of its own: a heap for
	// an ordinary table or a partition, none for a partitioned parent.
	// StorageUnread when the fact was not read, as in an offline lint.
	Storage TableStorage
	// Tablespaces maps the tablespace a SET TABLESPACE on a partitioned
	// parent names to whether the connected role may name it
	// (preflight.ReadTablespaceUse). A name absent from the map was not
	// read, as in an offline lint or a host that builds Facts itself, or for
	// a table with storage, whose move routes to copy-and-swap; on a
	// partitioned parent an unread name keeps the metadata-only route marked
	// unverified, and the server's own check at execution remains the
	// backstop.
	Tablespaces map[string]preflight.TablespaceUse
	// SessionTimeZone is the TimeZone setting the engine's sessions run
	// with (preflight.SessionTimeZone): the zone a change between
	// timestamp and timestamptz reads every stored value in. Empty when
	// the fact was not read, as in an offline lint.
	SessionTimeZone string
	// KeyedColumns are the columns an index or a foreign key reads, on
	// the table or on a table below it (preflight.KeyedColumns). Nil when
	// the fact was not read, as in an offline lint; a column absent from a
	// non-nil map has no index and no foreign key.
	KeyedColumns map[string]bool
	// CheckedColumns are the columns a CHECK constraint reads, on the table
	// or on a table below it (preflight.CheckedColumns). Nil when the fact
	// was not read; a column absent from a non-nil map has no CHECK.
	CheckedColumns map[string]bool
	// PartitionedIndexes maps each column of a partitioned parent that one
	// of its partitioned indexes reads to those indexes
	// (preflight.PartitionedIndexes): a type change on one rebuilds every
	// partition's attached index under the change's exclusive lock, even a
	// change PostgreSQL relabels. Nil when the fact was not read; a column
	// absent from a non-nil map has no partitioned index.
	PartitionedIndexes map[string][]preflight.PartitionedIndex
	// DefaultsRunNoUserCode names the columns whose SET DEFAULT in the
	// statement the server proved refers to nothing a user defined
	// (preflight.ProveExpressions). A column absent from the map is
	// unproven.
	DefaultsRunNoUserCode map[string]bool
	// ChecksRunNoUserCode maps the name of each CHECK the statement adds,
	// as the statement spells it, to whether the server proved it refers to
	// nothing a user defined (preflight.ProveExpressions). A name absent
	// from the map is unproven.
	ChecksRunNoUserCode map[string]bool
	// ValidatedNotNull names the columns a validated CHECK (column IS NOT
	// NULL) covers on the table and every table below it
	// (preflight.ValidatedNotNullColumns), so SET NOT NULL reads no row.
	// A column absent from the map is unproven.
	ValidatedNotNull map[string]bool
	// NotNullColumns names the columns already NOT NULL, by a valid NOT
	// NULL, on the table and every table below it
	// (preflight.NotNullColumns), so SET NOT NULL changes nothing. A
	// column absent from the map allows NULL somewhere in the tree, or the
	// fact was not read, as in an offline lint. Set it only together with
	// NotNullHelpers, read from the same table: a column NOT NULL whose
	// helper CHECK an earlier run left still takes the sequence, which drops
	// the helper, and without NotNullHelpers it is taken for a no-op and the
	// helper stays (NotNullAlreadyHeld).
	NotNullColumns map[string]bool
	// Publishing names the publications that send the table's changes,
	// or a new table's, and the pgoutput slots that may read them
	// (preflight.ReadTablePublishing, preflight.ReadNewTablePublishing).
	// The zero value names none, as when the fact was not read in an
	// offline lint.
	Publishing preflight.Publishing
}

// TableStorage is what a live read says about a table's own storage.
type TableStorage uint8

const (
	// StorageUnread means the fact was not read, as in an offline lint.
	StorageUnread TableStorage = iota
	// StorageHeap is an ordinary table or a partition, whose rows live in
	// a heap of its own.
	StorageHeap
	// StoragePartitionedParent is a partitioned parent, which has no
	// storage of its own; its rows live in its partitions.
	StoragePartitionedParent
)

// FactsFrom extracts the facts a live introspection model provides: the
// canonical type of every live column, the collation of every column that
// has one of its own, and what the table's replica identity keys on. Every
// front door — the declarative diff and the imperative dry-run — extracts
// facts through this one function so equivalent changes classify
// identically.
func FactsFrom(live schemadiff.Model) Facts {
	types := make(map[string]string, len(live.Columns))
	collations := make(map[string]string)
	for _, col := range live.Columns {
		types[col.Name] = col.Type
		if col.Collation != "" {
			collations[col.Name] = col.Collation
		}
	}
	storage := StorageHeap
	if live.PartitionKey != "" {
		storage = StoragePartitionedParent
	}
	return Facts{ColumnTypes: types, ColumnCollations: collations, ReplicaIdentity: live.ReplicaIdentity,
		Storage: storage, CheckConstraints: checkConstraints(live.Constraints)}
}

// checkConstraints names the CHECK constraints among cons: the server
// decompiles a CHECK, and only a CHECK, to a definition that starts with
// "CHECK ".
func checkConstraints(cons []schemadiff.Constraint) map[string]bool {
	checks := make(map[string]bool)
	for _, con := range cons {
		if !con.ForeignKey && strings.HasPrefix(con.Def, "CHECK ") {
			checks[con.Name] = true
		}
	}
	return checks
}

// ColumnDependents maps a column to the objects that depend on it, read
// for each set of tables an ALTER COLUMN TYPE or DROP COLUMN reaches
// (preflight.ReadColumnDependents). A column absent from a map has none,
// or the facts were not read, as in an offline lint; either way the
// server's own refusal at execution remains the backstop.
type ColumnDependents struct {
	// Tree covers the table and every table below it, which is what a
	// recursive ALTER COLUMN TYPE changes.
	Tree map[string][]string
	// Drop covers the tables whose copy of the column a recursive DROP
	// COLUMN drops: a child that declares the column itself or also
	// inherits it from a table outside the drop keeps its copy.
	Drop map[string][]string
	// Own covers the table alone, which is all an ALTER TABLE ONLY
	// changes.
	Own map[string][]string
}

// reached returns the dependents of the column op retypes or drops
// (dependentsReached).
func (c ColumnDependents) reached(op statement.Op) []string {
	return dependentsReached(op, c.Tree, c.Drop, c.Own)
}

// viewsReadingColumn returns the views that read the column op retypes or
// drops (dependentsReached).
func viewsReadingColumn(op statement.Op, facts Facts) []string {
	return dependentsReached(op, facts.DependentViews, facts.DropDependentViews, facts.OwnDependentViews)
}

// policiesReadingColumn returns the policies that read the column op
// retypes or drops (dependentsReached).
func policiesReadingColumn(op statement.Op, facts Facts) []string {
	return dependentsReached(op, facts.DependentPolicies, facts.DropDependentPolicies, facts.OwnDependentPolicies)
}

// dependentsReached returns the dependents that read the column op
// retypes or drops: the two column changes PostgreSQL refuses while a
// view, a policy, a trigger, a publication, a generated column, or a
// partition key reads the column. A rename is not one of them, since each follows the column. Under ONLY the change stops at
// the table, so only its own dependents count, and a recursive drop
// counts only the copies of the column it drops.
func dependentsReached(op statement.Op, tree, drop, own map[string][]string) []string {
	switch {
	case op.Kind != statement.OpAlterColumnType && op.Kind != statement.OpDropColumn:
		return nil
	case op.Only:
		return own[op.Column]
	case op.Kind == statement.OpDropColumn:
		return drop[op.Column]
	default:
		return tree[op.Column]
	}
}

// dependentFix picks the manual path for a change that dependents block:
// a drop needs them rewritten, and a type change is judged by what the
// conversion itself costs, whatever else also blocks it.
func dependentFix(op statement.Op, facts Facts) DependentFix {
	if op.Kind == statement.OpDropColumn {
		return DependentFixRewriteDependents
	}
	// The operator runs the manual path in a session of their own, whose
	// time zone the plan did not read, so a change between timestamp and
	// timestamptz is not promised to stay in place there.
	if swapsTimeZone(op, facts) {
		return DependentFixExpandContract
	}
	if route, _, _ := classifyTypeChange(op, facts); route == RouteNative {
		return DependentFixRecreateAroundChange
	}
	return DependentFixExpandContract
}

// NotNullWithoutDefaultHelp is the operator-facing manual path for a
// not-null-without-default decision.
const NotNullWithoutDefaultHelp = "Give the column a constant DEFAULT, which PostgreSQL stores without rewriting the table, " +
	"or add it without NOT NULL, backfill it, then set NOT NULL"

// ColumnLimitSubject names what is at the column limit for a column-limit
// decision: the table itself, its partitions or inheritance children that have
// used the most numbers, or both. When numbers are left it says how many, so
// a refusal of the adds past them agrees with the help's offer to add fewer.
func ColumnLimitSubject(numbers *preflight.ColumnNumbers) string {
	full := fmt.Sprintf("all %d of PostgreSQL's column numbers", preflight.MaxColumnNumber)
	if numbers != nil && numbers.Left > 0 {
		full = fmt.Sprintf("all but %d of PostgreSQL's %d column numbers", numbers.Left, preflight.MaxColumnNumber)
	}
	root, children := columnLimitTables(numbers)
	switch {
	case len(children) == 0:
		return "a table that has used " + full
	case root:
		return fmt.Sprintf("a table that has used %s, as have its %s", full, childrenPhrase(children))
	case len(children) == 1:
		return fmt.Sprintf("a table whose %s has used %s", childrenPhrase(children), full)
	default:
		return fmt.Sprintf("a table whose %s have used %s", childrenPhrase(children), full)
	}
}

// ColumnLimitHelp is the operator-facing manual path for a column-limit
// decision: ColumnLimitFix, then, when the table has no number left, the
// state that holds until the rebuild.
func ColumnLimitHelp(numbers *preflight.ColumnNumbers) string {
	fix := ColumnLimitFix(numbers)
	if numbers != nil && numbers.Left == 0 {
		return fix + ". Until then no column number is free"
	}
	return fix
}

// ColumnLimitFix is the fix for a column-limit decision as one sentence:
// rebuild the tables at the limit, since copying a table gives back the
// numbers its dropped columns hold, or add fewer columns when the table has a
// number left for some. Without the read it names the table alone. A caller
// whose own sentence already says every number is used takes it without the
// state ColumnLimitHelp closes on.
func ColumnLimitFix(numbers *preflight.ColumnNumbers) string {
	const givesBack = "which gives back the numbers its dropped columns hold (VACUUM FULL does not)"
	root, children := columnLimitTables(numbers)
	var rebuild string
	switch {
	case len(children) == 0:
		rebuild = "Copy the table into a new one, " + givesBack
	case root:
		rebuild = "Copy the table into a new one, " + givesBack + ", and copy its " + childrenPhrase(children) + " the same way"
	case len(children) == 1 && children[0].Partition:
		rebuild = "Copy partition " + children[0].Name + " into a new table, " + givesBack +
			", then detach the partition and attach the copy in its place"
	case len(children) == 1:
		rebuild = "Copy inheritance child " + children[0].Name + " into a new table, " + givesBack +
			", then make the copy inherit from the same parent in its place"
	default:
		rebuild = "Copy each of the " + childrenPhrase(children) + " into a new table, " + givesBack +
			", then put each copy in its table's place: detach a partition and attach its copy, or make a child's copy inherit from the same parent"
	}
	switch {
	case numbers == nil, numbers.Left == 0:
		return rebuild
	case numbers.Left == 1:
		return rebuild + ", or add at most 1 column"
	default:
		return fmt.Sprintf("%s, or add at most %d columns", rebuild, numbers.Left)
	}
}

// columnLimitTables splits the tables at the column limit into whether the
// table the statement alters is one of them and its partitions or inheritance
// children that are.
func columnLimitTables(numbers *preflight.ColumnNumbers) (root bool, children []preflight.FullTable) {
	if numbers == nil {
		return false, nil
	}
	for _, t := range numbers.Fullest {
		if t.Root {
			root = true
			continue
		}
		children = append(children, t)
	}
	return root, children
}

// childrenPhrase names partitions or inheritance children with the noun that
// fits them: "partition "s"."p1"", "partitions "s"."p1", "s"."p2"", or
// "inheritance children ..." once any of them is not a partition.
func childrenPhrase(children []preflight.FullTable) string {
	names := make([]string, 0, len(children))
	partitions := true
	for _, t := range children {
		names = append(names, t.Name)
		partitions = partitions && t.Partition
	}
	noun := map[bool]string{true: "partition", false: "inheritance child"}[partitions]
	if len(children) > 1 {
		noun = map[bool]string{true: "partitions", false: "inheritance children"}[partitions]
	}
	return noun + " " + strings.Join(names, ", ")
}

// ColumnsPastLimit names the columns ops add once no column number is left,
// given the numbers left before ops run, and returns how many are left after
// them. columns are the table's live columns: adding one it already has
// takes no number, unless an earlier operation of ops drops it. A dropped
// column does not give its number back.
func ColumnsPastLimit(ops []statement.Op, columns map[string]string, left int) (map[string]bool, int) {
	dropped := map[string]bool{}
	var past map[string]bool
	for _, op := range ops {
		switch op.Kind {
		case statement.OpDropColumn:
			dropped[op.Column] = true
			continue
		case statement.OpAddColumn:
		default:
			continue
		}
		if _, exists := columns[op.Column]; exists && !dropped[op.Column] {
			continue
		}
		if left > 0 {
			left--
			continue
		}
		if past == nil {
			past = map[string]bool{}
		}
		past[op.Column] = true
	}
	return past, left
}

// NotNullFromTypeHelp is the operator-facing manual path for a
// not-null-without-default decision whose NOT NULL comes from the column's
// type, typeName, a domain. Neither manual path of NotNullWithoutDefaultHelp
// exists for it: the column cannot be added without NOT NULL, and
// PostgreSQL rewrites the table to check every row against a domain with
// constraints, whatever default the column is given. The NOT NULL may be
// declared by a domain the named one is defined over rather than by the
// named one itself.
func NotNullFromTypeHelp(typeName string) string {
	return "The column's type, " + typeName + ", is a domain that makes it NOT NULL, so the column needs a default. " +
		"With one, PostgreSQL rewrites the table to check every row against the domain. " + domainBaseTypePath
}

// ConstrainedTypeHelp is the operator-facing manual path for adding a
// column whose type, typeName, is a domain with constraints: PostgreSQL
// rewrites the table to check every row against them, whatever default the
// column is given.
func ConstrainedTypeHelp(typeName string) string {
	return "The column's type, " + typeName + ", is a domain with constraints, and PostgreSQL rewrites the table " +
		"to check every row against them whatever default the column is given. " + domainBaseTypePath
}

// domainBaseTypePath is the manual path for adding a column of a domain
// with constraints: the column takes the type the domain chain ends in and
// carries the chain's constraints itself, in forms PostgreSQL adds without
// a rewrite. A domain can be defined over another domain, whose
// constraints it inherits, so the type to use is the first one in the
// chain that is not a domain, and the constraints are those of every
// domain in it.
const domainBaseTypePath = "Add the column with the type the domain is defined over instead " +
	"(for a domain over another domain, the first type in the chain that is not a domain), " +
	"with NOT NULL and a constant DEFAULT if a domain in the chain declares NOT NULL. " +
	"Add each CHECK the chain declares as NOT VALID, then VALIDATE CONSTRAINT"

// notNullFromType returns the type op spells for its column when that type
// is what makes the added column NOT NULL: the column spells neither NOT
// NULL nor PRIMARY KEY, so only its type can. It returns "" otherwise.
func notNullFromType(op statement.Op) string {
	if op.DeclaresNotNull || slices.Contains(op.InlineConstraints, statement.ConstraintPrimaryKey) {
		return ""
	}
	return spelledType(op)
}

// spelledType is the added column's type as op spells it, schema-qualified
// when the statement qualifies it, with every identifier quoted so a name
// holding a dot or capitals reads unambiguously.
func spelledType(op statement.Op) string {
	if op.NewTypeSchema != "" {
		return pgx.Identifier{op.NewTypeSchema, op.NewType}.Sanitize()
	}
	return pgx.Identifier{op.NewType}.Sanitize()
}

// NullFillCandidates names the columns the operations of one ALTER TABLE
// add with no DEFAULT of their own, the ones whose existing rows may be
// left NULL: a front door reads Facts.NullFilledColumns only for these.
// The statement need not spell NOT NULL, since the column's domain or an
// inline PRIMARY KEY can make it NOT NULL, so the server's probe decides
// which candidates PostgreSQL would refuse. columns are the table's live
// columns. A column the table already has is skipped by ADD COLUMN IF NOT
// EXISTS, and refused as a duplicate otherwise, so neither fills anything,
// unless an earlier operation of the same statement drops it, which makes
// the add a new column again.
func NullFillCandidates(ops []statement.Op, columns map[string]string) []string {
	dropped := map[string]bool{}
	var candidates []string
	for _, op := range ops {
		if op.Kind == statement.OpDropColumn {
			dropped[op.Column] = true
			continue
		}
		if op.Kind != statement.OpAddColumn || op.Default != statement.DefaultNone || op.GeneratedStored {
			continue
		}
		if _, exists := columns[op.Column]; exists && !dropped[op.Column] {
			continue
		}
		candidates = append(candidates, op.Column)
	}
	return candidates
}

// fillsNotNullWithNull reports whether op adds a NOT NULL column that
// PostgreSQL would refuse because a row of the table would hold NULL in
// it.
func fillsNotNullWithNull(op statement.Op, facts Facts) bool {
	return op.Kind == statement.OpAddColumn && facts.NullFilledColumns[op.Column]
}

// addColumnProof returns what the server proved about adding op's
// column, or "" when no proof was run.
func addColumnProof(op statement.Op, facts Facts) statement.AddColumnProof {
	return facts.AddColumnProofs[op.Column]
}

// addsInPlace reports whether the server proved the column adds without
// rewriting the table, whether or not it then scans it to check a NOT
// NULL.
func addsInPlace(proof statement.AddColumnProof) bool {
	return proof == statement.AddColumnInPlace || proof == statement.AddColumnInPlaceScans ||
		proof == statement.AddColumnInPlaceRunsUserCode
}

// addsOnCatalogAlone reports whether adding op's column is proven to cost
// the same on a table of any size: the probe proved it adds in place,
// evaluating nothing a user defined (statement.AddColumnInPlace). A
// default the server stores in the catalog, a constant or a non-volatile
// expression such as now(), is evaluated once under the table's lock, so
// with only built-in code in it the cost does not grow with the table.
// Whether the server stores it or rewrites the table depends on the
// expression's volatility, a property of the functions it resolves to,
// and the probe resolves them on the path the executor runs the statement
// under. A volatile default rewrites the table and is never proven.
func addsOnCatalogAlone(op statement.Op, facts Facts) bool {
	return addColumnProof(op, facts) == statement.AddColumnInPlace
}

// ProvenCatalogOnly reports whether every decision is an operation
// PostgreSQL is certain to run on the catalog alone (see
// Decision.ProvenCatalogOnly), so running them costs the same on a table of
// any size. An empty plan proves nothing and reports false.
func ProvenCatalogOnly(decisions []Decision) bool {
	if len(decisions) == 0 {
		return false
	}
	for _, d := range decisions {
		if !d.ProvenCatalogOnly {
			return false
		}
	}
	return true
}

// unprovenRewriteReason names the only cause the statement's shape leaves
// for a rewrite nothing proved: an expression default may be computed for
// every row, and without one only the column's type can rewrite.
func unprovenRewriteReason(op statement.Op) Reason {
	if op.Default == statement.DefaultExpression {
		return ReasonVolatileDefault
	}
	return ReasonTypeRewrite
}

// Classify parses one statement and routes each of its operations. A parse
// failure is an error; an unrecognized operation is not — it comes back as
// a refuse decision so the caller can render the whole plan.
func Classify(sql string, facts Facts) (Plan, error) {
	st, err := statement.ParseOne(sql)
	if err != nil {
		return Plan{}, err
	}
	ops, err := statement.ParseOps(sql)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Statement: sql, Route: RouteNative}
	// PostgreSQL runs every drop of an ALTER TABLE before its other
	// operations, wherever the drop is written, and runs the drops
	// themselves in the order written. So a drop sees only the generated
	// columns the drops written before it remove, and every other
	// operation sees all of them removed.
	afterDrops := withoutDroppedGeneratedColumns(ops, facts)
	// Safer rewrites are only constructed for single-operation statements:
	// a partial rewrite of a multi-operation ALTER would be misleading. The
	// one multi-operation exception is a CHECK replaced under its own name,
	// whose sequence rewrites the whole statement (replacesCheck); every
	// other multi-operation statement with a blocking operation keeps no
	// sequence and is refused as rewrite-required.
	single := len(ops) == 1
	replacing := replacesCheck(ops, facts)
	for i, op := range ops {
		opFacts := afterDrops
		if op.Kind == statement.OpDropColumn {
			opFacts = withoutDroppedGeneratedColumns(ops[:i], facts)
		}
		d := classifyOp(op, st, opFacts, sql, single)
		replacement := replacing && op.Kind == statement.OpAddConstraint
		if replacement {
			d = withCheckReplacement(d, op, st, sql, opFacts)
		}
		if !single && !replacement {
			// A sequence stands for the whole statement (the router runs
			// it in the statement's place), so one built for a single
			// operation of several would drop the others. Whatever a
			// constructor returned, the decision keeps none and the
			// statement keeps its refusal.
			d.SaferSQL, d.CatalogOnlySteps = nil, nil
		}
		d.StopsSubscriptions, d.MayStallSubscriptions = subscriptionsReached(op, d.Reason, facts.Subscriptions)
		if op.Kind == statement.OpValidateConstraint && !allTakeShareUpdateExclusiveOnly(ops) {
			// One ALTER TABLE holds the strongest lock any of its
			// operations needs for the whole statement, so the
			// validation scan runs under it: blocking, and only online
			// beside operations that block neither reads nor writes.
			d.Reason = ReasonSaferIdiom
		}
		if len(d.SaferSQL) > 0 {
			// Stamped here, in the one place every decision passes
			// through, so a constructed sequence can never ship without
			// its execution contract.
			d.SaferSQLExecution = ExecutionAutocommit
		}
		d.ReplicatingPublications, d.ReplicationSlots = publishingReached(op, facts.Publishing)
		plan.Route = worse(plan.Route, d.Route)
		plan.Decisions = append(plan.Decisions, d)
	}
	return plan, nil
}

// subscriptionsReached returns the subscriptions whose replication op
// stops, or else those whose replication a later row can stall, among the
// subscriptions that write a table op reaches: the table alone under
// ONLY, the table and every table below it otherwise. reason is how the
// planner routed op, which proves a binary-coercible retype a relabel the
// subscriber's column takes every value it took before.
func subscriptionsReached(op statement.Op, reason Reason, subs preflight.Subscriptions) (stops, mayStall []string) {
	reached := subs.Tree
	if op.Only {
		reached = subs.Own
	}
	switch {
	case len(reached) == 0:
		return nil, nil
	case op.Kind == statement.OpAlterColumnType && reason == ReasonBinaryCoercible:
		// The new type accepts every value of the old one, which already
		// accepts everything the publisher sends.
		return nil, nil
	case op.Kind == statement.OpSetNotNull && reason == ReasonMetadataOnly:
		// The column is already NOT NULL (NotNullAlreadyHeld), so the
		// subscriber's table already refuses what it will refuse after.
		return nil, nil
	case stopsReplication(op), subs.DropsIdentity(op.Kind, op.Name, op.Indexes):
		return reached, nil
	case mayStallReplication(op):
		return nil, reached
	}
	return nil, nil
}

// stopsReplication reports whether op leaves a subscriber's table unable
// to take a change its publisher sends as it sends it now. The apply
// worker finds the table by the publisher's schema and table name, and
// each column by the publisher's column name, so a rename or a move of
// either stops it. So does a column the publisher sends being dropped or
// retyped, or a column becoming NOT NULL that the publisher may send NULL
// in, or does not send at all because it does not have it. An added NOT
// NULL column with no DEFAULT is the last case; a NOT NULL that only the
// column's domain spells is not seen.
func stopsReplication(op statement.Op) bool {
	switch op.Kind {
	case statement.OpDropColumn, statement.OpAlterColumnType, statement.OpSetNotNull,
		statement.OpRenameColumn, statement.OpRenameTable, statement.OpSetSchema:
		return true
	case statement.OpAddConstraint:
		return op.Constraint == statement.ConstraintNotNull
	case statement.OpAddColumn:
		return addsNotNullColumnWithoutDefault(op)
	}
	return false
}

// addsNotNullColumnWithoutDefault reports whether the add-column op adds
// a column that is NOT NULL, declared or as part of a primary key, with no
// DEFAULT and no stored generation to fill it: a row the publisher sends
// without the column then fails it.
func addsNotNullColumnWithoutDefault(op statement.Op) bool {
	if op.Default != statement.DefaultNone || op.GeneratedStored {
		return false
	}
	return op.DeclaresNotNull || slices.Contains(op.InlineConstraints, statement.ConstraintPrimaryKey)
}

// mayStallReplication reports whether op adds a rule a row the publisher
// sends later can break: a primary key, unique, CHECK or exclusion
// constraint built with the statement, or a unique index. A subscriber's apply worker runs as a
// replica, so it fires no foreign key's triggers, and a foreign key does
// not count.
func mayStallReplication(op statement.Op) bool {
	switch op.Kind {
	case statement.OpAddConstraint:
		// USING INDEX promotes a unique index the table already has, whose
		// rule already holds.
		return !op.UsingIndex && constraintRuleRowsCanBreak(op.Constraint)
	case statement.OpCreateIndex:
		return op.Unique
	case statement.OpAddColumn:
		return slices.ContainsFunc(op.InlineConstraints, constraintRuleRowsCanBreak)
	}
	return false
}

// constraintRuleRowsCanBreak reports whether a constraint of kind adds a
// rule a row the subscriber's apply worker writes can break. A foreign key
// does not, since the worker fires no foreign key's triggers, and a NOT
// NULL stops replication outright instead (see stopsReplication).
func constraintRuleRowsCanBreak(kind statement.ConstraintKind) bool {
	return kind != statement.ConstraintForeignKey && kind != statement.ConstraintNotNull
}

// FactsAfter returns facts as they stand once sql has run: the generated
// columns it drops no longer block a later statement's change to the
// columns they read.
func FactsAfter(sql string, facts Facts) (Facts, error) {
	ops, err := statement.ParseOps(sql)
	if err != nil {
		return Facts{}, err
	}
	return withoutDroppedGeneratedColumns(ops, facts), nil
}

// withoutDroppedGeneratedColumns removes, from the generated columns that
// read each column, the copies the drops among ops remove. A copy the drop
// does not reach, such as a child's under ONLY or one the child declares
// itself, stays.
func withoutDroppedGeneratedColumns(ops []statement.Op, facts Facts) Facts {
	dropped := map[string]bool{}
	for _, op := range ops {
		if op.Kind != statement.OpDropColumn {
			continue
		}
		for _, name := range facts.GeneratedColumnCopies.reached(op) {
			dropped[name] = true
		}
	}
	if len(dropped) == 0 {
		return facts
	}
	g := facts.DependentGeneratedColumns
	facts.DependentGeneratedColumns = ColumnDependents{
		Tree: withoutNames(g.Tree, dropped),
		Drop: withoutNames(g.Drop, dropped),
		Own:  withoutNames(g.Own, dropped),
	}
	return facts
}

// withoutNames copies deps without the named dependents, leaving out a
// column none remain for.
func withoutNames(deps map[string][]string, names map[string]bool) map[string][]string {
	out := make(map[string][]string, len(deps))
	for column, objects := range deps {
		kept := slices.DeleteFunc(slices.Clone(objects), func(name string) bool { return names[name] })
		if len(kept) > 0 {
			out[column] = kept
		}
	}
	return out
}

// withoutInheritedCopies leaves out of generated the copies that dropping
// the table's own copy of the same generated column removes. PostgreSQL
// refuses to drop an inherited copy on its own, so naming one would point
// the operator at a drop that fails.
func withoutInheritedCopies(generated []string, copies ColumnDependents) []string {
	named := map[string]bool{}
	for _, name := range generated {
		named[name] = true
	}
	removed := map[string]bool{}
	for column, own := range copies.Own {
		if len(own) != 1 || !named[own[0]] {
			continue
		}
		for _, name := range copies.Drop[column] {
			if name != own[0] {
				removed[name] = true
			}
		}
	}
	if len(removed) == 0 {
		return generated
	}
	return slices.DeleteFunc(slices.Clone(generated), func(name string) bool { return removed[name] })
}

// dependentReason is the refusal reason for the first kind of dependent
// that blocks d, in the order views, policies, triggers, rules,
// publications, generated columns.
func dependentReason(d Decision) (Reason, bool) {
	switch {
	case len(d.DependentViews) > 0:
		return ReasonDependentView, true
	case len(d.DependentPolicies) > 0:
		return ReasonDependentPolicy, true
	case len(d.DependentTriggers) > 0:
		return ReasonDependentTrigger, true
	case len(d.DependentRules) > 0:
		return ReasonDependentRule, true
	case len(d.DependentPublications) > 0:
		return ReasonDependentPublication, true
	case len(d.DependentGeneratedColumns) > 0:
		return ReasonDependentGeneratedColumn, true
	}
	return "", false
}

// allTakeShareUpdateExclusiveOnly reports a statement whose every
// operation takes SHARE UPDATE EXCLUSIVE and nothing stronger, so a
// validation scan among them blocks neither reads nor writes.
func allTakeShareUpdateExclusiveOnly(ops []statement.Op) bool {
	for _, op := range ops {
		if !op.TakesShareUpdateExclusiveOnly() {
			return false
		}
	}
	return true
}

// classifyOp routes one operation per the reference table.
func classifyOp(op statement.Op, st statement.Statement, facts Facts, sql string, single bool) Decision {
	d := Decision{Operation: op.Describe(), Kind: op.Kind, Destructive: destructiveOp(op.Kind)}
	if facts.ReplicaIdentity.DroppedBy(op) {
		d.Route, d.Reason = RouteRefuse, ReasonReplicaIdentity
		return d
	}
	if op.Cascade {
		d.Route, d.Reason = RouteRefuse, ReasonCascadingDrop
		return d
	}
	// A partition key comes first among the dependents: no other object
	// can be moved aside to let the change run.
	if tables := facts.PartitionKeys.reached(op); len(tables) > 0 {
		d.Route, d.Reason, d.PartitionKeyTables = RouteRefuse, ReasonPartitionKey, tables
		return d
	}
	// Every kind of dependent that blocks the change is named, so the
	// manual path clears all of them; the reason is the first kind.
	d.DependentViews = viewsReadingColumn(op, facts)
	d.DependentViewDropOrder = viewDropOrder(d.DependentViews, facts.ViewReaders)
	for _, name := range slices.Concat(d.DependentViews, d.DependentViewDropOrder) {
		if slices.Contains(facts.MaterializedViews, name) && !slices.Contains(d.DependentMaterializedViews, name) {
			d.DependentMaterializedViews = append(d.DependentMaterializedViews, name)
		}
	}
	if len(d.DependentMaterializedViews) == 0 {
		d.DependentMaterializedViews = nil
	}
	d.DependentPolicies = policiesReadingColumn(op, facts)
	d.DependentTriggers = facts.DependentTriggers.reached(op)
	d.DependentRules = facts.DependentRules.reached(op)
	d.TriggerReads = facts.TriggerReads.reached(op)
	d.UncheckedTriggers = facts.UncheckedTriggers.reached(op)
	d.DependentPublications = facts.DependentPublications.reached(op)
	d.DependentGeneratedColumns = withoutInheritedCopies(facts.DependentGeneratedColumns.reached(op), facts.GeneratedColumnCopies)
	if len(d.DependentViews) > 0 || len(d.DependentPolicies) > 0 || len(d.DependentTriggers) > 0 || len(d.DependentRules) > 0 {
		d.DependentFix = dependentFix(op, facts)
	}
	if reason, blocked := dependentReason(d); blocked {
		d.Route, d.Reason = RouteRefuse, reason
		return d
	}
	switch op.Kind {
	case statement.OpCreateTable:
		if op.PartitionOf {
			// Creating a partition locks the partitioned parent ACCESS
			// EXCLUSIVE — briefly and without a scan, but it queues behind
			// any long-running query and then blocks every reader of the
			// parent while held.
			d.Route, d.Reason = RouteNative, ReasonPartitionParentLock
		} else {
			// A brand-new standalone table has no readers to lock out.
			d.Route, d.Reason = RouteNative, ReasonMetadataOnly
		}

	case statement.OpAddColumn:
		switch {
		case hasUnrecognizedConstraint(op.InlineConstraints):
			d.Route, d.Reason = RouteRefuse, ReasonUnsupportedOperation
		case facts.ColumnLimitReached[op.Column]:
			// Checked ahead of the adds that route to copy-and-swap only
			// because no backend carries an added column yet. The shadow is
			// a LIKE clone with fresh column numbers, so once a backend does,
			// the copy is the rebuild this refusal's help recommends, and
			// those adds belong ahead of this case.
			numbers := facts.ColumnNumbers
			d.Route, d.Reason, d.ColumnLimit = RouteRefuse, ReasonColumnLimit, &numbers
		case fillsNotNullWithNull(op, facts):
			d.Route, d.Reason, d.NotNullFromType = RouteRefuse, ReasonNotNullWithoutDefault, notNullFromType(op)
			d.Column = op.Column
		case op.GeneratedStored:
			d.Route, d.Reason = RouteCopyAndSwap, ReasonGeneratedStored
		case addColumnProof(op, facts) == statement.AddColumnDefaultRewrites:
			d.Route, d.Reason = RouteCopyAndSwap, ReasonVolatileDefault
		case addColumnProof(op, facts) == statement.AddColumnTypeRewrites:
			d.Route, d.Reason, d.ConstrainedType = RouteCopyAndSwap, ReasonTypeRewrite, spelledType(op)
		case addColumnProof(op, facts) == statement.AddColumnUnproven:
			d.Route, d.Reason, d.Unverified, d.ProbeLocked = RouteCopyAndSwap, unprovenRewriteReason(op), true, true
		case addColumnProof(op, facts) == statement.AddColumnDefaultNotProbed:
			// The type alone adds in place, and the default, which can read
			// data, was never evaluated, so whether it is computed for every
			// row is unknown, however it is written. Planning again proves
			// nothing more.
			d.Route, d.Reason, d.Unverified = RouteCopyAndSwap, ReasonVolatileDefault, true
		case op.Default == statement.DefaultExpression && !addsInPlace(addColumnProof(op, facts)):
			// No proof was run, as in an offline lint: the default may be
			// computed for every row.
			d.Route, d.Reason, d.Unverified = RouteCopyAndSwap, ReasonVolatileDefault, true
		case len(op.InlineConstraints) > 0:
			// An inline UNIQUE / PRIMARY KEY / FOREIGN KEY / CHECK does the
			// same index build or validation as its ADD CONSTRAINT form,
			// under the ADD COLUMN's ACCESS EXCLUSIVE lock. The safer path
			// splits the column addition from an online constraint build.
			// The planner constructs that split for a single-operation add
			// whose inline constraints are plain CHECKs (inlineCheckSequence);
			// for an inline UNIQUE, PRIMARY KEY, or FOREIGN KEY, a NO INHERIT
			// CHECK, or a multi-operation statement the decision carries no
			// rewrite and routing fails closed.
			d.Route, d.Reason = RouteNative, ReasonSaferIdiom
			if single {
				d.SaferSQL = inlineCheckSequence(op, st, sql, facts)
			}
		case op.Default != statement.DefaultNone:
			// A constant, or an expression the server proved it stores
			// in the catalog.
			d.Route, d.Reason = RouteNative, ReasonFastDefault
			d.ProvenCatalogOnly = addsOnCatalogAlone(op, facts)
		default:
			d.Route, d.Reason = RouteNative, ReasonMetadataOnly
			d.ProvenCatalogOnly = addsOnCatalogAlone(op, facts)
		}

	case statement.OpDropColumn, statement.OpDropDefault,
		statement.OpDropNotNull, statement.OpDropConstraint:
		// PostgreSQL never touches the table's rows for these and runs no
		// user code: a dropped column is only marked dropped, a dropped
		// default applies to rows written later, and dropping a NOT NULL
		// or a constraint has nothing to check. An index the drop takes
		// with it is removed as a file, not read.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly
		d.ProvenCatalogOnly = true

	case statement.OpSetIdentity:
		// The identity kind is a flag on the column's catalog row. The
		// column's sequence and the table's rows are not touched, and no
		// user code runs. Rows written later are checked against the new
		// kind: GENERATED ALWAYS refuses an explicit value for the column.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly
		d.ProvenCatalogOnly = true

	case statement.OpSetDefault:
		// The new default applies to rows written later, so no row is
		// read. The server coerces the expression to the column's type
		// under the lock, and for a user-defined base type that runs the
		// type's input function, which can read any table. So it is proven
		// catalog-only only when the server proved the column's type and
		// the expression refer to nothing a user defined.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly
		d.ProvenCatalogOnly = facts.DefaultsRunNoUserCode[op.Column]

	case statement.OpSetColumnOptions, statement.OpSetRelOptions,
		statement.OpSetSchema:
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly

	case statement.OpRenameColumn, statement.OpRenameTable:
		// Metadata-only for PostgreSQL, but not for the application: a
		// rename cannot land atomically across deployed instances, so
		// code querying the old name breaks the instant it commits. The
		// submitted form is not executable as submitted, so the router
		// marks the statement rewrite-required and the typed guidance
		// names the safe sequence; the acknowledged override is the one
		// way to run the rename itself.
		d.Route, d.Reason = RouteNative, ReasonAppBreakingRename

	case statement.OpRenameIndex:
		// Ordinary SQL names tables and columns, not indexes, so an index
		// rename is metadata-only. An index that backs a primary-key,
		// unique, or exclusion constraint is the exception: renaming it
		// renames the constraint, which ON CONFLICT ON CONSTRAINT and
		// error handling name, so it breaks the application like a column
		// rename does. Without the live fact — an offline lint — the
		// rename classifies as metadata-only, and the executor re-checks
		// the constraint under the table's lock before it runs. Either way
		// the rename changes only the catalog's names: it reads no row of
		// the table and runs no user code.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly
		d.ProvenCatalogOnly = true
		if facts.RenamedIndexConstraint != "" {
			d.Reason = ReasonAppBreakingRename
		}

	case statement.OpAlterColumnType:
		d.Route, d.Reason, d.Unverified = classifyTypeChange(op, facts)
		d.LiveType = facts.ColumnTypes[op.Column]
		d.RebuildsPartitionedIndexes = rebuildsPartitionedIndexes(op, facts)
		if swapsTimeZone(op, facts) {
			d.ReadsInTimeZone = facts.SessionTimeZone
		}
		d.ProvenCatalogOnly = relabelsOnCatalogAlone(op, d.Reason, facts)

	case statement.OpSetNotNull:
		// Native pattern: prove the invariant with a NOT VALID CHECK plus
		// an online VALIDATE, then SET NOT NULL is a catalog flip (PG 12+).
		// A validated CHECK (column IS NOT NULL) already on every table of
		// the tree makes the flip catalog-only on its own, but only when
		// SET NOT NULL is the statement's one operation. The facts were read
		// before the statement runs, and another operation in it can drop
		// that check: PostgreSQL runs a DROP CONSTRAINT before SET NOT NULL,
		// which then scans every row.
		//
		// The sequence still runs over a validated check. The facts were
		// read at plan time, and a check dropped before the apply would leave
		// a bare SET NOT NULL to scan every row under ACCESS EXCLUSIVE, while
		// the sequence validates its helper under SHARE UPDATE EXCLUSIVE.
		//
		// A column already NOT NULL on every table of the tree makes the
		// statement a no-op PostgreSQL runs on the catalog alone, so there
		// is nothing for the sequence to prove (NotNullAlreadyHeld).
		d.Route, d.Reason = RouteNative, ReasonSaferIdiom
		d.ProvenCatalogOnly = single && facts.ValidatedNotNull[op.Column]
		switch {
		case single && NotNullAlreadyHeld(op.Column, facts):
			d.Reason = ReasonMetadataOnly
			d.ProvenCatalogOnly = true
		case single:
			d.SaferSQL, d.CatalogOnlySteps = setNotNullSequence(st, op.Column, facts.NotNullHelpers[op.Column])
		}

	case statement.OpSetTablespace:
		d.Route, d.Reason, d.Unverified = classifySetTablespace(facts.Storage, facts.Tablespaces[op.Name])
		if facts.Storage == StoragePartitionedParent && d.Route == RouteNative {
			d.PartitionDefaultTablespace = op.Name
		}

	case statement.OpAddConstraint:
		d = classifyAddConstraint(op, st, sql, single)
		if len(d.SaferSQL) > 0 && validatedOnAdd(op) {
			// Restated from the live facts, which name an unnamed
			// constraint as the server would on this table.
			d.SaferSQL = notValidSequence(st, sql, facts)
		}
		notValidCatalogOnly := addsNotValidOnCatalogAlone(op, facts)
		d.ProvenCatalogOnly = op.NotValid && notValidCatalogOnly
		if len(d.SaferSQL) > 0 && validatedOnAdd(op) && notValidCatalogOnly {
			d.CatalogOnlySteps = d.SaferSQL[:1]
		}

	case statement.OpValidateConstraint:
		d.Route, d.Reason = RouteNative, ReasonOnlineIdiom

	case statement.OpAttachPartition:
		// Native pattern, stated by suggest.GuidancePrevalidatedCheck. The
		// planner cannot construct its CHECKs from the statement, so it
		// routes native without a rewrite.
		d.Route, d.Reason = RouteNative, ReasonSaferIdiom

	case statement.OpDetachPartition:
		d = concurrentlyDecision(d, op.Concurrent, sql, single)

	case statement.OpCreateIndex, statement.OpDropIndex, statement.OpReindex:
		d = concurrentlyDecision(d, op.Concurrent, sql, single)

	case statement.OpAddEnumValue:
		// Adding a label writes one catalog row under a lock on the type
		// alone: no table that uses the type is locked, scanned, or
		// rewritten, and the existing labels keep their order. Sessions
		// can use the new label once the statement commits.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly

	case statement.OpCreateEnumType:
		// Creating a type writes its catalog rows and locks nothing a
		// session already uses: no table can use a type before it exists.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly

	case statement.OpCreateExtension:
		// Creating an extension runs its script, which creates the
		// extension's own objects; it locks no table a session already
		// uses, since nothing can use those objects before they exist.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly

	case statement.OpCreateSequence:
		// Creating a sequence writes its catalog rows and its one-row
		// relation, and locks nothing a session already uses: no table
		// can draw from a sequence before it exists.
		d.Route, d.Reason = RouteNative, ReasonMetadataOnly

	default:
		d.Route, d.Reason = RouteRefuse, ReasonUnsupportedOperation
	}
	return d
}

// concurrentlyDecision routes an operation that is online in its
// CONCURRENTLY form: already concurrent is the idiom; otherwise native with
// the concurrent rewrite as the safer sequence. The rewrite trades the
// blocking lock for a different failure mode — non-transactional, and a
// failed build leaves an invalid index — which the executor, not the
// planner, guards.
func concurrentlyDecision(d Decision, concurrent bool, sql string, single bool) Decision {
	if concurrent {
		d.Route, d.Reason = RouteNative, ReasonOnlineIdiom
		return d
	}
	d.Route, d.Reason = RouteNative, ReasonSaferIdiom
	if single {
		if safer, err := statement.Concurrently(sql); err == nil {
			d.SaferSQL = []string{safer}
		}
	}
	return d
}

// classifyAddConstraint routes ADD CONSTRAINT per constraint family.
func classifyAddConstraint(op statement.Op, st statement.Statement, sql string, single bool) Decision {
	d := Decision{Operation: op.Describe(), Kind: op.Kind}
	switch {
	case op.UsingIndex, op.NotValid:
		// Already the safe pattern's cheap step.
		d.Route, d.Reason = RouteNative, ReasonOnlineIdiom

	case op.Constraint == statement.ConstraintPrimaryKey,
		op.Constraint == statement.ConstraintUnique:
		// Direct ADD PK/UNIQUE builds its index under ACCESS EXCLUSIVE;
		// the safer sequence builds it concurrently and attaches it.
		d.Route, d.Reason = RouteNative, ReasonSaferIdiom
		if canBuildUsingIndexSequence(single, op) {
			d.SaferSQL = usingIndexSequence(st, op)
		}

	case validatedOnAdd(op):
		// Direct ADD CHECK/FK validates under ACCESS EXCLUSIVE; the safer
		// sequence is NOT VALID plus an online VALIDATE. An unnamed
		// constraint gets the server's first choice here, from the
		// statement alone; classifyOp restates the sequence from the live
		// facts.
		d.Route, d.Reason = RouteNative, ReasonSaferIdiom
		if single {
			d.SaferSQL = notValidSequence(st, sql, Facts{})
		}

	case op.Constraint == statement.ConstraintNotNull:
		d.Route, d.Reason = RouteNative, ReasonSaferIdiom

	default:
		// EXCLUDE and anything unrecognized: no online pattern exists.
		d.Route, d.Reason = RouteRefuse, ReasonUnsupportedOperation
	}
	return d
}

// addsNotValidOnCatalogAlone reports whether adding op's CHECK or FOREIGN
// KEY as NOT VALID is proven to change only the catalog. NOT VALID checks no
// existing row. A foreign key then only creates its triggers and looks up
// the referenced key's index, running no code a user defined. A CHECK's
// expression is parsed under the lock, which runs a user-defined type's
// input function for any literal of that type, so it is proven only when
// the server proved it refers to nothing a user defined
// (Facts.ChecksRunNoUserCode).
func addsNotValidOnCatalogAlone(op statement.Op, facts Facts) bool {
	switch op.Constraint {
	case statement.ConstraintForeignKey:
		return true
	case statement.ConstraintCheck:
		return facts.ChecksRunNoUserCode[op.Name]
	default:
		return false
	}
}

// relabelsOnCatalogAlone reports whether a type change the planner
// classified as binary coercible is proven to change only the catalog.
// PostgreSQL keeps the stored values, but it still checks every CHECK
// constraint on the column against every row, rebuilds an index on it
// whose operator class or expression changes, checks again a foreign key
// it is part of, and recomputes a stored generated column that reads it.
// So the column must have none of them, by facts that were read: a nil set
// is unread and proves nothing. A change between timestamp and timestamptz
// depends on the session's time zone at execution and is never proven.
func relabelsOnCatalogAlone(op statement.Op, reason Reason, facts Facts) bool {
	if reason != ReasonBinaryCoercible || swapsTimeZone(op, facts) {
		return false
	}
	if facts.KeyedColumns == nil || facts.CheckedColumns == nil {
		return false
	}
	if facts.KeyedColumns[op.Column] || facts.CheckedColumns[op.Column] {
		return false
	}
	return len(facts.DependentGeneratedColumns.Tree[op.Column]) == 0
}

// validatedOnAdd reports a CHECK or FOREIGN KEY, the constraints ADD
// CONSTRAINT validates against every row unless told NOT VALID.
func validatedOnAdd(op statement.Op) bool {
	return op.Constraint == statement.ConstraintCheck || op.Constraint == statement.ConstraintForeignKey
}

// notValidSequence is the safer sequence for a single ADD CHECK or FOREIGN
// KEY: the constraint added NOT VALID, then validated online. It is nil
// when the statement cannot take NOT VALID.
func notValidSequence(st statement.Statement, sql string, facts Facts) []string {
	notValid, name, err := statement.AddNotValid(sql, constraintNaming(facts))
	if err != nil {
		return nil
	}
	return []string{
		notValid,
		"ALTER TABLE " + tableIdent(st) + " VALIDATE CONSTRAINT " + pgx.Identifier{name}.Sanitize(),
	}
}

// replacesCheck reports whether ops replace a CHECK under its own name: a
// DROP CONSTRAINT, without CASCADE, of a CHECK the live table declares
// (Facts.CheckConstraints), then an ADD CONSTRAINT of a CHECK under the
// same name, not already NOT VALID, and nothing else. The add written
// before the drop is left out: PostgreSQL runs the drop first either way,
// but the planner rewrites only the order the replacement is written in.
// A live constraint of the name that is not a CHECK, or one the facts do
// not show, is left out too, and the statement keeps its refusal.
func replacesCheck(ops []statement.Op, facts Facts) bool {
	if len(ops) != 2 {
		return false
	}
	drop, add := ops[0], ops[1]
	switch {
	case drop.Kind != statement.OpDropConstraint, add.Kind != statement.OpAddConstraint:
		return false
	case drop.Cascade:
		// Refused on its own (ReasonCascadingDrop).
		return false
	case !facts.CheckConstraints[drop.Name]:
		return false
	case add.Constraint != statement.ConstraintCheck:
		return false
	case add.NotValid:
		// Already the online idiom: the statement runs as submitted.
		return false
	}
	return add.Name == drop.Name
}

// withCheckReplacement gives d, the decision on the ADD CONSTRAINT of a
// CHECK replaced under its own name (replacesCheck), the replacement
// sequence, which stands for the whole statement: the drop and the add NOT
// VALID in one statement, then the VALIDATE. The first step's drop changes
// only the catalog, so the step does when the add's expression runs no
// user code (addsNotValidOnCatalogAlone).
//
// The first step holds ACCESS EXCLUSIVE only for the catalog change: the
// old rule checks every write until it commits and the new rule every
// write after, so the table never takes a row neither rule allows. The
// VALIDATE reads every row under SHARE UPDATE EXCLUSIVE, which lets reads
// and writes run. A VALIDATE that fails on a row leaves the new rule in
// place NOT VALID, still checking every new write, and running VALIDATE
// CONSTRAINT again once the rows are fixed finishes the change.
func withCheckReplacement(d Decision, op statement.Op, st statement.Statement, sql string, facts Facts) Decision {
	d.SaferSQL = checkReplacementSequence(st, sql)
	if len(d.SaferSQL) > 0 && addsNotValidOnCatalogAlone(op, facts) {
		d.CatalogOnlySteps = d.SaferSQL[:1]
	}
	return d
}

// checkReplacementSequence is the safer sequence for a CHECK replaced under
// its own name: the statement with its add NOT VALID, then the VALIDATE. It
// is nil when the statement does not have that shape
// (statement.ReplaceCheckNotValid).
func checkReplacementSequence(st statement.Statement, sql string) []string {
	notValid, name, err := statement.ReplaceCheckNotValid(sql)
	if err != nil {
		return nil
	}
	return []string{
		notValid,
		"ALTER TABLE " + tableIdent(st) + " VALIDATE CONSTRAINT " + pgx.Identifier{name}.Sanitize(),
	}
}

// constraintNaming is what facts tell the rewrite about naming an unnamed
// constraint: the live columns, and the names the schema already uses.
func constraintNaming(facts Facts) statement.ConstraintNaming {
	naming := statement.ConstraintNaming{Taken: facts.ConstraintNames}
	if facts.ColumnTypes != nil {
		naming.Columns = make(map[string]bool, len(facts.ColumnTypes))
		for column := range facts.ColumnTypes {
			naming.Columns[column] = true
		}
	}
	return naming
}

// classifySetTablespace routes SET TABLESPACE by the table's storage. A
// heap moves to the new tablespace, a rewrite-scale copy under ACCESS
// EXCLUSIVE. A partitioned parent has no heap to move: the server records
// the tablespace as the default for partitions created later, under a
// brief ACCESS EXCLUSIVE on the parent alone, and moves no existing
// partition or index. Unread storage fails closed to the move, and says so.
// On a partitioned parent the statement could still only fail when it names
// a tablespace the server does not have or the role may not use, which
// PostgreSQL checks before it changes anything.
func classifySetTablespace(storage TableStorage, use preflight.TablespaceUse) (Route, Reason, bool) {
	switch storage {
	case StoragePartitionedParent:
		return classifyParentTablespace(use)
	case StorageHeap:
		return RouteCopyAndSwap, ReasonRelocation, false
	case StorageUnread:
		return RouteCopyAndSwap, ReasonRelocation, true
	}
	return RouteCopyAndSwap, ReasonRelocation, true
}

// classifyParentTablespace routes SET TABLESPACE on a partitioned parent by
// whether the role may name the tablespace. A tablespace the planner has no
// answer for, unread or in a state it does not know, keeps the metadata-only
// route marked unverified, since the server may still refuse the name; the
// server's own check at execution remains the backstop.
func classifyParentTablespace(use preflight.TablespaceUse) (Route, Reason, bool) {
	switch use {
	case preflight.TablespaceMissing:
		return RouteRefuse, ReasonTablespaceNotFound, false
	case preflight.TablespaceCreateDenied:
		return RouteRefuse, ReasonTablespaceCreateDenied, false
	case preflight.TablespaceUsable:
		return RouteNative, ReasonMetadataOnly, false
	case preflight.TablespaceUnread:
		return RouteNative, ReasonMetadataOnly, true
	}
	return RouteNative, ReasonMetadataOnly, true
}

// classifyTypeChange routes ALTER COLUMN TYPE: binary-coercible changes are
// a brief catalog relabel; everything else — or anything the planner cannot
// verify against live column facts — is a rewrite.
func classifyTypeChange(op statement.Op, facts Facts) (Route, Reason, bool) {
	if op.HasUsing {
		return RouteCopyAndSwap, ReasonTypeRewrite, false
	}
	collationKept := false
	if live, collated := facts.ColumnCollations[op.Column]; collated {
		// The live column has a collation of its own. A type change with
		// no COLLATE clause resets it to the new type's default, and one
		// naming another collation replaces it; either way every index on
		// the column is rebuilt. A clause naming the live collation keeps
		// it, and the type rules decide.
		if !keepsCollation(live, op.NewTypeCollationName) {
			return RouteCopyAndSwap, ReasonTypeRewrite, false
		}
		collationKept = true
	}
	oldType, ok := facts.ColumnTypes[op.Column]
	if !ok {
		// No live type for the column: fail closed to the rewrite route,
		// but say so — the conversion may be a free relabel that a fact
		// would prove.
		return RouteCopyAndSwap, ReasonTypeRewrite, true
	}
	old, next := parseTypeText(oldType), targetTypeShape(op, collationKept)
	if timeZoneSwap(old, next) {
		return classifyTimeZoneSwap(op, next, facts)
	}
	if binaryCoercible(old, next) {
		return classifyRelabel(op, facts)
	}
	return RouteCopyAndSwap, ReasonTypeRewrite, false
}

// classifyRelabel classifies a type change PostgreSQL relabels in place. On
// a partitioned parent it still rebuilds, under the change's exclusive lock
// on the whole tree, every partition's index attached to a partitioned index
// that reads the column, so such a change is a rewrite-scale change, not a
// relabel; a parent whose partitioned indexes were not read fails closed to
// it, marked unverified.
func classifyRelabel(op statement.Op, facts Facts) (Route, Reason, bool) {
	if facts.Storage != StoragePartitionedParent {
		return RouteNative, ReasonBinaryCoercible, false
	}
	if facts.PartitionedIndexes == nil {
		return RouteCopyAndSwap, ReasonTypeRewrite, true
	}
	if len(facts.PartitionedIndexes[op.Column]) > 0 {
		return RouteCopyAndSwap, ReasonTypeRewrite, false
	}
	return RouteNative, ReasonBinaryCoercible, false
}

// rebuildsPartitionedIndexes names the partitioned indexes that read op's
// column when op is a type change on a partitioned parent that, classified
// against the same facts as a plain table's, would relabel in place: the
// partitioned indexes are then the one thing that routes it to the rewrite
// (classifyRelabel). It is nil for a change that rewrites the column on a
// plain table too, or one a fact was missing to prove.
func rebuildsPartitionedIndexes(op statement.Op, facts Facts) []preflight.PartitionedIndex {
	indexes := facts.PartitionedIndexes[op.Column]
	if facts.Storage != StoragePartitionedParent || len(indexes) == 0 {
		return nil
	}
	plain := facts
	plain.Storage = StorageHeap
	route, _, unverified := classifyTypeChange(op, plain)
	if route != RouteNative || unverified {
		return nil
	}
	return indexes
}

// classifyTimeZoneSwap classifies a change between timestamp and
// timestamptz. PostgreSQL reads each stored value in the session time
// zone, and keeps the stored bytes only when that zone is UTC: in any
// other zone every value moves by the zone's offset and the table is
// rewritten. Even in UTC every index on the column is rebuilt under the
// change's exclusive lock, since the index's operator class changes with
// the type, and a foreign key the column is part of is checked again with
// a scan, since its equality operator changes too. A precision below the
// maximum rounds every value, and an array's elements are converted one by
// one. So the change is a relabel only in UTC, for a scalar column no
// index or foreign key reads, to an unspecified or maximum precision. A
// zone or a key that was not read fails closed to the rewrite route,
// marked unverified. The executor checks the zone again inside the
// change's own transaction.
func classifyTimeZoneSwap(op statement.Op, next typeShape, facts Facts) (Route, Reason, bool) {
	if op.HasUsing || next.array || !keepsTemporalPrecision(nil, next.mods) {
		return RouteCopyAndSwap, ReasonTypeRewrite, false
	}
	if facts.SessionTimeZone == "" {
		return RouteCopyAndSwap, ReasonTypeRewrite, true
	}
	if !preflight.UTCTimeZone(facts.SessionTimeZone) {
		return RouteCopyAndSwap, ReasonTypeRewrite, false
	}
	if facts.KeyedColumns == nil {
		return RouteCopyAndSwap, ReasonTypeRewrite, true
	}
	if facts.KeyedColumns[op.Column] {
		return RouteCopyAndSwap, ReasonTypeRewrite, false
	}
	return RouteNative, ReasonBinaryCoercible, false
}

// swapsTimeZone reports whether op changes a column between timestamp and
// timestamptz, reading each stored value in the session time zone: a
// USING expression decides the conversion itself.
func swapsTimeZone(op statement.Op, facts Facts) bool {
	if op.Kind != statement.OpAlterColumnType || op.HasUsing {
		return false
	}
	live, ok := facts.ColumnTypes[op.Column]
	if !ok {
		return false
	}
	return timeZoneSwap(parseTypeText(live), targetTypeShape(op, true))
}

// timeZoneSwap reports whether old to next changes timestamp to
// timestamptz or timestamptz to timestamp, as scalars or as arrays.
func timeZoneSwap(old, next typeShape) bool {
	if old.array != next.array {
		return false
	}
	return (old.name == "timestamp" && next.name == "timestamptz") ||
		(old.name == "timestamptz" && next.name == "timestamp")
}

// typeShape is a normalized type family plus its modifiers and whether it
// is an array of that family, comparable across the grammar's spelling and
// format_type's rendering.
type typeShape struct {
	name  string
	mods  []int32
	array bool
}

// keepsCollation reports whether a type change's COLLATE clause names the
// live column's collation, rendered schema-qualified as schemadiff reads
// it. An unqualified name keeps a pg_catalog collation of that name, since
// the engine's sessions search pg_catalog first; a collation in any other
// schema is kept only by a clause qualified with that schema, since an
// unqualified name resolves through the search path. No clause, or a live
// collation that does not parse, keeps nothing.
func keepsCollation(live string, stated statement.QualifiedName) bool {
	if stated.Name == "" {
		return false
	}
	liveName, err := statement.ParseCollationName(live)
	if err != nil {
		return false
	}
	if stated.Schema == "" {
		return liveName.Schema == "pg_catalog" && liveName.Name == stated.Name
	}
	return liveName == stated
}

// targetTypeShape reads the statement's target type into the shape
// parseTypeText gives the live one. A type qualified with a schema other
// than pg_catalog is a user type that only shares a built-in's name, and a
// COLLATE clause that changes the collation changes the one every index on
// the column is built with, so neither gets a shape and neither matches a
// rule. collationKept says the clause names the live collation. The name is
// taken as the parser left it: the grammar already spells every built-in
// the rules know by its catalog name (varchar, numeric, timestamptz), so a
// target named "decimal" or "character varying" was quoted and names a
// user type.
func targetTypeShape(op statement.Op, collationKept bool) typeShape {
	if op.NewTypeSchema != "" || (op.NewTypeCollation != "" && !collationKept) {
		return typeShape{}
	}
	return typeShape{name: strings.TrimSpace(op.NewType), mods: op.NewTypeMods, array: op.NewTypeArray}
}

// binaryCoercible reports whether changing old to new is a relabel
// PostgreSQL performs without a rewrite or scan. The rules are the
// reference table's rows, deliberately narrow: widening varchar, varchar to
// text, widening numeric precision at the same scale, widening or removing
// the precision of timestamp, timestamptz, time, and timetz, widening or
// removing a varbit length, and cidr to inet. Anything not provably on this
// list is not coercible.
//
// The widening rules hold for scalar columns only. An array column's
// elements are converted one by one, and PostgreSQL rewrites the table for
// any element change, widenings included; only an unchanged element type
// is a relabel.
func binaryCoercible(old, next typeShape) bool {
	if old.name == "" || next.name == "" {
		return false
	}
	if old.array != next.array {
		return false
	}
	if old.name == next.name && int32sEqual(old.mods, next.mods) {
		return true // no-op relabel
	}
	if old.array {
		return false
	}
	switch old.name {
	case "varchar":
		if next.name == "text" {
			return true
		}
		if next.name != "varchar" {
			return false
		}
		if len(next.mods) == 0 {
			return true // dropping the length bound
		}
		return len(old.mods) == 1 && len(next.mods) == 1 && next.mods[0] >= old.mods[0]
	case "numeric":
		if next.name != "numeric" {
			return false
		}
		if len(next.mods) == 0 {
			return true // dropping the precision bound
		}
		return len(old.mods) == 2 && len(next.mods) == 2 &&
			next.mods[1] == old.mods[1] && next.mods[0] >= old.mods[0]
	case "timestamp", "timestamptz", "time", "timetz":
		return next.name == old.name && keepsTemporalPrecision(old.mods, next.mods)
	case "varbit":
		if next.name != "varbit" {
			return false
		}
		if len(next.mods) == 0 {
			return true // dropping the length bound
		}
		return len(old.mods) == 1 && len(next.mods) == 1 && next.mods[0] >= old.mods[0]
	case "cidr":
		// A cidr value is an inet value with no host bits set, stored the
		// same way, so the cast is a relabel. The reverse masks host bits
		// and rewrites.
		return next.name == "inet" && len(next.mods) == 0
	default:
		return false
	}
}

// maxTemporalPrecision is the largest fractional-seconds precision
// PostgreSQL stores for timestamp, timestamptz, time, and timetz; an
// unspecified precision means the same.
const maxTemporalPrecision = 6

// keepsTemporalPrecision reports whether a temporal type's new precision
// keeps every stored value as it is: unspecified, the maximum, or at least
// the old precision. PostgreSQL relabels those without a rewrite, and
// rounds every value, rewriting the table, for a lower one.
func keepsTemporalPrecision(old, next []int32) bool {
	if len(next) == 0 {
		return true
	}
	if len(next) != 1 {
		return false
	}
	if next[0] >= maxTemporalPrecision {
		return true
	}
	return len(old) == 1 && next[0] >= old[0]
}

// int32sEqual reports element-wise equality.
func int32sEqual(a, b []int32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// catalogTypeName maps format_type's SQL-standard spelling of a built-in
// onto the catalog name the grammar gives the same type, so a live type and
// a target type compare by name. Unknown names pass through unchanged (and
// will never match a rule).
//
// The match is case-sensitive on purpose. format_type renders the catalog's
// name, and a name that still carries upper case was quoted, so "TEXT"
// names a user type, not the built-in text, and folding it would let that
// type pass as the built-in.
func catalogTypeName(name string) string {
	switch name = strings.TrimSpace(name); name {
	case "character varying":
		return "varchar"
	case "timestamp without time zone":
		return "timestamp"
	case "timestamp with time zone":
		return "timestamptz"
	case "time without time zone":
		return "time"
	case "time with time zone":
		return "timetz"
	case "bit varying":
		return "varbit"
	default:
		return name
	}
}

// parseTypeText splits a format_type rendering ("character varying(50)",
// "numeric(10,2)", "text", "character varying(50)[]",
// "timestamp(3) with time zone") into its normalized shape. This reads
// catalog output, not SQL — format_type's rendering is stable, and it marks
// every array with one trailing "[]" whatever the declared dimensions. The
// modifiers can sit inside the name, so whatever follows them is part of
// the name: "timestamp(3) with time zone" is timestamptz, not timestamp.
func parseTypeText(s string) typeShape {
	s, array := strings.CutSuffix(strings.TrimSpace(s), "[]")
	name, rest, found := strings.Cut(s, "(")
	if !found {
		return typeShape{name: catalogTypeName(name), array: array}
	}
	mods, suffix, found := strings.Cut(rest, ")")
	if !found {
		return typeShape{}
	}
	shape := typeShape{name: catalogTypeName(name + suffix), array: array}
	for part := range strings.SplitSeq(mods, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 32)
		if err != nil {
			return typeShape{}
		}
		shape.mods = append(shape.mods, int32(n))
	}
	return shape
}

// hasUnrecognizedConstraint reports whether an added column carries an
// inline constraint family the engine does not model.
func hasUnrecognizedConstraint(kinds []statement.ConstraintKind) bool {
	return slices.Contains(kinds, statement.ConstraintUnrecognized)
}

// maxIdentifierBytes is PostgreSQL's NAMEDATALEN-1: the server silently
// truncates longer identifiers, which would let a generated name collide
// with the table itself or with a sibling scaffold.
const maxIdentifierBytes = 63

// fitIdentifier returns name unchanged when it fits PostgreSQL's identifier
// limit, otherwise a deterministic variant that does: the head of the name
// plus an 8-hex-digit hash of the full name, so distinct inputs stay
// distinct after fitting.
func fitIdentifier(name string) string {
	if len(name) <= maxIdentifierBytes {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := fmt.Sprintf("_%x", sum[:4])
	head := name[:maxIdentifierBytes-len(suffix)]
	for !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return head + suffix
}

// tableIdent renders the statement's target table as a quoted identifier,
// schema-qualified when the statement was.
func tableIdent(st statement.Statement) string {
	if st.Schema() != "" {
		return pgx.Identifier{st.Schema(), st.Table()}.Sanitize()
	}
	return pgx.Identifier{st.Table()}.Sanitize()
}

// setNotNullSequence is the native four-step SET NOT NULL pattern: prove
// the invariant online with a NOT VALID CHECK, flip the column, drop the
// scaffold.
//
// The scaffold is named <table>_<column>_not_null_check, never
// <table>_<column>_not_null: from PostgreSQL 18, SET NOT NULL records a
// NOT NULL constraint under that second name, and while the scaffold held
// it the server would pick the next free one instead. The converged table
// would then carry a different constraint name from the same table built
// directly from its definition.
//
// Partial-failure contract: step 1 leaves a NOT VALID CHECK under the
// generated scaffold name, and re-running step 1 then fails with SQLSTATE
// 42710 (duplicate_object) — a retry resumes at step 2. A failed VALIDATE
// (step 2) leaves the same scaffold and is safe to re-run. Steps 3 and 4
// are metadata-only and safe to re-run; a leftover scaffold is removed by
// running step 4 alone.
//
// helperLive is set when the scaffold is already on the live table, left by
// a run that stopped before step 4 (Facts.NotNullHelpers). The sequence then
// starts at step 2: validating a scaffold that a run already validated
// checks no rows, and the scaffold checks new writes until step 4 drops it,
// as it did while that run was in progress.
//
// It also returns the steps that change only the catalog: adding the helper
// CHECK (column IS NOT NULL) NOT VALID, whose expression calls nothing
// whatever the column's type; SET NOT NULL, which runs only after the
// VALIDATE before it proved no row holds NULL; and dropping the helper. The
// VALIDATE reads the table, so it is left out.
func setNotNullSequence(st statement.Statement, column string, helperLive bool) (steps, catalogOnly []string) {
	table := tableIdent(st)
	con := pgx.Identifier{NotNullHelperName(st.Table(), column)}.Sanitize()
	col := pgx.Identifier{column}.Sanitize()
	addHelper := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s CHECK (%s IS NOT NULL) NOT VALID", table, con, col)
	validate := fmt.Sprintf("ALTER TABLE %s VALIDATE CONSTRAINT %s", table, con)
	setNotNull := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL", table, col)
	dropHelper := fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT %s", table, con)
	if helperLive {
		return []string{validate, setNotNull, dropHelper}, []string{setNotNull, dropHelper}
	}
	return []string{addHelper, validate, setNotNull, dropHelper}, []string{addHelper, setNotNull, dropHelper}
}

// NotNullAlreadyHeld reports whether a SET NOT NULL on column, as its
// statement's only operation, has nothing left to do: the column is already
// NOT NULL on the table and every table below it (Facts.NotNullColumns), and
// no helper of an earlier run is on the table (Facts.NotNullHelpers). A run
// that stopped after its SET NOT NULL and before dropping its helper leaves
// the column NOT NULL and the helper rejecting writes, so that column still
// takes the sequence, which drops the helper.
func NotNullAlreadyHeld(column string, facts Facts) bool {
	if facts.NotNullHelpers[column] {
		return false
	}
	return facts.NotNullColumns[column]
}

// NotNullHelperName is the name of the helper CHECK the online SET NOT NULL
// sequence adds to table for column, fitted to PostgreSQL's identifier
// limit.
func NotNullHelperName(table, column string) string {
	return fitIdentifier(fmt.Sprintf("%s_%s_not_null_check", table, column))
}

// canBuildUsingIndexSequence reports whether an ADD PRIMARY KEY / UNIQUE
// can be rewritten to the two-step USING INDEX sequence: the statement
// has this one operation, the key names its columns, and every storage
// parameter renders faithfully. A sequence that left a parameter out
// would build a different index than the statement declares, so such a
// key gets guidance instead.
func canBuildUsingIndexSequence(single bool, op statement.Op) bool {
	return single && len(op.Columns) > 0 && !op.IndexOptionsUnrenderable
}

// usingIndexSequence is the native two-step ADD PRIMARY KEY / UNIQUE
// pattern: build the unique index concurrently, then attach it as the
// constraint under a brief lock. The sequence must declare the same
// constraint the statement does, so the index carries the INCLUDE columns,
// NULLS NOT DISTINCT, and the tablespace, and the attach carries
// DEFERRABLE and INITIALLY DEFERRED; a key built without one of them
// accepts rows, or checks them at a moment, the statement did not ask for.
// The index carries the key's WITH (...) storage parameters too; the
// caller builds no sequence when one cannot be rendered faithfully
// (canBuildUsingIndexSequence).
//
// Partial-failure contract: a failed CREATE INDEX CONCURRENTLY (step 1)
// leaves an INVALID index under the generated name, and re-running step 1
// then fails with SQLSTATE 42P07 (duplicate_table) — the retry path is
// DROP INDEX, then re-run step 1. Step 2 consumes the index into the
// constraint under a brief lock and does not scan.
func usingIndexSequence(st statement.Statement, op statement.Op) []string {
	suffix := "_key"
	keyword := "UNIQUE"
	if op.Constraint == statement.ConstraintPrimaryKey {
		suffix = "_pkey"
		keyword = "PRIMARY KEY"
	}
	name := op.Name
	if name == "" {
		// A user-supplied name is used as-is: the server truncates it the
		// same way in every step. A generated name is built to fit so it
		// cannot truncate into the table's own name or a sibling's.
		name = fitIdentifier(st.Table() + "_" + strings.Join(op.Columns, "_") + suffix)
	}
	idx := pgx.Identifier{name}.Sanitize()
	cols := make([]string, len(op.Columns))
	for i, c := range op.Columns {
		cols[i] = pgx.Identifier{c}.Sanitize()
	}
	table := tableIdent(st)
	create := fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY %s ON %s (%s)", idx, table, strings.Join(cols, ", "))
	if len(op.IncludeColumns) > 0 {
		include := make([]string, len(op.IncludeColumns))
		for i, c := range op.IncludeColumns {
			include[i] = pgx.Identifier{c}.Sanitize()
		}
		create += " INCLUDE (" + strings.Join(include, ", ") + ")"
	}
	if op.NullsNotDistinct {
		create += " NULLS NOT DISTINCT"
	}
	if len(op.IndexStorageParams) > 0 {
		params := make([]string, len(op.IndexStorageParams))
		for i, p := range op.IndexStorageParams {
			params[i] = pgx.Identifier{p.Name}.Sanitize()
			if p.HasValue {
				params[i] += " = '" + strings.ReplaceAll(p.Value, "'", "''") + "'"
			}
		}
		create += " WITH (" + strings.Join(params, ", ") + ")"
	}
	if op.IndexTablespace != "" {
		create += " TABLESPACE " + pgx.Identifier{op.IndexTablespace}.Sanitize()
	}
	attach := fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s %s USING INDEX %s", table, idx, keyword, idx)
	if op.Deferrable {
		attach += " DEFERRABLE"
	}
	if op.InitiallyDeferred {
		attach += " INITIALLY DEFERRED"
	}
	return []string{create, attach}
}
