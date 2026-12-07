package migrate

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file is the CLI operator's account of a copy-and-swap run a refusal
// stopped, or refused to resume, with its checkpoint row standing: what
// the run leaves standing, and the two commands past it. The Runner names
// what stands on a *schemachange.StandingRunError beside its refusal, with
// its own remedy in the library's option names; the verdict detail names
// the CLI's commands instead, as copySwapStoppedRemedy's does, and a
// library host routes on the verdict's cause. The verdict's StandingRun
// carries the same leftovers typed, for a host that reads --json.

// standingRunField is the verdict's typed record of what a stopped run
// leaves, the same leftovers standing.Leftovers names in the detail. A hold
// of a kind this package does not know is a broken contract with the
// library, not a verdict.
func standingRunField(standing *schemachange.StandingRunError) (*verdict.StandingRun, error) {
	field := &verdict.StandingRun{
		Shadow: pgx.Identifier{standing.Schema, standing.Shadow}.Sanitize(),
		Phase:  standing.Phase.String(),
	}
	switch standing.Hold {
	case schemachange.HoldReplicationSlot:
		field.Hold = verdict.StandingHoldSlot
		field.Slot = standing.Slot
		if standing.Publication != "" {
			field.Publication = pgx.Identifier{standing.Publication}.Sanitize()
		}
	case schemachange.HoldWriteFence:
		field.Hold = verdict.StandingHoldWriteFence
	default:
		return nil, fmt.Errorf("%w: stopped run on %s.%s names a hold of unknown kind %q",
			executor.ErrInvariantViolation, standing.Schema, standing.Table, standing.Hold)
	}
	return field, nil
}

// sourceChangedDetail is the detail of a resume refused as
// resume-source-changed: the table was changed since the stopped run
// built its shadow, so the run cannot resume, and what it leaves stands
// until it is started over or discarded.
func sourceChangedDetail(standing *schemachange.StandingRunError) string {
	table := standing.Schema + "." + standing.Table
	return fmt.Sprintf("%s changed since this run built its shadow (for example a column or index added by hand); "+
		"the stopped run cannot resume, and it leaves %s; %s",
		table, standing.Leftovers(), standingRunRemedy(table))
}

// standingRefusalDetail is the detail of a refusal with cause that leaves
// a stopped run standing and has no account of its own here: a run the
// cutover gate stopped because the source or the shadow changed under it,
// a resume of a run whose shadow changed under it, a run or a resume over
// a catalog changed under its conversions, and a resume whose slot another
// backend holds. It is the refusal's own account, any failure joined beside
// it (a checkpoint save that also failed, say, which tells the reader the
// row may be behind what ran), what the run leaves, how the run goes on
// where acting on the cause lets it, and the two commands past it. A
// refusal that names nothing the run leaves, such as a row that is not
// this table's run, is rendered as it came.
func standingRefusalDetail(cause schemachange.RefusalCause, err error) string {
	standing, ok := errors.AsType[*schemachange.StandingRunError](err)
	if !ok {
		return err.Error()
	}
	refused, ok := errors.AsType[*schemachange.RefusalError](err)
	if !ok {
		return err.Error()
	}
	account := refused.Error()
	if others := besideRefusal(err, refused, standing); len(others) > 0 {
		account += "; the stop also met: " + strings.Join(others, "; ")
	}
	table := standing.Schema + "." + standing.Table
	return fmt.Sprintf("%s; the run stopped and leaves %s; %s%s", account, standing.Leftovers(), standingResume(cause), standingRunRemedy(table))
}

// besideRefusal is the text of every failure err carries other than the
// refusal and the standing error, such as a save error joined beside the
// refusal. A wrapper that holds either of the two is descended into, since
// its own words only frame them; any other branch is kept whole, with its
// context. It walks err's tree one node at a time, so it compares each node
// by identity and reads its own Unwrap, which errors.Is and errors.As would
// look through.
func besideRefusal(err error, refused *schemachange.RefusalError, standing *schemachange.StandingRunError) []string {
	node := any(err)
	if err == nil || node == any(refused) || node == any(standing) {
		return nil
	}
	if !errors.Is(err, refused) && !errors.Is(err, standing) {
		return []string{err.Error()}
	}
	switch wrapped := node.(type) {
	case interface{ Unwrap() []error }:
		var others []string
		for _, e := range wrapped.Unwrap() {
			others = append(others, besideRefusal(e, refused, standing)...)
		}
		return others
	case interface{ Unwrap() error }:
		return besideRefusal(wrapped.Unwrap(), refused, standing)
	default:
		return nil
	}
}

// standingResume is how a run stopped on cause goes on once the cause is
// acted on, ending where standingRunRemedy's ways past it begin; empty for
// a cause no action short of a restart gets past.
func standingResume(cause schemachange.RefusalCause) string {
	switch cause {
	case schemachange.CauseCopyConversionDrift:
		return "to resume, undo the change to the functions, operators, types, or collations the conversion expressions name and run the same pg-sprite migrate command again, or "
	case schemachange.CauseResumeSlotHeld:
		return "to resume, run the same pg-sprite migrate command again once the backend holding the slot lets it go, or "
	default:
		return ""
	}
}

// holdNote ends the detail of a refusal that leaves a run's checkpoint
// row, saying whether its write fence still stands on the source (fenced),
// as the catalog showed, or the table takes writes. A run stopped on a
// table or a shadow changed under it cannot resume, so what it leaves
// stands until it is started over or discarded; any other refusal's run
// can still be resumed once its cause is acted on.
func holdNote(cause schemachange.RefusalCause, fenced bool) string {
	hold := "the source stays fenced against writes"
	if !fenced {
		hold = "no write fence stands on the source, so the table takes writes"
	}
	switch cause {
	case schemachange.CauseResumeSourceChanged, schemachange.CauseSchemaDrift, schemachange.CauseFidelityDrift,
		schemachange.CauseResumeRowMismatch:
		return "; the checkpoint row remains and " + hold + " until the run is started over or discarded"
	default:
		return "; the checkpoint row remains and " + hold + " until the run is resumed or started over, as the cause says"
	}
}

// standingRunRemedy names the two ways past a stopped run on table that
// cannot go on: start it over, or abandon it without running the change.
func standingRunRemedy(table string) string {
	return fmt.Sprintf("start over by running the same pg-sprite migrate command with --restart %s, "+
		"or abandon the run without running the change with pg-sprite discard %s", table, table)
}
