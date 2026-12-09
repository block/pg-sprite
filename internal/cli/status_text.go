package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/decode"
)

// nothingToShowLine is the whole report when there is no session and no
// unfinished row. A pgsprite_ slot no row names still keeps WAL and is not
// a run, so the line points at the command that lists such slots.
const nothingToShowLine = "no pg-sprite sessions or stopped runs; pg-sprite reap --dry-run lists any pgsprite_ slot no checkpoint row names\n"

// renderStatus is the human-readable status report: the live sessions,
// then every run with a checkpoint row in a non-terminal phase, each
// stopped one ending with the two ways past it.
func renderStatus(r statusReport) string {
	var b strings.Builder
	unread := checkpointTableNote(r.CheckpointTable)
	if len(r.Sessions) == 0 && len(r.StoppedRuns) == 0 && unread == "" {
		b.WriteString(nothingToShowLine)
		return b.String()
	}
	writeSessions(&b, r.Sessions)
	if unread != "" {
		fmt.Fprintf(&b, "copy-and-swap runs: unknown: %s\n", unread)
		return b.String()
	}
	if len(r.StoppedRuns) == 0 {
		b.WriteString("no copy-and-swap runs with a checkpoint row\n")
		return b.String()
	}
	fmt.Fprintf(&b, "copy-and-swap runs with a checkpoint row: %d\n", len(r.StoppedRuns))
	for _, run := range r.StoppedRuns {
		writeStatusRun(&b, run)
	}
	return b.String()
}

// checkpointTableNote says why the runs could not be read, "" when they
// were or when there is no table to read them from.
func checkpointTableNote(state checkpointTableState) string {
	switch state {
	case checkpointTablePermissionDenied:
		return fmt.Sprintf("this role may not read %s.%s; ask for SELECT on it, or run status as the role that runs schema changes",
			checkpoint.SchemaName, checkpoint.TableName)
	case checkpointTableOlderEngine:
		return fmt.Sprintf("%s.%s was created by an older pg-sprite; run status with that version, or let a schema change of this version upgrade it",
			checkpoint.SchemaName, checkpoint.TableName)
	case checkpointTableStandby:
		return "this server is a standby, and whether a run is going and what its slot holds are known only on the primary; run status against the primary"
	default:
		return ""
	}
}

// writeSessions writes the live session listing, or says there is none.
func writeSessions(b *strings.Builder, sessions []session) {
	if len(sessions) == 0 {
		b.WriteString("no active pg-sprite sessions\n")
		return
	}
	b.WriteString("active pg-sprite sessions:\n")
	for _, s := range sessions {
		fmt.Fprintf(b, "  pid=%d state=%s wait=%s running_for=%s query=%q\n",
			s.PID, s.State, s.WaitEvent, s.RunningFor, s.Query)
	}
}

// writeStatusRun writes one run: its state and phase, its statement, what
// it holds, and, for a stopped run, how to resume or abandon it.
func writeStatusRun(b *strings.Builder, run statusRun) {
	saved := run.UpdatedAt.Format(time.RFC3339)
	if run.Running {
		fmt.Fprintf(b, "  %s: running (pid %d) in phase %s, last saved %s\n", run.Table, run.RunningPID, run.Phase, saved)
	} else {
		fmt.Fprintf(b, "  %s: stopped in phase %s, last saved %s\n", run.Table, run.Phase, saved)
	}
	if run.Statement != "" {
		fmt.Fprintf(b, "    statement: %s\n", run.Statement)
	}
	if run.Slot != nil {
		fmt.Fprintf(b, "    replication slot %s: %s\n", run.Slot.Name, slotSummary(*run.Slot))
	}
	writeFenceLine(b, run)
	if !run.stopped() {
		return
	}
	switch run.mode {
	case checkpoint.ModeNeither:
		fmt.Fprintf(b, "    next: no resume continues this run, since its row is not one a run that blocks or streams writes leaves; abandon the change with: pg-sprite discard %s\n", run.Table)
		return
	case checkpoint.ModeBlockedWrites:
		fmt.Fprintf(b, "    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes %s to resume%s, or abandon the change with: pg-sprite discard %s\n",
			run.Table, refenceNote(run), run.Table)
	case checkpoint.ModeStreamedWrites:
		fmt.Fprintf(b, "    next: re-run the same pg-sprite migrate --copy-and-swap command to resume, or abandon the change with: pg-sprite discard %s\n", run.Table)
	}
	if run.Phase == checkpoint.PhaseCutover.String() {
		b.WriteString("    (discard is refused once the swap has committed; the same migrate command then finishes the change)\n")
	}
}

// refenceNote is what a resume of a run that blocked writes does to a
// table its fence no longer guards: before the cutover the resume installs
// the fence again, enabled, and the table takes no write until the run
// finishes. It is empty when the fence stands or could not be read, and in
// the cutover phase, where a committed swap left the fence on the retained
// source.
func refenceNote(run statusRun) string {
	if run.WriteFenceStanding == nil || *run.WriteFenceStanding || run.Phase == checkpoint.PhaseCutover.String() {
		return ""
	}
	return " (the resume installs the write fence again, refusing every write to " + run.Table + " until it finishes)"
}

// writeFenceLine writes what the run's write fence does to the table's
// writes: refuses them while it stands, or lets them through when the
// trigger is on the table but disabled, enabled for replica sessions
// only, or not of the fence's shape. For a cutover row, a fence that
// stands with no fence trigger on the table stands on the retained source
// the committed swap carried it to; before the cutover the standing fence
// can only be the table's own. A fence the role could not read is unknown,
// never absent. A run with no fence writes nothing.
func writeFenceLine(b *strings.Builder, run statusRun) {
	switch {
	case run.WriteFenceStandingUnknown != nil:
		writeUnknownFenceLine(b, run, *run.WriteFenceStandingUnknown)
	case run.standing() && !run.WriteFence && run.Phase == checkpoint.PhaseCutover.String():
		b.WriteString("    write fence: installed on the retained source the swap left, and refusing writes to it until the run finishes\n")
	case run.standing():
		fmt.Fprintf(b, "    write fence: installed and refusing writes; every write to %s is refused until the run finishes or is discarded\n", run.Table)
	case run.WriteFence:
		fmt.Fprintf(b, "    write fence: installed but not refusing writes (disabled, enabled for replica sessions only, or not of the fence's shape); %s takes writes meanwhile\n", run.Table)
	default:
		// No fence on the table: a live run, or a fence already gone.
	}
}

// writeUnknownFenceLine writes the fence line of a run whose fence the
// role could not read, with why and how to read it.
func writeUnknownFenceLine(b *strings.Builder, run statusRun, reason writeFenceUnknownReason) {
	switch reason {
	case writeFenceUnknownPermissionDenied:
		fmt.Fprintf(b, "    write fence: unknown (permission denied on schema %s); ask for USAGE on it, or run status as the role that runs schema changes\n", run.schema)
	default:
		fmt.Fprintf(b, "    write fence: unknown (%s)\n", reason)
	}
}

// slotSummary is one slot's line after its name.
func slotSummary(slot statusSlot) string {
	if !slot.Exists {
		return "gone; a resume creates a new slot and reconciles the copy against the source"
	}
	holder := "inactive"
	if slot.Active {
		holder = "active"
	}
	if slot.WALStatus == string(decode.WALStatusLost) {
		return fmt.Sprintf("%s, wal_status lost; the server removed WAL it needs, so a resume creates a new slot and reconciles the copy against the source", holder)
	}
	retained := "retained WAL unknown (the slot has no restart position)"
	if slot.RetainedBytes != nil {
		retained = "retaining " + formatBytes(uint64(max(*slot.RetainedBytes, 0))) + " of WAL"
	}
	return fmt.Sprintf("%s, wal_status %s, %s", holder, slot.WALStatus, retained)
}
