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
// attach is metadata only, so nothing in the transaction scans or builds,
// but each costs round trips while the tree's ACCESS EXCLUSIVE lock is
// held: a catalog read, a rename, and an attach for every leaf of every
// partitioned index, so the window grows linearly with leaves times
// indexes.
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
	names := make([]string, 0, len(trees))
	for _, tree := range trees {
		roots = append(roots, tree.root().oid)
		names = append(names, tree.root().qualified())
	}
	built := slices.Sorted(maps.Keys(s.copies))
	if !slices.Equal(slices.Sorted(slices.Values(roots)), built) {
		return fmt.Errorf("%w: the partitioned indexes reading %s are %q; the copies were built for %q",
			ErrRetypeTreeChanged, strings.Join(s.columns, ", "), names, slices.Sorted(maps.Values(s.builtFor)))
	}
	for _, tree := range trees {
		root := tree.root()
		if !root.valid {
			return fmt.Errorf("%w: %s is no longer valid", ErrRetypeTreeChanged, root.qualified())
		}
		if err := tree.requireCarriable(); err != nil {
			return err
		}
		rootFacts, found, err := relationByOID(ctx, q, root.oid)
		if err != nil {
			return err
		}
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
			if err := requireCopyStands(ctx, q, cp, rootKey); err != nil {
				return err
			}
		}
	}
	return nil
}

// requireCopyStands refuses a copy that is no longer a valid index of the
// definition rootKey, on its partition, attached to nothing.
func requireCopyStands(ctx context.Context, q querier, cp retypeIndexCopy, rootKey string) error {
	idx, found, err := relationByOID(ctx, q, cp.index.oid)
	if err != nil {
		return err
	}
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
// requires the root valid.
func (s *retypeSwap) rebuildTree(ctx context.Context, tx pgx.Tx, tree retypeIndexTree) error {
	root := tree.root()
	copies := map[uint32]retypeIndexCopy{}
	for _, cp := range s.copies[root.oid] {
		copies[cp.partition.oid] = cp
	}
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
		if _, err := tx.Exec(ctx, create); err != nil {
			return fmt.Errorf("create %s again: %w", n.qualified(), err)
		}
		if n.oid != root.oid {
			parent := byOID[n.parentOID]
			if _, err := tx.Exec(ctx, "ALTER INDEX "+parent.quoted()+" ATTACH PARTITION "+n.quoted()); err != nil {
				return fmt.Errorf("attach %s to %s: %w", n.qualified(), parent.qualified(), err)
			}
		}
		if n.comment != "" {
			if err := commentOnIndex(ctx, tx, n); err != nil {
				return err
			}
		}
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

// commentOnIndex gives the index n's name its comment, quoted by the
// server.
func commentOnIndex(ctx context.Context, tx pgx.Tx, n retypeIndexNode) error {
	var sql string
	if err := tx.QueryRow(ctx, `SELECT pg_catalog.format('COMMENT ON INDEX %I.%I IS %L', $1::pg_catalog.text, $2::pg_catalog.text, $3::pg_catalog.text)`,
		n.schema, n.name, n.comment).Scan(&sql); err != nil {
		return fmt.Errorf("quote the comment of %s: %w", n.qualified(), err)
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("restore the comment of %s: %w", n.qualified(), err)
	}
	return nil
}
