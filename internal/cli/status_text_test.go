package cli

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// With no session and no unfinished row, the text says there is neither,
// whether or not the database has a checkpoint table.
func TestRenderStatusWithNothingToShow(t *testing.T) {
	for _, state := range []checkpointTableState{checkpointTablePresent, checkpointTableAbsent} {
		text := renderStatus(statusReport{Sessions: []session{}, CheckpointTable: state, StoppedRuns: []statusRun{}})
		assert.Equal(t, "no pg-sprite sessions or stopped runs; pg-sprite reap --dry-run lists any pgsprite_ slot no checkpoint row names\n", text, "checkpoint table %s", state)
	}
}

// A stopped live run prints its phase and last save, its statement, its
// slot with the WAL it retains, and the two ways past it; a running one
// prints its pid and no next step.
func TestRenderStatusStoppedAndRunningRuns(t *testing.T) {
	retained := int64(523 << 20)
	saved := time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC)
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{
			{
				Table:     "public.orders",
				Statement: "ALTER TABLE public.orders ALTER COLUMN qty TYPE bigint",
				Phase:     "copying",
				UpdatedAt: saved,
				mode:      checkpoint.ModeStreamedWrites,
				Slot: &statusSlot{
					Name:          "pgsprite_b32f988b",
					Exists:        true,
					WALStatus:     "reserved",
					RetainedBytes: &retained,
				},
			},
			{
				Table:      "public.ledger",
				Phase:      "catching_up",
				UpdatedAt:  saved,
				Running:    true,
				RunningPID: 4242,
				Slot:       &statusSlot{Name: "pgsprite_0badf00d"},
			},
		},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 2\n"+
		"  public.orders: stopped in phase copying, last saved 2026-11-28T10:15:02Z\n"+
		"    statement: ALTER TABLE public.orders ALTER COLUMN qty TYPE bigint\n"+
		"    replication slot pgsprite_b32f988b: inactive, wal_status reserved, retaining 523.0 MiB of WAL\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command to resume, or abandon the change with: pg-sprite discard public.orders\n"+
		"  public.ledger: running (pid 4242) in phase catching_up, last saved 2026-11-28T10:15:02Z\n"+
		"    replication slot pgsprite_0badf00d: gone; a resume creates a new slot and reconciles the copy against the source\n", text)
}

// A role that may not read the checkpoint table gets the sessions and a
// line saying the runs are unknown, never "no stopped runs".
func TestRenderStatusUnreadableCheckpointTable(t *testing.T) {
	text := renderStatus(statusReport{Sessions: []session{}, CheckpointTable: checkpointTablePermissionDenied, StoppedRuns: []statusRun{}})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs: unknown: this role may not read pgsprite.pgsprite_checkpoint; ask for SELECT on it, or run status as the role that runs schema changes\n", text)
}

// On a standby the runs are unknown, never "no stopped runs": the table
// lock and the slots that say whether a run is going are the primary's.
func TestRenderStatusOnAStandby(t *testing.T) {
	text := renderStatus(statusReport{Sessions: []session{}, CheckpointTable: checkpointTableStandby, StoppedRuns: []statusRun{}})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs: unknown: this server is a standby, and whether a run is going and what its slot holds are known only on the primary; run status against the primary\n", text)
}

// A stopped run in its cutover phase carries the caveat that discard is
// refused once the swap has committed, so the next step it prints is not
// read as two equal choices.
func TestRenderStatusCutoverRunCarriesTheDiscardCaveat(t *testing.T) {
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{{
			Table:     "public.orders",
			Phase:     "cutover",
			UpdatedAt: time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC),
			mode:      checkpoint.ModeStreamedWrites,
		}},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 1\n"+
		"  public.orders: stopped in phase cutover, last saved 2026-11-28T10:15:02Z\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command to resume, or abandon the change with: pg-sprite discard public.orders\n"+
		"    (discard is refused once the swap has committed; the same migrate command then finishes the change)\n", text)
}

// A stopped offline run's fence line says whether the fence refuses the
// table's writes: a standing fence refuses them, and a fence trigger that
// no longer fires, disabled by hand, lets them through. Either way the run
// blocked writes, so its resume carries --block-writes; where the fence
// refuses nothing, the line says the resume refuses the table's writes
// again.
func TestRenderStatusStandingAndNotStandingWriteFence(t *testing.T) {
	saved := time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC)
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{
			{Table: "public.ledger", Phase: "verifying", UpdatedAt: saved, WriteFence: true, WriteFenceStanding: new(false), mode: checkpoint.ModeBlockedWrites},
			{Table: "public.orders", Phase: "verifying", UpdatedAt: saved, WriteFence: true, WriteFenceStanding: new(true), mode: checkpoint.ModeBlockedWrites},
		},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 2\n"+
		"  public.ledger: stopped in phase verifying, last saved 2026-11-28T10:15:02Z\n"+
		"    write fence: installed but not refusing writes (disabled, enabled for replica sessions only, or not of the fence's shape); public.ledger takes writes meanwhile\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes public.ledger to resume (the resume installs the write fence again, refusing every write to public.ledger until it finishes), or abandon the change with: pg-sprite discard public.ledger\n"+
		"  public.orders: stopped in phase verifying, last saved 2026-11-28T10:15:02Z\n"+
		"    write fence: installed and refusing writes; every write to public.orders is refused until the run finishes or is discarded\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes public.orders to resume, or abandon the change with: pg-sprite discard public.orders\n", text)
}

// A cutover row whose swap committed carried its standing fence to the
// retained source, so the table itself carries none: the fence line says
// where the fence stands, and the resume still carries --block-writes.
func TestRenderStatusCutoverRunFencedOnTheRetainedSource(t *testing.T) {
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{{
			Table:              "public.orders",
			Phase:              "cutover",
			UpdatedAt:          time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC),
			WriteFenceStanding: new(true),
			mode:               checkpoint.ModeBlockedWrites,
		}},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 1\n"+
		"  public.orders: stopped in phase cutover, last saved 2026-11-28T10:15:02Z\n"+
		"    write fence: installed on the retained source the swap left, and refusing writes to it until the run finishes\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes public.orders to resume, or abandon the change with: pg-sprite discard public.orders\n"+
		"    (discard is refused once the swap has committed; the same migrate command then finishes the change)\n", text)
}

// Before the cutover no swap has carried the fence anywhere, so a fence
// that stands is the table's own even when the read of the trigger on the
// table came first and missed it, as a fence installed between the two
// reads leaves the run.
func TestRenderStatusRunningRunBeforeCutoverFencedOnTheTable(t *testing.T) {
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{{
			Table:              "public.orders",
			Phase:              "copying",
			UpdatedAt:          time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC),
			Running:            true,
			RunningPID:         4242,
			WriteFenceStanding: new(true),
		}},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 1\n"+
		"  public.orders: running (pid 4242) in phase copying, last saved 2026-11-28T10:15:02Z\n"+
		"    write fence: installed and refusing writes; every write to public.orders is refused until the run finishes or is discarded\n", text)
}

// A run whose schema the role may not enter has a fence status could not
// read: the line says it is unknown and why, never that there is none. The
// row records a run that blocked writes, so the resume still carries
// --block-writes.
func TestRenderStatusWriteFenceUnknownForASchemaTheRoleMayNotEnter(t *testing.T) {
	reason := writeFenceUnknownPermissionDenied
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{{
			Table:                     "billing.orders",
			Phase:                     "verifying",
			UpdatedAt:                 time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC),
			WriteFence:                true,
			WriteFenceStandingUnknown: &reason,
			mode:                      checkpoint.ModeBlockedWrites,
			schema:                    "billing",
		}},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 1\n"+
		"  billing.orders: stopped in phase verifying, last saved 2026-11-28T10:15:02Z\n"+
		"    write fence: unknown (permission denied on schema billing); ask for USAGE on it, or run status as the role that runs schema changes\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes billing.orders to resume, or abandon the change with: pg-sprite discard billing.orders\n", text)
}

// After a committed swap the table under the source's name carries no
// fence trigger, and the fence of a run that blocked writes stands on the
// retained copy. When that copy cannot be read the fence line says so, and
// the resume line still names --block-writes outright: the row, not the
// fence, records that the run blocked writes.
func TestRenderStatusResumeOfACutoverRowWhoseFenceIsUnknown(t *testing.T) {
	reason := writeFenceUnknownPermissionDenied
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{{
			Table:                     "billing.orders",
			Phase:                     "cutover",
			UpdatedAt:                 time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC),
			WriteFenceStandingUnknown: &reason,
			mode:                      checkpoint.ModeBlockedWrites,
			schema:                    "billing",
		}},
	})
	assert.Contains(t, text, "    write fence: unknown (permission denied on schema billing)")
	assert.Contains(t, text, "    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes billing.orders to resume, or abandon the change with: pg-sprite discard billing.orders\n")
}

// The resume line follows the mode the row records, as migrate does when
// it decides whether a resume may continue the run, not the fence trigger
// on the table: a run that blocked writes whose fence was dropped by hand
// still resumes only under --block-writes, which installs the fence again,
// and a live run's table that carries a trigger of the fence's name
// resumes without it.
func TestRenderStatusResumeFollowsTheRowsModeNotTheFence(t *testing.T) {
	saved := time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC)
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{
			{Table: "public.ledger", Phase: "verifying", UpdatedAt: saved, WriteFenceStanding: new(false), mode: checkpoint.ModeBlockedWrites},
			{Table: "public.orders", Phase: "copying", UpdatedAt: saved, WriteFence: true, WriteFenceStanding: new(false), mode: checkpoint.ModeStreamedWrites},
		},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 2\n"+
		"  public.ledger: stopped in phase verifying, last saved 2026-11-28T10:15:02Z\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes public.ledger to resume (the resume installs the write fence again, refusing every write to public.ledger until it finishes), or abandon the change with: pg-sprite discard public.ledger\n"+
		"  public.orders: stopped in phase copying, last saved 2026-11-28T10:15:02Z\n"+
		"    write fence: installed but not refusing writes (disabled, enabled for replica sessions only, or not of the fence's shape); public.orders takes writes meanwhile\n"+
		"    next: re-run the same pg-sprite migrate --copy-and-swap command to resume, or abandon the change with: pg-sprite discard public.orders\n", text)
}

// A lost slot has no restart position, so its retained WAL is unknown for
// that reason, and the line says a resume reconciles; a negative retained
// figure, which the server reports when the slot's restart position is
// ahead of the write position, prints as nothing retained.
func TestSlotSummaryLostSlotAndNegativeRetained(t *testing.T) {
	assert.Equal(t, "inactive, wal_status lost; the server removed WAL it needs, so a resume creates a new slot and reconciles the copy against the source",
		slotSummary(statusSlot{Name: "pgsprite_b32f988b", Exists: true, WALStatus: "lost"}))

	ahead := int64(-4096)
	assert.Equal(t, "active, wal_status reserved, retaining 0 B of WAL",
		slotSummary(statusSlot{Name: "pgsprite_b32f988b", Exists: true, Active: true, WALStatus: "reserved", RetainedBytes: &ahead}))
}

// A row neither kind of run leaves, such as one naming a slot and no
// publication, or one naming neither in a phase only a run that streams
// writes enters, is refused by every resume, so the next step names only
// the discard.
func TestRenderStatusRowNoRunWritesOffersOnlyTheDiscard(t *testing.T) {
	saved := time.Date(2026, 11, 28, 10, 15, 2, 0, time.UTC)
	text := renderStatus(statusReport{
		Sessions:        []session{},
		CheckpointTable: checkpointTablePresent,
		StoppedRuns: []statusRun{
			{Table: "public.orders", Phase: "catching_up", UpdatedAt: saved, mode: checkpoint.ModeNeither},
		},
	})
	assert.Equal(t, "no active pg-sprite sessions\n"+
		"copy-and-swap runs with a checkpoint row: 1\n"+
		"  public.orders: stopped in phase catching_up, last saved 2026-11-28T10:15:02Z\n"+
		"    next: no resume continues this run, since its row is not one a run that blocks or streams writes leaves; abandon the change with: pg-sprite discard public.orders\n", text)
}
