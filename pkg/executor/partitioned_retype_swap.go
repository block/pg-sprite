package executor

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// The swap: the transaction an online retype of a partitioned table's
// column runs its statement in. Ahead of the statement it drops each
// partitioned index that reads a retyped column, which takes every index
// attached under it, so the statement relabels the column in place and
// finds only the copies, standalone indexes it relabels like a plain
// table's. After the statement it creates each partitioned index again,
// under the same name, with ON ONLY, gives each sub-partitioned partition
// its ON ONLY index under the name it had, and attaches each leaf's copy,
// renamed to the name of the index it replaces. Every drop, create, and
// attach is metadata only, so nothing in the transaction scans or builds.
// The round trips under the tree's ACCESS EXCLUSIVE lock do not grow with
// the leaves: one statement reads every copy, and each partitioned index's
// creates, renames, attaches, and comments go to the server as one batch.
// The server still runs a rename and an attach for every leaf, so the
// window grows with the leaves only by that work.
//
// The partitioned indexes are created again from definitions that name no
// tablespace, so the transaction pins default_tablespace to the database's
// default: each lands where the index it replaces was, which the copy step
// requires to be that default tablespace.

// retypeSwap is the swap's state: what the run read and built before it,
// and what the transaction reads ahead of the statement for after it.
type retypeSwap struct {
	tableOID      uint32
	schema, table string
	columns       []string
	// copies maps each partitioned index's OID to its copies, and builtFor
	// to its qualified name as the run read it when it built them, which
	// names an index the swap no longer finds.
	copies     map[uint32][]retypeIndexCopy
	builtFor   map[uint32]string
	searchPath []string

	// Read by before, under the tree's lock, for after.
	trees     []retypeIndexTree
	filenodes map[string]uint32
}

// addCopies records the copies the run built for the partitioned index
// root, under its OID, with the name the run read it by.
func (s *retypeSwap) addCopies(root retypeIndexNode, copies []retypeIndexCopy) {
	if s.copies == nil {
		s.copies = make(map[uint32][]retypeIndexCopy)
		s.builtFor = make(map[uint32]string)
	}
	s.copies[root.oid] = copies
	s.builtFor[root.oid] = root.qualified()
}

// describeIndexChange names, by OID, the partitioned indexes that read the
// columns now but had no copies built (gained) and those the copies were
// built for that no longer read them (lost). A name on both sides is an
// index dropped and created again under its name, said outright, since the
// two lists alone read as if nothing changed.
func describeIndexChange(builtFor, reading map[uint32]string) string {
	gained := namesMissingFrom(reading, builtFor)
	lost := namesMissingFrom(builtFor, reading)
	var parts []string
	if len(gained) > 0 {
		parts = append(parts, fmt.Sprintf("gained %q", gained))
	}
	if len(lost) > 0 {
		parts = append(parts, fmt.Sprintf("lost %q", lost))
	}
	for _, name := range gained {
		if slices.Contains(lost, name) {
			parts = append(parts, fmt.Sprintf("%s was dropped and created again under the same name", name))
		}
	}
	return strings.Join(parts, "; ")
}

// namesMissingFrom is the sorted names in from whose OIDs other lacks.
func namesMissingFrom(from, other map[uint32]string) []string {
	var names []string
	for oid, name := range from {
		if _, ok := other[oid]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// before locks the tree, proves the copies still cover it, records the
// storage of every index the statement must keep, and drops the
// partitioned indexes. It leaves the statement's own search_path in force.
func (s *retypeSwap) before(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(catalogReadPath()...)); err != nil {
		return fmt.Errorf("scope the swap's catalog reads: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL default_tablespace = ''"); err != nil {
		return fmt.Errorf("pin the swap's indexes to the database's default tablespace: %w", err)
	}
	table := pgx.Identifier{s.schema, s.table}.Sanitize()
	if _, err := tx.Exec(ctx, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("lock %s for the swap: %w", table, err)
	}
	// INV: ST-7 — the name still resolves to the table the run read, and
	// the lock holds it there until the transaction ends.
	oid, err := retypeTableOID(ctx, tx, s.schema, s.table)
	if err != nil {
		return err
	}
	if oid != s.tableOID {
		return fmt.Errorf("%w: ST-7: %s is no longer the table the run read; another table took its name",
			ErrInvariantViolation, qualifiedName(s.schema, s.table))
	}
	trees, err := readRetypeIndexTrees(ctx, tx, s.tableOID, s.columns)
	if err != nil {
		return err
	}
	if err := s.requireCovered(ctx, tx, trees); err != nil {
		return err
	}
	if err := requireNoRebuiltPartitionIndex(ctx, tx, s.tableOID, s.columns); err != nil {
		return err
	}
	if s.filenodes, err = readTreeIndexFilenodes(ctx, tx, s.tableOID, trees); err != nil {
		return err
	}
	s.trees = trees
	for _, tree := range trees {
		if _, err := tx.Exec(ctx, "DROP INDEX "+tree.root().quoted()); err != nil {
			return fmt.Errorf("drop the partitioned index %s: %w", tree.root().qualified(), err)
		}
	}
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(s.searchPath...)); err != nil {
		return fmt.Errorf("restore the statement's search_path: %w", err)
	}
	return nil
}

// requireCovered refuses trees the copies no longer cover: a partitioned
// index gained or lost, one that is no longer valid or carriable, a leaf
// with no copy or a copy for a partition that left the tree, and a copy
// that is no longer a valid standalone index of its partitioned index's
// definition.
func (s *retypeSwap) requireCovered(ctx context.Context, q querier, trees []retypeIndexTree) error {
	roots := make([]uint32, 0, len(trees))
	reading := make(map[uint32]string, len(trees))
	for _, tree := range trees {
		roots = append(roots, tree.root().oid)
		reading[tree.root().oid] = tree.root().qualified()
	}
	if !slices.Equal(slices.Sorted(slices.Values(roots)), slices.Sorted(maps.Keys(s.copies))) {
		return fmt.Errorf("%w: of the partitioned indexes reading %s, %s",
			ErrRetypeTreeChanged, strings.Join(s.columns, ", "), describeIndexChange(s.builtFor, reading))
	}
	// One statement reads the partitioned indexes and every copy, so the
	// reads under the tree's lock do not grow with its leaves.
	oids := slices.Clone(roots)
	for _, cp := range slices.Concat(slices.Collect(maps.Values(s.copies))...) {
		oids = append(oids, cp.index.oid)
	}
	read, err := relationsByOID(ctx, q, oids)
	if err != nil {
		return err
	}
	for _, tree := range trees {
		root := tree.root()
		if !root.valid {
			return fmt.Errorf("%w: %s is no longer valid", ErrRetypeTreeChanged, root.qualified())
		}
		if err := tree.requireCarriable(); err != nil {
			return err
		}
		rootFacts, found := read[root.oid]
		if !found {
			return fmt.Errorf("%w: %s is gone", ErrRetypeTreeChanged, root.qualified())
		}
		rootKey, err := rootFacts.definitionKey()
		if err != nil {
			return err
		}
		leaves := tree.leaves()
		copies := s.copies[root.oid]
		if len(leaves) != len(copies) {
			return fmt.Errorf("%w: %s has %d leaf partitions, and %d copies were built",
				ErrRetypeTreeChanged, root.qualified(), len(leaves), len(copies))
		}
		for _, cp := range copies {
			if _, ok := leaves[cp.partition.oid]; !ok {
				return fmt.Errorf("%w: partition %s is no longer under %s", ErrRetypeTreeChanged, cp.partition.qualified(), root.qualified())
			}
			if err := requireCopyStands(cp, read, rootKey); err != nil {
				return err
			}
		}
	}
	return nil
}

// requireCopyStands refuses a copy that is no longer a valid index of the
// definition rootKey, on its partition, attached to nothing, judged from
// read, the relations read by OID under the tree's lock.
func requireCopyStands(cp retypeIndexCopy, read map[uint32]relationFacts, rootKey string) error {
	idx, found := read[cp.index.oid]
	if !found || idx.name != cp.index.name {
		return fmt.Errorf("%w: the copy %s on partition %s is gone",
			ErrRetypeTreeChanged, qualifiedName(cp.index.schema, cp.index.name), cp.partition.qualified())
	}
	if _, err := judgeIndexOccupant(idx, cp.partition, "i", rootKey); err != nil {
		return err
	}
	if !idx.valid {
		return fmt.Errorf("%w: the copy %s on partition %s is no longer valid",
			ErrRetypeTreeChanged, qualifiedName(idx.schema, idx.name), cp.partition.qualified())
	}
	return nil
}

// after proves the statement rebuilt no index, then rebuilds each
// partitioned index's tree from its copies and commits it only once the
// partitioned index is valid.
func (s *retypeSwap) after(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(catalogReadPath()...)); err != nil {
		return fmt.Errorf("scope the swap's catalog reads: %w", err)
	}
	now, err := readTreeIndexFilenodes(ctx, tx, s.tableOID, nil)
	if err != nil {
		return err
	}
	for name, before := range s.filenodes {
		// INV: LK-2 — the swap's ACCESS EXCLUSIVE window holds only
		// metadata changes: an index the statement rebuilt was built inside
		// it, so the swap rolls back rather than commit that window.
		if after, ok := now[name]; !ok || after != before {
			return fmt.Errorf("%w: LK-2: the retype rebuilt or dropped index %s under the tree's ACCESS EXCLUSIVE lock",
				ErrInvariantViolation, name)
		}
	}
	for _, tree := range s.trees {
		if err := s.rebuildTree(ctx, tx, tree); err != nil {
			return err
		}
	}
	return nil
}

// rebuildTree creates the partitioned index tree's root again with ON ONLY,
// each sub-partitioned partition's index under its name, attaches each
// leaf's copy renamed to its index's name, restores each comment, and
// requires the root valid. It sends every statement in one batch, in the
// tree's order, so each index exists before it is attached.
func (s *retypeSwap) rebuildTree(ctx context.Context, tx pgx.Tx, tree retypeIndexTree) error {
	root := tree.root()
	copies := map[uint32]retypeIndexCopy{}
	for _, cp := range s.copies[root.oid] {
		copies[cp.partition.oid] = cp
	}
	var batch []swapStatement
	byOID := map[uint32]retypeIndexNode{}
	for _, n := range tree {
		byOID[n.oid] = n
		var create string
		var err error
		switch {
		case n.oid == root.oid:
			create, err = statement.OnlyIndex(root.def)
		case n.relkind == "I":
			create, err = statement.PartitionIndex(root.def, n.schema, n.table, n.name, statement.PartitionIndexOnly)
		default:
			cp, ok := copies[n.tableOID]
			if !ok {
				return fmt.Errorf("%w: %s has no copy to replace it, which the swap proved before it dropped anything",
					ErrInvariantViolation, n.qualified())
			}
			create = "ALTER INDEX " + pgx.Identifier{cp.index.schema, cp.index.name}.Sanitize() + " RENAME TO " + pgx.Identifier{n.name}.Sanitize()
		}
		if err != nil {
			return fmt.Errorf("make the statement that creates %s again: %w", n.qualified(), err)
		}
		batch = append(batch, swapStatement{sql: create, what: "create " + n.qualified() + " again"})
		if n.oid != root.oid {
			parent := byOID[n.parentOID]
			batch = append(batch, swapStatement{sql: "ALTER INDEX " + parent.quoted() + " ATTACH PARTITION " + n.quoted(),
				what: "attach " + n.qualified() + " to " + parent.qualified()})
		}
		if n.quotedComment != "" {
			batch = append(batch, swapStatement{sql: "COMMENT ON INDEX " + n.quoted() + " IS " + n.quotedComment,
				what: "restore the comment of " + n.qualified()})
		}
	}
	if err := execSwapBatch(ctx, tx, batch); err != nil {
		return err
	}
	rebuilt, found, err := relationByName(ctx, tx, root.schema, root.name)
	if err != nil {
		return err
	}
	if !found || !rebuilt.isPartitionedIndex() || !rebuilt.valid {
		return fmt.Errorf("%w: %s is not a valid partitioned index after its copies were attached", ErrInvariantViolation, root.qualified())
	}
	return nil
}

// swapStatement is one statement of a rebuildTree batch and what it does,
// which names it in its error.
type swapStatement struct {
	sql, what string
}

// execSwapBatch sends the statements to the server together and reads
// their results in order, so an error the server raises while running a
// statement names that statement; the server runs none after it. An error
// raised while the driver prepares the batch, before any statement runs,
// is read with the first statement's result and named as it.
func execSwapBatch(ctx context.Context, tx pgx.Tx, statements []swapStatement) (err error) {
	batch := &pgx.Batch{}
	for _, st := range statements {
		batch.Queue(st.sql)
	}
	results := tx.SendBatch(ctx, batch)
	defer func() {
		if closeErr := results.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("finish the swap's batch: %w", closeErr)
		}
	}()
	for _, st := range statements {
		if _, execErr := results.Exec(); execErr != nil {
			return fmt.Errorf("%s: %w", st.what, execErr)
		}
	}
	return nil
}
