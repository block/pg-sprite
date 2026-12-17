package executor

import (
	"context"
	"fmt"
)

// The constraint step refuses a column the parent declares NOT NULL that it
// cannot set NOT NULL without a scan: a nullable column of a composite type,
// and, on PostgreSQL 18, a column whose not-null constraint is NOT VALID on
// the table or a partition below it. Each refusal depends on the catalog
// alone, but the step runs only after the bound proof was added and
// validated, so the attach decides them before it gives the table anything,
// and its dry run does too. The online create needs no such check before it
// creates the table: CREATE TABLE ... (LIKE parent) gives every column the
// parent declares NOT NULL a valid NOT NULL of its own. The constraint step
// keeps its own checks, for a parent NOT NULL or a table column changed
// since.

// requireAttachNotNullsSupported refuses, as the constraint step would, the
// first column of table, in the parent's column order, that the parent
// declares NOT NULL and the step cannot set NOT NULL (checkAttachColumn).
func requireAttachNotNullsSupported(ctx context.Context, q querier, parentOID uint32, table attachTable) error {
	columns, err := readParentNotNullColumns(ctx, q, parentOID)
	if err != nil {
		return err
	}
	for _, column := range columns {
		if _, err := checkAttachColumn(ctx, q, table, column); err != nil {
			return fmt.Errorf("make column %q of %s NOT NULL: %w", column, table.qualified(), err)
		}
	}
	return nil
}
