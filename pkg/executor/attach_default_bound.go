package executor

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/statement"
)

// The proof of an ATTACH PARTITION ... DEFAULT. The server proves that the
// table holds no row of any other partition's bound, so the proof is
// rendered from the parent's partitions as they stand (defaultBoundCheck),
// not from the statement, and it holds only while they stay. The attach step
// reads the partitions again under the ATTACH's lock on the parent, which
// keeps any partition from being created, attached, or detached until the
// attach commits, and refuses the attach when they are not the ones the
// proof was rendered from. Every read runs under catalogReadPath, and every
// relation, function, and operator here is pg_catalog-qualified (CO-9).

// attachPartitionsSQL lists the parent's partitions in OID order: each one's
// OID, its bound as the server prints it, and whether a detach of it has not
// finished.
const attachPartitionsSQL = `SELECT c.oid,
		       pg_catalog.pg_get_expr(c.relpartbound, c.oid),
		       i.inhdetachpending
		  FROM pg_catalog.pg_inherits i
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) i.inhrelid
		 WHERE i.inhparent OPERATOR(pg_catalog.=) $1
		 ORDER BY c.oid`

// attachPartition is one partition of the parent as attachPartitionsSQL
// reads it.
type attachPartition struct {
	oid           uint32
	bound         string
	detachPending bool
}

// attachPartitions is the parent's partitions, read in one statement.
type attachPartitions []attachPartition

// readAttachPartitions reads the parent's partitions.
func readAttachPartitions(ctx context.Context, q querier, parentOID uint32) (attachPartitions, error) {
	rows, err := q.Query(ctx, attachPartitionsSQL, parentOID)
	if err != nil {
		return nil, fmt.Errorf("read the partitions of table %d: %w", parentOID, err)
	}
	parts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (attachPartition, error) {
		var p attachPartition
		err := r.Scan(&p.oid, &p.bound, &p.detachPending)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the partitions of table %d: %w", parentOID, err)
	}
	return parts, nil
}

// signature is the partitions as one string, OID, printed bound, and
// whether a detach is pending, each, so two reads compare equal exactly when
// they found the same partitions under the same bounds, none of them since
// put into a detach whose proof the server may no longer count.
func (ps attachPartitions) signature() string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(strconv.FormatUint(uint64(p.oid), 10))
		b.WriteString(" ")
		b.WriteString(strconv.FormatBool(p.detachPending))
		b.WriteString(" ")
		b.WriteString(p.bound)
		b.WriteString("\n")
	}
	return b.String()
}

// deriveDefaultBoundCheck reads the parent's partitions and renders the
// proof of a table attached as its DEFAULT partition. It returns the
// partitions it read, for the attach step to compare under its lock. A
// partition whose detach has not finished is refused: the server's DEFAULT
// constraint may or may not count it, so the proof cannot be rendered until
// the detach is finished. A DEFAULT partition already under the parent is
// left out, as the server leaves it out; the attach refuses a second one.
func deriveDefaultBoundCheck(ctx context.Context, q querier, key attachKey, parentOID uint32) (string, attachPartitions, error) {
	parts, err := readAttachPartitions(ctx, q, parentOID)
	if err != nil {
		return "", nil, err
	}
	var others []attachBound
	for _, p := range parts {
		if p.detachPending {
			return "", nil, fmt.Errorf("%w: partition %d of table %d has a detach that has not finished; finish it with DETACH PARTITION ... FINALIZE, then rerun",
				ErrPartitionDetachPending, p.oid, parentOID)
		}
		parsed, err := statement.PrintedPartitionBound(p.bound)
		if err != nil {
			return "", nil, err
		}
		if parsed.Default {
			continue
		}
		resolved, err := resolveAttachBound(ctx, q, key, parsed)
		if err != nil {
			return "", nil, fmt.Errorf("partition %d of table %d: %w", p.oid, parentOID, err)
		}
		others = append(others, resolved)
	}
	if key.strategy == statement.PartitionByList && len(others) > 0 {
		merged, err := sortedListBound(ctx, q, key, parentOID, others)
		if err != nil {
			return "", nil, err
		}
		others = []attachBound{merged}
	}
	check, err := defaultBoundCheck(key, others)
	if err != nil {
		return "", nil, err
	}
	return check, parts, nil
}

// sortedListBound merges the list partitions' values into one list bound as
// the server builds its DEFAULT partition's array: each value under the
// key's collation, sorted by the key's own less-than operator. The server's
// implication proof matches an array of more values than it expands one by
// one only as a whole, so the order and each value's collation are part of
// the proof. A NULL a partition lists goes first; its place does not change
// the rendered CHECK.
func sortedListBound(ctx context.Context, q querier, key attachKey, parentOID uint32, others []attachBound) (attachBound, error) {
	merged := attachBound{strategy: statement.PartitionByList}
	var values []boundValue
	for _, o := range others {
		for _, v := range o.list {
			if v.kind == statement.BoundValue {
				values = append(values, v)
			} else {
				merged.list = append(merged.list, v)
			}
		}
	}
	if len(values) == 0 {
		return merged, nil
	}
	collation, err := readListKeyCollation(ctx, q, parentOID)
	if err != nil {
		return attachBound{}, err
	}
	rows := make([]string, len(values))
	for i := range values {
		values[i].literal += collation
		rows[i] = "(" + strconv.Itoa(i) + ", " + values[i].literal + ")"
	}
	sortSQL := "SELECT t.n FROM (VALUES " + strings.Join(rows, ", ") + ") AS t(n, v) ORDER BY t.v USING " + key.columns[0].lt
	result, err := q.Query(ctx, sortSQL)
	if err != nil {
		return attachBound{}, fmt.Errorf("sort the list partitions' values of table %d: %w", parentOID, err)
	}
	order, err := pgx.CollectRows(result, pgx.RowTo[int32])
	if err != nil {
		return attachBound{}, fmt.Errorf("sort the list partitions' values of table %d: %w", parentOID, err)
	}
	if len(order) != len(values) {
		return attachBound{}, fmt.Errorf("%w: sorted %d of the list partitions' %d values", ErrInvariantViolation, len(order), len(values))
	}
	for _, n := range order {
		merged.list = append(merged.list, values[n])
	}
	return merged, nil
}

// listKeyCollationSQL prints the list key's collation as a COLLATE clause,
// schema-qualified, or the empty string for a key whose type has none.
const listKeyCollationSQL = `SELECT COALESCE(' COLLATE ' OPERATOR(pg_catalog.||) pg_catalog.quote_ident(n.nspname)
		       OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident(coll.collname), '')
		  FROM pg_catalog.pg_partitioned_table pt
		  LEFT JOIN pg_catalog.pg_collation coll ON coll.oid OPERATOR(pg_catalog.=) pt.partcollation[0]
		  LEFT JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) coll.collnamespace
		 WHERE pt.partrelid OPERATOR(pg_catalog.=) $1`

// readListKeyCollation reads the list key's collation as a COLLATE clause.
func readListKeyCollation(ctx context.Context, q querier, parentOID uint32) (string, error) {
	var collation string
	if err := q.QueryRow(ctx, listKeyCollationSQL, parentOID).Scan(&collation); err != nil {
		return "", fmt.Errorf("read the partition key collation of table %d: %w", parentOID, err)
	}
	return collation, nil
}

// requireSamePartitions refuses, under the ATTACH's locks, an attach of a
// DEFAULT partition whose parent's partitions are no longer the ones its
// proof was rendered from: one created, attached, or detached since, or a
// bound that changed with a detach and an attach. The proof may then not
// imply the DEFAULT partition's constraint, and the ATTACH would scan. The
// rerun renders the proof again and drops the old one.
func requireSamePartitions(ctx context.Context, q querier, parentOID uint32, rendered attachPartitions) error {
	now, err := readAttachPartitions(ctx, q, parentOID)
	if err != nil {
		return err
	}
	if now.signature() != rendered.signature() {
		return fmt.Errorf("%w: the partitions of table %d changed after the DEFAULT partition's proof was rendered from them; rerun the statement",
			errAttachProofsNotOfTheBound, parentOID)
	}
	return nil
}
