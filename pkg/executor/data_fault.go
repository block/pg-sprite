package executor

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE classes of the faults the table's rows themselves raise: a value
// an expression or type will not take (22, data exception) and a constraint
// the rows break (23, integrity constraint violation — a unique build over
// duplicate rows is 23505). The class is the first two characters of the
// five-character code.
const (
	sqlstateClassDataException       = "22"
	sqlstateClassIntegrityConstraint = "23"
)

// catalogSchema is the schema of the server's own catalogs, which a
// violation names when the write it refused was to a catalog row.
const catalogSchema = "pg_catalog"

// isDataFault reports whether err is the server rejecting the table's rows,
// a fault every rerun of the same statement meets again until the data is
// corrected. With violatesCatalog, which every caller here applies beside
// it, it is pkg/schemachange's IsDataFault, copied because that package
// imports this one.
func isDataFault(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || len(pgErr.Code) < 2 {
		return false
	}
	switch pgErr.Code[:2] {
	case sqlstateClassDataException, sqlstateClassIntegrityConstraint:
		return true
	default:
		return false
	}
}

// isRelationRowFault reports whether err is the server rejecting the rows
// of a relation it names, outside the server's own catalogs: a class 22 or
// 23 error whose TableName is set and whose SchemaName is not pg_catalog.
// It is how OutcomeCode recognizes a row fault from a native step that is
// not a concurrent index build (whose InvalidIndexError judges its own):
// SET NOT NULL's VALIDATE CONSTRAINT over null rows (23514), a CHECK's
// VALIDATE CONSTRAINT over rows it rejects (23514), a foreign key's over
// rows with no referenced row (23503, naming the referencing table, the
// one the statement alters), or a blocking unique or exclusion build over
// duplicate rows (23505, 23P01). Every rerun meets the same rows until
// they are corrected.
//
// OutcomeCode sees only the error, not the relation the step targeted, so
// the rule rests on what the server names. A catalog collision names a
// pg_catalog relation (two sessions committing one name in pg_class's or
// pg_type's unique index), clears once the other session's object is seen,
// and is not a row fault. An error that names no relation is not judged a
// row fault either: an invalid_parameter_value (22023) from a statement's
// option or an enum label, or a value an expression raises on (a division
// by zero, 22012, or a failed cast, 22P02) — the server does not say
// whether a row or the statement's own text raised it, so it stays
// execution-failed, except at a VALIDATE CONSTRAINT step, where only rows
// are evaluated (isValidateRowFault). In practice the server names a
// relation on a constraint violation (class 23), and on few class 22
// errors. A class 22 or 23 error naming a user relation other
// than the step's target maps to data-fault too, and the one native step
// known to raise one is still stopped by rows: a DETACH PARTITION from a
// table another table's foreign key references fails with 23503 naming
// the referencing table while a row of it references the partition, and
// every rerun meets that row until it is deleted.
func isRelationRowFault(err error) bool {
	if !isDataFault(err) || violatesCatalog(err) {
		return false
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.TableName != ""
}

// isValidateRowFault reports whether stepErr is a VALIDATE CONSTRAINT step
// stopped by a class 22 or 23 error outside the server's catalogs, whether
// or not the error names a relation. The step scans the table's existing
// rows against a constraint already added NOT VALID, which evaluated
// nothing, so what raised it is a row: a CHECK expression's division by
// zero (22012) or failed cast (22P02) names no relation, yet every rerun
// meets the same row until it is corrected.
func isValidateRowFault(stepErr *SequenceStepError) bool {
	if stepErr.Kind != StepValidateConstraint {
		return false
	}
	return isDataFault(stepErr.Err) && !violatesCatalog(stepErr.Err)
}

// sqlstateClassInsufficientResources is SQLSTATE class 53: the server ran
// out of a resource or hit a configured limit — disk full (53100), out of
// memory (53200), or a limit such as temp_file_limit (53400).
const sqlstateClassInsufficientResources = "53"

// isResourceExhausted reports whether err is the server running out of a
// resource or hitting a configured limit. Every rerun of the same statement
// meets the same limit until an operator frees the resource or raises the
// limit.
func isResourceExhausted(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && len(pgErr.Code) >= 2 && pgErr.Code[:2] == sqlstateClassInsufficientResources
}
