package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// The attach step, the last of an online ATTACH PARTITION: the proof step
// (ensureAttachProof) gives the table a validated CHECK that implies the
// bound and the parent's DEFAULT partition one that excludes it, the
// constraint step (ensureAttachConstraints) gives the table the parent's
// CHECKs and NOT NULLs, the index step (ensureAttachIndexes) the parent's
// indexes, and the foreign key step the parent's foreign keys; this step
// then runs the reviewed ATTACH.
//
// Once both proofs are validated, the ATTACH skips both scans. Once the
// table also has, for every index of the parent, an index the ATTACH takes,
// and for every foreign key of the parent, a validated one it adopts, it
// builds and validates nothing either, and changes only the catalog. The
// step reads all of that before it requests any lock, and again under the
// locks, and refuses an ATTACH that would do more, so the transaction it
// runs is brief: the ATTACH and the drop of the two proof CHECKs, under the
// locks the ATTACH already holds, so the proofs never outlive it. The run's
// statement budget bounds the ATTACH all the same: were the server not to
// take a proof as implying what it proves, the ATTACH would scan under its
// locks, and past the budget the attempt ends and rolls back. Within the
// budget it attaches, and the step reports the scan, which it reads from
// the server's notices on the ATTACH's own session (collectAttachNotices).

var (
	// errAttachProofNotReady is returned when the table's or the DEFAULT
	// partition's proof CHECK is missing or NOT VALID. Running the proof
	// step again brings it to a validated CHECK.
	errAttachProofNotReady = errors.New("the attach's proof CHECK is missing or NOT VALID")
	// errAttachDefaultPartitionChanged is returned when the parent's
	// DEFAULT partition is not the one the run proved, or the parent has
	// one and the run proved none. The run's proofs stand on another
	// table, so the attach needs a new plan.
	errAttachDefaultPartitionChanged = errors.New("the parent's DEFAULT partition is not the one the run proved")
	// errAttachProofsNotOfTheBound is returned when the proofs the step is
	// given are not the CHECKs the statement's bound derives, so they
	// would not let the ATTACH skip its scans. The attach needs a new
	// plan.
	errAttachProofsNotOfTheBound = errors.New("the attach's proofs are not the ones its bound derives")
	// errAttachIndexNotReady is returned when the table has no index the
	// ATTACH takes for an index of the parent, which the ATTACH would build
	// under its locks. Running the index step again gives the table one.
	errAttachIndexNotReady = errors.New("the attach would build an index on the table")
	// errAttachForeignKeyNotReady is returned when the table has no
	// validated foreign key the ATTACH adopts for a foreign key of the
	// parent, which the ATTACH would create and validate under its locks.
	// Running the foreign key step again gives the table one.
	errAttachForeignKeyNotReady = errors.New("the attach would create or validate a foreign key on the table")
	// errAttachedUnderAnotherBound is returned when the table is already a
	// partition of the parent, under a bound other than the reviewed
	// statement's. The step leaves it and the proofs as they are, for an
	// operator to decide.
	errAttachedUnderAnotherBound = errors.New("the table is a partition of the parent under another bound")
)

// attachNotReady reports whether err says the attach found the table or the
// DEFAULT partition short of what the earlier steps give them, so that the
// ATTACH would scan or build. A rerun of those steps gives them what is
// missing.
func attachNotReady(err error) bool {
	for _, notReady := range []error{
		errAttachProofNotReady,
		errAttachDefaultPartitionChanged,
		errAttachProofsNotOfTheBound,
		errAttachIndexNotReady,
		errAttachForeignKeyNotReady,
		// Of its three checks, a parent whose indexes changed during the
		// step clears on a rerun. The other two compare the step's work with
		// a second read through the same pairing, so only a concurrent change
		// makes them differ; one that differs without it is a pairing bug a
		// rerun repeats, not something an operator can fix.
		errAttachIndexIncomplete,
	} {
		if errors.Is(err, notReady) {
			return true
		}
	}
	return false
}

// attachPartitionAction says what the step did.
type attachPartitionAction string

const (
	// attachPartitionFound: the table was already a partition of the parent.
	attachPartitionFound attachPartitionAction = "found"
	// attachPartitionAttached: the step attached it.
	attachPartitionAttached attachPartitionAction = "attached"
)

// attachPartitionResult is the table once the step is done: a partition of
// the parent, with the bound the catalog records for it.
type attachPartitionResult struct {
	action attachPartitionAction
	// bound is the partition's FOR VALUES clause as the server prints it.
	bound string
	// dropped are the proofs the step dropped from a table it found
	// already attached, set on an error too.
	dropped []attachProof
	// tableScan and defaultScan say whether the ATTACH the step ran skipped
	// the scan of the table and of the DEFAULT partition; empty when the
	// step found the table attached.
	tableScan, defaultScan AttachScan
}

// attachPartitionTarget is the reviewed ATTACH and what the run resolved
// for it.
type attachPartitionTarget struct {
	// st is the reviewed ATTACH PARTITION, run as it was reviewed, under
	// searchPath.
	st         statement.Statement
	searchPath []string
	parentOID  uint32
	// parentIsPartition is set when the parent is itself a partition.
	parentIsPartition bool
	// bound is the proof on the table being attached. Its table is that
	// table.
	bound attachProof
	// partitioned is true when the table being attached is a partitioned
	// table.
	partitioned bool
	// deflt is the proof on the parent's DEFAULT partition, or the zero
	// value when the parent has none.
	deflt attachProof
	// empty is set when the table must still hold no rows when it is
	// attached: the online create made it for a new, empty partition, and
	// a writer may have added rows since. The online create's table is
	// never partitioned; the attach refused one when it resolved the table.
	empty bool
}

// table is the table being attached, as the readiness reads it.
func (t attachPartitionTarget) table() attachTable {
	return attachTable{oid: t.bound.tableOID, schema: t.bound.schema, name: t.bound.table, partitioned: t.partitioned}
}

// hasDefault reports whether the run proved a DEFAULT partition.
func (t attachPartitionTarget) hasDefault() bool { return t.deflt.tableOID != 0 }

// proofs are the proof CHECKs the attach stands on.
func (t attachPartitionTarget) proofs() []attachProof {
	if t.hasDefault() {
		return []attachProof{t.bound, t.deflt}
	}
	return []attachProof{t.bound}
}

// lockOrder is the proofs' tables in the order the ATTACH takes ACCESS
// EXCLUSIVE on them: ATExecAttachPartition locks the DEFAULT partition
// before it opens the table it attaches.
func (t attachPartitionTarget) lockOrder() []attachProof {
	if t.hasDefault() {
		return []attachProof{t.deflt, t.bound}
	}
	return []attachProof{t.bound}
}

// validate refuses a target the step cannot act on.
func (t attachPartitionTarget) validate() error {
	if t.parentOID == 0 {
		return fmt.Errorf("%w: the attach names no resolved parent", ErrInvariantViolation)
	}
	if len(t.searchPath) == 0 {
		return fmt.Errorf("%w: the attach names no search_path to run under", ErrInvariantViolation)
	}
	if t.bound.kind != attachProofBound {
		return fmt.Errorf("%w: the attach's table proof is of kind %q", ErrInvariantViolation, t.bound.kind)
	}
	if t.hasDefault() && t.deflt.kind != attachProofDefault {
		return fmt.Errorf("%w: the attach's DEFAULT partition proof is of kind %q", ErrInvariantViolation, t.deflt.kind)
	}
	for _, p := range t.proofs() {
		if err := p.validate(); err != nil {
			return err
		}
	}
	attach, ok, err := statement.AttachedPartition(t.st.SQL())
	if err != nil {
		return fmt.Errorf("parse the attach: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: the attach step takes an ATTACH PARTITION", ErrInvariantViolation)
	}
	if attach.Bound.Default && t.hasDefault() {
		return fmt.Errorf("%w: an attach of a DEFAULT partition proves no other DEFAULT partition", ErrInvariantViolation)
	}
	return nil
}

// attachPartitionOnline attaches the table to the parent, reading and
// deciding every call, so a rerun resumes:
//
//   - a table that is already a partition of the parent under the
//     statement's bound is found as it stands, and any proof CHECK still on
//     it, or on the DEFAULT partition, is dropped; under another bound it
//     is refused, and nothing is dropped;
//   - a standalone table is first required to carry the proofs the
//     statement's bound derives; one whose proofs are validated, under a
//     parent whose DEFAULT partition is the one proved, and that has every
//     index and foreign key of the parent the ATTACH would otherwise build
//     or validate, is attached;
//   - anything else is refused before any lock is requested.
//
// Before the ATTACH requests its locks, the step waits outside the lock
// queue, up to holderWait, while a reader or writer holds the table or the
// DEFAULT partition, or a table the ATTACH reaches through a foreign key:
// a reader or writer of a table an enforced foreign key of the parent
// references, a writer of any other such table. It reports the wait to
// tracker, which may be nil. The transaction then takes the ATTACH's locks
// in the server's own order, proves under them that the statement's names
// resolve to the tables the run resolved and decides again as in the first
// read, runs the ATTACH,
// proves the table a partition of the parent, and drops the proofs, all
// under b, on a session of its own opened as pool opens its sessions, and
// reports whether the ATTACH skipped the scan of the table and of the
// DEFAULT partition. The caller holds the parent's advisory table lock
// (LK-1).
func attachPartitionOnline(ctx context.Context, pool *pgxpool.Pool, t attachPartitionTarget, b Budget,
	holderWait time.Duration, tracker *progress.Tracker, started attachProofStatementStarted) (attachPartitionResult, error) {
	if err := t.validate(); err != nil {
		return attachPartitionResult{}, err
	}
	if err := b.validate(); err != nil {
		return attachPartitionResult{}, err
	}
	attach, _, err := statement.AttachedPartition(t.st.SQL())
	if err != nil {
		return attachPartitionResult{}, fmt.Errorf("parse the attach: %w", err)
	}
	tx := briefTx{pool: pool}
	var parent relationFacts
	var membership attachMembership
	var present []attachProof
	var fkTables []lockedTable
	var rendered attachPartitions
	err = tx.read(ctx, "inspect the attach of "+t.bound.qualified(), func(ctx context.Context, q querier) error {
		var err error
		if parent, err = attachParent(ctx, q, t.parentOID); err != nil {
			return err
		}
		if membership, err = readAttachMembership(ctx, q, t.bound); err != nil {
			return err
		}
		// A table already attached is compared by its bound alone: it needs
		// no proof, and a DEFAULT bound's proof cannot be rendered again
		// while another partition's detach is pending.
		if membership.isPartitionOf(t.parentOID) {
			if err := requireAttachedUnderBound(ctx, q, t.parentOID, attach.Bound, t.bound, membership.bound); err != nil {
				return err
			}
			present, err = presentAttachProofs(ctx, q, t.proofs())
			return err
		}
		if err := membership.requireStandalone(t.bound); err != nil {
			return err
		}
		if rendered, err = requireProofsOfBound(ctx, q, t, attach.Bound); err != nil {
			return err
		}
		facts, err := requireAttachReady(ctx, q, t, nil)
		if err != nil {
			return err
		}
		fkTables, err = attachForeignKeyLockedTables(ctx, q, facts.parentFKs, t.parentOID, facts.indexes.serverMajor)
		return err
	})
	if err != nil {
		return attachPartitionResult{}, err
	}
	if membership.isPartitionOf(t.parentOID) {
		// An earlier run's attach committed, or someone else attached the
		// table under the same bound: the proofs are redundant either way.
		// Only those still there are dropped, so a rerun with nothing left
		// to drop neither waits for nor locks either table.
		var dropped []attachProof
		for _, p := range present {
			if err := dropAttachProof(ctx, pool, p, holderWait, tracker); err != nil {
				return attachPartitionResult{dropped: dropped}, err
			}
			dropped = append(dropped, p)
		}
		return attachPartitionResult{action: attachPartitionFound, bound: membership.bound, dropped: dropped}, nil
	}
	// INV: LK-2 — the ATTACH takes ACCESS EXCLUSIVE on the table and the
	// DEFAULT partition, the step takes it on every partition below the
	// DEFAULT partition and below a partitioned table before the ATTACH
	// (lockAttachTables), and the ATTACH then takes ACCESS EXCLUSIVE on the
	// tables the parent's foreign keys reference and SHARE ROW EXCLUSIVE on
	// the tables whose foreign keys reference the parent, so it requests
	// its locks once no long-lived reader or writer holds the tables it
	// takes ACCESS EXCLUSIVE on, and no long-lived writer the others, or
	// once holderWait runs out.
	var locked []lockedTable
	for _, p := range t.proofs() {
		locked = append(locked, p.lockedTables()...)
	}
	locked = append(locked, fkTables...)
	if _, err := waitOutsideLockQueue(ctx, pool, locked, holderWait, systemHolderWaitClock(), trackerHolderWaitReport(tracker)); err != nil {
		return attachPartitionResult{}, err
	}
	oids := map[uint32]uint32{}
	before := func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAttachTables(ctx, tx, parent, t); err != nil {
			return err
		}
		// INV: ST-7 — the statement's names resolve, under its own
		// search_path, to the tables the run resolved, and the locks hold
		// them there until the transaction ends.
		if err := proveAttachNames(ctx, tx, t, parent); err != nil {
			return err
		}
		// The ACCESS EXCLUSIVE lock holds out every writer, so a table
		// found empty here is attached empty, and a plain one stays plain.
		if t.empty {
			if err := requireCreatedTableEmpty(ctx, tx, t.bound.tableOID); err != nil {
				return err
			}
		}
		// The index definitions the readiness compares are printed fully
		// qualified only under pg_catalog alone, so the decision reads
		// under it, and the statement's own search_path is restored for
		// the ATTACH.
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(catalogReadPath()...)); err != nil {
			return fmt.Errorf("scope the attach's catalog reads: %w", err)
		}
		m, err := readAttachMembership(ctx, tx, t.bound)
		if err != nil {
			return err
		}
		if err := m.requireStandalone(t.bound); err != nil {
			return err
		}
		if _, err := requireAttachReady(ctx, tx, t, oids); err != nil {
			return err
		}
		// A DEFAULT partition's proof stands on the parent's other
		// partitions, which the parent's SHARE UPDATE EXCLUSIVE now holds
		// as they are until the attach commits.
		if attach.Bound.Default {
			if err := requireSamePartitions(ctx, tx, t.parentOID, rendered); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(t.searchPath...)); err != nil {
			return fmt.Errorf("restore the attach's search_path: %w", err)
		}
		return askForScanNotices(ctx, tx)
	}
	after := func(ctx context.Context, tx pgx.Tx) error {
		m, err := readAttachMembership(ctx, tx, t.bound)
		if err != nil {
			return err
		}
		if !m.isPartitionOf(t.parentOID) {
			return fmt.Errorf("%w: ST-7: %s is not a partition of %s after the attach",
				ErrInvariantViolation, t.bound.qualified(), qualifiedName(parent.schema, parent.name))
		}
		for _, p := range t.proofs() {
			if err := requireAttachProofState(ctx, tx, p, oids[p.tableOID], attachProofDone); err != nil {
				return err
			}
			reportAttachProofStatement(started, progress.OperationBrief, p.dropSQL())
			// INV: LK-2 — the DROP needs ACCESS EXCLUSIVE, which the ATTACH
			// already holds on this table, and changes only the catalog.
			if _, err := tx.Exec(ctx, p.dropSQL()); err != nil {
				return fmt.Errorf("drop attach proof %s on %s: %w", p.name(), p.qualified(), err)
			}
		}
		return nil
	}
	reportAttachProofStatement(started, progress.OperationBrief, t.st.SQL())
	notices, err := collectAttachNotices(ctx, pool, func(session *pgx.Conn) error {
		return executeBoundedAttemptAs(ctx, session, t.st, b, t.searchPath, "", before, after)
	})
	if err != nil {
		return attachPartitionResult{}, fmt.Errorf("attach %s to %s: %w", t.bound.qualified(), qualifiedName(parent.schema, parent.name), err)
	}
	// A DEFAULT partition of a parent with no other partition, the parent
	// not itself a partition, has no partition constraint, which the
	// requireSamePartitions read under the ATTACH's locks held so.
	noPartitionConstraint := attach.Bound.Default && len(rendered) == 0 && !t.parentIsPartition
	tableScan, defaultScan := t.scans(notices, noPartitionConstraint)
	var bound string
	err = tx.read(ctx, "read the bound of "+t.bound.qualified(), func(ctx context.Context, q querier) error {
		m, err := readAttachMembership(ctx, q, t.bound)
		bound = m.bound
		return err
	})
	if err != nil {
		return attachPartitionResult{}, err
	}
	return attachPartitionResult{action: attachPartitionAttached, bound: bound, tableScan: tableScan, defaultScan: defaultScan}, nil
}

// attachParent reads the parent and requires a partitioned table.
func attachParent(ctx context.Context, q querier, parentOID uint32) (relationFacts, error) {
	parent, found, err := relationByOID(ctx, q, parentOID)
	if err != nil {
		return relationFacts{}, err
	}
	if !found || parent.relkind != "p" {
		return relationFacts{}, fmt.Errorf("%w: ST-7: table %d is no longer the partitioned table the run resolved",
			ErrInvariantViolation, parentOID)
	}
	return parent, nil
}

// presentAttachProofs returns the proofs whose CHECK is still on its table,
// NOT VALID or validated.
func presentAttachProofs(ctx context.Context, q querier, proofs []attachProof) ([]attachProof, error) {
	var present []attachProof
	for _, p := range proofs {
		state, _, err := readAttachProof(ctx, q, p)
		if err != nil {
			return nil, err
		}
		if state != attachProofAddNeeded {
			present = append(present, p)
		}
	}
	return present, nil
}

// lockAttachTables takes, under the transaction's lock_timeout (LK-2), the
// locks the ATTACH takes, in its order: SHARE UPDATE EXCLUSIVE on the
// parent, then ACCESS EXCLUSIVE on its DEFAULT partition and on the table
// (lockOrder). The DEFAULT partition and a partitioned table being attached
// are each locked with every partition below it (lockedWithPartitions), so
// no partition can be created, attached, or detached anywhere in either
// tree until the attach commits, and a writer holding a partition below
// either is waited for here rather than after the ATTACH has run. It then
// proves each proof's table under its name, a plain or partitioned table,
// and each partitioned one's tree free of a partition its proof did not
// read, such as a foreign table created under it since the run resolved
// it; the locks keep that tree as read until the attach commits.
func lockAttachTables(ctx context.Context, tx pgx.Tx, parent relationFacts, t attachPartitionTarget) error {
	if err := lockOnly(ctx, tx, parent.schema, parent.name, "SHARE UPDATE EXCLUSIVE"); err != nil {
		return err
	}
	for _, p := range t.lockOrder() {
		lock := lockOnly
		if t.lockedWithPartitions(p) {
			lock = lockWithPartitions
		}
		if err := lock(ctx, tx, p.schema, p.table, "ACCESS EXCLUSIVE"); err != nil {
			return err
		}
		if err := lockAndProveAttachProofTable(ctx, tx, p); err != nil {
			return err
		}
		if err := requireAttachProofTree(ctx, tx, t, p); err != nil {
			return err
		}
	}
	return nil
}

// lockedWithPartitions reports whether the proof's table is locked with
// every partition below it. The DEFAULT partition's are the locks its
// proof's drop takes later in the transaction; a partitioned table's are
// the locks PostgreSQL's ATTACH takes on every partition of the table it
// attaches, so taking them first changes when they are taken, not which.
func (t attachPartitionTarget) lockedWithPartitions(p attachProof) bool {
	if p.kind == attachProofDefault {
		return true
	}
	return t.partitioned
}

// requireAttachProofTree refuses, under the ATTACH's locks, a proof's tree
// grown since the run resolved it into one the run would have refused: the
// DEFAULT partition's by requireAttachDefaultTree, a partitioned table being
// attached by requireAttachTableTree, and a plain one by
// requireNoInheritanceChildren. The ACCESS EXCLUSIVE lock already held on
// the table keeps a new inheritance child out, since adding one locks the
// parent too.
func requireAttachProofTree(ctx context.Context, tx pgx.Tx, t attachPartitionTarget, p attachProof) error {
	switch {
	case p.kind == attachProofDefault:
		return requireAttachDefaultTree(ctx, tx, p.tableOID, p.qualified())
	case t.partitioned:
		return requireAttachTableTree(ctx, tx, p.tableOID, p.qualified())
	}
	return requireNoInheritanceChildren(ctx, tx, p.tableOID, p.qualified())
}

// lockOnly locks one table, not its partitions, in mode.
func lockOnly(ctx context.Context, tx pgx.Tx, schema, table, mode string) error {
	return lockTable(ctx, tx, "LOCK TABLE ONLY ", schema, table, mode)
}

// lockWithPartitions locks a table and every partition below it, at any
// level, in mode.
func lockWithPartitions(ctx context.Context, tx pgx.Tx, schema, table, mode string) error {
	return lockTable(ctx, tx, "LOCK TABLE ", schema, table, mode)
}

func lockTable(ctx context.Context, tx pgx.Tx, lockSQL, schema, table, mode string) error {
	_, err := tx.Exec(ctx, lockSQL+pgx.Identifier{schema, table}.Sanitize()+" IN "+mode+" MODE")
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateUndefinedTable {
		return fmt.Errorf("%w: ST-7: table %s no longer exists under that name; it was renamed or dropped since the run resolved it",
			ErrInvariantViolation, qualifiedName(schema, table))
	}
	return err
}

// proveAttachNames requires the parent and the table, as the statement
// spells them, to resolve under the transaction's search_path to the tables
// the run resolved.
func proveAttachNames(ctx context.Context, tx pgx.Tx, t attachPartitionTarget, parent relationFacts) error {
	attach, _, err := statement.AttachedPartition(t.st.SQL())
	if err != nil {
		return fmt.Errorf("parse the attach: %w", err)
	}
	for _, name := range []struct {
		schema, table string
		want          uint32
	}{
		{attach.ParentSchema, attach.Parent, parent.oid},
		{attach.Schema, attach.Name, t.bound.tableOID},
	} {
		spelled := pgx.Identifier{name.table}
		if name.schema != "" {
			spelled = pgx.Identifier{name.schema, name.table}
		}
		var got uint32
		if err := tx.QueryRow(ctx, attachResolveSQL, spelled.Sanitize()).Scan(&got); err != nil {
			return fmt.Errorf("resolve %s: %w", spelled.Sanitize(), err)
		}
		if got != name.want {
			return fmt.Errorf("%w: ST-7: the attach's name %s resolves to table %d, and the run resolved table %d",
				ErrInvariantViolation, spelled.Sanitize(), got, name.want)
		}
	}
	return nil
}

// attachResolveSQL resolves a name as a statement under the session's
// search_path would, 0 for none. The function and cast are
// pg_catalog-qualified (CO-9).
const attachResolveSQL = `SELECT COALESCE(pg_catalog.to_regclass($1)::pg_catalog.oid, 0)`

// attachMembership is what the table is a child of.
type attachMembership struct {
	isPartition bool
	// parents are the tables it inherits from, a partition's one parent
	// included.
	parents []uint32
	// detachPending is whether a DETACH PARTITION CONCURRENTLY of it has not
	// finished.
	detachPending bool
	// bound is its FOR VALUES clause as the server prints it, empty unless
	// it is a partition.
	bound string
}

// attachMembershipSQL reads what the table is a child of. Every relation,
// function, and operator is pg_catalog-qualified (CO-9).
const attachMembershipSQL = `SELECT c.relispartition,
		ARRAY(SELECT h.inhparent FROM pg_catalog.pg_inherits h
		       WHERE h.inhrelid OPERATOR(pg_catalog.=) c.oid ORDER BY h.inhparent),
		EXISTS (SELECT 1 FROM pg_catalog.pg_inherits h
		         WHERE h.inhrelid OPERATOR(pg_catalog.=) c.oid AND h.inhdetachpending),
		COALESCE(pg_catalog.pg_get_expr(c.relpartbound, c.oid), '')
	FROM pg_catalog.pg_class c
	WHERE c.oid OPERATOR(pg_catalog.=) $1`

// readAttachMembership reads what the proof's table is a child of.
func readAttachMembership(ctx context.Context, q querier, p attachProof) (attachMembership, error) {
	var m attachMembership
	err := q.QueryRow(ctx, attachMembershipSQL, p.tableOID).Scan(&m.isPartition, &m.parents, &m.detachPending, &m.bound)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, fmt.Errorf("%w: ST-7: table %s (%d) no longer exists", ErrInvariantViolation, p.qualified(), p.tableOID)
	}
	if err != nil {
		return m, fmt.Errorf("read the parents of %s: %w", p.qualified(), err)
	}
	return m, nil
}

// isPartitionOf reports whether the table is a partition of the parent, with
// no detach of it pending.
func (m attachMembership) isPartitionOf(parentOID uint32) bool {
	return m.isPartition && !m.detachPending && len(m.parents) == 1 && m.parents[0] == parentOID
}

// requireStandalone requires the table to be a child of nothing.
func (m attachMembership) requireStandalone(p attachProof) error {
	if m.isPartition || len(m.parents) > 0 {
		return fmt.Errorf("%w: ST-7: %s is a partition or inheritance child of table %v, not the standalone table the run resolved",
			ErrInvariantViolation, p.qualified(), m.parents)
	}
	return nil
}
