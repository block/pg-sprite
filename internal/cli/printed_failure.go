package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// printedFailureError is the error a command returns once it has printed
// a failed verdict, or a stopped report, that already states the failure.
// The printed account gives the operator what happened and what to do
// next, so the entry point's error line names the table and the outcome
// and points at it instead of printing the same account a second time. It
// wraps the run's error, so errors.Is and errors.As still reach the
// library's typed errors and the exit code is the one the run's error maps
// to.
type printedFailureError struct {
	// subject is what failed, naming its table: "the schema change on
	// public.orders".
	subject string
	// outcome is the printed outcome with its code: "failed (data-fault)".
	outcome string
	// printed names what stdout holds: "verdict" or "report".
	printed string
	err     error
}

func (e *printedFailureError) Error() string {
	return fmt.Sprintf("%s %s; the %s on stdout says what happened and what to do next", e.subject, e.outcome, e.printed)
}

func (e *printedFailureError) Unwrap() error { return e.err }

// printedVerdictError is the error a migrate run returns after printing
// v for runErr: when v is a failed verdict that states runErr, an error
// line that points at the verdict; otherwise runErr as it is, so a cause
// the verdict leaves out still reaches stderr.
func printedVerdictError(v verdict.Verdict, runErr error) error {
	if v.Outcome != verdict.OutcomeFailed || !verdictStatesError(v, runErr) {
		return runErr
	}
	return &printedFailureError{
		subject: schemaChangeOn(v.Table),
		outcome: withCode("failed", v.Code),
		printed: "verdict",
		err:     runErr,
	}
}

// printedDesiredError is the error a desired-state run returns after
// printing result for runErr. A run stops at its failed statement, so a
// failed statement's verdict, when there is one, is the last, and it
// decides the error line. A run whose statements all committed but whose
// convergence is unproven states the error in the result's own detail. A
// result that is not failed, such as a refusal, keeps runErr as it is: its
// printed account is the refusal, not the run's error.
func printedDesiredError(result migrate.DesiredResult, runErr error) error {
	if n := len(result.Verdicts); n > 0 && result.Verdicts[n-1].Outcome == verdict.OutcomeFailed {
		return printedVerdictError(result.Verdicts[n-1], runErr)
	}
	if result.Outcome != verdict.OutcomeFailed || !detailStatesError(result.Detail, runErr) {
		return runErr
	}
	// The closing line prints the outcome and the detail, not the
	// convergence status, so the error line names only what it printed.
	return &printedFailureError{
		subject: schemaChangeOn(qualifiedPlanTable(result)),
		outcome: string(verdict.OutcomeFailed),
		printed: "verdict",
		err:     runErr,
	}
}

// verdictStatesError reports whether the failed verdict v already states
// err. A slot-lag stop's detail is built from the slot's reading rather
// than from the error's text, and says everything the error does, so a
// verdict with its code or its slot_lag figures states it; any other
// verdict states err when its detail holds the text of err or of an error
// err wraps.
func verdictStatesError(v verdict.Verdict, err error) bool {
	if v.SlotLag != nil || v.Code == string(executor.CodeSlotLagExceeded) {
		return true
	}
	return detailStatesError(v.Detail, err)
}

// detailStatesError reports whether detail holds the text of err or of an
// error err wraps. The verdict is built from the error a step returned,
// and the callers above that step wrap it only with context the printed
// verdict carries already, such as the table or the statement's place in
// the plan, so a detail that holds the step's error states the failure. A
// bare sentinel such as context.Canceled or io.EOF is no such error: its
// few words can stand in a detail's prose that names some other cause, so
// a layer that is one never counts, and the error line keeps the full
// error unless a layer with its own text matches. A layer that joins
// several errors, through errors.Join or more than one %w, is stated when
// its own text is, or when the detail states every error it joins that is
// not a bare sentinel (detailStatesEveryError).
func detailStatesError(detail string, err error) bool {
	if err == nil {
		return false
	}
	if !isBareSentinel(err) {
		if text := err.Error(); text != "" && strings.Contains(detail, text) {
			return true
		}
	}
	// The switch asks how this one layer wraps, which errors.As cannot:
	// errors.As would answer for the first layer down the chain that wraps.
	var layer any = err
	switch layer := layer.(type) {
	case interface{ Unwrap() []error }:
		return detailStatesEveryError(detail, layer.Unwrap())
	case interface{ Unwrap() error }:
		return detailStatesError(detail, layer.Unwrap())
	}
	return false
}

// detailStatesEveryError reports whether detail states each of errs that is
// not a bare sentinel, and at least one is. A detail that states the step's
// error but not a close error joined beside it leaves the close error to
// the full error line, rather than dropping it from stderr.
func detailStatesEveryError(detail string, errs []error) bool {
	stated := false
	for _, e := range errs {
		if e == nil || isBareSentinel(e) {
			continue
		}
		if !detailStatesError(detail, e) {
			return false
		}
		stated = true
	}
	return stated
}

// isBareSentinel reports whether the layer e says no more than one of the
// standard library's sentinel errors, whose text says what ended a read or
// a wait but not which step failed or why: its text is the sentinel's. That
// is the sentinel itself, a %w of it with no words around it, and an
// errors.Join of it and a nil error. A layer that joins a sentinel with an
// error of its own has text of its own and is not one.
func isBareSentinel(e error) bool {
	text := e.Error()
	return slices.ContainsFunc([]error{context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF},
		func(sentinel error) bool { return text == sentinel.Error() })
}

// schemaChangeOn names a schema change by its table, or without one when
// the verdict names none.
func schemaChangeOn(table string) string {
	if table == "" {
		return "the schema change"
	}
	return "the schema change on " + table
}

// withCode appends a non-empty code to the outcome in parentheses, as the
// verdict's headline spells it.
func withCode(outcome, code string) string {
	if code == "" {
		return outcome
	}
	return fmt.Sprintf("%s (%s)", outcome, code)
}

// qualifiedPlanTable is the desired-state plan's table, qualified by its
// schema when the plan names one, and empty for a plan with no table, such
// as an enum type's.
func qualifiedPlanTable(result migrate.DesiredResult) string {
	if result.Plan.Table == "" || result.Plan.Schema == "" {
		return result.Plan.Table
	}
	return result.Plan.Schema + "." + result.Plan.Table
}
