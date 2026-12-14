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

// createSequence is Run for a CREATE SEQUENCE. A sequence that does not
// exist yet is used by nothing, so no table is preflighted: the role's right
// to create in the schema is checked (preflight.CheckCreatePrivilegesAs,
// which resolves an unqualified name's creation schema), the name is proved
// free of every relation and standalone type (preflight.CheckTableAbsent),
// and the statement runs as one bounded attempt that confirms before the
// commit that it created exactly the declared sequence, owned by the create
// owner.
func createSequence(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	if err := RejectTypeStatementAcks(st, opts); err != nil {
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
	logger.Debug("sequence create routed",
		"route", string(classified.Route), "disposition", string(rs.Disposition))
	if rs.Disposition != router.DispositionExecute {
		// The planner routes CREATE SEQUENCE native as metadata-only; any
		// other disposition is a classification this path was not written
		// for.
		return verdict.Verdict{}, fmt.Errorf("%w: sequence create routed to disposition %q",
			executor.ErrInvariantViolation, rs.Disposition)
	}

	ref := st.Sequence()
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
		return verdict.Verdict{}, fmt.Errorf("verify creation access for sequence %s: %w", ref.Name, err)
	}
	at, err := preflight.CheckTableAbsent(ctx, pool, cr.Schema(), ref.Name)
	if preflight.IsNameOccupied(err) {
		return refusedVerdict(st, createCollisionRefusal(), fmt.Sprintf(
			"the statement creates sequence %s.%s but the name is already occupied (%v); nothing was executed",
			cr.Schema(), ref.Name, err)), nil
	}
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("verify sequence %s.%s is absent: %w", cr.Schema(), ref.Name, err)
	}
	qualified := at.Schema() + "." + at.Table()

	opts.startStep(step, st.SQL())
	start := time.Now()
	err = executor.ExecuteSequenceCreate(ctx, pool, at, cr, st, opts.Budget.Brief, opts.retry())
	elapsed := time.Since(start)
	if errors.Is(err, executor.ErrCreateCollision) {
		logger.Debug("sequence create collided", "sequence", qualified, "elapsed", elapsed)
		return refusedVerdict(st, createCollisionRefusal(), fmt.Sprintf(
			"another session took the name %s after it was checked (%v); nothing was executed", qualified, err)), nil
	}
	if v, refused := execRefusal(st, err, false, false, false); refused {
		logger.Debug("sequence create refused",
			"sequence", qualified, "reason", string(v.Reason), "cause", string(v.Cause), "elapsed", elapsed)
		return v, nil
	}
	if err != nil {
		v := failureVerdict(st, err, executor.SequenceReport{}, false)
		logger.Debug("sequence create failed", "sequence", qualified, "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("create sequence %s: %w", qualified, err)
	}
	logger.Debug("sequence create committed", "sequence", qualified, "owner", cr.Owner(), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Detail: fmt.Sprintf("committed within budgets (lock %s, statement %s): created sequence %s, and no table was locked",
			opts.Budget.Brief.LockTimeout, opts.Budget.Brief.StatementTimeout, qualified),
	}, nil
}
