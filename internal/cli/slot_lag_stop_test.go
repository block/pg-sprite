package cli

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A printed slot-lag-exceeded verdict's error line points at the verdict
// rather than repeating the library's account, and still carries the
// library's typed stop for a caller that matches it.
func TestPrintedRunErrorPointsASlotLagStopAtItsVerdict(t *testing.T) {
	lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetained,
		Retained: 3 << 20, Unconfirmed: 1 << 20, Ceiling: 1 << 20}
	runErr := fmt.Errorf("run public.c200: catch-up on public.c200: %w", lag)
	v := verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeSlotLagExceeded), Table: "public.c200"}

	err := printedRunError(v, runErr)
	assert.Equal(t, "the copy-and-swap run on public.c200 stopped at its slot-lag ceiling (slot-lag-exceeded); the verdict on stdout says how to resume", err.Error())
	assert.ErrorIs(t, err, decode.ErrSlotLagCeiling)
	got, ok := errors.AsType[*decode.SlotLagExceededError](err)
	assert.True(t, ok)
	assert.Same(t, lag, got)
}

// Every other printed failure keeps its error line as it was.
func TestPrintedRunErrorKeepsEveryOtherError(t *testing.T) {
	runErr := fmt.Errorf("copy: %w", context.Canceled)
	v := verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeCancelledByCaller), Table: "public.c200"}
	assert.Same(t, runErr, printedRunError(v, runErr))
}
