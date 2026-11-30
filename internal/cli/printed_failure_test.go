package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/verdict"
)

// entryPointStderr is what Main prints on stderr for a command that
// returned err, and the exit code it returns.
func entryPointStderr(err error) (stderr string, code int) {
	code, report := exitStatus(err)
	if !report {
		return "", code
	}
	return "pg-sprite: error: " + err.Error() + "\n", code
}

// assertPrintedOnce holds a command that printed a failure on stdout and
// returned err to the printed-failure contract: exit 1, an error line that
// names the subject and the outcome and points at stdout, and fact, a
// piece of the failure's account, told on stdout and not again on stderr.
func assertPrintedOnce(t *testing.T, stdout string, err error, subject, outcome, fact string) {
	t.Helper()
	stderr, code := entryPointStderr(err)
	assert.Equal(t, exitFailed, code, "a printed failure still exits 1")
	printed, ok := errors.AsType[*printedFailureError](err)
	require.True(t, ok, "the error line points at stdout: %v", err)
	assert.Equal(t, subject, printed.subject)
	assert.Equal(t, outcome, printed.outcome)
	assert.Contains(t, stdout, fact, "stdout tells the failure")
	assert.NotContains(t, stderr, fact, "stderr does not tell it again")
}

// A printed slot-lag-exceeded verdict's error line points at the verdict
// rather than repeating the library's account, and still carries the
// library's typed stop for a caller that matches it. The verdict's detail
// is built from the slot's reading, not the error's text.
func TestPrintedVerdictErrorPointsASlotLagStopAtItsVerdict(t *testing.T) {
	lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetained,
		Retained: 3 << 20, Unconfirmed: 1 << 20, Ceiling: 1 << 20}
	runErr := fmt.Errorf("run public.c200: catch-up on public.c200: %w", lag)
	v := verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeSlotLagExceeded), Table: "public.c200",
		Detail:  "stopped: slot pgsprite_x holds 3 MiB of WAL, over the 1 MiB slot-lag ceiling",
		SlotLag: &verdict.SlotLag{Slot: "pgsprite_x", RetainedBytes: 3 << 20, CeilingBytes: 1 << 20}}

	err := printedVerdictError(v, runErr)
	assert.Equal(t, "the schema change on public.c200 failed (slot-lag-exceeded); the verdict on stdout says what happened and what to do next", err.Error())
	assert.ErrorIs(t, err, decode.ErrSlotLagCeiling)
	got, ok := errors.AsType[*decode.SlotLagExceededError](err)
	assert.True(t, ok)
	assert.Same(t, lag, got)
}

// A failed verdict whose detail holds the error a step returned states
// the failure, however the callers above the step wrapped it: the error
// line points at the verdict and the chain is intact.
func TestPrintedVerdictErrorPointsADetailThatHoldsTheErrorAtItsVerdict(t *testing.T) {
	stepErr := &executor.RowSecurityOutcomeUnknownError{Err: context.Canceled}
	// The failed verdict migrate.RunRowSecurity prints: its detail is the step's error.
	v := verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeRowSecurityOutcomeUnknown),
		Table: "public.documents", Detail: stepErr.Error()}
	runErr := fmt.Errorf("apply row security: %w", stepErr)

	err := printedVerdictError(v, runErr)
	assert.Equal(t, "the schema change on public.documents failed (row-security-outcome-unknown); the verdict on stdout says what happened and what to do next", err.Error())
	assert.ErrorIs(t, err, context.Canceled)
	_, ok := errors.AsType[*executor.RowSecurityOutcomeUnknownError](err)
	assert.True(t, ok)
	stderr, code := entryPointStderr(err)
	assert.Equal(t, exitFailed, code)
	assert.NotContains(t, stderr, stepErr.Error())
}

// A failed verdict whose detail does not hold the error, such as a step
// that failed on a connection error the verdict names only by its code,
// keeps the full error line: it is the only place the cause is told.
func TestPrintedVerdictErrorKeepsACauseTheVerdictLeavesOut(t *testing.T) {
	runErr := fmt.Errorf("run schema change on public.users: %w", errors.New("read tcp: connection reset by peer"))
	v := verdict.Verdict{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeExecutionFailed), Table: "public.users",
		Detail: "execution failed; nothing committed — a started bounded attempt rolls back"}
	assert.Same(t, runErr, printedVerdictError(v, runErr))
}

// An error that comes with no failed verdict, such as one the pipeline
// returned before it reached a verdict, is returned as it is.
func TestPrintedVerdictErrorKeepsAnErrorWithoutAFailedVerdict(t *testing.T) {
	runErr := fmt.Errorf("copy: %w", context.Canceled)
	assert.Same(t, runErr, printedVerdictError(verdict.Verdict{}, runErr))
}

// A desired-state run whose statements all committed but whose
// convergence check failed states the error in the result's detail, so
// its error line points at the result. The text closing line prints the
// outcome and the detail, not the convergence status, so the error line
// names no code stdout does not show.
func TestPrintedDesiredErrorPointsAnUnprovenConvergenceAtTheResult(t *testing.T) {
	runErr := fmt.Errorf("%w; a rerun would plan: ALTER TABLE public.orders ADD COLUMN note text", migrate.ErrNotConverged)
	result := migrate.DesiredResult{
		Plan:        plan.Report{Schema: "public", Table: "orders"},
		Verdicts:    []verdict.Verdict{{Outcome: verdict.OutcomeExecuted, Table: "public.orders"}},
		Outcome:     verdict.OutcomeFailed,
		Detail:      "all 1 planned statements committed and remain in effect, but convergence is unproven: " + runErr.Error(),
		Convergence: &migrate.Convergence{Status: migrate.ConvergenceRemaining},
	}

	err := printedDesiredError(result, runErr)
	assert.Equal(t, "the schema change on public.orders failed; the verdict on stdout says what happened and what to do next", err.Error())
	assert.ErrorIs(t, err, migrate.ErrNotConverged)
}

// A refused desired-state result prints the refusal, not the run's
// error, so even a detail that holds the error's text leaves the error as
// it is: the pointer line is for a failure, and a refusal's exit code and
// silence on stderr follow from the error itself.
func TestPrintedDesiredErrorLeavesANonFailedResultAlone(t *testing.T) {
	runErr := errors.New("the file was refused: a rename needs the expand-contract idiom")
	result := migrate.DesiredResult{Outcome: verdict.OutcomeRefused, Detail: runErr.Error()}
	assert.Same(t, runErr, printedDesiredError(result, runErr))
}

// A cancelled step's error ends in context.Canceled, whose few words a
// detail can carry in prose about some other cause. A detail that holds
// only the sentinel's text does not state the error, so the error line
// keeps the full error, which says which step stopped.
func TestPrintedVerdictErrorKeepsAnErrorWhoseOnlyMatchIsASentinel(t *testing.T) {
	runErr := fmt.Errorf("copy chunk [1, 2000] of public.orders: %w", context.Canceled)
	v := verdict.Verdict{
		Outcome: verdict.OutcomeFailed,
		Table:   "public.orders",
		Code:    "cancelled-by-caller",
		Detail:  "the run stopped when its context ended (context canceled); rerun the same statement to resume it",
	}
	assert.Same(t, runErr, printedVerdictError(v, runErr))
}

// Every sentinel the error line discounts is as short as context.Canceled,
// and io.EOF's three letters stand inside many words, so a detail that holds
// only a sentinel's text keeps the full error line for each of them.
func TestPrintedVerdictErrorKeepsAnErrorWhoseOnlyMatchIsAnyBareSentinel(t *testing.T) {
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			runErr := fmt.Errorf("copy chunk [1, 2000] of public.orders: %w", sentinel)
			v := verdict.Verdict{
				Outcome: verdict.OutcomeFailed,
				Table:   "public.orders",
				Code:    "execution-failed",
				Detail:  "the run stopped (" + sentinel.Error() + "); rerun the same statement to resume it",
			}
			assert.Same(t, runErr, printedVerdictError(v, runErr))
		})
	}
}

// A layer that joins a sentinel with an error of its own, with two %w, has a
// sentence of its own, so a detail that holds that sentence states the error
// and the error line points at the verdict.
func TestPrintedVerdictErrorPointsADetailThatHoldsAJoinedLayer(t *testing.T) {
	runErr := fmt.Errorf("copy chunk [1, 2000] of public.orders: %w: %w", errors.New("lock session lost"), context.Canceled)
	v := verdict.Verdict{
		Outcome: verdict.OutcomeFailed,
		Table:   "public.orders",
		Code:    "execution-failed",
		Detail:  "the copy-and-swap run stopped: " + runErr.Error() + "; rerun the same statement to resume it",
	}
	_, ok := errors.AsType[*printedFailureError](printedVerdictError(v, runErr))
	assert.True(t, ok, "the detail holds the whole error, so the error line points at it")
}

// errors.Join(err, cleanupErr) with a nil cleanupErr says only err, so a
// layer that joins context.Canceled with nothing is as bare as the
// sentinel, and a detail whose prose mentions "context canceled" keeps the
// full error line.
func TestPrintedVerdictErrorKeepsAnErrorWhoseOnlyMatchIsASentinelJoinedWithNothing(t *testing.T) {
	var closeErr error
	runErr := fmt.Errorf("copy chunk [1, 2000] of public.orders: %w", errors.Join(context.Canceled, closeErr))
	v := verdict.Verdict{
		Outcome: verdict.OutcomeFailed,
		Table:   "public.orders",
		Code:    "cancelled-by-caller",
		Detail:  "the run stopped when its context ended (context canceled); rerun the same statement to resume it",
	}
	assert.Same(t, runErr, printedVerdictError(v, runErr))
}

// The detail is built from the step's error, and the layer above it joins
// that error with context.Canceled. The detail states every error the layer
// joins that is not a bare sentinel, so the error line points at the verdict.
func TestPrintedVerdictErrorPointsADetailThatHoldsTheStepErrorAJoinedLayerWraps(t *testing.T) {
	stepErr := fmt.Errorf("lock session lost: %w", errors.New("connection reset"))
	runErr := fmt.Errorf("copy chunk [1, 2000] of public.orders: %w: %w", stepErr, context.Canceled)
	v := verdict.Verdict{
		Outcome: verdict.OutcomeFailed,
		Table:   "public.orders",
		Code:    "execution-failed",
		Detail:  "the copy-and-swap run stopped: " + stepErr.Error() + "; rerun the same statement to resume it",
	}
	_, ok := errors.AsType[*printedFailureError](printedVerdictError(v, runErr))
	assert.True(t, ok, "the detail holds the step's own error, which the layer wraps")
}

// errors.Join(stepErr, closeErr) where the detail states the step's error
// but not the close error: pointing at the verdict would drop the close
// error from stderr, so the error line keeps the full error.
func TestPrintedVerdictErrorKeepsAJoinedCloseErrorTheDetailDoesNotState(t *testing.T) {
	stepErr := errors.New("lock session lost")
	runErr := fmt.Errorf("copy chunk [1, 2000] of public.orders: %w",
		errors.Join(stepErr, errors.New("close copy connection: broken pipe")))
	v := verdict.Verdict{
		Outcome: verdict.OutcomeFailed,
		Table:   "public.orders",
		Code:    "execution-failed",
		Detail:  "the copy-and-swap run stopped: " + stepErr.Error() + "; rerun the same statement to resume it",
	}
	assert.Same(t, runErr, printedVerdictError(v, runErr))
}

// A desired-state run stops at its failed statement, so the last of the
// printed verdicts is the slot lag stop's, and the error line points at
// it. The statement before it executed; pointing at that one would leave
// the library's account as the error line.
func TestFinishDesiredPointsASlotLagStopAtItsVerdict(t *testing.T) {
	lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetained,
		Retained: 3 << 20, Unconfirmed: 1 << 20, Ceiling: 1 << 20}
	runErr := fmt.Errorf("planned statement 2: run public.c200: %w", lag)
	result := migrate.DesiredResult{
		Outcome: verdict.OutcomeFailed,
		Detail:  "stopped at statement 2",
		Verdicts: []verdict.Verdict{
			{Outcome: verdict.OutcomeExecuted, Table: "public.c200",
				Statement: "CREATE INDEX CONCURRENTLY c200_v ON public.c200 (v)"},
			{Outcome: verdict.OutcomeFailed, Code: string(executor.CodeSlotLagExceeded), Table: "public.c200",
				Statement: "ALTER TABLE public.c200 ALTER COLUMN v TYPE bigint"},
		},
	}
	cmd := &MigrateCmd{JSON: true}
	var out strings.Builder

	err := cmd.finishDesired(&out, result, runErr)

	assert.Equal(t, "the schema change on public.c200 failed (slot-lag-exceeded); the verdict on stdout says what happened and what to do next", err.Error())
	got, ok := errors.AsType[*decode.SlotLagExceededError](err)
	assert.True(t, ok)
	assert.Same(t, lag, got)
}

// A desired-state run that stopped before its statement reached a verdict
// prints a detail that names only how far the plan got, so the error line
// keeps the error.
func TestPrintedDesiredErrorKeepsAStopBeforeAVerdict(t *testing.T) {
	runErr := fmt.Errorf("verify public.orders is absent: %w", context.DeadlineExceeded)
	result := migrate.DesiredResult{
		Plan:    plan.Report{Schema: "public", Table: "orders"},
		Outcome: verdict.OutcomeFailed,
		Detail:  "stopped before planned statement 1 of 1 reached a verdict; nothing was executed",
	}
	assert.Same(t, runErr, printedDesiredError(result, runErr))
}

// A refusal is told by its verdict alone: it exits 2 and the entry point
// prints no error line, so the detail appears once. The gate refuses
// before connecting, so the URL is never dialed.
func TestRefusedVerdictIsToldOnceWithNoErrorLine(t *testing.T) {
	cmd := newMigrateCmd("postgres://nobody@localhost:1/nope", "REINDEX TABLE t")
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)

	stderr, code := entryPointStderr(err)
	assert.Equal(t, verdict.ExitCodeRefused, code)
	assert.Empty(t, stderr)
	assert.Contains(t, out.String(), "refused (index-statement)")
	_, detail, found := strings.Cut(out.String(), "detail:")
	require.True(t, found, "the verdict has a detail: %q", out.String())
	lead, _, _ := strings.Cut(strings.TrimSpace(detail), "\n")
	assert.Equal(t, 1, strings.Count(out.String()+stderr, lead))
}

// A connection failure prints no verdict, so its error line is the whole
// account: exit 1, nothing on stdout, and the full error on stderr.
func TestConnectionFailureKeepsItsFullErrorLine(t *testing.T) {
	cmd := newMigrateCmd("postgres://nobody@127.0.0.1:1/nope?connect_timeout=5", "ALTER TABLE t ADD COLUMN x int")
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	require.Error(t, err)
	assert.Empty(t, out.String())
	_, printed := errors.AsType[*printedFailureError](err)
	assert.False(t, printed, "no verdict to point at")

	stderr, code := entryPointStderr(err)
	assert.Equal(t, exitFailed, code)
	assert.Equal(t, "pg-sprite: error: "+err.Error()+"\n", stderr)
	assert.Contains(t, stderr, "127.0.0.1")
}
