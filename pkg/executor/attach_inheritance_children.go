package executor

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// attachInheritanceChildrenNamed is how many inheritance children a refusal
// names. A table that anchors inheritance-based partitioning can have
// thousands, and the refusal reaches the verdict and every surface that
// shows it.
const attachInheritanceChildrenNamed = 5

// InheritanceChildrenError refuses a plain table to attach that other tables
// inherit from. PostgreSQL's ATTACH refuses an inheritance parent as a
// partition, and every step before it would reach the children too: a CHECK
// or NOT NULL added to the table is inherited by them. Count is how many
// children the table has, and Named the first few by name, as qualified
// names in name order. It unwraps to ErrAttachPartitionTable.
type InheritanceChildrenError struct {
	Table string
	Count int
	Named []string
}

// Error implements the error interface.
func (e *InheritanceChildrenError) Error() string {
	children := strings.Join(e.Named, ", ")
	if e.Count > len(e.Named) {
		children = fmt.Sprintf("%d, among them %s", e.Count, children)
	}
	return fmt.Sprintf("%v: %s has inheritance children (%s), and PostgreSQL does not attach an inheritance parent as a partition; "+
		"detach each child (ALTER TABLE <child> NO INHERIT %s) or drop it, then rerun",
		ErrAttachPartitionTable, e.Table, children, e.Table)
}

// Unwrap exposes ErrAttachPartitionTable.
func (e *InheritanceChildrenError) Unwrap() error { return ErrAttachPartitionTable }

// attachInheritanceChildrenSQL lists the first few tables that inherit from
// a plain table, as qualified names, each row carrying how many there are in
// all. Every relation, function, and operator is pg_catalog-qualified (CO-9).
const attachInheritanceChildrenSQL = `SELECT pg_catalog.format('%I.%I', n.nspname, c.relname), pg_catalog.count(*) OVER ()
	FROM pg_catalog.pg_inherits h
	JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) h.inhrelid
	JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	WHERE h.inhparent OPERATOR(pg_catalog.=) $1
	ORDER BY 1
	LIMIT $2`

// requireNoInheritanceChildren returns an *InheritanceChildrenError for a
// plain table that other tables inherit from.
func requireNoInheritanceChildren(ctx context.Context, q querier, tableOID uint32, qualified string) error {
	rows, err := q.Query(ctx, attachInheritanceChildrenSQL, tableOID, attachInheritanceChildrenNamed)
	if err != nil {
		return fmt.Errorf("read the inheritance children of %s: %w", qualified, err)
	}
	refusal := &InheritanceChildrenError{Table: qualified}
	var name string
	var count int64
	_, err = pgx.ForEachRow(rows, []any{&name, &count}, func() error {
		refusal.Named = append(refusal.Named, name)
		refusal.Count = int(count)
		return nil
	})
	if err != nil {
		return fmt.Errorf("read the inheritance children of %s: %w", qualified, err)
	}
	if refusal.Count == 0 {
		return nil
	}
	return refusal
}
