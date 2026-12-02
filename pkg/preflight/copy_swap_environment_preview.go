package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// CopySwapEnvironmentAdvisory is one environment cause a copy-and-swap run
// would meet, found by PreviewCopySwapEnvironment for a table whose shape
// the route refuses. It is a preview, not a verdict: it admits nothing and
// refuses nothing, and the proof-gated CheckCopySwapEnvironment decides the
// environment once the shape passes.
type CopySwapEnvironmentAdvisory struct {
	// Cause is the environment cause CheckCopySwapEnvironment raises for the
	// same fact.
	Cause CopySwapRefusalCause
	// Setting is the server setting the fact is about, or the zero value
	// when none is (a slot collision).
	Setting CopySwapSetting
	// Detail is the measurement behind the cause, worded as the
	// environment refusal words it.
	Detail string
	// NextStep is the change to the server that clears it. It does not
	// say why the full environment check has not run, nor how to run the
	// change offline instead, which decodes no WAL; the caller knows the
	// shape was refused and which door it is on, and adds both.
	NextStep string
}

// PreviewCopySwapEnvironment reads, without the shape proof, the cluster
// facts a copy-and-swap run of schema.table needs when it decodes WAL, and
// returns every one that falls short, in the order CheckCopySwapEnvironment
// decides them: logical decoding (wal_level), a slot of the target's
// derived name held by another database or as a physical slot, a free
// replication slot, and free WAL senders. A run that does not decode WAL
// (logicalDecoding false, a run that blocks the table's writes) needs none
// of them, so the preview reads nothing and returns none.
//
// It is for a caller whose run the shape check refused, so one refusal can
// also name the server settings to change, a restart-only wal_level above
// all. It mints no proof and is never a gate. It previews only the checks
// that read settings and the replication views: the disk check is left
// out, since it reads the table's size, which locks the relation, and a
// resume's measure of what a stopped run holds, which locks the shadow; and
// it is decided on the proven relation. The reads take no lock on any
// relation and write nothing. The slot name is derived from the pool's
// database and the schema and table as given, as the shape proof derives
// it. The pool should come from dbconn.NewPool, which bounds every
// session's timeouts.
func PreviewCopySwapEnvironment(ctx context.Context, pool *pgxpool.Pool, schema, table string, logicalDecoding bool) ([]CopySwapEnvironmentAdvisory, error) {
	if !logicalDecoding {
		return nil, nil
	}
	f, err := gatherCopySwapDecodingFacts(ctx, pool, schema, table)
	if err != nil {
		return nil, err
	}
	return previewCopySwapDecoding(f)
}

// gatherCopySwapDecodingFacts reads the pool's database, derives the
// target's slot name from it, and snapshots the decoding facts with the
// same columns the environment check reads.
func gatherCopySwapDecodingFacts(ctx context.Context, pool *pgxpool.Pool, schema, table string) (copySwapDecodingFacts, error) {
	var database string
	if err := pool.QueryRow(ctx, `SELECT pg_catalog.current_database()::pg_catalog.text`).Scan(&database); err != nil {
		return copySwapDecodingFacts{}, fmt.Errorf("preview copy-and-swap environment for %s: read the database: %w", qualifiedName(schema, table), err)
	}
	f := copySwapDecodingFacts{slotName: CopySwapDecodingName(database, schema, table)}
	err := pool.QueryRow(ctx, `SELECT `+copySwapDecodingFactsColumns, f.slotName).Scan(
		&f.walLevel, &f.rdsParameterPresent, &f.maxReplicationSlots, &f.usedSlots, &f.maxWALSenders, &f.usedWALSenders, &f.foreignSlots)
	if err != nil {
		return copySwapDecodingFacts{}, fmt.Errorf("preview copy-and-swap environment for %s: %w", qualifiedName(schema, table), err)
	}
	return f, nil
}

// previewCopySwapDecoding runs every decoding check on the facts and
// returns an advisory for each that refuses, rather than stopping at the
// first as the environment check does. Nothing a stopped run holds is
// measured for a preview, so the slot headroom advisory asks for a free
// slot as a fresh run's check would.
func previewCopySwapDecoding(f copySwapDecodingFacts) ([]CopySwapEnvironmentAdvisory, error) {
	var advisories []CopySwapEnvironmentAdvisory
	for _, refuse := range copySwapDecodingChecks() {
		refusal := refuse(f, CopySwapHeld{})
		if refusal == nil {
			continue
		}
		step, err := copySwapAdvisoryNextStep(refusal, f.slotName)
		if err != nil {
			return nil, err
		}
		advisories = append(advisories, CopySwapEnvironmentAdvisory{
			Cause:    refusal.Cause,
			Setting:  refusal.Setting,
			Detail:   refusal.Detail,
			NextStep: step,
		})
	}
	return advisories, nil
}

// copySwapAdvisoryNextStep is the change that clears a decoding refusal,
// keyed on the setting it names; the slot collision is the one decoding
// refusal that names none.
func copySwapAdvisoryNextStep(refusal *CopySwapEnvironmentError, slotName string) (string, error) {
	switch refusal.Setting {
	case CopySwapSettingWALLevel:
		return "set wal_level = logical, which takes effect only after a server restart", nil
	case CopySwapSettingRDSLogicalReplication:
		return "set rds.logical_replication = 1 in the parameter group, which takes effect only after a reboot", nil
	case CopySwapSettingMaxReplicationSlots:
		return "drop a replication slot nothing uses, or raise max_replication_slots, which takes effect only after a server restart; a pgsprite_ slot belongs to a stopped run, so resume or discard that run instead of dropping its slot by hand", nil
	case CopySwapSettingMaxWALSenders:
		return "raise max_wal_senders, which takes effect only after a server restart", nil
	case "":
		if refusal.Cause != CopySwapCauseSlotCollision {
			return "", fmt.Errorf("%w: decoding refusal %s names no setting", dbconn.ErrInvariantViolation, refusal.Cause)
		}
		return fmt.Sprintf("drop replication slot %s once you have confirmed nothing uses it", slotName), nil
	default:
		return "", fmt.Errorf("%w: decoding refusal %s names unknown setting %q", dbconn.ErrInvariantViolation, refusal.Cause, refusal.Setting)
	}
}
