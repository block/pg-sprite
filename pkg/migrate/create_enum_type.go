package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// createEnumType is Run for a CREATE TYPE ... AS ENUM. A type that does not
// exist yet is used by no table, so no table is preflighted: the role's
// right to create in the schema is checked (preflight.CheckCreatePrivilegesAs,
// which resolves an unqualified name's creation schema), the name is proved
// free (preflight.CheckTypeAbsent), and the statement runs as one bounded
// attempt that confirms before the commit that it created exactly the
// declared type, owned by the create owner.
func createEnumType(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	if err := rejectTableAcks(opts, "creating an enum type"); err != nil {
		return verdict.Verdict{}, err
	}
	canonical, err := statement.Canonical(st.SQL())
	if err != nil {
		return verdict.Verdict{}, err
	}
	classified, err := planner.Classify(canonical, planner.Facts{})
	if err != nil {
		return verdict.Verdict{}, err
	}
	rs := router.Route([]planner.Plan{classified}).Statements[0]
	logger.Debug("enum type create routed",
		"route", string(classified.Route), "disposition", string(rs.Disposition))
	if rs.Disposition != router.DispositionExecute {
		// The planner routes CREATE TYPE native as metadata-only; any other
		// disposition is a classification this path was not written for.
		return verdict.Verdict{}, fmt.Errorf("%w: enum type create routed to disposition %q",
			executor.ErrInvariantViolation, rs.Disposition)
	}

	ref := st.EnumType()
	cr, err := preflight.CheckCreatePrivilegesAs(ctx, pool, ref.Schema, opts.CreateOwner)
	if privErr, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return privilegeVerdict(st, privErr, false), nil
	}
	if errors.Is(err, preflight.ErrCreateOwnerNotFound) {
		return refusedVerdict(st, insufficientPrivilegesRefusal(), fmt.Sprintf(
			"the create owner role %q does not exist on the server; create the role or correct the configured owner; nothing was executed",
			opts.CreateOwner)), nil
	}
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("verify creation access for enum type %s: %w", ref.Name, err)
	}
	at, err := preflight.CheckTypeAbsent(ctx, pool, cr.Schema(), ref.Name)
	if preflight.IsNameOccupied(err) {
		return refusedVerdict(st, createCollisionRefusal(), fmt.Sprintf(
			"the statement creates enum type %s.%s but the name is already occupied (%v); nothing was executed",
			cr.Schema(), ref.Name, err)), nil
	}
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("verify enum type %s.%s is absent: %w", cr.Schema(), ref.Name, err)
	}
	qualifiedType := at.Schema() + "." + at.Name()

	opts.startStep(step, st.SQL())
	start := time.Now()
	err = executor.ExecuteEnumTypeCreate(ctx, pool, at, cr, st, opts.Budget.Brief, opts.retry())
	elapsed := time.Since(start)
	if errors.Is(err, executor.ErrCreateCollision) {
		logger.Debug("enum type create collided", "type", qualifiedType, "elapsed", elapsed)
		return refusedVerdict(st, createCollisionRefusal(), fmt.Sprintf(
			"another session took the name %s after it was checked (%v); nothing was executed", qualifiedType, err)), nil
	}
	if v, refused := execRefusal(st, err, false, false, false); refused {
		logger.Debug("enum type create refused",
			"type", qualifiedType, "reason", string(v.Reason), "cause", string(v.Cause), "elapsed", elapsed)
		return v, nil
	}
	if err != nil {
		v := failureVerdict(st, err, executor.SequenceReport{}, false)
		logger.Debug("enum type create failed", "type", qualifiedType, "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("create enum type %s: %w", qualifiedType, err)
	}
	logger.Debug("enum type create committed", "type", qualifiedType, "owner", cr.Owner(), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Detail: fmt.Sprintf("committed within budgets (lock %s, statement %s): created enum type %s, and no table was locked",
			opts.Budget.Brief.LockTimeout, opts.Budget.Brief.StatementTimeout, qualifiedType),
	}, nil
}
