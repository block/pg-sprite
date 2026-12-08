package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/progress"
)

// partitionedFKFlow is one run of the partitioned foreign key build under the
// parent's table lock. The parent's step is in partitioned_fk_parent.go.
type partitionedFKFlow struct {
	tx      briefTx
	pool    *pgxpool.Pool
	budget  ValidateBudget
	tracker *progress.Tracker
	// runStep is the step of the run that owns the tracker; every report
	// goes to it.
	runStep int
	req     partitionedFKRequest
	target  indexTarget
	fk      resolvedFK

	// leaves is each leaf's foreign key as its latest leaf step left it, by
	// the leaf's OID: the foreign key the parent's step proves is still
	// there before it adds the parent's.
	leaves map[uint32]leafFKResult
	rep    PartitionedForeignKeyReport
}

// runPartitionedFK is the build's body, run under the context the table lock
// is bound to.
func runPartitionedFK(ctx context.Context, pool *pgxpool.Pool, req partitionedFKRequest, b ValidateBudget, tracker *progress.Tracker, runStep int) (PartitionedForeignKeyReport, error) {
	f := &partitionedFKFlow{
		tx: briefTx{pool: pool}, pool: pool, budget: b, tracker: tracker, runStep: runStep, req: req,
		leaves: map[uint32]leafFKResult{},
		rep:    PartitionedForeignKeyReport{Schema: req.schema, Table: req.table, Constraint: req.spec.name},
	}
	err := f.run(ctx)
	return f.rep, err
}

func (f *partitionedFKFlow) run(ctx context.Context) error {
	if err := f.resolve(ctx); err != nil {
		return err
	}
	done, err := f.checkParent(ctx)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	tree, err := f.readTree(ctx)
	if err != nil {
		return err
	}
	passes, err := settlePasses(ctx, maxPartitionedForeignKeyPasses, ErrPartitionedForeignKeyUnsettled, func(ctx context.Context, pass int) (bool, error) {
		if pass > 1 {
			var err error
			if tree, err = f.readTree(ctx); err != nil {
				return false, err
			}
		}
		added, err := f.pass(ctx, tree)
		// A pass that could not add a foreign key found a partition it had
		// not covered, and the next pass covers it.
		return !added, err
	})
	f.rep.Passes = passes
	if errors.Is(err, ErrPartitionedForeignKeyUnsettled) {
		return fmt.Errorf("%w: %s still had partitions without the foreign key after %d passes",
			err, qualifiedName(f.req.schema, f.req.table), maxPartitionedForeignKeyPasses)
	}
	return err
}

// resolve re-proves, under the lock, what the preflight proved before it:
// the table the statement names exists and is partitioned. In the same read
// it refuses a server that has the native route, and resolves the
// referenced table and its columns, the primary key's when the statement
// names none.
func (f *partitionedFKFlow) resolve(ctx context.Context) error {
	return f.tx.read(ctx, "resolve the partitioned table and the referenced table", func(ctx context.Context, q querier) error {
		var versionNum int
		if err := q.QueryRow(ctx, `SELECT pg_catalog.current_setting('server_version_num')::pg_catalog.int4`).Scan(&versionNum); err != nil {
			return fmt.Errorf("read server_version_num: %w", err)
		}
		major := serverMajorOf(versionNum)
		// A route that read the server version, or called
		// NeedsPartitionedForeignKeyBuild, has already sent such a server's
		// foreign key to the ordinary steps; this is the build's own check,
		// for a caller that did not.
		if !partitionedFKBuildNeeded(major) {
			return fmt.Errorf("%w: PostgreSQL %d; add %s with ADD FOREIGN KEY ... NOT VALID, then VALIDATE CONSTRAINT",
				ErrPartitionedForeignKeyNotValidSupported, major, f.req.spec.name)
		}
		if err := f.req.spec.refuseDeleteSetColumns(major); err != nil {
			return err
		}
		target, err := resolveTarget(ctx, q, concurrentIndexBuild{tableSchema: f.req.schema, table: f.req.table})
		if err != nil {
			return err
		}
		var relkind string
		if err := q.QueryRow(ctx, relkindSQL, target.tableOID).Scan(&relkind); err != nil {
			return fmt.Errorf("read the kind of table %s: %w", qualifiedName(target.schema, target.table), err)
		}
		if relkind != "p" {
			return fmt.Errorf("%w: %s is not a partitioned table when the catalog is read under the table lock",
				ErrNotPartitionedTable, qualifiedName(target.schema, target.table))
		}
		spec, ref, err := resolveFKTarget(ctx, q, f.req.spec)
		if err != nil {
			return err
		}
		if err := f.requireResolved(target, ref); err != nil {
			return err
		}
		f.target, f.fk = target, resolvedFK{spec: spec, ref: ref, serverMajor: major}
		return nil
	})
}

// requireResolved refuses, when the request carries the OIDs a caller
// resolved and proved, a table or a referenced table whose name now
// resolves to another relation.
func (f *partitionedFKFlow) requireResolved(target indexTarget, ref fkReference) error {
	// INV: ST-7 — every later step is keyed on these OIDs, so they must be
	// the tables the caller proved, not ones renamed into their place.
	if f.req.tableOID != 0 && target.tableOID != f.req.tableOID {
		return fmt.Errorf("%w: ST-7: %s is not the table the run resolved: it was replaced before the build resolved it",
			ErrInvariantViolation, qualifiedName(target.schema, target.table))
	}
	if f.req.refOID != 0 && ref.oid != f.req.refOID {
		return fmt.Errorf("%w: ST-7: %s is not the referenced table the run resolved: it was replaced before the build resolved it",
			ErrInvariantViolation, qualifiedName(ref.schema, ref.table))
	}
	return nil
}

// checkParent reads what the parent already has and decides whether the
// build may start (false), the parent already carries exactly the requested
// foreign key adopted on every partition, which the build reports as done
// (true), or something stands in the way (a typed refusal). It runs before
// any partition is touched, so a refusal leaves the tree as it was, and a run
// resumed after the parent's foreign key was added does not mistake the
// adopted partitions' foreign keys for conflicts.
func (f *partitionedFKFlow) checkParent(ctx context.Context) (bool, error) {
	parent := qualifiedName(f.target.schema, f.target.table)
	var done bool
	err := f.tx.read(ctx, "inspect the constraints of "+parent, func(ctx context.Context, q querier) error {
		attnums, err := fkColumnAttnums(ctx, q, f.target.tableOID, parent, f.req.spec.columns)
		if err != nil {
			return err
		}
		fks, err := readForeignKeys(ctx, q, f.target.tableOID, parent, f.fk.serverMajor)
		if err != nil {
			return err
		}
		var nameHeld bool
		if err := q.QueryRow(ctx, fkConstraintNamedSQL, f.target.tableOID, f.req.spec.name).Scan(&nameHeld); err != nil {
			return fmt.Errorf("look for constraint %s on %s: %w", f.req.spec.name, parent, err)
		}
		existing, found, err := decideParentFK(parent, f.fk, attnums, fks, nameHeld, f.req.takeAnyName)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		partitions, err := requireAdoptedFKEverywhere(ctx, q, f.target, existing)
		if err != nil {
			return err
		}
		if err := q.QueryRow(ctx, `SELECT pg_catalog.current_setting('server_version')`).Scan(&f.rep.ServerVersion); err != nil {
			return fmt.Errorf("read server_version: %w", err)
		}
		done = true
		f.rep.Constraint, f.rep.ConstraintOID, f.rep.Partitions = existing.name, existing.oid, partitions
		return nil
	})
	return done, err
}

// decideParentFK judges the parent's foreign keys: the requested one,
// validated, under the requested name is an earlier run's finished work
// (found); anything else under the name, or the requested foreign key under
// another name, is refused; otherwise the build starts. With takeAnyName,
// the one validated foreign key of the definition is found under any name,
// and two of the definition are refused, as the leaf step decides.
func decideParentFK(parent string, fk resolvedFK, attnums []int16, fks []catalogFK, nameHeld, takeAnyName bool) (catalogFK, bool, error) {
	matches := requestedForeignKeys(fks, fk.spec, attnums, fk.ref)
	if takeAnyName && len(matches) > 1 {
		return catalogFK{}, false, fmt.Errorf("%w: %s has %d foreign keys of the requested definition",
			ErrPartitionedForeignKeyConflict, parent, len(matches))
	}
	if takeAnyName && len(matches) == 1 && matches[0].validated {
		return matches[0], true, nil
	}
	for _, k := range matches {
		if k.name == fk.spec.name && k.validated {
			return k, true, nil
		}
	}
	if nameHeld {
		return catalogFK{}, false, fmt.Errorf("%w: %s already has a constraint named %s that is not the requested validated foreign key",
			ErrPartitionedForeignKeyParentConflict, parent, fk.spec.name)
	}
	if len(matches) > 0 {
		return catalogFK{}, false, fmt.Errorf("%w: %s already has the requested foreign key as %s",
			ErrPartitionedForeignKeyParentConflict, parent, matches[0].name)
	}
	return catalogFK{}, false, nil
}

// requireAdoptedFKEverywhere proves every partition directly under the
// parent has a foreign key the parent's existing foreign key adopted, and
// returns how many partitions the tree holds. A sub-partitioned partition's
// own foreign key adopted the ones below it.
func requireAdoptedFKEverywhere(ctx context.Context, q querier, target indexTarget, existing catalogFK) (int, error) {
	tree, err := listPartitionTree(ctx, q, target.tableOID)
	if err != nil {
		return 0, err
	}
	for _, n := range childrenOf(tree, target.tableOID) {
		adopted, err := adoptedFKs(ctx, q, n, existing.oid)
		if err != nil {
			return 0, err
		}
		if len(adopted) != 1 {
			return 0, fmt.Errorf("%w: partition %s has %d foreign keys adopted by %s on %s, not one",
				ErrInvariantViolation, n.qualified(), len(adopted), existing.name, qualifiedName(target.schema, target.table))
		}
	}
	return len(tree), nil
}

// readTree lists the partition tree and refuses a tree the build does not
// take. It is read at the start and on every later pass, so a foreign table
// attached mid-run, or a detach left pending mid-run, refuses the run too.
func (f *partitionedFKFlow) readTree(ctx context.Context) ([]partitionNode, error) {
	var tree []partitionNode
	err := f.tx.read(ctx, "list the partition tree", func(ctx context.Context, q querier) error {
		var err error
		tree, err = listPartitionTree(ctx, q, f.target.tableOID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := refuseFKTree(f.target, f.fk.ref, tree); err != nil {
		return nil, err
	}
	f.rep.Partitions = len(tree)
	return tree, nil
}

// pass walks the tree once, bottom up: it decides every partition, then
// gives every leaf that needs it the foreign key, adds the foreign key to
// every sub-partitioned partition that needs it from the deepest up, and
// then adds the parent's. It reports whether the parent's foreign key was
// added; a step that found a partition no earlier step covered ends the pass
// without it.
func (f *partitionedFKFlow) pass(ctx context.Context, tree []partitionNode) (bool, error) {
	done, err := f.decideTree(ctx, tree)
	if err != nil {
		return false, err
	}
	leaves, subPartitions := pendingFKNodes(tree, done)
	if err := f.ensureLeaves(ctx, leaves); err != nil {
		return false, err
	}
	for _, n := range slices.Backward(subPartitions) {
		added, err := f.addSubPartitionFK(ctx, n)
		if err != nil {
			return false, err
		}
		if !added {
			return false, nil
		}
	}
	return f.addParentFK(ctx)
}

// decideTree decides every partition from one read-only transaction before
// the pass's first step, from the top of the tree down, and returns the
// first refusal a step would meet: two foreign keys of the requested
// definition, one attached to a parent's, one the parent's statement could
// adopt that has an ON DELETE column list, or the derived name held by
// another constraint. So a conflict on a late partition refuses the pass
// before any earlier leaf is given the foreign key. A sub-partitioned
// partition that already has the validated foreign key, adopted by nothing,
// is recorded as found, and it and every partition under it, whose foreign
// keys it already adopted, are returned as needing no step this pass. Each
// step still decides again, so a partition that changes after this read is
// refused at its own step.
func (f *partitionedFKFlow) decideTree(ctx context.Context, tree []partitionNode) (map[uint32]bool, error) {
	var (
		done  map[uint32]bool
		found map[uint32]catalogFK
	)
	err := f.tx.read(ctx, "inspect the foreign keys of every partition", func(ctx context.Context, q querier) error {
		done, found = map[uint32]bool{}, map[uint32]catalogFK{}
		for _, n := range tree {
			if done[n.parentOID] {
				done[n.oid] = true
				continue
			}
			plan, err := readAndDecideLeafFK(ctx, q, f.fk, n, derivedPartitionIndexName(f.fk.spec.name, n.oid))
			if err != nil {
				return err
			}
			if !n.subPartitioned() {
				continue
			}
			switch plan.state {
			case leafFKDone:
				done[n.oid], found[n.oid] = true, plan.fk
			case leafFKAddNeeded:
			default:
				// A partitioned table's foreign key is never NOT VALID
				// before PostgreSQL 18, the only servers the build runs on,
				// so this cannot be reached and no test reaches it; it
				// fails closed should that change.
				return fmt.Errorf("%w: sub-partitioned partition %s has foreign key %s NOT VALID",
					ErrInvariantViolation, n.qualified(), plan.fk.name)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, n := range tree {
		if k, ok := found[n.oid]; ok {
			if err := f.record(n, leafFKResult{action: leafFKFound, constraint: k.name, constraintOID: k.oid}); err != nil {
				return nil, err
			}
		}
	}
	return done, nil
}

// pendingFKNodes splits the partitions that need a step this pass, in tree
// order, into the leaves and the sub-partitioned partitions.
func pendingFKNodes(tree []partitionNode, done map[uint32]bool) (leaves, subPartitions []partitionNode) {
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

// refuseFKTree refuses a tree holding a foreign table, which cannot carry a
// foreign key, a partition whose detach did not finish, or the referenced
// table itself.
func refuseFKTree(target indexTarget, ref fkReference, tree []partitionNode) error {
	parent := qualifiedName(target.schema, target.table)
	if foreign := foreignPartitions(tree); len(foreign) > 0 {
		return fmt.Errorf("%w: %s under %s", ErrForeignTablePartition, strings.Join(foreign, ", "), parent)
	}
	if pending := detachPendingPartitions(tree); len(pending) > 0 {
		return fmt.Errorf("%w: %s under %s", ErrPartitionDetachPending, strings.Join(pending, ", "), parent)
	}
	for _, n := range tree {
		if n.oid == ref.oid {
			return fmt.Errorf("%w: %s is a partition of %s", ErrPartitionedForeignKeyReferencedTable, qualifiedName(ref.schema, ref.table), parent)
		}
	}
	return nil
}

// ensureLeaves gives each leaf the foreign key, in order, and records what
// each step left. A leaf step's ADD FOREIGN KEY takes the leaf's lock before
// the referenced table's, so it can deadlock as the steps above it can, and
// so can its VALIDATE CONSTRAINT. Either cancellation is typed as this build's
// deadlock: only the cancelled transaction rolled back, so a cancelled ADD
// leaves the leaf no foreign key and a cancelled VALIDATE leaves the NOT VALID
// one, and a rerun resumes at that leaf.
func (f *partitionedFKFlow) ensureLeaves(ctx context.Context, leaves []partitionNode) error {
	for _, n := range leaves {
		res, err := ensureLeafForeignKey(ctx, f.pool, f.fk, n, f.budget, f.startStep)
		if err != nil {
			return deadlockedFK(err, derivedPartitionIndexName(f.fk.spec.name, n.oid), n.qualified())
		}
		if err := f.record(n, res); err != nil {
			return err
		}
	}
	return nil
}

// record keeps what a partition's step left, for the step above it to prove
// and adopt. A partition's first result is the one the report keeps: a later
// pass finds what the first one made.
func (f *partitionedFKFlow) record(n partitionNode, res leafFKResult) error {
	if _, seen := f.leaves[n.oid]; !seen {
		action, err := res.action.reported()
		if err != nil {
			return err
		}
		f.rep.Leaves = append(f.rep.Leaves, PartitionForeignKeyResult{
			Schema: n.schema, Table: n.name,
			Constraint: res.constraint, ConstraintOID: res.constraintOID,
			Action: action,
		})
	}
	f.leaves[n.oid] = res
	return nil
}

// reported is the leaf step's action as the report names it.
func (a leafFKAction) reported() (PartitionForeignKeyAction, error) {
	switch a {
	case leafFKFound:
		return PartitionForeignKeyFound, nil
	case leafFKValidated:
		return PartitionForeignKeyValidated, nil
	case leafFKAdded:
		return PartitionForeignKeyAdded, nil
	case leafFKAdopted:
		return PartitionForeignKeyAdopted, nil
	default:
		return "", fmt.Errorf("%w: unknown leaf foreign key action %q", ErrInvariantViolation, a)
	}
}

// startStep reports the statement in flight on the run's step.
func (f *partitionedFKFlow) startStep(op progress.Operation, sql string) {
	if f.tracker == nil {
		return
	}
	f.tracker.StartStep(f.runStep, op, sql)
}
