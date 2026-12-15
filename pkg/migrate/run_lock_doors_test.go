package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// runLockExempt names the functions that reach work on a table without
// holdRunLock, each with why Options.RunLock does not cover it.
var runLockExempt = map[string]string{}

// Every exported door that executes work on a table does so under
// holdRunLock, which takes Options.RunLock when it is set (LK-6). A new
// door wired to the executor without it fails here, rather than running
// unprotected for a caller who handed it the application's key. The walk
// is the stopped-run door test's, with holdRunLock as the only check.
func TestEveryDoorHoldsTheRunLockBeforeItExecutes(t *testing.T) {
	w := newDoorWalk(t, []string{"holdRunLock"}, runLockExempt)
	for _, fn := range w.entries {
		w.visit(fn, nil)
	}
	assert.Empty(t, w.violations,
		"each path reaches work on a table outside holdRunLock: run it under holdRunLock, or name the function "+
			"in runLockExempt with why the run lock does not cover it")
	for name := range runLockExempt {
		assert.True(t, w.exemptUsed[name],
			"runLockExempt names %s, which no exported door reaches executing outside holdRunLock: drop the exemption", name)
	}
}
