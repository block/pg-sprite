package schemachange

import (
	"slices"

	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE classes of the faults the data itself raises when it is shaped
// into the shadow: a value the new type will not hold (22, data exception:
// a string too long, a number out of range, a cast that fails) and a
// constraint the rows break (23, integrity constraint violation: NOT NULL,
// a check, a unique key). The class is the first two characters of the
// five-character code.
const (
	sqlstateClassDataException       = "22"
	sqlstateClassIntegrityConstraint = "23"
)

// catalogSchema is the schema of the server's own catalogs, which a
// violation names when the write it refused was to a catalog row.
const catalogSchema = "pg_catalog"

// IsDataFault reports whether err is the server rejecting the data under
// the statement's new shape — a fault a rerun meets again on the same rows,
// as opposed to a lost connection, a cancelled context, or a lock the run
// could take next time. It is the predicate Runner.Run abandons a stopped
// run on, and the one a verdict's remedy reads. A violation of one of the
// server's catalogs is not one: a 23505 on pg_class's or pg_type's name
// index is another session committing the same name first, which clears
// once that object is seen, so the run is left to resume, as the native
// path's rule leaves the same error retryable. Every branch of a joined
// error is read, so a data fault joined behind another server error, such
// as a capture's lock timeout ahead of the copy's overflow, still counts:
// the rows fail the same way on a rerun, whatever else stopped this one.
// It walks err's tree one node at a time, since errors.As stops at the
// first server error it meets.
func IsDataFault(err error) bool {
	switch node := any(err).(type) {
	case *pgconn.PgError:
		return isDataFaultError(node)
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(node.Unwrap(), IsDataFault)
	case interface{ Unwrap() error }:
		return IsDataFault(node.Unwrap())
	default:
		return false
	}
}

// isDataFaultError reports whether one server error is a data fault: its
// SQLSTATE is in one of the two data classes and it names no catalog.
func isDataFaultError(pgErr *pgconn.PgError) bool {
	if len(pgErr.Code) < 2 || pgErr.SchemaName == catalogSchema {
		return false
	}
	switch pgErr.Code[:2] {
	case sqlstateClassDataException, sqlstateClassIntegrityConstraint:
		return true
	default:
		return false
	}
}
