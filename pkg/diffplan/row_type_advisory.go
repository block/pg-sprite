package diffplan

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// runningChanges returns the changes whose planned statement the plan does
// not refuse, in plan order. A refused change leaves the table as it is, so
// it changes no row type and reports no row-type-change advisory. The plan
// holds one statement per change; any other count is an invariant
// violation.
func runningChanges(changes []schemadiff.Change, statements []plan.Statement) ([]schemadiff.Change, error) {
	if len(changes) != len(statements) {
		return nil, fmt.Errorf("%w: the plan has %d statements for %d derived changes", dbconn.ErrInvariantViolation, len(statements), len(changes))
	}
	var running []schemadiff.Change
	for i, ch := range changes {
		if statements[i].Disposition != router.DispositionRefuse {
			running = append(running, ch)
		}
	}
	return running, nil
}
