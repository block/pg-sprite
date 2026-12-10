package diffplan

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// PlanSequence derives the routed convergence plan for a desired sequence
// against the live relation of the same name in schema: a CREATE SEQUENCE
// that spells out every parameter when the schema lacks the sequence
// (schemadiff.CreateSequence), and an empty plan when the live sequence
// holds the declared parameters. Creating a sequence locks nothing a session
// uses. The report names the sequence in Sequence and has no Table.
//
// A live sequence whose parameters differ from the file, and a name that
// holds a relation that is not a sequence, return the
// *schemadiff.UnsupportedChangeError for the cause, and nothing is planned:
// a plan never alters a live sequence, so it never moves the value the
// sequence hands out next. A schema that does not exist returns
// preflight.ErrSchemaNotFound. PlanSequence only reads the catalog, so a
// read-only connection serves it. It does not close the pool.
func PlanSequence(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredSequence) (plan.Report, error) {
	if schema == "" {
		return plan.Report{}, errors.New("plan desired sequence: schema name is required")
	}
	if desired.Name() == "" {
		return plan.Report{}, errors.New("plan desired sequence: desired state names no sequence")
	}
	changes, err := sequenceChanges(ctx, pool, schema, desired)
	if err != nil {
		return plan.Report{}, err
	}
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Sequence = schema, desired.Name()
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return plan.Report{}, err
	}
	if report.Statements, report.Disposition, err = classifyChanges(changes, planner.Facts{}); err != nil {
		return plan.Report{}, err
	}
	report.Fingerprint = report.ComputeFingerprint()
	return report, nil
}

// sequenceChanges derives the changes that converge schema's relation of
// the desired name onto the desired sequence: its creation when the schema
// holds no relation of that name, and nothing when the live sequence holds
// the declared parameters.
func sequenceChanges(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredSequence) ([]schemadiff.Change, error) {
	live, err := schemadiff.IntrospectSequence(ctx, pool, schema, desired.Name())
	if unsupported, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err); ok && unsupported.Cause == schemadiff.CauseSequenceMissing {
		// A schema that does not exist holds no sequence either, and the
		// apply cannot create one there. A standalone type of the name
		// collides with the sequence's row type. So the plan proves the name
		// free of both in an existing schema before it plans the create.
		if _, err := preflight.CheckTableAbsent(ctx, pool, schema, desired.Name()); err != nil {
			return nil, fmt.Errorf("plan desired sequence %s: %w", desired.Name(), err)
		}
		return schemadiff.CreateSequence(schema, desired)
	}
	if err != nil {
		return nil, err
	}
	return schemadiff.DiffSequence(live, desired)
}
