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

// PlanExtension derives the routed convergence plan for a desired extension:
// a CREATE EXTENSION when the database lacks it (schemadiff.CreateExtension),
// and an empty plan when the installed extension holds the schema and the
// version the file declares. Creating an extension locks no table a session
// uses. The report names the extension in Extension and has no Table.
//
// The create names the schema its objects go in: the one the file declares,
// else the one the extension's control file requires, else schema, the
// target schema. An extension the file places in no schema is satisfied by
// an installation in any schema, and one that declares no version by any
// installed version.
//
// An installed extension in another schema or at another version than the
// file declares returns the *schemadiff.UnsupportedChangeError for
// schemadiff.CauseExtensionChanged, and nothing is planned: a plan never
// moves or updates an installed extension. An extension the server does not
// offer, at the declared version or at all, and one that requires an
// extension the database lacks, are refused the same way before anything is
// planned (schemadiff.CheckExtensionAvailable). A target schema that does
// not exist returns preflight.ErrSchemaNotFound when the create would use
// it. PlanExtension only reads the catalog, so a read-only connection serves
// it. It does not close the pool.
func PlanExtension(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredExtension) (plan.Report, error) {
	if schema == "" {
		return plan.Report{}, errors.New("plan desired extension: schema name is required")
	}
	if desired.Name() == "" {
		return plan.Report{}, errors.New("plan desired extension: desired state names no extension")
	}
	changes, err := extensionChanges(ctx, pool, schema, desired)
	if err != nil {
		return plan.Report{}, err
	}
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Extension = schema, desired.Name()
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return plan.Report{}, err
	}
	if report.Statements, report.Disposition, err = classifyChanges(changes, planner.Facts{}); err != nil {
		return plan.Report{}, err
	}
	report.Fingerprint = report.ComputeFingerprint()
	return report, nil
}

// extensionChanges derives the changes that converge the database onto the
// desired extension: its creation when the database lacks it, and nothing
// when the installed one holds every declared attribute.
func extensionChanges(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredExtension) ([]schemadiff.Change, error) {
	live, err := schemadiff.IntrospectExtension(ctx, pool, desired.Name())
	if unsupported, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err); ok && unsupported.Cause == schemadiff.CauseExtensionMissing {
		return createExtensionChanges(ctx, pool, schema, desired)
	}
	if err != nil {
		return nil, err
	}
	return schemadiff.DiffExtension(live, desired)
}

// createExtensionChanges plans the creation of an extension the database
// lacks, once the server is proved to offer it with everything it requires
// already installed, in a schema that exists.
func createExtensionChanges(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredExtension) ([]schemadiff.Change, error) {
	available, err := schemadiff.CheckExtensionAvailable(ctx, pool, desired.Spec())
	if err != nil {
		return nil, err
	}
	placement := desired.Spec().Schema
	if placement == "" {
		placement = available.FixedSchema
	}
	if placement == "" {
		placement = schema
	}
	if _, err := preflight.CheckExtensionAbsent(ctx, pool, placement, desired.Name()); err != nil {
		return nil, fmt.Errorf("plan desired extension %s: %w", desired.Name(), err)
	}
	return schemadiff.CreateExtension(placement, desired)
}
