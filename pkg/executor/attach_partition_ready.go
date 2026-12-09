package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// What the attach step requires before it runs the ATTACH: the proofs that
// let the server skip its two scans, and on the table, everything else the
// ATTACH would otherwise build or validate under its ACCESS EXCLUSIVE locks.
// For each index of the parent the ATTACH builds an index unless the table
// has one it takes (AttachPartitionEnsureIndexes); for each foreign key of
// the parent it creates and validates a foreign key unless the table has one
// it adopts (CloneFkReferencing). Every read runs under catalogReadPath, and
// every relation, function, operator, and cast is pg_catalog-qualified
// (CO-9).

// requireAttachReady requires the DEFAULT partition of the parent to be the
// one the run proved, or none, every proof to be a validated CHECK, and the
// table to hold, for every index and foreign key of the parent, one the
// ATTACH takes as it stands. When oids is set, it records each proof's
// constraint OID by its table. It returns the table facts it read.
func requireAttachReady(ctx context.Context, q querier, t attachPartitionTarget, oids map[uint32]uint32) (attachTableFacts, error) {
	var defaultOID uint32
	err := q.QueryRow(ctx, attachDefaultPartitionSQL, t.parentOID).Scan(&defaultOID)
	if errors.Is(err, pgx.ErrNoRows) {
		return attachTableFacts{}, fmt.Errorf("%w: ST-7: table %d is no longer partitioned", ErrInvariantViolation, t.parentOID)
	}
	if err != nil {
		return attachTableFacts{}, fmt.Errorf("read the DEFAULT partition of table %d: %w", t.parentOID, err)
	}
	if defaultOID != t.deflt.tableOID {
		return attachTableFacts{}, fmt.Errorf("%w: the parent's DEFAULT partition is table %d, and the run proved table %d",
			errAttachDefaultPartitionChanged, defaultOID, t.deflt.tableOID)
	}
	for _, p := range t.proofs() {
		state, oid, err := readAttachProof(ctx, q, p)
		if err != nil {
			return attachTableFacts{}, err
		}
		if state != attachProofDone {
			return attachTableFacts{}, fmt.Errorf("%w: %s has no validated CHECK %s", errAttachProofNotReady, p.qualified(), p.name())
		}
		if oids != nil {
			oids[p.tableOID] = oid
		}
	}
	facts, err := readAttachTableFacts(ctx, q, t)
	if err != nil {
		return attachTableFacts{}, err
	}
	if err := facts.requireReady(t.bound.qualified()); err != nil {
		return attachTableFacts{}, err
	}
	return facts, nil
}

// attachDefaultPartitionSQL reads the parent's DEFAULT partition, 0 for
// none. Every relation and operator is pg_catalog-qualified (CO-9).
const attachDefaultPartitionSQL = `SELECT p.partdefid
	FROM pg_catalog.pg_partitioned_table p
	WHERE p.partrelid OPERATOR(pg_catalog.=) $1`

// attachTableFacts is one read of the parent's indexes and foreign keys and
// the table's.
type attachTableFacts struct {
	indexes   attachIndexState
	parentFKs []catalogFK
	tableFKs  []catalogFK
	// tableKeys are, for each foreign key of the parent, its columns as the
	// table numbers them.
	tableKeys [][]int16
}

// readAttachTableFacts reads the indexes the attach's pairing turns on
// (readAttachIndexState, which proves the table still standalone), both
// tables' foreign keys, and each of the parent's foreign key columns by the
// table's numbering, matched by name as the attach matches columns.
func readAttachTableFacts(ctx context.Context, q querier, t attachPartitionTarget) (attachTableFacts, error) {
	var f attachTableFacts
	table := t.table().node()
	var err error
	if f.indexes, err = readAttachIndexState(ctx, q, t.parentOID, table); err != nil {
		return f, err
	}
	parentName := "table " + strconv.FormatUint(uint64(t.parentOID), 10)
	parentFKs, err := readForeignKeys(ctx, q, t.parentOID, parentName, f.indexes.serverMajor)
	if err != nil {
		return f, err
	}
	f.parentFKs = withoutReferencedPartitionCopies(parentFKs)
	if f.tableFKs, err = readForeignKeys(ctx, q, table.oid, table.qualified(), f.indexes.serverMajor); err != nil {
		return f, err
	}
	for _, fk := range f.parentFKs {
		names, err := attachColumnNames(ctx, q, t.parentOID, parentName, fk.key)
		if err != nil {
			return f, err
		}
		attnums, err := fkColumnAttnums(ctx, q, table.oid, table.qualified(), names)
		if err != nil {
			return f, err
		}
		f.tableKeys = append(f.tableKeys, attnums)
	}
	return f, nil
}

const attachColumnNameSQL = `SELECT a.attname::pg_catalog.text
	FROM pg_catalog.pg_attribute a
	WHERE a.attrelid OPERATOR(pg_catalog.=) $1
	  AND a.attnum OPERATOR(pg_catalog.=) $2
	  AND NOT a.attisdropped`

// attachColumnNames reads the names of a table's columns by attribute
// number, in the order given.
func attachColumnNames(ctx context.Context, q querier, relOID uint32, relName string, attnums []int16) ([]string, error) {
	names := make([]string, 0, len(attnums))
	for _, attnum := range attnums {
		var name string
		if err := q.QueryRow(ctx, attachColumnNameSQL, relOID, attnum).Scan(&name); err != nil {
			return nil, fmt.Errorf("read column %d of %s: %w", attnum, relName, err)
		}
		names = append(names, name)
	}
	return names, nil
}

// requireReady refuses a table the ATTACH would give an index or a foreign
// key under its locks. A NOT ENFORCED foreign key of the parent is left
// out, as the foreign key step leaves it out: the attach clones it without
// a scan.
func (f attachTableFacts) requireReady(table string) error {
	for i, oid := range pairAttachIndexes(f.indexes) {
		if oid == 0 {
			return fmt.Errorf("%w: %s has no index the attach takes for the parent's index %s",
				errAttachIndexNotReady, table, f.indexes.parent[i].facts.name)
		}
	}
	for i, oid := range pairAttachForeignKeys(f.parentFKs, f.tableKeys, f.tableFKs) {
		if oid == 0 && !f.parentFKs[i].notEnforced {
			return fmt.Errorf("%w: %s has no validated foreign key the attach adopts for the parent's foreign key %s",
				errAttachForeignKeyNotReady, table, f.parentFKs[i].name)
		}
	}
	return nil
}

// pairAttachForeignKeys returns, for each foreign key of the parent in
// order, the OID of the table's foreign key the attach adopts for it, or 0
// when the attach would create and validate one. The attach adopts a foreign
// key of the same definition attached to no other parent's, one per foreign
// key of the parent; the ON DELETE column list must match too, or the
// adopted foreign key clears other columns than the parent's. The table's
// foreign key must also be validated: before PostgreSQL 18 the attach
// adopts only a validated one, and from 18 it validates a NOT VALID one
// under its locks.
// The order the server tries the table's foreign keys in is not the OID
// order, and it does not compare the ON DELETE column list when it picks
// one, so a candidate of the definition that is NOT VALID or has another
// list makes the pairing 0 even beside a validated one with the right list.
// A parent's list that names a column outside its key is 0 as well.
func pairAttachForeignKeys(parent []catalogFK, keys [][]int16, table []catalogFK) []uint32 {
	paired := make([]uint32, len(parent))
	taken := map[uint32]bool{}
	for i, p := range parent {
		spec := partitionedFKSpec{match: p.match, onUpdate: p.onUpdate, onDelete: p.onDelete,
			deferrable: p.deferrable, initiallyDeferred: p.initiallyDeferred}
		ref := fkReference{oid: p.refOID, attnums: p.refKey}
		deleteSet, ok := tableDeleteSetColumns(p, keys[i])
		if !ok {
			continue
		}
		var pick uint32
		for _, k := range table {
			if !attachCandidate(k, taken, spec, keys[i], ref) {
				continue
			}
			if !k.validated || !sameColumnSet(k.deleteSetColumns, deleteSet) {
				pick = 0
				break
			}
			if pick == 0 {
				pick = k.oid
			}
		}
		if pick != 0 {
			paired[i] = pick
			taken[pick] = true
		}
	}
	return paired
}

// attachCandidate reports whether the server may pick the table's foreign
// key k when it attaches a foreign key of the parent: k is not adopted for
// another of the parent's, is attached to no parent's, and has the same
// definition, its columns numbered as the table numbers them (key). Like the
// server, it does not compare the ON DELETE column list or validation.
func attachCandidate(k catalogFK, taken map[uint32]bool, spec partitionedFKSpec, key []int16, ref fkReference) bool {
	if taken[k.oid] {
		return false
	}
	if k.parentOID != 0 {
		return false
	}
	return k.sameDefinition(spec, key, ref)
}

// tableDeleteSetColumns numbers the parent foreign key p's ON DELETE column
// list as the table numbers its columns: each listed column is the one at
// the same position in the table's foreign key columns (key) as in p's. It
// reports false when the list names a column outside p's key, which the
// server refuses when it creates the foreign key.
func tableDeleteSetColumns(p catalogFK, key []int16) ([]int16, bool) {
	out := make([]int16, 0, len(p.deleteSetColumns))
	for _, attnum := range p.deleteSetColumns {
		pos := slices.Index(p.key, attnum)
		if pos < 0 {
			return nil, false
		}
		out = append(out, key[pos])
	}
	return out, true
}

// attachForeignKeyLockedTables lists the tables the ATTACH locks through
// foreign keys, with the reads and writes its lock there conflicts with.
// Each table a foreign key of the parent references (CloneFkReferencing)
// it locks ACCESS EXCLUSIVE, with its partitions when it is partitioned:
// adopting the table's foreign key drops that key's own action triggers on
// the referenced table, and the online attach adopts every one, so its
// readers and writers are both waited out. A NOT ENFORCED key has no action
// triggers to drop, and the ATTACH locks its referenced table only against
// writers, so a table that only NOT ENFORCED keys reference has only its
// writers waited out. On PostgreSQL 14 a partitioned table an enforced key
// references has its root locked only against writers
// (partitionedReferencedRootLockedForWritesOnly), so there a reader of the
// root alone is not waited for, and readers of every relation below it are.
// That is the server's lock from 14.18 on, ACCESS EXCLUSIVE on the leaf
// partitions; a partitioned partition in between is locked only SHARE ROW
// EXCLUSIVE, and before 14.18 the leaves are too. Waiting for readers there
// as well is a superset of those locks, never less, and narrowing it to
// match them would stop waiting for the leaf readers 14.18 and later block
// on. Each
// table whose own foreign key references the parent (CloneFkReferenced) it
// locks at most SHARE ROW EXCLUSIVE, so only its writers are. The ATTACH
// requests these locks while it holds ACCESS EXCLUSIVE on the table and the
// DEFAULT partition, so their holders are waited out before it runs. A table both references and is
// referenced by keeps the wider set.
func attachForeignKeyLockedTables(ctx context.Context, q querier, parentFKs []catalogFK, parentOID uint32, serverMajor int) ([]lockedTable, error) {
	type locked struct {
		oid   uint32
		modes []string
		// referencedEnforced is set for a table an enforced key of the
		// parent references, and never for a table whose own key
		// references the parent, whose partitions the ATTACH does not
		// lock. Before PostgreSQL 18 every key is enforced, so there it
		// tells the referenced tables from the referencing ones.
		referencedEnforced bool
	}
	var want []locked
	enforced := map[uint32]bool{}
	for _, fk := range parentFKs {
		enforced[fk.refOID] = enforced[fk.refOID] || !fk.notEnforced
	}
	for _, fk := range parentFKs {
		modes := writeLockModes()
		if enforced[fk.refOID] {
			modes = readAndWriteLockModes()
		}
		want = append(want, locked{oid: fk.refOID, modes: modes, referencedEnforced: enforced[fk.refOID]})
	}
	rows, err := q.Query(ctx, attachReferencingTablesSQL, parentOID)
	if err != nil {
		return nil, fmt.Errorf("list the tables referencing table %d: %w", parentOID, err)
	}
	referencing, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
	if err != nil {
		return nil, fmt.Errorf("list the tables referencing table %d: %w", parentOID, err)
	}
	for _, oid := range referencing {
		want = append(want, locked{oid: oid, modes: writeLockModes()})
	}
	seen := map[uint32]bool{}
	var tables []lockedTable
	for _, w := range want {
		if seen[w.oid] {
			continue
		}
		seen[w.oid] = true
		rel, found, err := relationByOID(ctx, q, w.oid)
		if err != nil {
			return nil, err
		}
		if !found {
			// Dropped since the foreign key was read: the ATTACH no
			// longer locks it.
			continue
		}
		t := lockedTable{schema: rel.schema, table: rel.name, descendants: rel.relkind == "p", modes: w.modes}
		if w.referencedEnforced && rel.relkind == "p" && partitionedReferencedRootLockedForWritesOnly(serverMajor) {
			t.modes, t.partitionModes = writeLockModes(), readAndWriteLockModes()
		}
		tables = append(tables, t)
	}
	return tables, nil
}

// partitionedReferencedRootLockedForWritesOnly reports whether the ATTACH,
// adopting a foreign key to a partitioned table, locks that table's root
// only SHARE ROW EXCLUSIVE, against writers, while it locks the partitions
// below ACCESS EXCLUSIVE. PostgreSQL 14 does; from 15 the root is locked
// ACCESS EXCLUSIVE like its partitions. Once 14 is no longer supported this
// is always false, and lockedTable.partitionModes and lockedRelation.root
// can go with it.
func partitionedReferencedRootLockedForWritesOnly(serverMajor int) bool {
	return serverMajor == 14
}

// attachReferencingTablesSQL lists the tables whose own foreign keys
// reference the table, leaving out the copies a partitioned referencing
// table's partitions carry, which the ATTACH does not lock.
const attachReferencingTablesSQL = `SELECT DISTINCT k.conrelid
	FROM pg_catalog.pg_constraint k
	WHERE k.confrelid OPERATOR(pg_catalog.=) $1
	  AND k.contype::pg_catalog.text OPERATOR(pg_catalog.=) 'f'
	  AND k.conparentid OPERATOR(pg_catalog.=) 0::pg_catalog.oid
	ORDER BY k.conrelid`
