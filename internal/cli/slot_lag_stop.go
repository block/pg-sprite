package cli

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// slotLagStopError is the error a migrate run returns once it has printed
// a failed slot-lag-exceeded verdict. The verdict already gives the
// operator the stop and how to resume, so the entry point's error line
// points at it instead of printing the library's account a second time.
// It wraps the run's error, so errors.Is and errors.As still reach the
// library's typed stop.
type slotLagStopError struct {
	table string
	err   error
}

func (e *slotLagStopError) Error() string {
	return fmt.Sprintf("the copy-and-swap run on %s stopped at its slot-lag ceiling (%s); the verdict on stdout says how to resume",
		e.table, executor.CodeSlotLagExceeded)
}

func (e *slotLagStopError) Unwrap() error { return e.err }

// printedRunError is the error a migrate run returns after printing v
// for runErr: a slot-lag-exceeded verdict's own error line points at the
// verdict, and every other run error is returned as it is.
func printedRunError(v verdict.Verdict, runErr error) error {
	if v.Outcome != verdict.OutcomeFailed || v.Code != string(executor.CodeSlotLagExceeded) {
		return runErr
	}
	return &slotLagStopError{table: v.Table, err: runErr}
}
