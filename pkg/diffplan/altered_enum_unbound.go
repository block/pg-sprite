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
// malformed input value, a label its enum type does not carry among them.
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
// server rejects whatever the types. The table is unbound only when the live
// build gets past the statement the listed build rejected, or stops at that
// same statement on a bad input value. A live build that stops earlier, even
// on a bad value, never reached that statement, so it cannot say the
// statement is sound: the server's rejection comes back as it came.
func introspectDesired(ctx context.Context, pool *pgxpool.Pool, schema string, ds statement.DesiredSchema, opts schemadiff.DesiredOptions) (schemadiff.Model, error) {
	desired, err := schemadiff.IntrospectDesiredWith(ctx, pool, schema, ds, opts)
	if err == nil || len(opts.AlteredEnumTypes) == 0 {
		return desired, err
	}
	rejected, ok := errors.AsType[*schemadiff.DesiredStatementError](err)
	if !ok {
		// Not the statement's fault (a lost connection, a missing
		// privilege, and the like): nothing for the live types to settle.
		return schemadiff.Model{}, err
	}
	if rejectsABadValue(rejected) {
		// A bad value against the listed types, which carry every label the
		// change adds, is the file's own: a misspelled label, say.
		return schemadiff.Model{}, err
	}
	live := opts
	live.AlteredEnumTypes = nil
	_, liveErr := schemadiff.IntrospectDesiredWith(ctx, pool, schema, ds, live)
	if liveErr == nil {
		return schemadiff.Model{}, unboundError(opts.AlteredEnumTypes, rejected)
	}
	liveRejected, ok := errors.AsType[*schemadiff.DesiredStatementError](liveErr)
	if !ok {
		// The live build failed for a reason that is not the statement's,
		// so it says nothing about the file: keep the listed build's error.
		return schemadiff.Model{}, err
	}
	if liveRejected.Statement != rejected.Statement {
		// The live build stopped at another statement and never ran the
		// one the listed build rejected.
		return schemadiff.Model{}, err
	}
	if !rejectsABadValue(liveRejected) {
		// The live types reject the statement too, for a reason other than
		// a label they lack: the file is wrong as written.
		return schemadiff.Model{}, err
	}
	return schemadiff.Model{}, unboundError(opts.AlteredEnumTypes, rejected)
}

// unboundError names the listed types and wraps the listed build's
// rejection.
func unboundError(altered []statement.DesiredEnumType, rejected *schemadiff.DesiredStatementError) error {
	types := make([]string, 0, len(altered))
	for _, typ := range altered {
		types = append(types, typ.Name())
	}
	return &AlteredEnumTypeUnboundError{Types: types, Err: rejected}
}

// rejectsABadValue reports whether the server rejected the statement for a
// value its type cannot take: any malformed input literal, of which a label
// the enum type does not carry is one, along with a bad integer, uuid or
// boolean. Against the live types it is how a label the change adds fails;
// the statement match in introspectDesired keeps a file's other bad values
// from passing for one.
func rejectsABadValue(rejected *schemadiff.DesiredStatementError) bool {
	return rejected.Err != nil && rejected.Err.Code == sqlstateInvalidTextRepresentation
}
