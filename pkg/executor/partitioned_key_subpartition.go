package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/progress"
)

// The sub-partitioned partition's step of the partitioned key build. A
// partitioned table's ADD CONSTRAINT adopts the matching constraint of each
// partition directly under it, and the constraint of a sub-partitioned
// partition is one it can adopt. So the build gives the key from the bottom
// of the tree up: every leaf first, then every sub-partitioned partition,
// deepest first, whose ADD CONSTRAINT adopts its own partitions' constraints
// the way the parent's does, then the parent. A sub-partitioned partition's
// constraint and its index take the name a leaf's would, derived from the
// requested name and the partition's OID.

// findSubPartitionKeys reads every sub-partitioned partition, from the top of
// the tree down, and records each that already has the requested key, an
// earlier run's or one an operator made. It returns every partition that
// needs no step this pass: each sub-partitioned partition found keyed and
// every partition under it, whose constraints that partition's constraint
// already adopted. A sub-partitioned partition with a constraint in the way
// of the key, or a relation under the name its constraint would take, is
// refused before any leaf is touched.
func (f *partitionedKeyFlow) findSubPartitionKeys(ctx context.Context, tree []partitionNode) (map[uint32]bool, error) {
	done := map[uint32]bool{}
	for _, n := range tree {
		if done[n.parentOID] {
			done[n.oid] = true
			continue
		}
		if !n.subPartitioned() {
			continue
		}
		res, found, err := f.findSubPartitionKey(ctx, n)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if err := f.record(n, res); err != nil {
			return nil, err
		}
		done[n.oid] = true
	}
	return done, nil
}

// pendingKeyNodes splits the partitions that need a step this pass, in tree
// order, into the leaves and the sub-partitioned partitions.
func pendingKeyNodes(tree []partitionNode, done map[uint32]bool) (leaves, subPartitions []partitionNode) {
	for _, n := range tree {
		switch {
		case done[n.oid]:
		case n.subPartitioned():
			subPartitions = append(subPartitions, n)
		default:
			leaves = append(leaves, n)
		}
	}
	return leaves, subPartitions
}

// findSubPartitionKey reads one sub-partitioned partition and reports the
// requested key on it, when it already has it.
func (f *partitionedKeyFlow) findSubPartitionKey(ctx context.Context, n partitionNode) (leafKeyResult, bool, error) {
	name := derivedPartitionIndexName(f.req.spec.name, n.oid)
	var facts leafKeyFacts
	err := f.tx.read(ctx, "inspect the key of partition "+n.qualified(), func(ctx context.Context, q querier) error {
		var err error
		facts, err = readLeafKeyFacts(ctx, q, n, f.req.spec, name)
		return err
	})
	if err != nil {
		return leafKeyResult{}, false, err
	}
	match, err := decideSubPartitionKey(f.req.spec, n, name, facts)
	if err != nil {
		return leafKeyResult{}, false, err
	}
	if match == nil {
		return leafKeyResult{}, false, nil
	}
	return leafKeyResult{
		action:     leafKeyFound,
		constraint: match.name, constraintOID: match.oid,
		index: match.index.name, indexOID: match.index.oid,
	}, true, nil
}

// decideSubPartitionKey returns the sub-partitioned partition's constraint
// that already is the requested key, or nil when its step has to add one. It
// judges the partition's constraints as a leaf's are judged, so a conflicting
// one refuses the build; then a primary key's columns, which the partition's
// ADD CONSTRAINT would otherwise set NOT NULL; then the derived name, which
// its constraint and index take.
func decideSubPartitionKey(spec partitionedKeySpec, n partitionNode, name string, facts leafKeyFacts) (*leafConstraint, error) {
	match, err := matchingLeafConstraint(spec, n, facts, leafKeyDefinitionKey(facts.columns))
	if err != nil {
		return nil, err
	}
	if match != nil {
		return match, nil
	}
	if err := requireNotNullForPrimaryKey(spec, n, facts.columns); err != nil {
		return nil, err
	}
	if facts.nameHeldByConstraint {
		return nil, fmt.Errorf("%w: partition %s already has a constraint named %s that is not the requested key",
			ErrPartitionedKeyNameTaken, n.qualified(), name)
	}
	if facts.occupied {
		return nil, fmt.Errorf("%w: %s is %s, and the key constraint of partition %s takes that name",
			ErrPartitionedKeyNameTaken, qualifiedName(facts.occupant.schema, facts.occupant.name), describeRelation(facts.occupant), n.qualified())
	}
	return nil, nil
}

// addSubPartitionKey runs a sub-partitioned partition's step and reports
// whether it added the partition's constraint. Its ADD CONSTRAINT takes
// ACCESS EXCLUSIVE on the partition and every partition under it and holds it
// until the transaction ends, and only changes the catalog: the step proves
// first, under that lock, that every partition directly under it has the
// constraint its step recorded. A partition that appeared since the pass
// listed the tree has none, so the step adds nothing and the next pass covers
// it.
func (f *partitionedKeyFlow) addSubPartitionKey(ctx context.Context, n partitionNode) (bool, error) {
	spec := f.req.spec
	spec.name = derivedPartitionIndexName(f.req.spec.name, n.oid)
	target := indexTarget{tableOID: n.oid, schema: n.schema, table: n.name}
	f.startStep(progress.OperationBrief, parentKeySQL(target, spec))
	var out parentKeyOutcome
	err := f.tx.run(ctx, "add the key constraint of partition "+n.qualified(), catalogReadPath(), true,
		func(ctx context.Context, tx pgx.Tx) error {
			if err := lockSubPartition(ctx, tx, n); err != nil {
				return err
			}
			var err error
			out, err = adoptPartitionKeys(ctx, tx, target, spec, f.leaves)
			return err
		})
	if err != nil {
		return false, err
	}
	if !out.added {
		return false, nil
	}
	return true, f.record(n, leafKeyResult{
		action:     leafKeyAdopted,
		constraint: spec.name, constraintOID: out.constraintOID,
		index: spec.name, indexOID: out.indexOID,
	})
}

// lockSubPartition locks the sub-partitioned partition and every partition
// under it ACCESS EXCLUSIVE, the lock its ADD CONSTRAINT takes, and proves it
// is still the partition the pass listed, under its name and directly under
// the same table. The partitioned partitions above it are locked and proved
// first, from the top down, with the lock that excludes their detach, so the
// partition is still under the target. A detach of the partition or of any of
// them needs a lock these exclude, so the proof holds until the transaction
// ends.
// INV: LK-2 — the lock is taken before anything is proved, its wait bounded
// by the transaction's lock_timeout.
// INV: ST-7 — the statement names the partition and the server resolves the
// name, so the name must still be the partition the pass listed.
func lockSubPartition(ctx context.Context, tx pgx.Tx, n partitionNode) error {
	if err := lockAndProveAncestors(ctx, tx, n); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{n.schema, n.name}.Sanitize()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateUndefinedTable {
			return fmt.Errorf("%w: ST-7: partition %s no longer exists under that name; it was renamed or dropped since the build listed it",
				ErrInvariantViolation, n.qualified())
		}
		return err
	}
	return proveNodeIn(ctx, tx, n)
}
