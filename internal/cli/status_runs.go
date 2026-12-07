package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// checkpointTableState is whether the status report could read the
// checkpoint table, and why not when it could not.
type checkpointTableState string

const (
	// checkpointTablePresent: the table was read; stopped_runs lists every
	// row in a non-terminal phase.
	checkpointTablePresent checkpointTableState = "present"
	// checkpointTableAbsent: the database has no checkpoint table, so no
	// copy-and-swap run has ever saved a row in it.
	checkpointTableAbsent checkpointTableState = "absent"
	// checkpointTablePermissionDenied: the role may not read the table, so
	// stopped runs are unknown, not absent.
	checkpointTablePermissionDenied checkpointTableState = "permission-denied"
	// checkpointTableOlderEngine: an older pg-sprite shaped the table and
	// no run of this version has upgraded it yet, so stopped runs are
	// unknown, not absent.
	checkpointTableOlderEngine checkpointTableState = "older-engine"
	// checkpointTableStandby: the server is in recovery. The rows replicate
	// from the primary, but the table lock that shows a run is going and
	// the slot it decodes from are the primary's alone, so here every run
	// would read as stopped with its slot gone. Stopped runs are unknown,
	// not absent; status against the primary reads them.
	checkpointTableStandby checkpointTableState = "standby"
)

// sqlstateInsufficientPrivilege is the SQLSTATE PostgreSQL raises when the
// role lacks a privilege the statement needs.
const sqlstateInsufficientPrivilege = "42501"

// statusRun is one copy-and-swap run with a checkpoint row in a
// non-terminal phase.
type statusRun struct {
	// Table is the run's table, schema.table as discard and --restart take it.
	Table string `json:"table"`
	// Statement is the SQL the run is carrying out; "" in a row an older
	// engine wrote.
	Statement string `json:"statement"`
	// Phase is the row's phase name.
	Phase string `json:"phase"`
	// UpdatedAt is when the run last saved its row.
	UpdatedAt time.Time `json:"updated_at"`
	// Running is true while a session holds the table's lock, as a run in
	// progress (or a discard) does; RunningPID is that session, 0 when
	// nothing holds it.
	Running    bool   `json:"running"`
	RunningPID uint32 `json:"running_pid"`
	// Slot is the replication slot the row names, null for a run that
	// decodes no WAL.
	Slot *statusSlot `json:"slot"`
	// WriteFence is true when the table carries a trigger of the write
	// fence's name (schemachange.WriteFencePresent), whatever its
	// enablement: what a discard takes off the table.
	WriteFence bool `json:"write_fence"`
	// WriteFenceStanding is true when the run's write fence refuses
	// application writes (schemachange.WriteFenceStands), read as a
	// migrate verdict's writes_blocked reads it: on the table, or, for a
	// row in phase cutover, whose swap may have committed and carried the
	// fence to the retained copy, on that copy. It is nil when the fence
	// could not be read, and WriteFenceStandingUnknown then says why.
	WriteFenceStanding *bool `json:"write_fence_standing"`
	// WriteFenceStandingUnknown is why WriteFenceStanding is nil, and nil
	// when it was read.
	WriteFenceStandingUnknown *writeFenceUnknownReason `json:"write_fence_standing_unknown"`
	// mode is the kind of run the row records (checkpoint.RowMode), which
	// decides the only resume the Runner admits: a run that blocked writes
	// resumes only under --block-writes, whatever its fence's state, and a
	// row neither kind of run writes resumes under no flags.
	mode checkpoint.Mode
	// schema is the table's schema, which the text names when the fence
	// in it could not be read.
	schema string
}

// writeFenceUnknownReason is why the status report could not read whether
// a run's write fence refuses writes.
type writeFenceUnknownReason string

// writeFenceUnknownPermissionDenied: the role has no USAGE on the table's
// schema, so the table cannot be resolved by name to read its fence.
const writeFenceUnknownPermissionDenied writeFenceUnknownReason = "permission-denied"

// stopped reports whether no session is running the run: its leftovers
// stand until someone resumes or discards it.
func (r statusRun) stopped() bool { return !r.Running }

// standing reports whether the run's write fence was read and found to
// refuse writes; a fence that could not be read is not known to stand.
func (r statusRun) standing() bool {
	return r.WriteFenceStanding != nil && *r.WriteFenceStanding
}

// statusSlot is the replication slot a run's row names, as
// pg_replication_slots reports it.
type statusSlot struct {
	Name string `json:"name"`
	// Exists is false when no logical slot of the name is in this
	// database: dropped by hand or by the server, so a resume makes a
	// new one and reconciles.
	Exists bool `json:"exists"`
	// Active is true while a process holds the slot.
	Active bool `json:"active"`
	// WALStatus is the server's wal_status, "" when the slot does not
	// exist.
	WALStatus string `json:"wal_status"`
	// RetainedBytes is the WAL the slot keeps on the volume,
	// pg_current_wal_lsn() - restart_lsn; null when it does not exist or
	// has no restart position, as a lost slot does.
	RetainedBytes *int64 `json:"retained_bytes"`
}

// readStatusRuns lists the runs with a checkpoint row in a non-terminal
// phase, each with what it holds now. A server in recovery, or a checkpoint
// table the database does not have, the role may not read, or an older
// engine shaped, is reported as such with no runs, not as an error.
func readStatusRuns(ctx context.Context, pool *pgxpool.Pool) (checkpointTableState, []statusRun, error) {
	var inRecovery bool
	if err := pool.QueryRow(ctx, `SELECT pg_catalog.pg_is_in_recovery()`).Scan(&inRecovery); err != nil {
		return "", nil, fmt.Errorf("read whether the server is in recovery: %w", err)
	}
	if inRecovery {
		return checkpointTableStandby, []statusRun{}, nil
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	if err != nil {
		return "", nil, err
	}
	rows, err := store.Unfinished(ctx)
	if err != nil {
		state, ok := unreadableCheckpointTable(err)
		if !ok {
			return "", nil, err
		}
		return state, []statusRun{}, nil
	}
	runs := make([]statusRun, 0, len(rows))
	for _, row := range rows {
		run, err := readStatusRun(ctx, pool, row)
		if err != nil {
			return "", nil, err
		}
		runs = append(runs, run)
	}
	return checkpointTablePresent, runs, nil
}

// unreadableCheckpointTable sorts an error from reading the checkpoint
// table into the state the report shows for it, or reports false for an
// error the report cannot stand in for.
func unreadableCheckpointTable(err error) (checkpointTableState, bool) {
	if errors.Is(err, checkpoint.ErrTableMissing) {
		return checkpointTableAbsent, true
	}
	if errors.Is(err, checkpoint.ErrTableBehind) {
		return checkpointTableOlderEngine, true
	}
	if insufficientPrivilege(err) {
		return checkpointTablePermissionDenied, true
	}
	return "", false
}

// insufficientPrivilege reports whether err is PostgreSQL refusing the
// role a privilege the statement needs.
func insufficientPrivilege(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == sqlstateInsufficientPrivilege
}

// readStatusRun reads what the run on row's table holds now: the session
// running it, its slot, and its write fence.
func readStatusRun(ctx context.Context, pool *pgxpool.Pool, row checkpoint.Unfinished) (statusRun, error) {
	run := statusRun{
		Table:     row.Schema + "." + row.Table,
		Statement: row.Statement,
		Phase:     row.Phase,
		UpdatedAt: row.UpdatedAt,
		// The row records the mode, as migrate reads it when it decides
		// whether a resume may continue the run: a fence trigger dropped or
		// created by hand changes the table, not the row.
		mode:   row.Mode(),
		schema: row.Schema,
	}
	holder, held, err := dbconn.LookupTableLockHolder(ctx, pool, row.Schema, row.Table)
	if err != nil {
		return statusRun{}, fmt.Errorf("read who runs %s: %w", run.Table, err)
	}
	run.Running, run.RunningPID = held, holder.PID
	if run.WriteFence, err = schemachange.WriteFencePresent(ctx, pool, row.Schema, row.Table); err != nil {
		return statusRun{}, err
	}
	standing, err := writeFenceStanding(ctx, pool, row, run.WriteFence)
	switch {
	case err == nil:
		run.WriteFenceStanding = &standing
	case insufficientPrivilege(err):
		// Whether the fence refuses writes is read by resolving the table
		// by name, which needs USAGE on its schema; the trigger's presence
		// is read from the catalogs alone. One schema the role may not
		// enter leaves this run's fence unknown, not the whole report.
		reason := writeFenceUnknownPermissionDenied
		run.WriteFenceStandingUnknown = &reason
	default:
		return statusRun{}, err
	}
	if row.SlotName == "" {
		return run, nil
	}
	slot, found, err := decode.InspectSlot(ctx, pool, row.SlotName)
	if err != nil {
		return statusRun{}, fmt.Errorf("read slot of %s: %w", run.Table, err)
	}
	run.Slot = &statusSlot{Name: row.SlotName}
	if !found || !slot.Own {
		// A slot of the name in another database, or a physical one, is
		// not the one this run decodes from.
		return run, nil
	}
	run.Slot.Exists, run.Slot.Active, run.Slot.WALStatus = true, slot.Active, string(slot.WALStatus)
	if slot.Retained.Known {
		retained := slot.Retained.Bytes
		run.Slot.RetainedBytes = &retained
	}
	return run, nil
}

// writeFenceStanding reports whether the write fence of the run on row's
// table refuses application writes, as migrate reads it for a stopped
// run's writes_blocked. Before its swap the fence stands on the source; a
// swap commits in phase cutover and carries the fence to the retained
// copy, so for a cutover row the retained copy's fence counts too.
// present is whether a fence trigger is on the table, as
// schemachange.WriteFencePresent read it from the catalogs.
func writeFenceStanding(ctx context.Context, pool *pgxpool.Pool, row checkpoint.Unfinished, present bool) (bool, error) {
	cutover := row.Phase == checkpoint.PhaseCutover.String()
	if !present && !cutover {
		// No fence trigger is on the table and no swap can have carried one
		// to a retained copy, so nothing refuses writes: the answer needs no
		// read by name, which a role without USAGE on the schema could not
		// make.
		return false, nil
	}
	standing, err := schemachange.WriteFenceStands(ctx, pool, row.Schema, row.Table)
	if err != nil {
		return false, err
	}
	if standing || !cutover {
		return standing, nil
	}
	return schemachange.WriteFenceStands(ctx, pool, row.Schema, schemachange.OldName(row.Schema, row.Table))
}
