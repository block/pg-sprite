package migrate

import (
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// notNullAlreadyHeld reports whether st is an ALTER TABLE whose only
// operation is a SET NOT NULL with nothing left to do on the live table
// (planner.NotNullAlreadyHeld), and names its column.
func notNullAlreadyHeld(st statement.Statement, facts planner.Facts) (string, bool, error) {
	if st.Kind() != statement.KindAlterTable {
		return "", false, nil
	}
	ops, err := statement.ParseOps(st.SQL())
	if err != nil {
		return "", false, fmt.Errorf("read the operations of %q: %w", st.SQL(), err)
	}
	if len(ops) != 1 || ops[0].Kind != statement.OpSetNotNull {
		return "", false, nil
	}
	return ops[0].Column, planner.NotNullAlreadyHeld(ops[0].Column, facts), nil
}

// notNullAlreadyHeldVerdict is the verdict of a SET NOT NULL on a column
// already NOT NULL on the table and every table below it: executed, with
// nothing run, as for any change the live table already matches.
func notNullAlreadyHeldVerdict(st statement.Statement, column string) verdict.Verdict {
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail: fmt.Sprintf("already converged: column %s is already NOT NULL on %s and every table below it; nothing to run",
			pgx.Identifier{column}.Sanitize(), qualified(st)),
	}
}
