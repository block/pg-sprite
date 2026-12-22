package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// discardFormatVersion identifies the discard report's JSON shape. It is
// bumped whenever a field is added, removed, or changes meaning; a consumer
// must reject a version it does not know.
const discardFormatVersion = 2

// discardTimeout bounds one discard. Dropping a stopped live run's slot
// waits for any server process still holding it, such as the walsender of
// a run whose host died, which the server ends once wal_sender_timeout
// passes, or, where that is zero, only once the connection is found dead;
// the bound leaves room for that wait at the server's default and
// keeps a slot held for longer from holding the command forever.
const discardTimeout = 5 * time.Minute

// discardOutcome is how one discard ended.
type discardOutcome string

const (
	// discardOutcomeDiscarded: the stopped run's leftovers were dropped.
	discardOutcomeDiscarded discardOutcome = "discarded"
	// discardOutcomeNothing: the table has no stopped run and no leftover
	// under its names; nothing was dropped and the command exits 0.
	discardOutcomeNothing discardOutcome = "nothing-to-discard"
	// discardOutcomeRefused: the discard was refused before it dropped
	// anything; the command exits 2.
	discardOutcomeRefused discardOutcome = "refused"
	// discardOutcomeStopped: the discard failed after it dropped part of
	// what the run left; the command exits 1, and a second discard picks
	// up what is left.
	discardOutcomeStopped discardOutcome = "stopped"
)

// Refusal causes the discard report names that are not the engine's own
// shadow refusal causes, which it reports as they are.
const (
	// discardCauseTableLockHeld: a run in progress, or another discard,
	// holds the table's lock. It is the token migrate's verdict carries for
	// the same refusal.
	discardCauseTableLockHeld = string(executor.CodeTableLockHeld)
	// discardCauseSlotActive: a process holds the replication slot of the
	// table's derived name that no checkpoint row records.
	discardCauseSlotActive = "slot-active"
	// discardCauseTableLockUnconfirmed: the table lock session runs as a
	// role that cannot read when its own session started, so the lock was
	// never taken. It is the token migrate's verdict carries for the same
	// refusal.
	discardCauseTableLockUnconfirmed = string(executor.CodeTableLockUnconfirmed)
	// discardCauseRelationExists: the name the discard took for a table
	// since dropped is borne by a relation, one that is not a table or a
	// table made after the name was read.
	discardCauseRelationExists = "relation-exists"
	// discardCauseLockBudget: a drop waited out --lock-timeout, the shadow
	// drop for a session reading the shadow, or the fence removal for a
	// reader or writer of the table. It is the code migrate's verdict
	// carries for a lock wait that ran out.
	discardCauseLockBudget = string(executor.CodeBudgetLockExceeded)
)

// errDiscardTableAmbiguous reports a SCHEMA.TABLE name that names a table
// at more than one of its dots.
var errDiscardTableAmbiguous = errors.New("the name names more than one table, splitting at different dots")

// discardReport is the discard command's output. Every name field is empty,
// and write_fence false, for a leftover the discard did not drop.
type discardReport struct {
	FormatVersion int            `json:"format_version"`
	Table         string         `json:"table"`
	Outcome       discardOutcome `json:"outcome"`
	// Cause is the typed refusal cause of a refused or stopped discard,
	// empty otherwise and for a stop that was not a refusal.
	Cause string `json:"cause"`
	// Detail is the error behind a refused or stopped discard, or the
	// table lock's release error after a discard that completed.
	Detail string `json:"detail"`
	// RowPhase is the phase of the checkpoint row deleted.
	RowPhase string `json:"row_phase"`
	// Shadow is the shadow table dropped, in the table's schema.
	Shadow      string `json:"shadow"`
	Slot        string `json:"slot"`
	Publication string `json:"publication"`
	WriteFence  bool   `json:"write_fence"`
	// PublicationLeft names the publication a stopped discard left after
	// no replication slot of its name remained: the slot is gone, whether
	// this discard dropped it or it was gone already, and the publication
	// was not dropped.
	PublicationLeft string `json:"publication_left"`
	// PublicationRefused names the publication a refused discard would not
	// drop (cause resume-publication-foreign), for the operator to drop by
	// hand before discarding again.
	PublicationRefused string `json:"publication_refused"`
	// SourceReplaced reports that the run's source had been dropped and a
	// table made under its name: the discard took the publication the
	// source's drop emptied with the slot, and the shadow it dropped may
	// have held the only copy of the old table's rows.
	SourceReplaced bool `json:"source_replaced"`

	// schema is the table's schema, for the text's shadow name.
	schema string
}

// newDiscardReport fills the report's leftovers from what the discard
// dropped.
func newDiscardReport(table string, outcome discardOutcome, discarded schemachange.Discarded) discardReport {
	report := discardReport{
		FormatVersion:  discardFormatVersion,
		Table:          table,
		Outcome:        outcome,
		Shadow:         discarded.Shadow,
		Slot:           discarded.Slot,
		Publication:    discarded.Publication,
		WriteFence:     discarded.WriteFence,
		SourceReplaced: discarded.SourceReplaced,
		schema:         discarded.Schema,
	}
	if discarded.RowPhase != 0 {
		report.RowPhase = discarded.RowPhase.String()
	}
	return report
}

// run discards the stopped copy-and-swap run on the named table through
// schemachange.Runner.DiscardByName, which proves the table's shape when
// it stands and its absence when it is gone, and discards under that
// proof. A refusal before anything was dropped prints a refused report
// and returns verdict.ErrRefused; a discard that fails after dropping
// part of what the run left prints a stopped report, whose detail is the
// error, and returns the error behind a line that points at the report.
// A failure before any drop that is not a refusal, such as a connection
// failure, prints nothing.
func (c *DiscardCmd) run(ctx context.Context, out io.Writer) error {
	if !strings.Contains(c.Table, ".") {
		return fmt.Errorf("discard needs the table as SCHEMA.TABLE, as --restart names it; got %q", c.Table)
	}
	cfg := c.Config()
	pool, err := dbconn.NewPool(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return err
	}
	schema, table, exists, err := resolveDiscardTarget(ctx, pool, store, c.Table)
	if err != nil {
		return err
	}
	var database string
	if err := pool.QueryRow(ctx, `SELECT pg_catalog.current_database()::pg_catalog.text`).Scan(&database); err != nil {
		return fmt.Errorf("read the database of %s: %w", c.Table, err)
	}
	runner, err := schemachange.NewRunner(cfg, store, c.runOptions())
	if err != nil {
		return err
	}
	c.audit().Warn("discard requested; whatever a stopped copy-and-swap run on the table left will be dropped and its change not run",
		"schema", schema, "table", table, "table_exists", exists)
	discardCtx, cancel := context.WithTimeout(ctx, discardTimeout)
	defer cancel()
	discarded, err := runner.DiscardByName(discardCtx, pool, schema, table)
	if err == nil {
		return c.finish(out, newDiscardReport(c.Table, completedOutcome(discarded), discarded), nil)
	}
	outcome, cause := discardFailure(err, discarded)
	switch outcome {
	case discardOutcomeDiscarded, discardOutcomeNothing:
		// The discard completed and only the table lock's release failed;
		// the lock is free once the server sees its session gone.
		report := newDiscardReport(c.Table, outcome, discarded)
		report.Detail = err.Error()
		return c.finish(out, report, nil)
	case discardOutcomeRefused:
		report := newDiscardReport(c.Table, outcome, discarded)
		report.Cause, report.Detail = cause, err.Error()
		report.PublicationRefused = refusedPublication(err)
		return c.finish(out, report, verdict.ErrRefused)
	case discardOutcomeStopped:
		report := newDiscardReport(c.Table, outcome, discarded)
		report.Cause, report.Detail = cause, err.Error()
		if errors.Is(err, decode.ErrSlotDroppedPublicationLeft) {
			report.PublicationLeft = preflight.CopySwapDecodingName(database, schema, table)
		}
		stopped := fmt.Errorf("discard %s: %w", c.Table, err)
		if writeErr := c.write(out, report); writeErr != nil {
			return errors.Join(stopped, writeErr)
		}
		// The report's detail is the error, so the error line points at
		// the report instead of printing it again.
		return &printedFailureError{
			subject: "the discard of " + c.Table,
			outcome: withCode(string(outcome), cause),
			printed: "report",
			err:     stopped,
		}
	default:
		return fmt.Errorf("discard %s: %w", c.Table, err)
	}
}

// runOptions is the Runner's policy for the discard: --lock-timeout is the
// lock_timeout of every step that locks the table or its shadow — the
// shadow drop and the write fence removal, each taking ACCESS EXCLUSIVE,
// and the shadow drop of a run whose table is gone —
// as it is for a copy-and-swap run, rather than each step's own default,
// and the longest the fence removal first waits outside the lock queue.
// The checkpoint row's delete and the publication drop run on the pool,
// whose sessions take the same lock_timeout from the flag.
func (c *DiscardCmd) runOptions() schemachange.RunOptions {
	return schemachange.RunOptions{Shadow: schemachange.Options{LockTimeout: c.LockTimeout}}
}

// discardFailure sorts a discard that returned err after dropping
// discarded into the outcome its report states, with the refusal cause
// err carries: refused when a refusal came before anything was dropped,
// stopped when something is gone, and no outcome, which prints no report,
// for a failure before anything was dropped that is not a refusal. A
// publication left after its slot is a stop even when the call names
// nothing it dropped, since the slot of its name is gone. A discard that
// completed before its table lock's release failed is sorted as it would
// be with no error, since nothing it found is left.
func discardFailure(err error, discarded schemachange.Discarded) (discardOutcome, string) {
	if errors.Is(err, schemachange.ErrLockReleaseFailed) {
		return completedOutcome(discarded), ""
	}
	cause, refused := discardRefusal(err)
	if errors.Is(err, decode.ErrSlotDroppedPublicationLeft) {
		return discardOutcomeStopped, cause
	}
	if !discarded.Nothing() {
		return discardOutcomeStopped, cause
	}
	if refused {
		return discardOutcomeRefused, cause
	}
	return "", ""
}

// refusedPublication is the publication err names as one the discard would
// not drop, or "" when err names none.
func refusedPublication(err error) string {
	foreign, ok := errors.AsType[*decode.ForeignStateError](err)
	if !ok || foreign.Object != decode.ForeignObjectPublication {
		return ""
	}
	return foreign.Name
}

// completedOutcome is the outcome of a discard that completed: discarded
// when it dropped something, nothing-to-discard when it found nothing.
func completedOutcome(discarded schemachange.Discarded) discardOutcome {
	if discarded.Nothing() {
		return discardOutcomeNothing
	}
	return discardOutcomeDiscarded
}

// finish prints the report and returns result, or the write's error
// alongside it.
func (c *DiscardCmd) finish(out io.Writer, report discardReport, result error) error {
	if err := c.write(out, report); err != nil {
		return errors.Join(result, err)
	}
	return result
}

// resolveDiscardTable finds the table named in the engine's flat
// SCHEMA.TABLE spelling, the one --restart compares against: the schema
// and table names joined by a dot, with no quoting. A name may itself hold
// a dot, so every dot is tried as the split, and exactly one split must
// name a table.
func resolveDiscardTable(ctx context.Context, pool *pgxpool.Pool, flat string) (schema, table string, err error) {
	var found [][2]string
	for i := range len(flat) {
		if flat[i] != '.' {
			continue
		}
		s, t := flat[:i], flat[i+1:]
		exists, err := schemachange.TableStands(ctx, pool, s, t)
		if err != nil {
			return "", "", err
		}
		if exists {
			found = append(found, [2]string{s, t})
		}
	}
	switch len(found) {
	case 0:
		return "", "", fmt.Errorf("%w: no table is named %s; name it as --restart does, the schema-qualified name with an unquoted name in lower case",
			preflight.ErrTableNotFound, flat)
	case 1:
		return found[0][0], found[0][1], nil
	default:
		return "", "", fmt.Errorf("%s: %w; nothing was discarded", flat, errDiscardTableAmbiguous)
	}
}

// discardRefusal sorts an error from the discard, its proof of the table
// included, into the refusal cause it stands for. A shadow refusal
// carries its own cause; a lock another session holds, a lock session
// that cannot read its own start, a held unrecorded slot, a slot the role
// may not drop, a missing privilege (an owner that cannot reach the
// shadow it would drop among them), a relation under the name of a
// table since dropped, and a drop that waited out its lock timeout are
// refusals of their own, and a table shape the copy-and-swap route does
// not take carries the preflight's cause.
// Anything else is not a refusal.
func discardRefusal(err error) (string, bool) {
	if cause := schemachange.RefusalCauseOf(err); cause != "" {
		return string(cause), true
	}
	if _, ok := errors.AsType[*dbconn.TableLockHeldError](err); ok {
		return discardCauseTableLockHeld, true
	}
	if errors.Is(err, dbconn.ErrSessionStartHidden) {
		return discardCauseTableLockUnconfirmed, true
	}
	if errors.Is(err, decode.ErrSlotActive) {
		return discardCauseSlotActive, true
	}
	if errors.Is(err, preflight.ErrCopySwapProofMismatch) {
		return string(verdict.ReasonInsufficientPrivileges), true
	}
	if _, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return string(verdict.ReasonInsufficientPrivileges), true
	}
	if errors.Is(err, preflight.ErrRelationExists) {
		return discardCauseRelationExists, true
	}
	if cause := preflight.CopySwapRefusalCauseOf(err); cause != "" {
		return string(cause), true
	}
	if executor.OutcomeCode(err) == executor.CodeBudgetLockExceeded {
		return discardCauseLockBudget, true
	}
	return "", false
}

// write prints the report as JSON or as text.
func (c *DiscardCmd) write(out io.Writer, report discardReport) error {
	if c.JSON {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("encode discard report: %w", err)
		}
		if _, err := fmt.Fprintln(out, string(b)); err != nil {
			return fmt.Errorf("write discard report: %w", err)
		}
		return nil
	}
	if _, err := io.WriteString(out, renderDiscard(report)); err != nil {
		return fmt.Errorf("write discard report: %w", err)
	}
	return nil
}

// renderDiscard is the human-readable discard report: the outcome, then
// one line for each leftover dropped, in the order the discard drops them.
func renderDiscard(report discardReport) string {
	var b strings.Builder
	switch report.Outcome {
	case discardOutcomeDiscarded:
		fmt.Fprintf(&b, "discarded the stopped copy-and-swap run on %s; its change was not run\n", report.Table)
	case discardOutcomeNothing:
		fmt.Fprintf(&b, "nothing to discard on %s: no checkpoint row, shadow table, write fence, or replication slot of a copy-and-swap run\n", report.Table)
		writeReleaseFailure(&b, report)
		return b.String()
	case discardOutcomeRefused:
		fmt.Fprintf(&b, "refused to discard the run on %s (%s): %s\nnothing was dropped\n", report.Table, report.Cause, report.Detail)
		return b.String()
	case discardOutcomeStopped:
		fmt.Fprintf(&b, "the discard on %s stopped partway: %s\n", report.Table, report.Detail)
	}
	writeDiscarded(&b, report)
	if report.Outcome == discardOutcomeDiscarded {
		writeReleaseFailure(&b, report)
	}
	if report.Outcome == discardOutcomeStopped {
		fmt.Fprintf(&b, "run discard %s again to drop what is left\n", report.Table)
	}
	if report.PublicationLeft != "" {
		fmt.Fprintf(&b, "a publication %s that discard leaves again is not of the engine's shape: drop it by hand once nothing uses it\n", report.PublicationLeft)
	}
	return b.String()
}

// writeReleaseFailure writes the table lock's release error a completed
// discard's report carries, if any: the discard is done, and the lock is
// free once the server sees its session gone.
func writeReleaseFailure(b *strings.Builder, report discardReport) {
	if report.Detail != "" {
		fmt.Fprintf(b, "the discard is complete, but releasing the table lock failed: %s\nthe lock is freed when the server ends its session; nothing needs to be discarded again\n", report.Detail)
	}
}

// writeDiscarded writes one line for each leftover the report names, after
// a line saying the run's source had been replaced when it had.
func writeDiscarded(b *strings.Builder, report discardReport) {
	if report.SourceReplaced {
		fmt.Fprintf(b, "  the run's source had been replaced: %s was dropped and made again after the run stopped\n", report.Table)
	}
	if report.Shadow != "" {
		fmt.Fprintf(b, "  dropped shadow table %s.%s\n", report.schema, report.Shadow)
	}
	if report.WriteFence {
		fmt.Fprintf(b, "  took the write fence off %s: writes to it succeed again\n", report.Table)
	}
	if report.Slot != "" {
		fmt.Fprintf(b, "  dropped replication slot %s\n", report.Slot)
	}
	if report.Publication != "" {
		fmt.Fprintf(b, "  dropped publication %s\n", report.Publication)
	}
	if report.RowPhase != "" {
		fmt.Fprintf(b, "  deleted the checkpoint row (phase %s)\n", report.RowPhase)
	}
	if report.PublicationLeft != "" {
		fmt.Fprintf(b, "  no replication slot %s remains; its publication was left in place\n", report.PublicationLeft)
	}
}
