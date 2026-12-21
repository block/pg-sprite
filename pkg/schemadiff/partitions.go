package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// livePartition is one partition of a live partitioned table.
type livePartition struct {
	schema, name string
	// bound is the partition's bound as the server prints it: FOR VALUES
	// ... or DEFAULT.
	bound     string
	isDefault bool
}

// partitionedParent is a live partitioned table and its partitions.
type partitionedParent struct {
	oid        uint32
	partitions []livePartition
}

// PartitionChanges derives the changes that converge the partitioned table
// desired.Parent() in schema onto a desired partitions file: a
// CREATE TABLE ... PARTITION OF ... FOR VALUES, schema-qualified and in
// file order, for each declared partition the parent lacks, kind
// [ChangeCreatePartition]. A partition is matched by name in schema, and
// the plan never drops, detaches, or re-bounds one: a live partition the
// file does not declare is reported as an [AdvisoryPartitionUndeclared],
// and a declared partition the parent has under another bound as an
// [AdvisoryPartitionBoundDiffers], each with the bounds as the server
// prints them. A relation of a declared name that is not a partition of the
// parent is not matched, so its create is planned and the online create
// decides at run time whether it can take that table.
//
// The bounds are compared and checked by the server, never in Go: in a
// transaction that is always rolled back, the declared partitions are
// created one at a time on an empty scratch copy of the parent in the
// session's temporary schema, which reads back each declared bound as the
// server prints it, and a declared bound the server rejects is a
// *DesiredStatementError. Then the live partitions are created there with
// their bounds, followed by each partition the plan creates; a bound the
// server finds overlapping is refused with [CausePartitionBoundOverlap]
// before anything runs. The live parent takes only ACCESS SHARE, from the
// LIKE that copies its columns.
//
// A parent the schema does not hold is refused with
// [CausePartitionParentMissing], one that is not a partitioned table with
// [CausePartitionParentNotPartitioned], and a plan that would create a
// partition of a parent with a DEFAULT partition with
// [CausePartitionParentDefault]. A schema that does not exist returns
// preflight.ErrSchemaNotFound, and a server or role that cannot create the
// scratch copy [ErrPartitionScratchUnavailable].
func PartitionChanges(ctx context.Context, db *pgxpool.Pool, schema string, desired statement.DesiredPartitions) ([]Change, []Advisory, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin partitions scratch transaction: %w", err)
	}
	// The transaction is never committed: rollback is the cleanup for
	// success and failure alike, and its error is surfaced on success.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	changes, advisories, err := partitionChanges(ctx, tx, schema, desired)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Rollback(ctx); err != nil {
		return nil, nil, fmt.Errorf("roll back partitions scratch transaction: %w", err)
	}
	return changes, advisories, nil
}

// partitionChanges is PartitionChanges inside tx.
func partitionChanges(ctx context.Context, tx pgx.Tx, schema string, desired statement.DesiredPartitions) ([]Change, []Advisory, error) {
	parent, err := readPartitionedParent(ctx, tx, schema, desired.Parent())
	if err != nil {
		return nil, nil, err
	}
	declared := desired.Partitions()
	scratch, err := newPartitionScratch(ctx, tx, schema, desired.Parent(), parent.oid)
	if err != nil {
		return nil, nil, err
	}
	bounds, err := scratch.declaredBounds(ctx, declared)
	if err != nil {
		return nil, nil, err
	}
	advisories, missing := matchPartitions(schema, parent.partitions, declared, bounds)
	if len(missing) == 0 {
		return nil, advisories, nil
	}
	if def, ok := defaultPartition(parent.partitions); ok {
		return nil, nil, unsupported(CausePartitionParentDefault,
			"%w: %s.%s has the DEFAULT partition %s, and creating a partition beside it opens a write window on it that a desired-state plan "+
				"does not accept; create the partition with migrate --alter and --accept-default-write-window, or detach the DEFAULT partition first",
			ErrUnsupportedChange, schema, desired.Parent(), qualifiedPartition(schema, def))
	}
	if err := scratch.checkOverlap(ctx, parent.partitions, missing); err != nil {
		return nil, nil, err
	}
	changes := make([]Change, 0, len(missing))
	for _, p := range missing {
		sql, err := statement.Qualify(p.Statement.SQL(), schema)
		if err != nil {
			return nil, nil, fmt.Errorf("qualify partition %s: %w", p.Name, err)
		}
		changes = append(changes, Change{SQL: sql, Kind: ChangeCreatePartition})
	}
	return changes, advisories, nil
}

// readPartitionedParent reads the partitioned table parent in schema and
// its partitions, ordered by schema and name.
func readPartitionedParent(ctx context.Context, tx pgx.Tx, schema, parent string) (partitionedParent, error) {
	// INV: CO-9 — every catalog relation, function, and operator is
	// pg_catalog-qualified, so a planted object on the session's
	// search_path cannot change which relation the read describes.
	const relation = `
		SELECT c.oid, c.relkind::pg_catalog.text
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1
		  AND c.relname OPERATOR(pg_catalog.=) $2`
	var (
		oid     uint32
		relkind string
	)
	err := tx.QueryRow(ctx, relation, schema, parent).Scan(&oid, &relkind)
	if errors.Is(err, pgx.ErrNoRows) {
		return partitionedParent{}, missingParent(ctx, tx, schema, parent)
	}
	if err != nil {
		return partitionedParent{}, fmt.Errorf("read partitioned table %s.%s: %w", schema, parent, err)
	}
	if relkind != "p" {
		return partitionedParent{}, unsupported(CausePartitionParentNotPartitioned,
			"%w: %s.%s is not a partitioned table, so no partition of it can be created",
			ErrUnsupportedChange, schema, parent)
	}
	const partitions = `
		SELECT n.nspname::pg_catalog.text, c.relname::pg_catalog.text,
		       pg_catalog.pg_get_expr(c.relpartbound, c.oid),
		       c.oid OPERATOR(pg_catalog.=) pt.partdefid
		FROM pg_catalog.pg_inherits i
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) i.inhrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		JOIN pg_catalog.pg_partitioned_table pt ON pt.partrelid OPERATOR(pg_catalog.=) i.inhparent
		WHERE i.inhparent OPERATOR(pg_catalog.=) $1
		ORDER BY 1, 2`
	rows, err := tx.Query(ctx, partitions, oid)
	if err != nil {
		return partitionedParent{}, fmt.Errorf("read partitions of %s.%s: %w", schema, parent, err)
	}
	live, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (livePartition, error) {
		var p livePartition
		err := row.Scan(&p.schema, &p.name, &p.bound, &p.isDefault)
		return p, err
	})
	if err != nil {
		return partitionedParent{}, fmt.Errorf("read partitions of %s.%s: %w", schema, parent, err)
	}
	return partitionedParent{oid: oid, partitions: live}, nil
}

// missingParent returns the refusal for a parent schema does not hold:
// preflight.ErrSchemaNotFound when the schema itself does not exist.
func missingParent(ctx context.Context, tx pgx.Tx, schema, parent string) error {
	const q = `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname OPERATOR(pg_catalog.=) $1)`
	var exists bool
	if err := tx.QueryRow(ctx, q, schema).Scan(&exists); err != nil {
		return fmt.Errorf("read schema %s: %w", schema, err)
	}
	if !exists {
		return fmt.Errorf("%w: schema %s does not exist", preflight.ErrSchemaNotFound, schema)
	}
	return unsupported(CausePartitionParentMissing,
		"%w: the partitioned table %s.%s does not exist; run the desired file that declares it (its CREATE TABLE ... PARTITION BY) first, "+
			"then plan its partitions", ErrUnsupportedChange, schema, parent)
}

// matchPartitions matches the declared partitions to the live ones by name
// in schema. It returns an advisory for each live partition the file does
// not declare and each declared one whose live bound differs from the bound
// the server read back for it (bounds, by name), and the declared
// partitions the parent lacks, in file order.
func matchPartitions(schema string, live []livePartition, declared []statement.DesiredPartition, bounds map[string]string) ([]Advisory, []statement.DesiredPartition) {
	liveByName := make(map[string]livePartition, len(live))
	for _, p := range live {
		if p.schema == schema {
			liveByName[p.name] = p
		}
	}
	declaredNames := make(map[string]bool, len(declared))
	var (
		advisories []Advisory
		missing    []statement.DesiredPartition
	)
	for _, d := range declared {
		declaredNames[d.Name] = true
		have, ok := liveByName[d.Name]
		switch {
		case !ok:
			missing = append(missing, d)
		case have.bound != bounds[d.Name]:
			advisories = append(advisories, Advisory{Kind: AdvisoryPartitionBoundDiffers, Partition: d.Name, Bound: have.bound, DesiredBound: bounds[d.Name]})
		}
	}
	for _, p := range live {
		if p.schema == schema && declaredNames[p.name] {
			continue
		}
		advisories = append(advisories, Advisory{Kind: AdvisoryPartitionUndeclared, Partition: qualifiedPartition(schema, p), Bound: p.bound})
	}
	return advisories, missing
}

// defaultPartition returns the parent's DEFAULT partition, if it has one.
func defaultPartition(live []livePartition) (livePartition, bool) {
	for _, p := range live {
		if p.isDefault {
			return p, true
		}
	}
	return livePartition{}, false
}

// qualifiedPartition names p by its name alone when it lives in schema,
// and schema-qualified otherwise.
func qualifiedPartition(schema string, p livePartition) string {
	if p.schema == schema {
		return p.name
	}
	return p.schema + "." + p.name
}
