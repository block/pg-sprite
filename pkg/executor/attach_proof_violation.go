package executor

import "fmt"

// AttachProofViolationKind is which proof CHECK of an online ATTACH
// PARTITION the rows broke.
type AttachProofViolationKind string

const (
	// AttachProofViolationBound is when rows of the table being attached
	// fall outside the new partition's bound, or, under a parent that is
	// itself a partition, outside the parent's own partition constraint.
	// AttachProofViolationError.ParentIsPartition tells the two apart.
	AttachProofViolationBound = AttachProofViolationKind(attachProofBound)
	// AttachProofViolationDefault is when rows of the parent's DEFAULT
	// partition fall inside the new partition's bound.
	AttachProofViolationDefault = AttachProofViolationKind(attachProofDefault)
	// AttachProofViolationParent is when rows of the table being attached
	// break a CHECK of the parent.
	AttachProofViolationParent = AttachProofViolationKind(attachProofParent)
	// AttachProofViolationNotNull is when rows of the table being attached
	// hold NULL in a column the parent declares NOT NULL.
	AttachProofViolationNotNull = AttachProofViolationKind(attachProofNotNull)
)

// AttachProofViolationError reports rows that broke a proof CHECK of an
// online ATTACH PARTITION when the step validated it. Schema and Table name
// the table the CHECK is on, Constraint the CHECK's exact name, and Kind
// which proof it is, so a host can name the rows to fix without parsing the
// message. The rows are corrected in the data before a rerun. OutcomeCode
// reports CodeDataFault, unless DropErr is set and carries a failure it
// ranks higher, such as a *BudgetError when the drop ran out of its lock
// budget; read the code from OutcomeCode, not from the type.
//
// Every kind but AttachProofViolationDefault leaves its CHECK NOT VALID on
// the table being attached, refusing new rows that break it, and the rerun
// validates it. The DEFAULT partition's CHECK is dropped again, because
// until the attach it refuses every write the parent routes there for the
// new bound; DropErr is set when the proof step's drop failed.
//
// It unwraps to Err, the validation's failure, which carries the server's
// check_violation (SQLSTATE 23514), and to DropErr when it is set.
type AttachProofViolationError struct {
	Schema     string
	Table      string
	Constraint string
	Kind       AttachProofViolationKind
	// Err is the validation's failure.
	Err error
	// DropErr is why the proof step's drop of the DEFAULT partition's CHECK
	// failed, for AttachProofViolationDefault only; nil when it was dropped.
	// The run tries the drop once more before it returns, and the error it
	// returns says whether that second drop removed the CHECK.
	DropErr error
	// Create is set, for AttachProofViolationDefault, when the attach runs
	// for the online create of a partition. Its new table must stay empty
	// for the rerun to take it, so the rows go back in through the parent
	// once the partition exists, not into the table first.
	Create bool
	// DefaultBound is set, for AttachProofViolationBound, when the table
	// is attached as the parent's DEFAULT partition. Its proof is that it
	// holds no row of another partition's bound, so the rows that broke it
	// belong to those partitions, and the fix is to move them there.
	DefaultBound bool
	// ParentIsPartition is set, for AttachProofViolationBound, when the
	// parent is itself a partition. The table's proof then also carries the
	// parent's own partition constraint, and the rows that broke it may lie
	// outside that constraint rather than the bound: such rows belong under
	// another partition of an ancestor.
	ParentIsPartition bool
}

// Error implements the error interface.
func (e *AttachProofViolationError) Error() string {
	table := qualifiedName(e.Schema, e.Table)
	switch e.Kind {
	case AttachProofViolationBound:
		if e.DefaultBound && e.ParentIsPartition {
			return fmt.Sprintf("rows of %s belong to other partitions of the parent, or lie outside the parent's own partition constraint, so it cannot be the DEFAULT partition yet; its CHECK %s stays NOT VALID and refuses new rows of either kind; move those rows into the parent's other partitions or under the partition of an ancestor they belong to, then rerun: %v",
				table, e.Constraint, e.Err)
		}
		if e.DefaultBound {
			return fmt.Sprintf("rows of %s belong to other partitions of the parent, so it cannot be the DEFAULT partition yet; its CHECK %s stays NOT VALID and refuses new rows of those partitions' bounds; move those rows into the parent's other partitions, then rerun: %v",
				table, e.Constraint, e.Err)
		}
		if e.ParentIsPartition {
			return fmt.Sprintf("rows of %s fall outside the new partition's bound or the parent's own partition constraint; its CHECK %s stays NOT VALID and refuses new rows outside either; fix or move those rows, then rerun: %v",
				table, e.Constraint, e.Err)
		}
		return fmt.Sprintf("rows of %s fall outside the new partition's bound; its CHECK %s stays NOT VALID and refuses new rows outside the bound; fix or move those rows, then rerun: %v",
			table, e.Constraint, e.Err)
	case AttachProofViolationParent:
		return fmt.Sprintf("rows of %s break the parent's CHECK %s, which stays NOT VALID on it and refuses new rows that break it; fix those rows, then rerun: %v",
			table, e.Constraint, e.Err)
	case AttachProofViolationNotNull:
		return fmt.Sprintf("rows of %s hold NULL in a column the parent declares NOT NULL; the CHECK %s stays NOT VALID and refuses new NULLs; fix those rows, then rerun: %v",
			table, e.Constraint, e.Err)
	case AttachProofViolationDefault:
		if e.DropErr != nil {
			return fmt.Sprintf("rows of the DEFAULT partition %s fall inside the new partition's bound, and the first drop of its CHECK %s failed; while it stands it refuses new rows for the bound, so drop it if it is still there, move those rows, then rerun: %v (drop: %v)",
				table, e.Constraint, e.Err, e.DropErr)
		}
		if e.Create {
			return fmt.Sprintf("rows of the DEFAULT partition %s fall inside the new partition's bound; its CHECK %s was dropped, so its writes go on; move those rows out of it into a table of your own, rerun, then insert them through the parent: the new table must stay empty for the rerun to take it: %v",
				table, e.Constraint, e.Err)
		}
		return fmt.Sprintf("rows of the DEFAULT partition %s fall inside the new partition's bound; its CHECK %s was dropped, so its writes go on; move those rows into the new table, then rerun: %v",
			table, e.Constraint, e.Err)
	default:
		return fmt.Sprintf("rows of %s break the attach proof CHECK %s of kind %q: %v", table, e.Constraint, e.Kind, e.Err)
	}
}

// Unwrap exposes the validation's failure and, when it is set, the failed
// drop.
func (e *AttachProofViolationError) Unwrap() []error {
	if e.DropErr != nil {
		return []error{e.Err, e.DropErr}
	}
	return []error{e.Err}
}
