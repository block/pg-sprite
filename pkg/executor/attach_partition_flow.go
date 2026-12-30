package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// The online ATTACH PARTITION flow. A plain ATTACH scans the new table to
// prove its rows fit the bound, scans the parent's DEFAULT partition to prove
// none of its rows does, builds every index of the parent the table lacks,
// and validates every CHECK, NOT NULL, and foreign key it must create, all
// while it holds ACCESS EXCLUSIVE on the table and the DEFAULT partition.
// This flow does each of those first, while writes go on, with the steps of
// the attach_*.go files, and then runs the reviewed ATTACH, which changes
// only the catalog.

var (
	// ErrAttachPartitionUnsupportedShape is returned when the statement is
	// not one ALTER TABLE schema.parent ATTACH PARTITION table FOR VALUES
	// ... or DEFAULT: another statement, or an unqualified parent.
	ErrAttachPartitionUnsupportedShape = errors.New("the statement is not an ATTACH PARTITION the online attach takes")
	// ErrAttachPartitionTable is returned when the table the statement
	// attaches does not exist, is neither a plain nor a partitioned table,
	// has a foreign table or an unfinished detach below it, is already a
	// partition or inheritance child of another table, is a plain table
	// that other tables inherit from, or does not have the
	// parent's columns by name, type, and collation; when the statement
	// attaches a DEFAULT partition to a parent that already has one; or when the parent's
	// DEFAULT partition, or a partition below it, is neither a plain nor a
	// partitioned table, whose rows the flow cannot prove online; or, for
	// the online create of a partition, when a table of the partition's name
	// holds rows or is a partitioned table. Every one of these is read
	// before anything is changed.
	ErrAttachPartitionTable = errors.New("the table to attach is not a standalone plain or partitioned table with the parent's columns")
	// ErrAttachPartitionDefaultWindow is returned, before anything is
	// added, when the parent has a DEFAULT partition and the caller did
	// not accept the write window its proof opens: from the moment the
	// proof is added until the attach commits, a write the parent routes to
	// the DEFAULT partition with a key inside the new bound fails with a
	// check violation. A proof an earlier run left on the DEFAULT partition
	// is dropped before the refusal returns.
	ErrAttachPartitionDefaultWindow = errors.New("the parent has a DEFAULT partition, and the attach's write window on it was not accepted")
	// errSecondDefaultPartition is returned, inside ErrAttachPartitionTable,
	// when a DEFAULT bound names a table other than the parent's DEFAULT
	// partition. It is checked before anything is read of the DEFAULT
	// partition's tree, which a DEFAULT bound never proves.
	errSecondDefaultPartition = errors.New("the parent already has a DEFAULT partition, and a partitioned table has at most one")
)

// secondDefaultPartition is the refusal of a DEFAULT bound under a parent
// whose DEFAULT partition is deflt.
func secondDefaultPartition(deflt relationFacts) error {
	return fmt.Errorf("%w: %w: %s", ErrAttachPartitionTable, errSecondDefaultPartition, qualifiedName(deflt.schema, deflt.name))
}

// AttachPartitionOptions bounds the online attach.
type AttachPartitionOptions struct {
	// Attach bounds the brief transaction that runs the ATTACH.
	Attach Budget
	// Validate bounds each validation of a proof, CHECK, NOT NULL helper,
	// or foreign key. From PostgreSQL 18 a partitioned table's foreign key
	// is validated in one statement across its whole tree, so Overall
	// bounds the tree's validation, not each partition's.
	Validate ValidateBudget
	// Index bounds each concurrent build of one of the parent's indexes on
	// the table. On a partitioned table it bounds each leaf's build inside
	// each parent index's partitioned build, so the step can take up to
	// leaves times indexes times the budget.
	Index ConcurrentBudget
	// HolderWait is the longest each of these waits outside the lock queue,
	// while a reader or writer holds a table it locks, before it requests
	// ACCESS EXCLUSIVE: the ADD of each proof, CHECK, and NOT NULL helper,
	// the drop of a proof, and the ATTACH. The index step's ADD CONSTRAINT
	// ... USING INDEX, which takes ACCESS EXCLUSIVE on the table, and the
	// foreign key step's ADD ... NOT VALID, which takes SHARE ROW EXCLUSIVE
	// on the table and the referenced table, and, for a partitioned
	// referenced table, on every partition of it, do not wait outside the
	// queue: each requests its lock at once, under the pool's lock_timeout.
	HolderWait time.Duration
	// AcceptDefaultWriteWindow accepts the write window the DEFAULT
	// partition's proof opens (see ErrAttachPartitionDefaultWindow). The
	// flow adds that proof last, right before the attach, to keep the
	// window short.
	AcceptDefaultWriteWindow bool

	// afterParentChecked runs, in the online create of a partition, after
	// the refusals it makes before the create and before the
	// transaction that creates the table; nil runs nothing. Only tests set
	// it, to change the parent or the relation under the name between the
	// two.
	afterParentChecked func()
}

func (o AttachPartitionOptions) validate() error {
	if err := o.Attach.validate(); err != nil {
		return err
	}
	if err := o.Validate.validate(); err != nil {
		return err
	}
	if err := o.Index.validate(); err != nil {
		return err
	}
	if o.HolderWait < 0 || o.HolderWait > maxOverallBudget {
		return fmt.Errorf("lock holder wait must be between 0 and %s, got %s", maxOverallBudget, o.HolderWait)
	}
	return nil
}

// AttachPartitionStepKind is what one step of the attach gave the table, or
// the DEFAULT partition.
type AttachPartitionStepKind string

const (
	// AttachPartitionStepBoundProof is the table's CHECK that implies the
	// bound.
	AttachPartitionStepBoundProof AttachPartitionStepKind = "bound-proof"
	// AttachPartitionStepIndex is one index of the parent.
	AttachPartitionStepIndex AttachPartitionStepKind = "index"
	// AttachPartitionStepCheck is one CHECK constraint of the parent.
	AttachPartitionStepCheck AttachPartitionStepKind = "check"
	// AttachPartitionStepNotNull is one column the parent declares NOT NULL.
	AttachPartitionStepNotNull AttachPartitionStepKind = "not-null"
	// AttachPartitionStepForeignKey is one enforced foreign key of the
	// parent.
	AttachPartitionStepForeignKey AttachPartitionStepKind = "foreign-key"
	// AttachPartitionStepDefaultProof is the DEFAULT partition's CHECK that
	// excludes the bound.
	AttachPartitionStepDefaultProof AttachPartitionStepKind = "default-proof"
)

// AttachPartitionStep is what the flow did for one thing the attach needs.
type AttachPartitionStep struct {
	Kind AttachPartitionStepKind `json:"kind"`
	// Name is the parent's index, constraint, or column, the proof CHECK's
	// name, or, for the table step, the table's name.
	Name string `json:"name"`
	// Action is what the step did: found, added, validated, built, keyed,
	// or set-not-null; for the table step, created or found; for a proof,
	// dropped when the run took it off outside the ATTACH's own
	// transaction.
	Action string `json:"action"`
}

// attachPartitionStepDropped is the Action of a proof the run dropped
// outside the ATTACH's own transaction.
const attachPartitionStepDropped = "dropped"

// AttachPartitionReport says what an online attach did.
type AttachPartitionReport struct {
	// ParentSchema and Parent identify the partitioned table.
	ParentSchema string `json:"parent_schema"`
	Parent       string `json:"parent"`
	// Schema and Table identify the attached table. They are set, on an
	// error too, once the flow has resolved the table, and empty when it
	// stopped before resolving it.
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table,omitempty"`
	// Bound is the partition's FOR VALUES clause as the server prints it.
	Bound string `json:"bound,omitempty"`
	// Attached is true when this run attached the table, and false when it
	// found it already attached.
	Attached bool `json:"attached"`
	// TableScan says whether the ATTACH this run ran read the table's rows
	// under ACCESS EXCLUSIVE: AttachScanSkipped when it did not, and
	// AttachScanNotSkipped when the server did not confirm it took the
	// table's proof CHECK as implying the bound, so it may have checked the
	// rows, or its partitions' rows. The attach goes on either way. Set only
	// when Attached.
	TableScan AttachScan `json:"table_scan,omitempty"`
	// DefaultScan says the same of the parent's DEFAULT partition and its
	// proof, or is AttachScanNoDefaultPartition when there is no DEFAULT
	// partition to check: the parent has none, or the table is attached as
	// that partition. Set only when Attached.
	DefaultScan AttachScan `json:"default_scan,omitempty"`
	// Steps lists what the run gave the table and the DEFAULT partition, in
	// order, including what it found already in place, and each proof it
	// dropped outside the ATTACH's own transaction: a proof an earlier run
	// left on a table found already attached, or the DEFAULT partition's
	// after a run that did not attach. It is returned with the error too.
	Steps []AttachPartitionStep `json:"steps,omitempty"`
	// Duration is the wall-clock time of the whole run. It encodes as
	// integer nanoseconds.
	Duration time.Duration `json:"duration_ns"`
}

// AttachPartitionOnline runs a reviewed ALTER TABLE ... ATTACH PARTITION ...
// FOR VALUES or DEFAULT online, and returns once the table is a partition of
// the parent.
//
// The statement is one ALTER TABLE schema.parent ATTACH PARTITION table FOR
// VALUES ... or DEFAULT, on the preflighted partitioned table; an unqualified table name
// resolves under AttemptSearchPath of the parent's schema. The run holds the
// parent's advisory table lock (LK-1), so a second run on the same parent is
// refused with a *dbconn.TableLockHeldError; cfg is the connection target
// that lock's session dials. Under the lock it:
//
//  1. resolves the parent, the table, and the parent's DEFAULT partition,
//     and refuses a table that is not a standalone plain or partitioned
//     table with the parent's columns, a plain one with inheritance
//     children, a partitioned one with a foreign
//     table or an unfinished detach below it, or a DEFAULT partition that
//     is not a plain or partitioned table, or has a partition below it
//     that is neither
//     (ErrAttachPartitionTable), and a DEFAULT partition the caller did not
//     accept the write window of (ErrAttachPartitionDefaultWindow); for a
//     DEFAULT bound, refuses a parent that already has a DEFAULT partition
//     (ErrAttachPartitionTable);
//  2. gives the table a validated CHECK that implies the bound, which from
//     then on refuses writes to the table outside it; for a DEFAULT bound
//     the CHECK is that the table holds no row of any other partition's
//     bound, rendered from the parent's partitions, which the ATTACH reads
//     again under its lock and refuses when they changed, and any such
//     CHECK an earlier run rendered from other partitions is dropped first;
//  3. gives the table every CHECK and NOT NULL of the parent, validated;
//  4. gives the table every index of the parent, built concurrently, and
//     its primary key and unique constraints;
//  5. gives the table every enforced foreign key of the parent, validated;
//  6. gives the DEFAULT partition, when there is one, a validated CHECK that
//     excludes the bound;
//  7. runs the reviewed ATTACH, which scans and builds nothing, and drops
//     both proof CHECKs in its transaction; were the server not to take a
//     proof as implying the bound, the ATTACH scans that table within its
//     budget and still attaches, and TableScan and DefaultScan report the
//     scan.
//
// Every step reads the catalog and decides, so a failure keeps what earlier
// steps finished on the table, and rerunning the same statement resumes; a
// table found already attached has any leftover proof dropped and is
// reported as found. The DEFAULT partition's proof is the exception: a run
// that stops without attaching, on an error, a cancel, or a lost table
// lock, drops it under a context of its own, so the DEFAULT partition takes
// the writes inside the new bound again, and reports the drop in Steps.
// When that drop fails, the error names the CHECK and the statement that
// drops it.
//
// A table that is itself partitioned gets a parent's unique index from the
// partitioned index build, whose ON ONLY index on the table, invalid while
// the build runs, is still cloned valid and unique onto every partition
// created under the table. The attach therefore cleans up after that build
// as BuildPartitionedIndex does: when the build is stopped by the caller or
// from outside (Tracker.CancelBuild, pg_cancel_backend), its ON ONLY indexes
// that no partition index is attached to are dropped within
// sessionCleanupTimeout of the cleanup's start, and the error is a
// *PartitionedIndexCancelError coded cancelled-by-caller or
// cancelled-externally; when a partition's rows break the index, the build
// unwinds (*PartitionedIndexUnwindError). Each ON ONLY index's drop first
// proves the attach's table lock held by its own session. With that lock lost the
// attach drops nothing, and the error is a *PartitionedIndexLockLostError,
// coded invariant-violation, that names each index the build left with its
// DROP statement. The leaf indexes stay, and the rerun recovers them.
//
// A pool smaller than a concurrent index build needs is refused with
// ErrPoolTooSmall before the lock is taken.
func AttachPartitionOnline(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string, o AttachPartitionOptions) (AttachPartitionReport, error) {
	return attachPartitionWith(ctx, cfg, pool, pt, sql, false, o, nil, 0)
}

// AttachPartitionOnlineAsStep is AttachPartitionOnline reported to the run
// step at: the whole attach is step at.Step of a run that owns the tracker,
// and each statement it runs is a statement of that one step. While one of
// the index step's concurrent builds runs, the tracker's Progress reads the
// server's progress of that build, and Tracker.CancelBuild stops it: the
// run then fails with ErrCancelledExternally inside the *InvalidIndexError
// the build leaves, and a rerun removes that index and builds it again. On
// a table that is itself partitioned, that error is inside the
// *PartitionedIndexCancelError of the table's partitioned index build,
// coded cancelled-externally (see AttachPartitionOnline). The call never
// calls Start or Finish.
func AttachPartitionOnlineAsStep(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string, o AttachPartitionOptions, at RunStep) (AttachPartitionReport, error) {
	if err := at.validate(); err != nil {
		return AttachPartitionReport{}, err
	}
	return attachPartitionWith(ctx, cfg, pool, pt, sql, false, o, at.Tracker, at.Step)
}

// attachPartitionWith runs the online attach of the ATTACH sql, first
// creating the table it attaches when create is set (see
// CreatePartitionOnline).
func attachPartitionWith(ctx context.Context, cfg dbconn.Config, pool *pgxpool.Pool, pt preflight.PreflightedTable, sql string, create bool, o AttachPartitionOptions, tracker *progress.Tracker, runStep int) (AttachPartitionReport, error) {
	rep := AttachPartitionReport{ParentSchema: pt.Schema(), Parent: pt.Table()}
	if err := o.validate(); err != nil {
		return rep, err
	}
	st, attach, err := admitAttachPartition(sql, pt)
	if err != nil {
		return rep, err
	}
	if pool.Config().MaxConns < buildMinConns {
		return rep, fmt.Errorf("the online attach builds indexes concurrently, which needs %d pool connections, and the pool holds %d: %w",
			buildMinConns, pool.Config().MaxConns, ErrPoolTooSmall)
	}
	start := time.Now()
	if tracker != nil {
		start = tracker.Now()
	}
	ran := false
	var stepErr error
	err = runUnderParentLockThen(ctx, cfg, pool, pt.Schema(), pt.Table(), "the online attach", func(lockedCtx context.Context) error {
		ran = true
		f := attachPartitionFlow{pool: pool, st: st, attach: attach, create: create, searchPath: AttemptSearchPath(pt.Schema(), nil), opts: o, tracker: tracker, runStep: runStep, rep: &rep}
		stepErr = f.run(lockedCtx)
		return stepErr
	}, afterAttachIndexStop(pt))
	if !ran {
		return rep, err
	}
	// INV: LK-1 — a lost lock dropped no index; the error names what the
	// index step's partitioned build created and left, still coded
	// invariant-violation.
	err = withAttachIndexLockLostLeftovers(ctx, err, stepErr)
	rep.Duration = elapsedSince(tracker, start)
	return rep, err
}

// AdmitAttachPartitionShape is the statement-shape half of the online
// attach's admission: one ALTER TABLE schema.parent ATTACH PARTITION table
// FOR VALUES ... or DEFAULT. It needs no connection, so a dry run learns the shape
// refusal the attach would return, ErrAttachPartitionUnsupportedShape,
// before it runs anything. A statement the parser rejects is returned as
// the parser's error, untyped.
func AdmitAttachPartitionShape(sql string) error {
	_, err := admitAttachPartitionShape(sql)
	return err
}

// admitAttachPartitionShape returns the ATTACH the statement is, refusing
// every shape the online attach does not take.
func admitAttachPartitionShape(sql string) (statement.AttachPartition, error) {
	attach, ok, err := statement.AttachedPartition(sql)
	if err != nil {
		return attach, err
	}
	if !ok {
		return attach, fmt.Errorf("%w: not a single ALTER TABLE ... ATTACH PARTITION", ErrAttachPartitionUnsupportedShape)
	}
	if attach.ParentSchema == "" {
		return attach, fmt.Errorf("%w: the partitioned table %s is not schema-qualified", ErrAttachPartitionUnsupportedShape, attach.Parent)
	}
	return attach, nil
}

// admitAttachPartition is the attach's admission check: the statement's
// shape, on the schema-qualified table the preflight verified, which must be
// partitioned. Nothing is executed on a refusal.
func admitAttachPartition(sql string, pt preflight.PreflightedTable) (statement.Statement, statement.AttachPartition, error) {
	attach, err := admitAttachPartitionShape(sql)
	if err != nil {
		return statement.Statement{}, attach, err
	}
	st, err := statement.ParseOne(sql)
	if err != nil {
		return statement.Statement{}, attach, err
	}
	// INV: ST-7 — the executor runs exactly the statement that was gated, and
	// only against the table the preflight proof verified.
	if attach.ParentSchema != pt.Schema() || attach.Parent != pt.Table() {
		return statement.Statement{}, attach, fmt.Errorf("%w: ST-7: statement targets %q but preflight verified %q",
			ErrInvariantViolation, qualifiedName(attach.ParentSchema, attach.Parent), qualifiedName(pt.Schema(), pt.Table()))
	}
	if !pt.Partitioned() {
		return statement.Statement{}, attach, fmt.Errorf("%w: %s", ErrNotPartitionedTable, qualifiedName(pt.Schema(), pt.Table()))
	}
	return st, attach, nil
}

// attachPartitionFlow is one run of the online attach under the parent's
// advisory lock.
type attachPartitionFlow struct {
	pool   *pgxpool.Pool
	st     statement.Statement
	attach statement.AttachPartition
	// create is set when the run first creates the table it attaches.
	create     bool
	searchPath []string
	opts       AttachPartitionOptions
	tracker    *progress.Tracker
	runStep    int
	rep        *AttachPartitionReport
}

// attachResolved is what the flow resolved under the lock.
type attachResolved struct {
	parentOID uint32
	// parentIsPartition is set when the parent is itself a partition, so
	// the table's proof carries the parent's own partition constraint.
	parentIsPartition bool
	table             relationFacts
	deflt             relationFacts
}

func (f attachPartitionFlow) run(ctx context.Context) error {
	if f.create {
		if err := f.createTable(ctx); err != nil {
			return err
		}
	}
	table, attached, target, err := f.resolveTarget(ctx)
	// The report takes the table's names before the error is checked: a
	// bound resolveTarget cannot prove comes back with the table resolved,
	// so the report still says which table it was. A table it could not
	// resolve leaves both names empty.
	f.rep.Schema, f.rep.Table = table.schema, table.name
	if err != nil {
		return err
	}
	if attached.found {
		return f.keepAttachedDefault(ctx, table, attached.bound)
	}
	if !target.hasDefault() {
		return f.attachTarget(ctx, table, target)
	}
	// A run that stops without attaching takes the DEFAULT partition's
	// proof off again, whichever step stopped it: the write window it opens
	// was accepted for an attach, not for a stopped run.
	if err := f.attachTarget(ctx, table, target); err != nil {
		return f.withdrawDefaultProof(ctx, target, err)
	}
	return nil
}

// resolveTarget resolves the tables of the attach and derives the proofs of
// its bound: the table's CHECK implying the bound and, when the parent has a
// DEFAULT partition, that partition's CHECK excluding it. It refuses what
// resolve refuses and a bound the attach cannot prove. A DEFAULT bound's
// table already a partition of the parent is returned as attached, with no
// target: it needs no proof (findAttachedDefault).
func (f attachPartitionFlow) resolveTarget(ctx context.Context) (attachTable, attachedDefault, attachPartitionTarget, error) {
	r, err := f.resolve(ctx)
	if err != nil {
		return attachTable{}, attachedDefault{}, attachPartitionTarget{}, err
	}
	table := r.attachTable()
	attached, err := f.findAttachedDefault(ctx, r.parentOID, table)
	if err != nil {
		return table, attachedDefault{}, attachPartitionTarget{}, err
	}
	if attached.found {
		return table, attached, attachPartitionTarget{}, nil
	}
	table, bound, deflt, err := deriveAttachBoundProofs(ctx, briefTx{pool: f.pool}, r, f.attach.Bound)
	if err != nil {
		return table, attachedDefault{}, attachPartitionTarget{}, err
	}
	return table, attachedDefault{}, attachPartitionTarget{st: f.st, searchPath: f.searchPath, parentOID: r.parentOID,
		parentIsPartition: r.parentIsPartition, bound: bound, partitioned: table.partitioned, deflt: deflt, empty: f.create}, nil
}

// attachTable is the table the attach resolved.
func (r attachResolved) attachTable() attachTable {
	return attachTable{oid: r.table.oid, schema: r.table.schema, name: r.table.name, partitioned: r.table.relkind == "p"}
}

// deriveAttachBoundProofs derives the proofs of the bound for the resolved
// tables: the table's CHECK implying the bound and, when the parent has a
// DEFAULT partition, that partition's CHECK excluding it (otherwise the zero
// proof). The flow and the leftovers list both take their proofs from it, so
// the list names exactly the CHECKs a run adds. A DEFAULT bound is proved
// on the table alone: a parent that already has another DEFAULT partition
// is refused, and the table itself as that partition, attached by an
// earlier run, needs no exclusion. A DEFAULT partition's proof a release
// that deparsed every key expression left is taken in place of this one's
// (attachProof.adoptDeparsed).
func deriveAttachBoundProofs(ctx context.Context, tx briefTx, r attachResolved, b statement.PartitionBound) (attachTable, attachProof, attachProof, error) {
	table := r.attachTable()
	if b.Default && r.deflt.oid != 0 && r.deflt.oid != r.table.oid {
		return table, attachProof{}, attachProof{}, secondDefaultPartition(r.deflt)
	}
	check, exclusion, err := deriveAttachBoundCheck(ctx, tx, r.parentOID, b)
	if err != nil {
		return table, attachProof{}, attachProof{}, err
	}
	var deflt attachProof
	if r.deflt.oid != 0 && !b.Default {
		deflt = attachProof{kind: attachProofDefault, tableOID: r.deflt.oid, schema: r.deflt.schema, table: r.deflt.name, expr: exclusion}
		if deflt, err = deflt.adoptDeparsed(ctx, tx, r.parentOID, b); err != nil {
			return table, attachProof{}, attachProof{}, err
		}
	}
	return table, table.proof(attachProofBound, check, ""), deflt, nil
}

// readMembership reads the parents of the table the attach resolved.
func (f attachPartitionFlow) readMembership(ctx context.Context, table attachTable, target attachPartitionTarget) (attachMembership, error) {
	var m attachMembership
	err := briefTx{pool: f.pool}.read(ctx, "read the parents of "+table.qualified(), func(ctx context.Context, q querier) error {
		var err error
		m, err = readAttachMembership(ctx, q, target.bound)
		return err
	})
	return m, err
}

// refusePrepare returns the attach's refusal of a table it would prepare: one
// that is already a partition or inheritance child of another table, a plain
// one with inheritance children, a partitioned one whose tree
// requireAttachTableTree refuses or that a unique
// index or key of the parent cannot be built on (requireAttachUniqueKeys),
// one with a column the constraint step could not set NOT NULL
// (requireAttachNotNullsSupported) or that the index step could not give
// a parent index or key
// (requireAttachIndexesSupported), and a DEFAULT partition whose write
// window the caller did not accept. It is the last refusal before the
// attach gives the table anything.
func (f attachPartitionFlow) refusePrepare(ctx context.Context, m attachMembership, table attachTable, target attachPartitionTarget) error {
	if m.isPartition || len(m.parents) > 0 {
		return fmt.Errorf("%w: %s is a partition or inheritance child of table %v", ErrAttachPartitionTable, table.qualified(), m.parents)
	}
	if table.partitioned {
		err := briefTx{pool: f.pool}.read(ctx, "inspect the partitions of "+table.qualified(), func(ctx context.Context, q querier) error {
			if err := requireAttachTableTree(ctx, q, table.oid, table.qualified()); err != nil {
				return err
			}
			return requireAttachUniqueKeys(ctx, q, target.parentOID, table)
		})
		if err != nil {
			return err
		}
	} else if err := f.refuseInheritanceParent(ctx, table); err != nil {
		return err
	}
	err := briefTx{pool: f.pool}.read(ctx, "read the NOT NULL columns and indexes of "+table.qualified()+" and of its partitioned parent", func(ctx context.Context, q querier) error {
		if err := requireAttachNotNullsSupported(ctx, q, target.parentOID, table); err != nil {
			return err
		}
		return requireAttachIndexesSupported(ctx, q, target.parentOID, table.node())
	})
	if err != nil {
		return err
	}
	if target.hasDefault() {
		return f.refuseDefaultWindow(target.deflt.qualified())
	}
	return nil
}

// refuseInheritanceParent refuses a plain table that other tables inherit
// from (requireNoInheritanceChildren), before the run gives it anything. A
// partitioned table's pg_inherits children are its partitions, which the
// attach takes along, so the caller asks this only of a plain table. The
// attach asks again under its locks, for a child added since.
func (f attachPartitionFlow) refuseInheritanceParent(ctx context.Context, table attachTable) error {
	return briefTx{pool: f.pool}.read(ctx, "read the inheritance children of "+table.qualified(), func(ctx context.Context, q querier) error {
		return requireNoInheritanceChildren(ctx, q, table.oid, table.qualified())
	})
}

// refuseDefaultWindow refuses the DEFAULT partition named deflt unless the
// caller accepted its write window.
func (f attachPartitionFlow) refuseDefaultWindow(deflt string) error {
	if f.opts.AcceptDefaultWriteWindow {
		return nil
	}
	return fmt.Errorf("%w: %s; until the attach commits, writes it receives inside the new bound would fail",
		ErrAttachPartitionDefaultWindow, deflt)
}

// attachTarget prepares the table and the DEFAULT partition unless the
// table is already attached, then runs the attach step.
func (f attachPartitionFlow) attachTarget(ctx context.Context, table attachTable, target attachPartitionTarget) error {
	m, err := f.readMembership(ctx, table, target)
	if err != nil {
		return err
	}
	// A table already attached to the parent, by an earlier run or by
	// someone else, needs only its leftover proofs dropped, which the attach
	// step does.
	if !m.isPartitionOf(target.parentOID) {
		if err := f.prepare(ctx, target.parentOID, m, table, target); err != nil {
			return err
		}
	}
	res, err := attachPartitionOnline(ctx, f.pool, target, f.opts.Attach, f.opts.HolderWait, f.tracker, f.started)
	for _, p := range res.dropped {
		f.record(attachProofStepKind(p), p.name(), attachPartitionStepDropped)
	}
	if err != nil {
		return err
	}
	f.rep.Bound, f.rep.Attached = res.bound, res.action == attachPartitionAttached
	f.rep.TableScan, f.rep.DefaultScan = res.tableScan, res.defaultScan
	return nil
}

// attachProofStepKind is the report's kind for a proof the attach step
// dropped.
func attachProofStepKind(p attachProof) AttachPartitionStepKind {
	if p.kind == attachProofDefault {
		return AttachPartitionStepDefaultProof
	}
	return AttachPartitionStepBoundProof
}

// resolve resolves the parent, the table as the statement spells it under
// the attempt's search_path, and the parent's DEFAULT partition, and refuses
// a table that is not a plain or partitioned table with the parent's
// columns, and, for a FOR VALUES bound, a DEFAULT partition whose rows the
// exclusion proof cannot prove (requireAttachDefaultTree). A partitioned
// table's own tree is refused only when an attach is to happen
// (refusePrepare), so a rerun on a table already attached finds it whatever
// has been added below it since.
func (f attachPartitionFlow) resolve(ctx context.Context) (attachResolved, error) {
	var r attachResolved
	err := briefTx{pool: f.pool}.run(ctx, "resolve the tables of the attach", f.searchPath, false, func(ctx context.Context, tx pgx.Tx) error {
		parent, err := f.resolveParent(ctx, tx)
		if err != nil {
			return err
		}
		r.parentOID = parent.oid
		r.parentIsPartition = parent.isPartition
		tableOID, err := resolveAttachName(ctx, tx, f.attach.Schema, f.attach.Name)
		if err != nil {
			return err
		}
		spelled := qualifiedName(f.attach.Schema, f.attach.Name)
		if tableOID == 0 {
			return fmt.Errorf("%w: %s does not exist", ErrAttachPartitionTable, spelled)
		}
		var found bool
		if r.table, found, err = relationByOID(ctx, tx, tableOID); err != nil {
			return err
		}
		if !found || (r.table.relkind != "r" && r.table.relkind != "p") {
			return fmt.Errorf("%w: %s is of kind %q, and the online attach takes a plain or partitioned table", ErrAttachPartitionTable, spelled, r.table.relkind)
		}
		// The online create's table may have been replaced by a partitioned
		// one since its create step read it; refuse it here, before any
		// prepare step adds a proof, key, index, or foreign key to it.
		if f.create {
			if err := refusePartitionedTable(r.table); err != nil {
				return err
			}
		}
		if err := requireAttachColumns(ctx, tx, parent.oid, r.table); err != nil {
			return err
		}
		// A DEFAULT bound proves nothing on the parent's DEFAULT partition:
		// it is the table, already attached, or a second one, refused.
		if f.attach.Bound.Default {
			r.deflt, err = readAttachDefault(ctx, tx, parent)
			return err
		}
		r.deflt, err = resolveAttachDefault(ctx, tx, parent)
		return err
	})
	return r, err
}

// resolveParent resolves the parent as the statement spells it and refuses
// one that is not a partitioned table.
func (f attachPartitionFlow) resolveParent(ctx context.Context, tx pgx.Tx) (relationFacts, error) {
	parentOID, err := resolveAttachName(ctx, tx, f.attach.ParentSchema, f.attach.Parent)
	if err != nil {
		return relationFacts{}, err
	}
	if parentOID == 0 {
		return relationFacts{}, fmt.Errorf("%w: %s does not exist", ErrNotPartitionedTable, qualifiedName(f.attach.ParentSchema, f.attach.Parent))
	}
	parent, found, err := relationByOID(ctx, tx, parentOID)
	if err != nil {
		return relationFacts{}, err
	}
	if !found || parent.relkind != "p" {
		return relationFacts{}, fmt.Errorf("%w: %s is not a partitioned table when the catalog is read under the table lock",
			ErrNotPartitionedTable, qualifiedName(f.attach.ParentSchema, f.attach.Parent))
	}
	return parent, nil
}

// resolveAttachDefault resolves the parent's DEFAULT partition, the zero
// value for none, and refuses one whose rows the exclusion proof cannot prove
// (requireAttachDefaultTree).
func resolveAttachDefault(ctx context.Context, tx pgx.Tx, parent relationFacts) (relationFacts, error) {
	deflt, err := readAttachDefault(ctx, tx, parent)
	if err != nil {
		return relationFacts{}, err
	}
	if deflt.oid == 0 {
		return deflt, nil
	}
	if err := requireAttachDefaultTree(ctx, tx, deflt.oid, qualifiedName(deflt.schema, deflt.name)); err != nil {
		return relationFacts{}, err
	}
	return deflt, nil
}

// readAttachDefault reads the parent's DEFAULT partition, the zero value
// for none.
func readAttachDefault(ctx context.Context, tx pgx.Tx, parent relationFacts) (relationFacts, error) {
	var defaultOID uint32
	if err := tx.QueryRow(ctx, attachDefaultPartitionSQL, parent.oid).Scan(&defaultOID); err != nil {
		return relationFacts{}, fmt.Errorf("read the DEFAULT partition of %s: %w", qualifiedName(parent.schema, parent.name), err)
	}
	if defaultOID == 0 {
		return relationFacts{}, nil
	}
	deflt, found, err := relationByOID(ctx, tx, defaultOID)
	if err != nil {
		return relationFacts{}, err
	}
	if !found {
		return relationFacts{}, fmt.Errorf("%w: ST-7: the DEFAULT partition %d of %s vanished", ErrInvariantViolation, defaultOID, qualifiedName(parent.schema, parent.name))
	}
	return deflt, nil
}

// requireAttachDefaultTree refuses a DEFAULT partition whose rows the
// exclusion proof cannot prove: one that is neither a plain nor a
// partitioned table, or a partitioned one with a partition at any level
// that is neither, such as a foreign table, whose CHECK the server marks
// validated without reading its rows.
func requireAttachDefaultTree(ctx context.Context, q querier, defaultOID uint32, spelled string) error {
	var rel, relkind string
	err := q.QueryRow(ctx, attachDefaultTreeKindSQL, defaultOID).Scan(&rel, &relkind)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the partitions of the DEFAULT partition %s: %w", spelled, err)
	}
	return fmt.Errorf("%w: %s, the DEFAULT partition %s or a partition below it, is of kind %q, and the online attach proves only a plain or partitioned table's rows",
		ErrAttachPartitionTable, rel, spelled, relkind)
}

// attachDefaultTreeKindSQL finds, in the DEFAULT partition's tree, the
// DEFAULT partition itself and every partition below it at any level, a
// relation that is neither a plain nor a partitioned table, in name order.
// It walks pg_inherits rather than calling pg_partition_tree, which takes
// ACCESS SHARE on every partition it lists, so the dry run and the run's
// first read do not queue behind a session waiting on a leaf; under the
// ATTACH's locks the tree is already held. Every relation, operator, and
// function is pg_catalog-qualified (CO-9).
const attachDefaultTreeKindSQL = `WITH RECURSIVE tree(relid) AS (
	    SELECT $1::pg_catalog.oid
	    UNION ALL
	    SELECT i.inhrelid
	      FROM pg_catalog.pg_inherits i
	      JOIN tree ON i.inhparent OPERATOR(pg_catalog.=) tree.relid
	)
	SELECT c.oid::pg_catalog.regclass::pg_catalog.text, c.relkind::pg_catalog.text
	  FROM tree t
	  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.relid
	 WHERE c.relkind::pg_catalog.text NOT IN ('r', 'p')
	 ORDER BY 1
	 LIMIT 1`

// requireAttachTableTree refuses a partitioned table to attach whose tree
// the run cannot prepare: one with a foreign table at any level, whose rows
// the bound proof's CHECK is marked validated on without reading them, and
// one with a partition whose detach has not finished, which the attach's
// index pairing leaves out.
func requireAttachTableTree(ctx context.Context, q querier, tableOID uint32, spelled string) error {
	tree, err := listPartitionTree(ctx, q, tableOID)
	if err != nil {
		return err
	}
	if foreign := foreignPartitions(tree); len(foreign) > 0 {
		return fmt.Errorf("%w: %s has the foreign table %s below it, and the online attach proves only a plain or partitioned table's rows",
			ErrAttachPartitionTable, spelled, strings.Join(foreign, ", "))
	}
	if pending := detachPendingPartitions(tree); len(pending) > 0 {
		return fmt.Errorf("%w: %s has the partition %s below it whose detach has not finished; finish it with DETACH PARTITION ... FINALIZE, then rerun",
			ErrAttachPartitionTable, spelled, strings.Join(pending, ", "))
	}
	return nil
}

// resolveAttachName resolves a name as the statement spells it, 0 for none.
func resolveAttachName(ctx context.Context, tx pgx.Tx, schema, name string) (uint32, error) {
	spelled := pgx.Identifier{name}
	if schema != "" {
		spelled = pgx.Identifier{schema, name}
	}
	var oid uint32
	if err := tx.QueryRow(ctx, attachResolveSQL, spelled.Sanitize()).Scan(&oid); err != nil {
		return 0, fmt.Errorf("resolve %s: %w", spelled.Sanitize(), err)
	}
	return oid, nil
}

// prepare gives the standalone table, and the DEFAULT partition, everything
// the attach needs to change only the catalog.
func (f attachPartitionFlow) prepare(ctx context.Context, parentOID uint32, m attachMembership, table attachTable, target attachPartitionTarget) error {
	if err := f.refusePrepare(ctx, m, table, target); err != nil {
		return prepareRefusal{err: err}
	}
	stale, err := dropOtherBoundProofs(ctx, f.pool, target.bound, f.opts.HolderWait, f.tracker, everyBoundProof)
	for _, name := range stale {
		f.record(AttachPartitionStepBoundProof, name, attachPartitionStepDropped)
	}
	if err != nil {
		return err
	}
	proof, err := ensureAttachProof(ctx, f.pool, target.bound, f.opts.Validate, f.opts.HolderWait, f.tracker, f.started)
	if violation, ok := errors.AsType[*AttachProofViolationError](err); ok {
		violation.DefaultBound = f.attach.Bound.Default
		violation.ParentIsPartition = target.parentIsPartition
	}
	if err != nil {
		return err
	}
	f.record(AttachPartitionStepBoundProof, proof.constraint, string(proof.action))
	// The NOT NULLs go before the indexes: a primary key's step refuses a
	// key column that allows NULL, because setting it NOT NULL there would
	// scan the table under ACCESS EXCLUSIVE.
	constraints, err := ensureAttachConstraints(ctx, f.pool, parentOID, table, f.opts.Validate, f.opts.HolderWait, f.tracker, f.started)
	for _, c := range constraints {
		if c.check != "" {
			f.record(AttachPartitionStepCheck, c.check, string(c.action))
		} else {
			f.record(AttachPartitionStepNotNull, c.column, string(c.action))
		}
	}
	if err != nil {
		return err
	}
	node := table.node()
	indexes, err := ensureAttachIndexes(ctx, f.pool, parentOID, node, f.opts.Index, f.tracker, f.runStep, f.started)
	for _, ix := range indexes {
		f.record(AttachPartitionStepIndex, ix.parentIndex, string(ix.action))
	}
	if err != nil {
		return err
	}
	fks, err := ensureAttachForeignKeys(ctx, f.pool, parentOID, node, f.opts.Validate, f.tracker, f.runStep, f.started)
	for _, fk := range fks {
		f.record(AttachPartitionStepForeignKey, fk.parentFK, string(fk.action))
	}
	if err != nil {
		return err
	}
	if target.hasDefault() {
		// The DEFAULT partition's proof goes last: it refuses the writes the
		// parent routes there inside the bound until the attach commits.
		proof, err := ensureAttachProof(ctx, f.pool, target.deflt, f.opts.Validate, f.opts.HolderWait, f.tracker, f.started)
		if violation, ok := errors.AsType[*AttachProofViolationError](err); ok {
			violation.Create = f.create
		}
		if err != nil {
			return err
		}
		f.record(AttachPartitionStepDefaultProof, proof.constraint, string(proof.action))
	}
	return nil
}

func (f attachPartitionFlow) record(kind AttachPartitionStepKind, name, action string) {
	f.rep.Steps = append(f.rep.Steps, AttachPartitionStep{Kind: kind, Name: name, Action: action})
}

// started reports the statement in flight on the run's step.
func (f attachPartitionFlow) started(op progress.Operation, sql string) {
	if f.tracker != nil {
		f.tracker.StartStep(f.runStep, op, sql)
	}
}
