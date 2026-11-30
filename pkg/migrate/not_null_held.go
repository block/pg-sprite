package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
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

// runNotNullAlreadyHeld ends a SET NOT NULL on a column already NOT NULL on
// the table and every table below it: executed, with nothing run, as for
// any change the live table already matches. The role must still hold what
// the statement needs, as PostgreSQL would check before it found nothing to
// do, so a role that could not run it is refused with the privilege it
// lacks rather than told the change converged.
func runNotNullAlreadyHeld(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, column string) (verdict.Verdict, error) {
	tier, err := preflight.RequiredTier([]string{st.SQL()})
	if err != nil {
		return verdict.Verdict{}, err
	}
	_, err = preflight.CheckPrivileges(ctx, pool, st.Schema(), st.Table(), preflight.Requirement{Tier: tier})
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return privilegeVerdict(st, privErr, false), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	return verdict.Verdict{
		Outcome:        verdict.OutcomeExecuted,
		Statement:      st.SQL(),
		Table:          qualified(st),
		AlreadyNotNull: true,
		Detail: fmt.Sprintf("already converged: column %s is already NOT NULL on %s and every table below it; nothing to run",
			pgx.Identifier{column}.Sanitize(), qualified(st)),
	}, nil
}
