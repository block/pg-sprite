package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
)

// A stopped run read for one table forecasts nothing for a plan on
// another: AdmitPlanStoppedRun fails closed rather than judge the plan's
// table by the other table's row.
func TestAdmitPlanStoppedRunRefusesARunReadForAnotherTable(t *testing.T) {
	stopped := StoppedRun{schema: "app", table: "orders"}
	_, _, err := AdmitPlanStoppedRun(plan.Report{Schema: "app", Table: "invoices"}, stopped)
	assert.ErrorIs(t, err, executor.ErrInvariantViolation)
}
