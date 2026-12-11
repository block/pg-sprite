package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// createExtension is Run for a plain CREATE EXTENSION. An extension that is
// not installed yet is used by nothing, so no table is preflighted. Before
// anything runs, the server must offer the extension at the declared
// version with every extension it requires already installed
// (schemadiff.CheckExtensionAvailable), and the extension must be absent
// with the schema its objects go in existing (preflight.CheckExtensionAbsent):
// the declared schema, else the one its control file requires, else the
// session's creation schema. The statement runs as one bounded attempt,
// under the create owner when one is configured, that confirms before the
// commit that it installed exactly the declared extension in that schema.
//
// Whether the role may create the extension is the server's decision, since
// it depends on whether the extension is trusted and on the role's rights on
// the database: an insufficient_privilege error from the attempt, which
// rolled back, is an insufficient-privileges refusal.
func createExtension(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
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
	logger.Debug("extension create routed",
		"route", string(classified.Route), "disposition", string(rs.Disposition))
	if rs.Disposition != router.DispositionExecute {
		// The planner routes CREATE EXTENSION native as metadata-only; any
		// other disposition is a classification this path was not written
		// for.
		return verdict.Verdict{}, fmt.Errorf("%w: extension create routed to disposition %q",
			executor.ErrInvariantViolation, rs.Disposition)
	}

	spec := st.Extension()
	quoted := pgx.Identifier{spec.Name}.Sanitize()
	available, err := schemadiff.CheckExtensionAvailable(ctx, pool, spec)
	if unsupported, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err); ok {
		r, classified := unsupportedCauseRefusal(unsupported.Cause)
		if !classified {
			return verdict.Verdict{}, fmt.Errorf("%w: extension availability refusal carries unclassified cause %q",
				executor.ErrInvariantViolation, unsupported.Cause)
		}
		return refusedVerdict(st, r, fmt.Sprintf("%v; nothing was executed", err)), nil
	}
	if err != nil {
		return verdict.Verdict{}, err
	}
	placement := spec.Schema
	if placement == "" {
		placement = available.FixedSchema
	}
	ae, err := preflight.CheckExtensionAbsent(ctx, pool, placement, spec.Name)
	if errors.Is(err, preflight.ErrExtensionExists) {
		return refusedVerdict(st, createCollisionRefusal(), fmt.Sprintf(
			"the statement installs extension %s but it is already installed (%v); nothing was executed", quoted, err)), nil
	}
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("verify extension %s is not installed: %w", quoted, err)
	}

	opts.startStep(step, st.SQL())
	start := time.Now()
	err = executor.ExecuteExtensionCreate(ctx, pool, ae, opts.CreateOwner, st, opts.Budget.Brief, opts.retry())
	elapsed := time.Since(start)
	if errors.Is(err, executor.ErrCreateCollision) {
		logger.Debug("extension create collided", "extension", spec.Name, "elapsed", elapsed)
		return refusedVerdict(st, createCollisionRefusal(), fmt.Sprintf(
			"another session installed extension %s after it was checked (%v); nothing was executed", quoted, err)), nil
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlstateInsufficientPrivilege {
		logger.Debug("extension create denied", "extension", spec.Name, "elapsed", elapsed)
		return refusedVerdict(st, insufficientPrivilegesRefusal(), fmt.Sprintf(
			"the server refused to install extension %s for this role (%s); grant CREATE on the database for a trusted extension, or have a superuser install an untrusted one; nothing was executed",
			quoted, pgErr.Message)), nil
	}
	if v, refused := execRefusal(st, err, false, false, false); refused {
		logger.Debug("extension create refused",
			"extension", spec.Name, "reason", string(v.Reason), "cause", string(v.Cause), "elapsed", elapsed)
		return v, nil
	}
	if err != nil {
		v := failureVerdict(st, err, executor.SequenceReport{}, false)
		logger.Debug("extension create failed", "extension", spec.Name, "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("create extension %s: %w", quoted, err)
	}
	logger.Debug("extension create committed", "extension", spec.Name, "schema", ae.Schema(), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Detail: fmt.Sprintf("committed within budgets (lock %s, statement %s): installed extension %s in schema %s, and no table was locked",
			opts.Budget.Brief.LockTimeout, opts.Budget.Brief.StatementTimeout, quoted, pgx.Identifier{ae.Schema()}.Sanitize()),
	}, nil
}
