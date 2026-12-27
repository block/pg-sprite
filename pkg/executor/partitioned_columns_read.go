package executor

import "fmt"

// columnsRead is one relation's requested columns as one batched read found
// them: every column in the requested order, as the read describes a column,
// or the first column, in that order, the relation does not have. The key
// read and the foreign key read share it, so both record a missing column
// the same way.
type columnsRead[T any] struct {
	columns []T
	// lacksColumn is whether the relation does not have the column missing
	// names; any name, the empty one included, can be missing.
	lacksColumn bool
	missing     string
}

// columnsConstraint is the constraint a columns read is for, as its errors
// name it.
type columnsConstraint string

const (
	columnsForKey        columnsConstraint = "key"
	columnsForForeignKey columnsConstraint = "foreign key"
)

// of returns the columns, or the error the single-relation read returns for
// a relation without one of them (readLeafKeyColumns for the key,
// fkColumnAttnums for the foreign key); constraint names which. A relation
// the read did not cover has neither, and fails closed.
func (r columnsRead[T]) of(node partitionNode, constraint columnsConstraint) ([]T, error) {
	if r.lacksColumn {
		return nil, fmt.Errorf("table %s has no column %q for the %s", node.qualified(), r.missing, constraint)
	}
	if len(r.columns) == 0 {
		return nil, fmt.Errorf("%w: the %s columns of %s were not read", ErrInvariantViolation, constraint, node.qualified())
	}
	return r.columns, nil
}

// fold adds one row of the read, for the requested column name, to r:
// column when the relation has it (found), or name as the missing column.
// Once a column is missing, r takes no more.
func (r *columnsRead[T]) fold(name string, found bool, column T) {
	switch {
	case r.lacksColumn:
		// A column earlier in the requested order is already missing.
	case !found:
		r.lacksColumn, r.missing = true, name
	default:
		r.columns = append(r.columns, column)
	}
}

// lackTooLong records tooLong, the name askableColumnNames held back from
// the read, as missing from a relation that has all the names before it.
func (r *columnsRead[T]) lackTooLong(tooLong string) {
	if !r.lacksColumn {
		r.lacksColumn, r.missing = true, tooLong
	}
}

// askableColumnNames splits names at the first name longer than
// maxIdentifierBytes: the names before it, which a name[] can carry, and
// that name, or nil when there is none. No column has such a name, and the
// server refuses it in a name[] (SQLSTATE 42622) rather than read it as
// missing, so a batched read asks for the names before it and records it
// as missing from every relation that has all of those.
func askableColumnNames(names []string) ([]string, *string) {
	for i, name := range names {
		if len(name) > maxIdentifierBytes {
			return names[:i], &names[i]
		}
	}
	return names, nil
}
