package diffplan

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// sqlstateInvalidTextRepresentation is the SQLSTATE the server raises for a
// label its enum type does not carry.
const sqlstateInvalidTextRepresentation = "22P02"

// AlteredEnumTypeUnboundError is returned when the desired table plans
// against the live enum types, or fails there only on a label the live type
// lacks, but the server rejects it once the request lists those types in
// AlteredEnumTypes. A listed type is a different type from the live one, so
// a foreign key to a live column of the type, or a function, operator, or
// cast declared on the live type, does not bind to it. The table cannot be
// planned against the labels the change adds; a caller plans it in a later
// change, once the labels are committed. It wraps the server's rejection,
// so errors.Is still matches schemadiff.ErrDesiredStatementRejected.
type AlteredEnumTypeUnboundError struct {
	// Types are the enum types the request listed in AlteredEnumTypes.
	Types []string
	// Err is the server's rejection of the desired statement against the
	// listed types.
	Err *schemadiff.DesiredStatementError
}

func (e *AlteredEnumTypeUnboundError) Error() string {
	return fmt.Sprintf("plan desired schema: the table binds the live enum types %s in a way a type listed in AlteredEnumTypes cannot stand in for: %v",
		strings.Join(e.Types, ", "), e.Err)
}

func (e *AlteredEnumTypeUnboundError) Unwrap() error { return e.Err }

// introspectDesired builds the desired table on the scratch schema. When the
// server rejects a statement of a build that lists altered enum types, it
// builds the table again against the live types to tell a table the listed
// types cannot stand in for (AlteredEnumTypeUnboundError) from a file the
// server rejects whatever the types.
func introspectDesired(ctx context.Context, pool *pgxpool.Pool, schema string, ds statement.DesiredSchema, opts schemadiff.DesiredOptions) (schemadiff.Model, error) {
	desired, err := schemadiff.IntrospectDesiredWith(ctx, pool, schema, ds, opts)
	if err == nil || len(opts.AlteredEnumTypes) == 0 {
		return desired, err
	}
	rejected, ok := errors.AsType[*schemadiff.DesiredStatementError](err)
	if !ok || rejectsALabel(rejected) {
		return schemadiff.Model{}, err
	}
	live := opts
	live.AlteredEnumTypes = nil
	_, liveErr := schemadiff.IntrospectDesiredWith(ctx, pool, schema, ds, live)
	if liveErr != nil {
		liveRejected, ok := errors.AsType[*schemadiff.DesiredStatementError](liveErr)
		if !ok || !rejectsALabel(liveRejected) {
			return schemadiff.Model{}, err
		}
	}
	types := make([]string, 0, len(opts.AlteredEnumTypes))
	for _, typ := range opts.AlteredEnumTypes {
		types = append(types, typ.Name())
	}
	return schemadiff.Model{}, &AlteredEnumTypeUnboundError{Types: types, Err: rejected}
}

// rejectsALabel reports whether the server rejected the statement for a
// label its enum type does not carry.
func rejectsALabel(rejected *schemadiff.DesiredStatementError) bool {
	return rejected.Err != nil && rejected.Err.Code == sqlstateInvalidTextRepresentation
}
