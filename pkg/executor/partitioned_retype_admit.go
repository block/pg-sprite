package executor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// AdmitPartitionedRetype is the catalog half of the online partitioned
// retype's admission, for sql, a schema-qualified ALTER TABLE of a
// partitioned table whose every subcommand retypes a column without USING
// and without ONLY: it reads the partitioned indexes the retype rebuilds and
// refuses, with the code partitioned-retype-index-shape, one whose shape the
// swap cannot carry across, the refusal the retype returns under its table
// lock before it builds the first copy. A desired-state run calls it before
// its first statement, so the statements planned ahead of the retype do not
// commit first. It only reads the catalog, in one bounded transaction on the
// pool that rolls back; the pool must come from pkg/dbconn. The retype reads
// the same again under its lock, and that reading decides.
func AdmitPartitionedRetype(ctx context.Context, pool *pgxpool.Pool, sql string) error {
	st, err := statement.ParseOne(sql)
	if err != nil {
		return err
	}
	if st.Kind() != statement.KindAlterTable || st.Schema() == "" {
		return fmt.Errorf("%w: the online partitioned retype runs a schema-qualified ALTER TABLE, got %q", ErrInvariantViolation, sql)
	}
	columns, err := retypedColumns(st)
	if err != nil {
		return err
	}
	_, _, err = carriableRetypeTrees(ctx, pool, st, columns)
	return err
}

// retypedColumns returns the columns st retypes, refusing a statement with a
// subcommand that is not a column retype without USING and without ONLY.
func retypedColumns(st statement.Statement) ([]string, error) {
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return nil, fmt.Errorf("read the retype %q: %w", st.SQL(), err)
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("%w: %q has no subcommand", ErrInvariantViolation, st.SQL())
	}
	columns := make([]string, 0, len(ops))
	for _, op := range ops {
		if !plainColumnRetype(op) {
			return nil, fmt.Errorf("%w: %q is not only column retypes without USING or ONLY", ErrInvariantViolation, st.SQL())
		}
		columns = append(columns, op.Column)
	}
	return columns, nil
}

// plainColumnRetype reports whether op retypes a column without USING and
// without ONLY.
func plainColumnRetype(op statement.Op) bool {
	return op.Kind == statement.OpAlterColumnType && !op.HasUsing && !op.Only
}
