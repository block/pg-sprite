package diffplan

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// PlanEnumType derives the routed convergence plan for a desired enum type
// against the live type of the same name in schema: a CREATE TYPE ... AS
// ENUM when the schema lacks the type (schemadiff.CreateEnumType), and
// otherwise an ALTER TYPE ... ADD VALUE for each label the type lacks, in
// declared order (schemadiff.DiffEnumType), classified and routed like every
// planned statement. Creating a type locks nothing a session uses, and
// adding a label locks only the type, never a table that uses it. The
// report names the type in Type and has no Table; an empty plan means the
// type carries every label the file lists. A live label the file no longer
// lists stays on the type, since PostgreSQL cannot drop one, and the report's
// Advisories name it (schemadiff.EnumAdvisories), so an empty plan with an
// advisory is a type that carries more than the file lists.
//
// A name that holds another kind of type, a file that reorders the live
// labels, and a file that lists a new label in place of a live one return the
// *schemadiff.UnsupportedChangeError for the cause, and nothing is planned. A schema that does not exist returns
// preflight.ErrSchemaNotFound. Unlike Plan, PlanEnumType only
// reads the catalog, so a read-only connection serves it. It does not close
// the pool.
func PlanEnumType(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredEnumType) (plan.Report, error) {
	if schema == "" {
		return plan.Report{}, errors.New("plan desired enum type: schema name is required")
	}
	if desired.Name() == "" {
		return plan.Report{}, errors.New("plan desired enum type: desired state names no type")
	}
	changes, advisories, err := enumTypeChanges(ctx, pool, schema, desired)
	if err != nil {
		return plan.Report{}, err
	}
	report := plan.NewReport(plan.SourceDiff)
	report.Schema, report.Type = schema, desired.Name()
	report.Advisories = advisories
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return plan.Report{}, err
	}
	if report.Statements, report.Disposition, err = classifyChanges(changes, planner.Facts{}); err != nil {
		return plan.Report{}, err
	}
	report.Fingerprint = report.ComputeFingerprint()
	return report, nil
}

// enumTypeChanges derives the changes that converge schema's type of the
// desired name onto the desired enum type: its creation when the schema
// lacks a type of that name, and the labels it lacks otherwise, with the
// live labels the file no longer lists as advisories.
func enumTypeChanges(ctx context.Context, pool *pgxpool.Pool, schema string, desired statement.DesiredEnumType) ([]schemadiff.Change, []schemadiff.Advisory, error) {
	live, err := schemadiff.IntrospectEnumType(ctx, pool, schema, desired.Name())
	if unsupported, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err); ok && unsupported.Cause == schemadiff.CauseEnumTypeMissing {
		// A schema that does not exist holds no type either, and the apply
		// cannot create one there, so the plan proves the name free in an
		// existing schema before it plans the create.
		if _, err := preflight.CheckTypeAbsent(ctx, pool, schema, desired.Name()); err != nil {
			return nil, nil, fmt.Errorf("plan desired enum type %s: %w", desired.Name(), err)
		}
		changes, err := schemadiff.CreateEnumType(schema, desired)
		return changes, nil, err
	}
	if err != nil {
		return nil, nil, err
	}
	changes, err := schemadiff.DiffEnumType(live, desired)
	if err != nil {
		return nil, nil, err
	}
	return changes, schemadiff.EnumAdvisories(live, desired), nil
}

// ErrEnumTypeListedTwice is returned when a plan request lists one enum
// type more than once across NewEnumTypes and AlteredEnumTypes. Each type
// is built once for the plan, so the request is refused before anything is
// built.
var ErrEnumTypeListedTwice = errors.New("an enum type is listed more than once in the plan request")

// refuseRepeatedEnumTypes refuses a request that lists an enum type twice,
// in either list or across both.
func refuseRepeatedEnumTypes(newTypes, altered []statement.DesiredEnumType) error {
	seen := make(map[string]bool, len(newTypes)+len(altered))
	for _, desired := range slices.Concat(newTypes, altered) {
		if seen[desired.Name()] {
			return fmt.Errorf("plan desired schema: %w: %s", ErrEnumTypeListedTwice, desired.Name())
		}
		seen[desired.Name()] = true
	}
	return nil
}

// enumTypesAfter reads each enum type a change adds labels to from schema
// and returns it as the change leaves it, so a table that names an added
// label plans against it (schemadiff.EnumTypeAfter). A listed type must be
// an enum in schema itself: one in another schema, such as public reached
// through the search path, is refused as missing, as is a type whose file
// the live type cannot converge onto.
func enumTypesAfter(ctx context.Context, pool *pgxpool.Pool, schema string, types []statement.DesiredEnumType) ([]statement.DesiredEnumType, error) {
	after := make([]statement.DesiredEnumType, 0, len(types))
	for _, desired := range types {
		live, err := schemadiff.IntrospectEnumType(ctx, pool, schema, desired.Name())
		if refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err); ok && refused.Cause == schemadiff.CauseEnumTypeMissing {
			return nil, fmt.Errorf("plan desired schema: AlteredEnumTypes lists enum type %s, which schema %s does not hold; a listed type must be an enum in the target schema, so a type in another schema is not one to list: %w", desired.Name(), schema, err)
		}
		if err != nil {
			return nil, fmt.Errorf("plan desired schema: read enum type %s.%s, which the change adds labels to: %w", schema, desired.Name(), err)
		}
		typ, err := schemadiff.EnumTypeAfter(live, desired)
		if err != nil {
			return nil, fmt.Errorf("plan desired schema: add the labels of enum type %s.%s: %w", schema, desired.Name(), err)
		}
		after = append(after, typ)
	}
	return after, nil
}
