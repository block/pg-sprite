// Package plan defines the machine-readable dry-run plan report: the
// stable JSON contract an operator or orchestrator consumes to decide
// whether and how a change would execute. Both front doors emit it — the
// imperative migrate --dry-run path and the declarative diff path — so a
// consumer parses one shape regardless of how the plan was derived.
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"time"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

// FormatVersion identifies the report contract. A consumer must reject a
// report whose version it does not understand instead of guessing at the
// field semantics. Version 2 added the guidance field on rewrite-required
// statements. Version 3 added the cause field on greenfield statements the
// create path refuses by shape. Version 4 added the class and owner fields on
// the report and on refused statements, and closed their vocabularies. Version
// 5 added blocking_passthrough_eligible to refused statements. Version 6
// added the add-foreign-key and drop-foreign-key change kinds and the
// foreign-key create-shape cause. Version 7 added the
// set-generated-expression change kind. Version 8 added the replica-identity
// planner reason. Version 9 added the validate-constraint and
// validate-foreign-key change kinds. Version 10 added the dependent-view
// planner reason and the dependent_views decision field. Version 11 added
// the cascading-drop planner reason. Version 12 routes an app-breaking
// rename to the rewrite-required disposition and added the
// expand-contract-column and coordinated-table-rename guidance codes.
// Version 13 classifies the rename of an index that backs a constraint as
// app-breaking-rename and added the coordinated-constraint-rename guidance
// code. Version 14 added the alter-column-type-in-place guidance code, which
// a destructive-change refusal verdict carries; no report emits it, but the
// report embeds the whole guidance vocabulary. Version 15 added the
// report-level advisories field and its closed kind vocabulary for the
// invalid indexes a diff observes and declines to drop. Version 16 added
// the dependent-policy planner reason and the dependent_policies decision
// field. Version 17 added the not-null-without-default planner reason.
// Version 18 added the dependent-trigger, dependent-generated-column, and
// partition-key planner reasons and the dependent_triggers,
// dependent_generated_columns, and partition_key_tables decision fields.
// Version 19 added the extension_schemas field and its part in the
// fingerprint. Version 20 added the add-enum-value change kind and the type
// field, for a plan of a desired enum type file. Version 21 added the
// add-integer-primary-key guidance code, which a
// copy-and-swap-pk-unsupported refusal verdict for a keyless table
// carries; no report emits it, but the report embeds the whole guidance
// vocabulary. Version 22 added the statement-level
// drops field and its part in the fingerprint, and the report-level
// pinnable_fingerprint field.
// Version 23 added the partitioned-index-build execution contract and its
// part in the fingerprint. Version 24 added the blocking-index-drop
// execution contract, which a refused drop of a partitioned table's index
// carries with its plain DROP INDEX as exec_sql, and its part in the
// fingerprint. Version 25 added the proven_catalog_only decision field.
// Version 26 runs the add-foreign-key and validate-foreign-key kinds
// instead of refusing them, and retires the foreign-key create-shape
// cause: a new table is created with its foreign keys. Version 27 added the
// partitioned-key-build execution contract and its part in the fingerprint.
// Version 28 added the partitioned-foreign-key-build execution contract and
// its part in the fingerprint.
// Version 29 added the rename-index kind and the replaced_by statement
// field, which a changed index the diff replaces rather than drops carries.
// Version 30 runs the drop-foreign-key kind instead of refusing it, and
// narrows the declarative-foreign-key reason to the drop of a key a desired
// file cannot declare, or changes under the same name where it cannot be
// replaced in one statement.
// Version 31 also carries replaced_by on the drop of the old object when a
// unique constraint and a unique index of the same name swap kinds: a
// drop-constraint whose replacement is a standalone index, and a drop-index
// whose replacement a constraint takes over.
// Version 32 added the dependent-publication planner reason and the
// dependent_publications decision field.
// Version 33 added the not_null_from_type and constrained_type decision
// fields.
// Version 34 added the column-limit planner reason and the column_limit
// decision field.
// Version 35 added the statement-level uniqueness_kept_by field.
// Version 36 added the statement-level refusal_cause field, the narrower
// cause of a refusal whose reason spans more than one meaning, such as which
// kind of foreign-key drop a declarative-foreign-key refusal is.
// Version 37 added the published-without-key create-shape cause.
// Version 38 added the statement-level lookups_kept_by field.
// Version 39 added the stops_subscriptions and may_stall_subscriptions
// decision fields.
// Version 40 added the replicating_publications and replication_slots
// decision fields.
// Version 41 added the trigger_reads and unchecked_triggers decision fields.
// Version 42 added the catalog_only_steps decision field and widened
// proven_catalog_only to every shape the server proves.
// Version 43 added the online-attach execution contract and its part in the
// fingerprint, which an ATTACH PARTITION ... FOR VALUES carries instead of
// rewrite-required.
// Version 44 added the create-enum-type change kind, which a plan for a
// desired enum type file carries when the schema lacks the type.
// Version 45 added the dependent-rule reason and the dependent_rules
// decision field.
// Version 46 added the statement-level resumes field, which the statement
// of a stopped copy-and-swap run carries with the copy-and-swap route and
// backend in place of the route against the table's current shape.
// Version 47 added the enum-label-kept advisory kind and the advisory-level
// label field, which a plan for a desired enum type file carries for each
// live label the file no longer lists, in place of the enum-value-removed
// refusal, and made the advisory-level index field present only on the
// invalid-index kinds.
// Version 48 added the live_type decision field, the column's type before an
// ALTER COLUMN TYPE, and the column decision field, the column a
// not-null-without-default refusal adds.
// Version 49 added the tablespace-not-found and tablespace-create-denied
// planner reasons, and keys a planner refusal's class on its reasons.
// Version 50 added the unfinished-partitioned-index-drop execution contract
// and its part in the fingerprint, which a desired-state drop of a
// partitioned table's invalid index carries instead of the refused
// blocking-index-drop.
// Version 51 added the statement-level rule_kept_by field, which names the
// check or foreign key constraint that keeps the rule a dropped constraint
// enforced, and which the fingerprint does not cover.
// Version 52 added the statement-level drop_and_add field, which shows a
// refused generated-expression change as the drop and re-add a server older
// than PostgreSQL 17 needs, and which the fingerprint does not cover.
// Version 53 added the online-create-partition execution contract and its
// part in the fingerprint, which a CREATE TABLE ... PARTITION OF carries in
// a migrate --dry-run plan.
// Version 54 added the statement-level accepts_default_write_window field,
// which an online attach beside a DEFAULT partition carries when the run
// accepts the write window it opens there.
// Version 55 added the set-identity kind, which a diff plan carries for an
// identity column that switches between GENERATED ALWAYS and GENERATED BY
// DEFAULT.
// Version 56 added the no-online-form planner reason, which a refused drop
// of a partitioned table's index carries in place of safer-idiom or
// online-idiom, since PostgreSQL has no concurrent drop for that index.
// Version 57 added the create-sequence kind and the report-level sequence
// field, which a diff plan for a desired sequence file carries.
// Version 58 added the report-level comments_removed field, which a
// migrate --dry-run plan carries when the submitted statement's comments
// were removed before it was planned, and which the fingerprint does not
// cover. Version 59 added the create-partition kind, which a diff plan for
// a desired partitions file carries for each declared partition the parent
// lacks, with the online-create-partition execution, and the
// partition-undeclared and partition-bound-differs advisory kinds with the
// advisory-level partition, bound, and desired_bound fields. Version 60
// added the create-extension kind and the report-level extension field,
// which a diff plan for a desired extension file carries. Version 61 added
// the row-type-change advisory kind and the advisory-level column and change
// fields, which a diff plan carries for each column it adds, drops, or
// retypes and does not refuse. Version 62 carries the advisories field on a
// migrate --dry-run plan too, with a row-type-change advisory for each
// operation of the submitted statement that adds, drops, or retypes a
// column. Version 63 added the foreign-key-refused reason and the
// project-rule class, which a plan carries on a statement that adds a
// foreign key when the run refuses foreign keys. Version 64 added the
// partitioned-retype execution contract, which a migrate --dry-run plan on
// a partitioned table carries, with the native route and backend in place
// of copy-and-swap, for an ALTER COLUMN TYPE the run executes as the online
// partitioned retype, and which the fingerprint covers. Version 65 added
// the rename column change, which a migrate --dry-run plan's
// row-type-change advisory carries for a RENAME COLUMN, naming the column
// by its new name.
const FormatVersion = 65

// Source identifies which front door derived the plan.
type Source string

const (
	// SourceAlter marks a plan derived from a submitted DDL statement
	// (migrate --alter --dry-run): the classify-and-route pipeline with
	// the diff step skipped.
	SourceAlter Source = "alter"
	// SourceDiff marks a plan derived from a desired-state schema diff
	// (diff --desired): the ordered statements that converge the live
	// table on the desired schema.
	SourceDiff Source = "diff"
)

// Sources returns the closed set of Source values. It is part of the
// plan-report contract (docs/plan-report.md): the set changes only with a
// format_version bump, and a consumer that meets an unrecognized value must
// treat the report as unknown and refuse it.
func Sources() []Source {
	return []Source{SourceAlter, SourceDiff}
}

// Statement is one planned statement: the SQL, its classification, and
// what execution would do with it now.
type Statement struct {
	// SQL is the statement in the engine's canonical rendering: parsed and
	// reprinted through the PostgreSQL deparser, whichever front door
	// derived it. It is never a verbatim echo of the submitted text, so
	// the same change carries the same string through either door.
	SQL string `json:"sql"`
	// Kind classifies a diff-derived statement so a consumer can gate
	// whole classes of change (see schemadiff.ChangeKind). Empty for the
	// alter source: a submitted statement may carry several operations and
	// has no single kind.
	Kind schemadiff.ChangeKind `json:"kind,omitempty"`
	// Adopts is the index a diff-derived ADD CONSTRAINT ... USING INDEX
	// takes over and the definition it must still have when execution
	// attaches it (see schemadiff.Change.Adopts). A diff-derived ADD
	// CONSTRAINT of a primary key or unique constraint that runs as a
	// concurrent build and then ADD CONSTRAINT ... USING INDEX carries the
	// index its build leaves (schemadiff.Change.AddsKey), which its attach
	// step checks. Nil otherwise, and out of the JSON: the SQL already
	// identifies the change.
	Adopts *schemadiff.IndexAdoption `json:"-"`
	// Validates is the constraint a diff-derived VALIDATE CONSTRAINT
	// validates and the definition it must still have when execution
	// validates it (see schemadiff.Change.Validates). A diff-derived ADD
	// CONSTRAINT that runs as ADD ... NOT VALID and then VALIDATE
	// CONSTRAINT carries the definition its add leaves
	// (schemadiff.Change.AddsNotValid), which its validation step checks.
	// A SET NOT NULL that runs as the online helper-constraint sequence
	// carries the helper CHECK it validates (see diffplan's
	// recordNotNullScaffolds). Nil otherwise, and out of the JSON
	// for the same reason.
	Validates *schemadiff.ConstraintValidation `json:"-"`
	// Drops is the live object a diff-derived DROP INDEX, DROP CONSTRAINT,
	// DROP COLUMN, or DROP NOT NULL removes, with the definition the diff
	// read (see schemadiff.Change.Drops). A reviewer sees what the dropped
	// name stood for, the fingerprint covers it, and execution refuses when
	// the object has changed since. Absent on every other statement.
	Drops *schemadiff.DroppedObject `json:"drops,omitempty"`
	// ReplacedBy is set on a diff-derived DROP INDEX of a changed index the
	// plan replaces rather than drops: the index an earlier statement of the
	// plan built under the desired definition, valid before the drop runs,
	// which the rename after the drop gives the dropped index's name (see
	// schemadiff.Change.ReplacedBy). A unique constraint and a unique index
	// of the same name that swap kinds carry it too, on the drop of the old
	// object: a DROP CONSTRAINT whose replacement the rename after it names,
	// or a DROP INDEX whose replacement the ADD CONSTRAINT ... USING INDEX
	// after it takes over. The table has an index with the desired
	// definition before the old one goes, so the drop removes only what the
	// desired definition no longer asks for. That can still be a guarantee,
	// as when a unique index becomes non-unique or its predicate narrows, so
	// the drop stays destructive and a consumer reviews it as one.
	// Explanatory: the fingerprint covers the statements that build and
	// rename the replacement.
	ReplacedBy string `json:"replaced_by,omitempty"`
	// Replacement is the index ReplacedBy names and the definition it must
	// still have when the drop runs (see schemadiff.Change.Replacement). Set
	// with ReplacedBy. Out of the JSON report for the same reason as
	// Adopts, and out of the fingerprint, which covers the statement that
	// builds the replacement.
	Replacement *schemadiff.IndexReplacement `json:"-"`
	// UniquenessKeptBy is set on a diff-derived DROP INDEX of a unique index
	// or DROP CONSTRAINT of a unique constraint when another unique index or
	// key of the desired table rejects every duplicate the dropped one
	// rejects and is in place before the drop runs (see
	// schemadiff.Change.UniquenessKeptBy). It names that index or
	// constraint, so a reviewer reads that the drop lets no duplicate in.
	// The drop still removes an object, so it stays destructive.
	// Explanatory: the fingerprint covers the statements that build the
	// object it names, not this field.
	UniquenessKeptBy string `json:"uniqueness_kept_by,omitempty"`
	// LookupsKeptBy is set on a diff-derived drop of an index, unique or
	// not, or of a unique constraint, when another index or key of the
	// desired table answers every lookup the dropped one's index answers and is in place before the drop
	// runs (see schemadiff.Change.LookupsKeptBy). It names that index or
	// constraint, so a reviewer reads that queries keep an index to use.
	// The drop still removes an object, so it stays destructive.
	// Explanatory: the fingerprint covers the statements that build the
	// object it names, not this field.
	LookupsKeptBy string `json:"lookups_kept_by,omitempty"`
	// RuleKeptBy is set on a diff-derived DROP CONSTRAINT of a CHECK or
	// foreign key when the desired table has a constraint with the same
	// definition under another name in place when the drop runs (see
	// schemadiff.Change.RuleKeptBy). It names that constraint, so a
	// reviewer reads a rename as one rather than as a rule that stops being
	// checked. The drop still removes the old name, so it stays
	// destructive. Explanatory: the fingerprint covers the statements that
	// add the constraint it names, not this field.
	RuleKeptBy string `json:"rule_kept_by,omitempty"`
	// Renames is the index a diff-derived ALTER INDEX ... RENAME TO
	// renames and the definition it must still have when the rename runs
	// (see schemadiff.Change.Renames). Out of the JSON report for the same
	// reason as Adopts: the SQL already identifies the change.
	Renames *schemadiff.IndexRename `json:"-"`
	// DropAndAdd is set on a diff-derived set-generated-expression statement
	// planned against a server older than PostgreSQL 17, which has no SET
	// EXPRESSION: the drop and re-add of the column that replaces its
	// expression there (see schemadiff.Change.DropAndAdd), so a reviewer
	// sees a statement the server can run. It also drops the column's
	// indexes and constraints, fails while anything outside the table
	// depends on the column, such as a view, policy, trigger, rule, or
	// another table's foreign key, and moves the column to the end of the table. It is
	// never executed,
	// since the statement it stands for is refused. Explanatory: the
	// fingerprint does not cover it.
	DropAndAdd string `json:"drop_and_add,omitempty"`
	// DropsHelper is the helper CHECK that a SET NOT NULL running as the
	// online helper-constraint sequence adds and then drops in a later
	// step, with the definition the helper has once validated (see
	// diffplan's recordNotNullScaffolds). A consumer that runs
	// each step on its own checks the drop step against it, so the drop
	// removes the plan's own helper rather than whatever took its name
	// between the steps. It matches only a helper whose validation
	// succeeded: a helper left NOT VALID by a failed validation is refused
	// as drift, and the sequence resumes at its validation step once the
	// rows are fixed. The helper is not live structure a reviewer
	// reviews, so the statement stays non-destructive and the field stays
	// out of the JSON and the fingerprint. Nil otherwise.
	DropsHelper *schemadiff.DroppedObject `json:"-"`
	// Destructive marks statements that discard live structure — a dropped
	// column, constraint, index, or NOT NULL. It is derived from the classifier's
	// decisions, so both sources report it identically; it is always
	// emitted, never omitted, because a safety flag a consumer gates on
	// must be explicit even when false.
	Destructive bool `json:"destructive"`
	// Route is the planner's aggregate route for the statement.
	Route planner.Route `json:"route"`
	// Backend is the assigned execution strategy; empty for refusals.
	Backend router.Backend `json:"backend,omitempty"`
	// Disposition is what execution would do with the statement now.
	Disposition router.Disposition `json:"disposition"`
	// Reason is the typed cause when target facts refuse this statement.
	Reason verdict.Reason `json:"reason,omitempty"`
	// Class identifies how a consumer routes a refused statement.
	Class verdict.Class `json:"class,omitempty"`
	// Owner identifies who owns work with no online-safety problem.
	Owner verdict.Owner `json:"owner,omitempty"`
	// BlockingPassthroughEligible reports whether an operator may request the
	// bounded blocking path for this refusal. Present exactly on refusals.
	BlockingPassthroughEligible *bool `json:"blocking_passthrough_eligible,omitempty"`
	// Cause is the create path's typed shape refusal for a statement of a
	// greenfield plan (executor.CreateShapeCause): why a table born in the
	// run cannot carry this statement. Present exactly when the create path
	// refused the statement by shape — on a diff-source plan whose table
	// does not exist, that is every statement with Disposition refuse and
	// Reason unsupported-statement. Absent for every other refusal,
	// including an alter-source refusal against an absent table. Stored
	// rather than derived because a JSON consumer has no desired schema to
	// recompute the shape check from; it is the executor's own explanation,
	// so a renderer prints Description() instead. Explanatory, so it is
	// excluded from the fingerprint. Route on Class, not Cause.Class(): Class
	// is the producer's answer, while Cause.Class() is the reading library's
	// and answers "" for a cause added in a newer engine.
	Cause executor.CreateShapeCause `json:"cause,omitempty"`
	// RefusalCause is the refusal's own cause, where its reason spans more
	// than one meaning: which kind of foreign-key drop a
	// declarative-foreign-key refusal is, say. A host branches on it to name
	// the one remedy that applies. Set once, by the refusal that first
	// refused the statement, and empty for a refusal with no narrower cause.
	// The JSON report carries it as refusal_cause, so a consumer of the
	// report can name the remedy too. Explanatory, so it is not part of the
	// fingerprint.
	RefusalCause verdict.Cause `json:"refusal_cause,omitempty"`
	// Publications names, sorted, the publications that would publish a new
	// table's updates or deletes, on a CREATE TABLE refused with the
	// published-without-key cause, so the operator learns which publication
	// the target has that another database may not. Empty otherwise.
	// Explanatory, so it is not part of the fingerprint.
	Publications []string `json:"publications,omitempty"`
	// Decisions are the planner's per-operation classifications.
	Decisions []planner.Decision `json:"decisions"`
	// ExecSQL is the ordered SQL the native backend would run — the safer
	// sequence when the planner constructed one. Empty for non-native
	// routes and for refusals, except a refused drop of a partitioned
	// table's index, which carries its plain DROP INDEX with the execution
	// blocking-index-drop: the one form a run that accepts the blocking
	// lock executes.
	ExecSQL []string `json:"exec_sql,omitempty"`
	// Execution is the typed execution contract for ExecSQL
	// (planner.Execution), present exactly when ExecSQL is. A consumer
	// that runs the statements itself branches on it — it is what says
	// each step runs in its own implicit transaction, never inside an
	// enclosing transaction block. It is derived from ExecSQL's presence,
	// so it is excluded from the fingerprint like the other explanatory
	// fields.
	Execution planner.Execution `json:"execution,omitempty"`
	// Guidance is the typed manual path for a rewrite-required refusal,
	// drawn from the suggest contract's Guidance vocabulary
	// (docs/suggest-report.md): the engine will not run the statement, and
	// this names what to do instead. Present exactly when Disposition is
	// rewrite-required. Explanatory, so it is excluded from the
	// fingerprint.
	Guidance suggest.Guidance `json:"guidance,omitempty"`
	// Resumes is present when the statement is the one a copy-and-swap run
	// stopped on the table records, which a run resumes through
	// copy-and-swap whatever the statement routes to against the table's
	// current shape (ResumeStoppedRun). Explanatory, so it is excluded from
	// the fingerprint; the route and backend it sets are not.
	Resumes *Resume `json:"resumes,omitempty"`
	// AcceptsDefaultWriteWindow is true on an online-attach or
	// online-create-partition statement whose parent has a DEFAULT
	// partition when the run's acknowledgement
	// (--accept-default-write-window, Options.AcceptDefaultWriteWindow)
	// accepts the write window the attach opens on it: from when the attach
	// adds the DEFAULT partition's proof CHECK until the ATTACH commits, a
	// write the parent routes there inside the new bound fails with SQLSTATE
	// 23514. Without the acknowledgement the run refuses such an attach, and
	// so does its dry run, which then prints no plan. Explanatory, so it is
	// excluded from the fingerprint, as every acknowledgement is.
	AcceptsDefaultWriteWindow bool `json:"accepts_default_write_window,omitempty"`
}

// Resume is the stopped copy-and-swap run a statement resumes.
type Resume struct {
	// Phase is the phase the run stopped in, by the checkpoint's stable
	// phase name (copying, catching_up, reconciling, verifying, or
	// cutover). The run reads its row again under the table's lock and
	// carries on from the phase it finds then.
	Phase ResumePhase `json:"phase"`
	// Mode is how the stopped run handled the table's writes, which a
	// resume must match: offline, blocking them, or live, streaming them
	// through a replication slot. Absent when the row records neither.
	Mode ResumeMode `json:"mode,omitempty"`
	// LastSaved is when the stopped run last saved its row, which says how
	// long ago it stopped.
	LastSaved time.Time `json:"last_saved"`
}

// ResumePhase is the phase a stopped copy-and-swap run stopped in, by the
// checkpoint's stable phase name. A host switches on these constants, with
// a default branch, since a later engine may add a phase.
type ResumePhase string

const (
	// ResumeCopying is a run stopped while it copied the source's rows.
	ResumeCopying ResumePhase = "copying"
	// ResumeCatchingUp is a run stopped while it applied captured changes.
	ResumeCatchingUp ResumePhase = "catching_up"
	// ResumeReconciling is a run stopped while it recovered from a lost
	// replication slot.
	ResumeReconciling ResumePhase = "reconciling"
	// ResumeVerifying is a run stopped while it verified the shadow
	// against the source.
	ResumeVerifying ResumePhase = "verifying"
	// ResumeCutover is a run stopped at the swap, which may have committed.
	ResumeCutover ResumePhase = "cutover"
)

// ResumeMode is how a stopped copy-and-swap run handled the table's
// writes.
type ResumeMode string

const (
	// ResumeOffline is a run that blocked the table's writes
	// (--block-writes); only an offline run resumes it.
	ResumeOffline ResumeMode = "offline"
	// ResumeLive is a run that streamed the table's writes through a
	// replication slot; only a live run resumes it.
	ResumeLive ResumeMode = "live"
)

// Report is the dry-run plan for one change against one table.
type Report struct {
	// FormatVersion is the report contract version; always FormatVersion.
	FormatVersion int `json:"format_version"`
	// Source is the front door that derived the plan.
	Source Source `json:"source"`
	// Schema is the target schema; empty when the submitted statement did
	// not qualify one.
	Schema string `json:"schema,omitempty"`
	// Table is the target table; empty when the statement has no single
	// table target (index maintenance, an enum type).
	Table string `json:"table,omitempty"`
	// Type is the target enum type of a diff-source plan for a desired enum
	// type file; empty for every other plan. Its statements are ALTER
	// TYPE ... ADD VALUE, which name the type themselves, so it is not part
	// of the fingerprint.
	Type string `json:"type,omitempty"`
	// Extension is the target extension of a diff-source plan for a
	// desired extension file; empty for every other plan. Its one
	// statement names the extension itself, so it is not part of the
	// fingerprint.
	Extension string `json:"extension,omitempty"`
	// Sequence is the target sequence of a diff-source plan for a desired
	// sequence file; empty for every other plan. Its one statement names
	// the sequence itself, so it is not part of the fingerprint.
	Sequence string `json:"sequence,omitempty"`
	// ServerVersion is the PostgreSQL server_version the plan was derived
	// against. Classification is version-sensitive, so a stored or
	// forwarded report names the server whose rules produced it; empty
	// only for sources that never connected.
	ServerVersion string `json:"server_version,omitempty"`
	// TableExists reports whether the live table was found. Set by every
	// source that introspects the target (diff, and the alter dry run);
	// nil means the plan has no single table target to introspect. For
	// diff, false means the statements are the full desired schema; for
	// an alter dry run, false means the plan was classified from zero
	// facts and executing it would fail.
	TableExists *bool `json:"table_exists,omitempty"`
	// Disposition is the aggregate disposition across all statements:
	// what would happen if the engine executed this plan now.
	Disposition router.Disposition `json:"disposition"`
	// Reason is the typed refusal cause when target facts make an otherwise
	// executable routed plan unsafe.
	Reason verdict.Reason `json:"reason,omitempty"`
	// Class identifies how a consumer routes an aggregate refusal.
	Class verdict.Class `json:"class,omitempty"`
	// Owner identifies who owns aggregate work with no online-safety problem.
	Owner verdict.Owner `json:"owner,omitempty"`
	// Fingerprint is the plan's stable identity (see ComputeFingerprint). An
	// approver pins it when the plan is reviewed; an executor recomputes it
	// at apply time and refuses on mismatch — that is how "the plan a
	// reviewer approves is the plan that executes" is enforced across
	// storage and forwarding.
	Fingerprint string `json:"fingerprint"`
	// PinnableFingerprint is set only on a desired-state preview that
	// withdrew a plan holding a destructive statement (RefuseDestructive):
	// the identity the plan had before the withdrawal, which is the value a
	// run pins with the acknowledgement to execute it. Fingerprint then
	// identifies the withdrawn, refused plan, which no run executes.
	// Explanatory: excluded from the fingerprint.
	PinnableFingerprint string `json:"pinnable_fingerprint,omitempty"`
	// ExtensionSchemas are the schemas the desired file's unqualified names
	// also resolved against (statement.DesiredSchema.WithExtensionSchemas),
	// in the order they were searched. A table that does not exist yet is
	// created from the file's own statements under that search path, so the
	// fingerprint covers them: the same SQL resolved against other schemas
	// can bind other types and functions. Empty when the file named none.
	ExtensionSchemas []string `json:"extension_schemas,omitempty"`
	// CommentsRemoved is true on an alter-source plan whose submitted
	// statement's comments were removed before it was planned
	// (statement.ParseOneRemovingComments), so the plan is the uncommented
	// statement's. Statement SQL is the deparser's rendering, which carries
	// no comment either way, so the fingerprint is the uncommented
	// statement's too: explanatory, so excluded from the fingerprint. A
	// diff-source plan never carries it, since a desired file with a
	// comment is refused (statement.ErrCommentLoss).
	CommentsRemoved bool `json:"comments_removed,omitempty"`
	// Statements is the ordered plan; empty means there is nothing to do.
	Statements []Statement `json:"statements"`
	// Advisories are the typed observations the diff made about the live
	// table or enum type that its statements do not carry
	// (schemadiff.Advisory): the invalid indexes it saw and declined to
	// drop, the enum labels the file no longer lists, which PostgreSQL
	// cannot drop, and the columns the plan adds, drops, or retypes, which
	// fail the application's prepared statements whose result type they
	// change. Present only on a plan whose table or type exists, and only
	// when there is something to report: a diff-source plan carries every
	// kind, and an alter-source plan only row-type-change.
	// Advisory, not executable — the change list and the destructive gate
	// are unaffected, and an empty Statements with an advisory present
	// means the table is not clean even though there is nothing to run.
	// Explanatory, so excluded from the fingerprint.
	Advisories []schemadiff.Advisory `json:"advisories,omitempty"`
}

// RoutePartitionedParent applies the partitioned-parent policy to a report
// whose target is a partitioned table, on a server of major version
// serverMajor. A statement whose steps are a CREATE INDEX is routed to the
// partition-aware index build instead of refused: its one step becomes the
// statement itself with the execution partitioned-index-build, because the
// substitute the planner made for a plain table (a concurrent build) cannot
// run on a partitioned parent and the submitted form blocks writes to the
// whole tree. The partitions are not in the plan; the build lists them when
// it runs. Every other statement is checked against
// preflight.RefusesPartitionedParent and refused by its cause, so the
// unsupported shapes (index adoption, a NOT VALID foreign key before version
// 18, a concurrent drop of the parent's index) stay refused. A refused
// diff-derived drop of the parent's index then discloses the one drop
// PostgreSQL accepts (see discloseBlockingIndexDrop). A statement
// RoutePartitionedKeyBuilds or RoutePartitionedForeignKeyBuilds already
// routed is left as it is. A report on a table that is not partitioned must
// not pass through here.
func RoutePartitionedParent(report *Report, serverMajor int) error {
	causes := make([]preflight.PartitionRefusalCause, len(report.Statements))
	for i := range report.Statements {
		st := &report.Statements[i]
		if routedOnStatement(st.Execution) {
			continue
		}
		routes, err := preflight.RoutesToPartitionedIndexBuild(st.ExecSQL)
		if err != nil {
			return err
		}
		if routes {
			routeToPartitionedBuild(st, planner.ExecutionPartitionedIndexBuild)
			continue
		}
		if causes[i], err = preflight.RefusesPartitionedParent(serverMajor, st.ExecSQL); err != nil {
			return err
		}
	}
	if err := RefuseUnsupportedPartitionedParent(report, causes); err != nil {
		return err
	}
	for i := range report.Statements {
		if causes[i] == preflight.PartitionCauseConcurrentIndexDrop {
			markNoOnlineForm(&report.Statements[i])
			discloseBlockingIndexDrop(&report.Statements[i])
		}
	}
	return nil
}

// markNoOnlineForm reports no-online-form on each decision of a refused drop
// of a partitioned table's index that claims a safe form: safer-idiom, whose
// concurrent drop refuseStatements already withdrew, and online-idiom, a
// submitted DROP INDEX CONCURRENTLY. PostgreSQL refuses a concurrent drop of
// that index, so a host keying on either reason would offer a form that
// cannot run.
func markNoOnlineForm(st *Statement) {
	for j := range st.Decisions {
		switch st.Decisions[j].Reason {
		case planner.ReasonSaferIdiom, planner.ReasonOnlineIdiom:
			st.Decisions[j].Reason = planner.ReasonNoOnlineForm
		}
	}
}

// discloseBlockingIndexDrop gives a refused diff-derived drop of a
// partitioned table's index the plain DROP INDEX as its one step, with the
// execution blocking-index-drop. PostgreSQL has no concurrent drop for that
// index, so the plain drop is the only one there is; the statement stays
// refused, and the fingerprint covers the step and its execution, so a
// reviewed plan pins the drop form a run accepting the blocking lock
// executes. A statement that is not a drop of one reviewed index is left as
// refused.
func discloseBlockingIndexDrop(st *Statement) {
	if st.Kind != schemadiff.ChangeDropIndex || st.Drops == nil || st.Drops.Kind != schemadiff.DroppedIndex {
		return
	}
	st.ExecSQL = []string{st.SQL}
	st.Execution = planner.ExecutionBlockingIndexDrop
}

// RoutePartitionedKeyBuilds routes, in a report whose target is a
// partitioned table, every executable statement that is a lone ADD PRIMARY
// KEY or ADD UNIQUE (preflight.RoutesToPartitionedKeyBuild) to the
// partitioned key build: its one step becomes the statement itself with the
// execution partitioned-key-build, because the substitute the planner made
// for a plain table (a concurrent unique build and ADD CONSTRAINT ... USING
// INDEX) cannot run on a partitioned parent. The partitions are not in the
// plan; the build lists them when it runs. The imperative dry run calls it
// before RoutePartitionedParent, which leaves the routed statements alone,
// and then runs the build's admission, which refuses a shape the build does
// not carry. A report on a table that is not partitioned must not pass
// through here. A desired-state plan, which runs no such admission, uses
// RouteDesiredPartitionedKeyBuilds instead.
func RoutePartitionedKeyBuilds(report *Report) error {
	return routePartitionedKeyBuilds(report, false)
}

// RouteDesiredPartitionedKeyBuilds is RoutePartitionedKeyBuilds for a
// desired-state plan, which runs no admission of its own between the plan
// and the run: it routes only a key whose shape the build admits
// (executor.AdmitPartitionedKeyShape), so a plan that shows the build is one
// the run executes as the build, once the run's whole-plan admission has
// read the build's catalog refusals (migrate.AdmitPlanPartitionedKeys). A
// key a desired file adds is planned schema-qualified and named, the
// server's default name filled in for an unnamed one; a key with a clause
// the build cannot carry, such as DEFERRABLE or INCLUDE, keeps the
// planner's steps and meets RoutePartitionedParent's refusal.
func RouteDesiredPartitionedKeyBuilds(report *Report) error {
	return routePartitionedKeyBuilds(report, true)
}

// routePartitionedKeyBuilds routes each executable statement
// preflight.RoutesToPartitionedKeyBuild accepts, and with admittedShapeOnly
// only those the build's static admission accepts too.
func routePartitionedKeyBuilds(report *Report, admittedShapeOnly bool) error {
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionExecute {
			continue
		}
		routes, err := preflight.RoutesToPartitionedKeyBuild(st.SQL)
		if err != nil {
			return err
		}
		if !routes {
			continue
		}
		if admittedShapeOnly && executor.AdmitPartitionedKeyShape(st.SQL) != nil {
			continue
		}
		routeToPartitionedBuild(st, planner.ExecutionPartitionedKeyBuild)
	}
	return nil
}

// RoutePartitionedForeignKeyBuilds routes, in a report whose target is a
// partitioned table on a server of major version serverMajor, every
// executable statement that is a lone ADD FOREIGN KEY without NOT VALID
// (preflight.RoutesToPartitionedForeignKeyBuild, which is false from
// version 18) to the partitioned foreign key build: its one step becomes the
// statement itself with the execution partitioned-foreign-key-build,
// because the substitute the planner made for a plain table (ADD ... NOT
// VALID, then VALIDATE) cannot run on a partitioned parent before version
// 18. The partitions are not in the plan; the build lists them when it runs.
// The imperative dry run calls it before RoutePartitionedParent, which
// leaves the routed statements alone, and then runs the build's admission,
// which refuses a shape the build does not carry. A report on a table that
// is not partitioned must not pass through here.
func RoutePartitionedForeignKeyBuilds(report *Report, serverMajor int) error {
	return routePartitionedForeignKeyBuilds(report, serverMajor, false)
}

// RouteDesiredPartitionedForeignKeyBuilds is RoutePartitionedForeignKeyBuilds
// for a desired-state plan, which runs no admission of its own between the
// plan and the run: it routes only a foreign key whose shape the build
// admits (executor.AdmitPartitionedForeignKeyShape), so a plan that shows
// the build is one the run executes as the build. A foreign key a desired
// file adds is planned with a qualified referenced table and an explicit
// referenced column list, which the build needs; one with a clause the build
// cannot carry, such as an unnamed foreign key, keeps the planner's NOT
// VALID then VALIDATE steps and meets RoutePartitionedParent's refusal.
func RouteDesiredPartitionedForeignKeyBuilds(report *Report, serverMajor int) error {
	return routePartitionedForeignKeyBuilds(report, serverMajor, true)
}

// routePartitionedForeignKeyBuilds routes each executable statement
// preflight.RoutesToPartitionedForeignKeyBuild accepts, and with
// admittedShapeOnly only those the build's static admission accepts too.
func routePartitionedForeignKeyBuilds(report *Report, serverMajor int, admittedShapeOnly bool) error {
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionExecute {
			continue
		}
		routes, err := preflight.RoutesToPartitionedForeignKeyBuild(serverMajor, st.SQL)
		if err != nil {
			return err
		}
		if !routes {
			continue
		}
		if admittedShapeOnly && executor.AdmitPartitionedForeignKeyShape(st.SQL) != nil {
			continue
		}
		routeToPartitionedBuild(st, planner.ExecutionPartitionedForeignKeyBuild)
	}
	return nil
}

// routedOnStatement reports whether a front door already routed the
// statement, on the statement as submitted, to an execution that runs it as
// a flow of its own, which the partitioned-parent policy leaves alone.
func routedOnStatement(e planner.Execution) bool {
	switch e {
	case planner.ExecutionPartitionedKeyBuild, planner.ExecutionPartitionedForeignKeyBuild, planner.ExecutionOnlineAttach,
		planner.ExecutionUnfinishedPartitionedIndexDrop, planner.ExecutionPartitionedRetype:
		return true
	default:
		return false
	}
}

// RouteOnlineAttach routes, in a report whose target is a partitioned
// table, every statement the router marked rewrite-required that is an
// ATTACH PARTITION, FOR VALUES or DEFAULT (preflight.RoutesToOnlineAttach), to the
// online attach: the statement executes, its one step is the statement
// itself with the execution online-attach, and it carries no manual
// guidance. The planner cannot construct the attach's proofs from the
// statement, so it offers no safer sequence; the online attach builds them
// from the live catalog when it runs. The imperative dry run calls it before
// RoutePartitionedParent, which leaves the routed statement alone. The
// report executes when every statement now does.
func RouteOnlineAttach(report *Report) error {
	lifted := false
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionRewriteRequired {
			continue
		}
		routes, err := preflight.RoutesToOnlineAttach(st.SQL)
		if err != nil {
			return err
		}
		if !routes {
			continue
		}
		st.Disposition = router.DispositionExecute
		st.Guidance = ""
		routeToPartitionedBuild(st, planner.ExecutionOnlineAttach)
		lifted = true
	}
	if lifted && allExecute(report.Statements) {
		report.Disposition = router.DispositionExecute
	}
	return nil
}

// RouteOnlineCreatePartition routes, in an alter-source report on the
// partitioned parent, the executing CREATE TABLE ... PARTITION OF ... FOR
// VALUES the router planned to run as written to the online create of a
// partition: its one step is the statement itself, with the execution
// online-create-partition. The imperative dry run calls it for a statement
// migrate.AdmitCreatePartition admitted. A statement that is not such a
// CREATE, or does not execute, is left alone.
func RouteOnlineCreatePartition(report *Report) error {
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionExecute {
			continue
		}
		_, creates, err := statement.CreatedPartition(st.SQL)
		if err != nil {
			return fmt.Errorf("route the online create of a partition: %w", err)
		}
		if !creates {
			continue
		}
		routeToPartitionedBuild(st, planner.ExecutionOnlineCreatePartition)
	}
	return nil
}

// RoutePartitionedRetype routes, in an alter-source report on a partitioned
// table, every executing statement the router sent to copy-and-swap to the
// online partitioned retype: the statement carries the native route and
// backend, since no shadow table is built, and its one step is the statement
// itself, with the execution partitioned-retype. The planner's decisions
// keep the copy-and-swap route they classified the change with, which is
// where PostgreSQL's own rebuild of the partitioned indexes sends it. The
// imperative dry run calls it for a statement migrate.RunsPartitionedRetype
// admits, so the report shows the retype the run executes.
func RoutePartitionedRetype(report *Report) {
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionExecute || st.Backend != router.BackendCopyAndSwap {
			continue
		}
		st.Route = planner.RouteNative
		st.Backend = router.BackendNative
		routeToPartitionedBuild(st, planner.ExecutionPartitionedRetype)
	}
}

// ResumeStoppedRun marks the first statement of a report as the statement
// of the copy-and-swap run stopped on the report's table, which the run
// resumes in place of the route the router chose against the table's
// current shape: a run stopped after its swap committed has already put
// the statement's shape live, so the statement may route elsewhere. It is
// the one statement of an imperative dry run's report, and the first of a
// desired-state dry run's plan, the one statement of the plan the run
// meets the stopped run with. The statement carries the copy-and-swap route
// and backend, executes, and carries resume as Resumes; the planner's
// decisions stay as they classified the current shape, without a safer
// sequence, since nothing native runs, and every refusal and execution
// field is cleared. The report executes once every statement does. An
// empty report is a contract violation: it has no statement a stopped run
// can record.
func ResumeStoppedRun(report *Report, resume Resume) error {
	if len(report.Statements) == 0 {
		return errors.New("resume stopped copy-and-swap run: no planned statement")
	}
	st := &report.Statements[0]
	st.Route = planner.RouteCopyAndSwap
	st.Backend = router.BackendCopyAndSwap
	st.Disposition = router.DispositionExecute
	st.Reason, st.Class, st.Owner = "", "", ""
	st.BlockingPassthroughEligible = nil
	st.Cause = ""
	st.RefusalCause = ""
	st.ExecSQL = nil
	st.Execution = ""
	st.Guidance = ""
	withdrawSaferAdvice(st)
	st.Resumes = &resume
	if allExecute(report.Statements) {
		report.Disposition = router.DispositionExecute
		report.Reason, report.Class, report.Owner = "", "", ""
	}
	return nil
}

// allExecute reports whether every statement executes.
func allExecute(statements []Statement) bool {
	for _, st := range statements {
		if st.Disposition != router.DispositionExecute {
			return false
		}
	}
	return true
}

// routeToPartitionedBuild makes the statement's execution the named
// partition-aware build: the one step is the statement, and a decision that
// carried the planner's substitute carries the build as its safer sequence
// instead.
func routeToPartitionedBuild(st *Statement, execution planner.Execution) {
	st.ExecSQL = []string{st.SQL}
	st.Execution = execution
	for i := range st.Decisions {
		if len(st.Decisions[i].SaferSQL) > 0 {
			st.Decisions[i].SaferSQL = []string{st.SQL}
			st.Decisions[i].SaferSQLExecution = execution
		}
	}
}

// RefuseUnsupportedPartitionedParent marks statements as refused when
// partition-aware admission rejects their execution steps. causes is
// positional over report.Statements — one entry per planned statement, empty
// where the statement is admitted — because the class of the refusal is a
// property of the cause (docs/refusal-classes.md), not of the reason. A
// length mismatch, or a cause the classification registry does not name,
// is a contract violation: the report would carry a refusal it cannot
// explain, so it fails closed before any statement is marked.
func RefuseUnsupportedPartitionedParent(report *Report, causes []preflight.PartitionRefusalCause) error {
	if len(causes) != len(report.Statements) {
		return fmt.Errorf("refuse partitioned parent: %d causes for %d planned statements", len(causes), len(report.Statements))
	}
	refusals := make([]verdict.Refusal, len(causes))
	for i, cause := range causes {
		if cause == "" {
			continue
		}
		r, ok := PartitionRefusal(cause)
		if !ok {
			return fmt.Errorf("%w: refuse partitioned parent: planned statement %d carries unclassified cause %q", executor.ErrInvariantViolation, i+1, cause)
		}
		refusals[i] = r
	}
	refuseStatements(report, func(i int) (verdict.Refusal, executor.CreateShapeCause) {
		return refusals[i], ""
	})
	return nil
}

// RefuseUnsupportedCreateShape marks the create-path statements whose
// connection-free shape checks refuse them and stamps each one with the
// executor's typed cause. refused is positional over report.Statements — one
// entry per planned statement, nil where the statement is admitted. A length
// mismatch means the two sides no longer agree on what the plan contains,
// so no positional marking is safe and the report is left untouched. A
// refusal the cause vocabulary does not name is a contract violation: the
// report would carry a refusal it cannot explain, so it fails closed before
// any statement is marked.
func RefuseUnsupportedCreateShape(report *Report, refused []error) error {
	if len(refused) != len(report.Statements) {
		return fmt.Errorf("refuse create shapes: %d refusals for %d planned statements", len(refused), len(report.Statements))
	}
	causes := make([]executor.CreateShapeCause, len(refused))
	refusals := make([]verdict.Refusal, len(refused))
	publications := make([][]string, len(refused))
	for i, err := range refused {
		if err == nil {
			continue
		}
		if shapeErr, ok := errors.AsType[*executor.CreateShapeError](err); ok {
			publications[i] = shapeErr.Publications
		}
		causes[i] = executor.CreateShapeCauseOf(err)
		if causes[i] == "" {
			return fmt.Errorf("%w: refuse create shapes: planned statement %d is refused without a create-shape cause: %w", executor.ErrInvariantViolation, i+1, err)
		}
		r, ok := CreateShapeRefusal(causes[i])
		if !ok {
			return fmt.Errorf("%w: refuse create shapes: planned statement %d carries unclassified cause %q", executor.ErrInvariantViolation, i+1, causes[i])
		}
		refusals[i] = r
	}
	refuseStatements(report, func(i int) (verdict.Refusal, executor.CreateShapeCause) {
		return refusals[i], causes[i]
	})
	for i := range report.Statements {
		// Only the refusal that set the statement's cause names its
		// publications; an earlier refusal keeps the statement as it was.
		st := &report.Statements[i]
		if st.Cause == executor.CreateShapePublishedWithoutKey && causes[i] == st.Cause {
			st.Publications = publications[i]
		}
	}
	return nil
}

// refuseStatements withdraws every piece of execution advice from each
// statement the selector classifies and, when any statement was refused,
// stamps the first refusal on the report. The selector returns the zero
// Refusal for a statement it leaves alone, and names the create path's cause
// for the statement, empty when the refusal is not the create path's. An
// already-refused statement or report keeps its reason, class, and cause:
// the first refusal wins because an earlier mutator saw the more specific
// cause. Every refusal mutator goes through here, so a field added later is
// withdrawn in one place.
func refuseStatements(report *Report, refused func(i int) (verdict.Refusal, executor.CreateShapeCause)) {
	for i := range report.Statements {
		r, cause := refused(i)
		if r.IsZero() {
			continue
		}
		st := &report.Statements[i]
		alreadyRefused := st.Disposition == router.DispositionRefuse
		st.Backend = ""
		st.Disposition = router.DispositionRefuse
		if !alreadyRefused {
			// INV: RF-7 — the statement's class comes from the proof.
			st.Reason, st.Class, st.Owner = r.Reason(), r.Class(), r.Owner()
			st.Cause = cause
			st.RefusalCause = r.Cause()
			st.BlockingPassthroughEligible = new(verdict.AcceptedBlockingEligible(r))
		}
		if report.Disposition != router.DispositionRefuse {
			report.Reason, report.Class, report.Owner = r.Reason(), r.Class(), r.Owner()
			report.Disposition = router.DispositionRefuse
		}
		st.ExecSQL = nil
		st.Execution = ""
		withdrawSaferAdvice(st)
	}
}

// DiscloseGreenfieldExecution makes executable statements describe the plain,
// bounded builds used for a table born in this run. The report must describe
// a table that does not exist yet; the function returns without mutation
// unless the report establishes that precondition. Each create step commits in
// its own transaction under the brief lock_timeout and statement_timeout
// budget, so CREATE TABLE is visible before its indexes build and a concurrent
// writer that already knows the name makes the step fail fast rather than
// block. The build is classified metadata-only because its cost is bounded by
// that budget on a table born in the run. Reclassifying keeps the statement in
// a state router.Route can produce: an execute disposition never carries a
// safer-idiom decision without its rewrite.
func DiscloseGreenfieldExecution(report *Report) {
	if report.TableExists == nil {
		return
	}
	if *report.TableExists {
		return
	}
	for i := range report.Statements {
		st := &report.Statements[i]
		if st.Disposition != router.DispositionExecute {
			continue
		}
		st.ExecSQL = []string{st.SQL}
		st.Execution = planner.ExecutionAutocommit
		withdrawSaferAdvice(st)
		for j := range st.Decisions {
			if st.Decisions[j].Reason == planner.ReasonSaferIdiom {
				st.Decisions[j].Reason = planner.ReasonMetadataOnly
			}
		}
	}
}

// withdrawSaferAdvice clears the planner's per-decision online rewrite from
// a statement whose execution advice no longer applies — a refusal, or a
// greenfield build that runs as written. Every mutator that withdraws
// execution advice goes through here, so a decision field added later is
// cleared in one place.
func withdrawSaferAdvice(st *Statement) {
	for j := range st.Decisions {
		st.Decisions[j].SaferSQL = nil
		st.Decisions[j].SaferSQLExecution = ""
	}
}

// NewReport returns an empty report for source with the contract version
// stamped and Statements non-nil, so an empty plan serializes as [] rather
// than null.
func NewReport(source Source) Report {
	return Report{
		FormatVersion: FormatVersion,
		Source:        source,
		Statements:    []Statement{},
	}
}

// FromRouted converts one routed statement into a plan statement.
// Destructive is derived from the classifier's decisions — one destructive
// operation makes the statement destructive — so every source that routes
// through the planner reports it identically by construction. A
// rewrite-required statement additionally carries the typed manual path
// (Guidance), derived through the same mapping the suggest report uses; a
// rewrite-required decision with no known guidance is a contract violation
// and fails closed.
func FromRouted(rs router.Statement) (Statement, error) {
	st := Statement{
		SQL:         rs.Statement,
		Route:       rs.Route,
		Backend:     rs.Backend,
		Disposition: rs.Disposition,
		Decisions:   rs.Decisions,
		ExecSQL:     rs.ExecSQL,
	}
	if len(st.ExecSQL) > 0 {
		st.Execution = planner.ExecutionAutocommit
	}
	if st.Disposition == router.DispositionRefuse {
		// A planner-level refusal carries no target-fact reason of its
		// own; stamp the same typed reason the run path's refusal verdict
		// reports, so a dry-run report and a run receipt for the same
		// statement match on the typed field alone.
		r := RoutedRefusal(rs.Decisions)
		st.Reason, st.Class, st.Owner = r.Reason(), r.Class(), r.Owner()
		st.BlockingPassthroughEligible = new(verdict.AcceptedBlockingEligible(r))
	}
	for _, d := range rs.Decisions {
		if d.Destructive {
			st.Destructive = true
			break
		}
	}
	if rs.Disposition == router.DispositionRewriteRequired {
		guidance, err := RewriteRequiredGuidance(rs)
		if err != nil {
			return Statement{}, err
		}
		st.Guidance = guidance
	}
	return st, nil
}

// RewriteRequiredGuidance derives the typed manual path for a statement
// the router marked rewrite-required, for the plan report and the run
// verdict alike: the first decision that is not executable as submitted — a
// safer-idiom decision or an app-breaking rename — names the operation the
// manual path is for. A multi-operation statement always
// advises splitting first (ManualGuidance's contract), which covers the
// case where the rewrite exists but could not be applied to a compound
// statement. The operation list and decision list are index-aligned by the
// planner's contract (one decision per operation, in order); a mismatch,
// or a rewrite-required statement whose every decision is executable as
// submitted, is a contract violation and fails closed.
func RewriteRequiredGuidance(rs router.Statement) (suggest.Guidance, error) {
	ops, err := statement.ParseOps(rs.Statement)
	if err != nil {
		return "", fmt.Errorf("parse rewrite-required statement: %w", err)
	}
	if len(ops) != len(rs.Decisions) {
		return "", fmt.Errorf("planner produced %d decisions for %d operations", len(rs.Decisions), len(ops))
	}
	for i, d := range rs.Decisions {
		if !d.ExecutableAsSubmitted() {
			return suggest.ManualGuidance(ops[i], len(ops) > 1)
		}
	}
	return "", fmt.Errorf("rewrite-required statement %q has no decision that needs a rewrite", rs.Statement)
}

// Fingerprint computes the plan's stable identity: "sha256:" plus the hex
// digest over what would execute — each statement's canonical SQL, route,
// backend, disposition, and exec_sql, in plan order, and for a statement
// that drops an object, the kind, name, and definition of what it drops
// after a file separator. Explanatory fields
// (decisions, kind, destructive, reason, cause, guidance) are excluded, so
// a reworded reason does not change identity but a rerouted or resequenced
// plan does. A statement that runs as the partitioned index build, the
// partitioned key build, or the partitioned foreign key build also hashes
// its execution: its exec_sql is the statement as written, and the same text
// run literally (a CREATE INDEX CONCURRENTLY, an ALTER TABLE ... ADD PRIMARY
// KEY, an ALTER TABLE ... ADD FOREIGN KEY) is a different plan.
// A refused drop of a partitioned table's index that carries the
// blocking-index-drop execution hashes it the same way, so a reviewed plan
// cannot switch drop forms unnoticed, and so does the drop of an unfinished
// partitioned index build's leftover that carries the
// unfinished-partitioned-index-drop execution.
// Every other statement leaves its execution out, so its identity is the one
// it always had. The exact
// serialization is part of the contract (docs/plan-report.md) and changes
// only with a format_version bump. This is a plan identity, not a schema
// fingerprint: it never participates in schema-state comparison.
//
// extensionSchemas are the report's ExtensionSchemas. When there are any,
// a group separator and each schema follow the statements, so a plan
// derived without them keeps the identity it always had.
func Fingerprint(statements []Statement, extensionSchemas ...string) string {
	h := sha256.New()
	for _, st := range statements {
		writeField(h, st.SQL)
		writeField(h, string(st.Route))
		writeField(h, string(st.Backend))
		writeField(h, string(st.Disposition))
		for _, sql := range st.ExecSQL {
			writeField(h, sql)
		}
		if hashesExecution(st.Execution) {
			writeField(h, string(st.Execution))
		}
		if st.Drops != nil {
			h.Write([]byte{0x1c}) // file separator: the dropped object follows
			writeField(h, string(st.Drops.Kind))
			writeField(h, st.Drops.Name)
			writeField(h, st.Drops.Definition)
			for _, dep := range st.Drops.Dependents {
				writeField(h, dep)
			}
		}
		h.Write([]byte{0x1e}) // record separator: one per statement
	}
	if len(extensionSchemas) > 0 {
		h.Write([]byte{0x1d}) // group separator: the search path follows
		for _, schema := range extensionSchemas {
			writeField(h, schema)
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeFingerprint returns the Fingerprint of everything in r that is
// part of the plan's identity: its statements and its extension schemas.
// Every path that builds a report sets r.Fingerprint from this method, so
// a field added to the identity cannot be left out at one call site.
func (r Report) ComputeFingerprint() string {
	return Fingerprint(r.Statements, r.ExtensionSchemas...)
}

// hashesExecution reports whether the fingerprint covers a statement's
// execution: one whose exec_sql is the statement as written and whose
// execution decides how it runs — the partitioned index, key, and foreign
// key builds, the online attach and create of a partition, the accepted
// blocking drop of a partitioned table's index, the proven drop of an
// unfinished partitioned index build's leftover, and the online retype of
// a partitioned table's columns.
// Every other execution is derived from exec_sql and keeps the identity it
// always had.
func hashesExecution(e planner.Execution) bool {
	switch e {
	case planner.ExecutionPartitionedIndexBuild, planner.ExecutionPartitionedKeyBuild,
		planner.ExecutionPartitionedForeignKeyBuild, planner.ExecutionBlockingIndexDrop,
		planner.ExecutionOnlineAttach, planner.ExecutionOnlineCreatePartition, planner.ExecutionUnfinishedPartitionedIndexDrop,
		planner.ExecutionPartitionedRetype:
		return true
	default:
		return false
	}
}

// writeField hashes one field with a trailing unit separator, so adjacent
// fields can never collide by concatenation.
func writeField(h hash.Hash, field string) {
	h.Write([]byte(field))
	h.Write([]byte{0x1f})
}
