package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// CopySwapCauseLogicalDecodingUnavailable means the server's wal_level
	// is not logical, so no replication slot can decode the table's
	// changes; on Aurora/RDS the setting behind it is
	// rds.logical_replication, a static parameter that needs a reboot.
	CopySwapCauseLogicalDecodingUnavailable CopySwapRefusalCause = "copy-and-swap-logical-decoding-unavailable"
	// CopySwapCauseSlotCollision means a replication slot already carries
	// the name derived for this target and belongs to another database or
	// is a physical slot: slot names are cluster-wide, so the route can
	// neither share nor drop it.
	CopySwapCauseSlotCollision CopySwapRefusalCause = "copy-and-swap-slot-collision"
	// CopySwapCauseSlotHeadroom means the cluster has no free replication
	// slot for a run that holds none of its own (CopySwapHeld.Slot), or
	// fewer free WAL senders than copySwapWALSenders.
	CopySwapCauseSlotHeadroom CopySwapRefusalCause = "copy-and-swap-slot-headroom"
	// CopySwapCauseDiskHeadroom means the volume's free space is below the
	// headroom the shadow copy needs, or was not measured at all.
	CopySwapCauseDiskHeadroom CopySwapRefusalCause = "copy-and-swap-disk-headroom"
)

// copySwapWALSenders is how many free WAL senders a run that decodes WAL
// requires before it starts. The run holds one at a time — the slot is
// created on a replication connection that closes once the checkpoint row
// naming it commits, and the stream later decodes on a connection of its
// own — so the second is headroom, not a sender the run uses.
const copySwapWALSenders = 2

// copySwapDiskHeadroomFactor is the multiple of the source's total size
// (heap, indexes, TOAST) the volume must have free: the shadow grows to the
// source's size, and the old table kept until the post-commit drop and
// index-build spill need room beyond it. A run that decodes WAL needs its
// slot lag ceiling on top (CopySwapEnvironment.SlotLagCeilingBytes).
const copySwapDiskHeadroomFactor = 2

// walLevelLogical is the wal_level value that enables logical decoding.
const walLevelLogical = "logical"

// CopySwapSetting is a server setting an environment refusal asks the
// operator to change. It is the machine-readable half of a refusal's
// Detail: an adapter can branch on it where prose would not do.
type CopySwapSetting string

const (
	// CopySwapSettingWALLevel is wal_level itself, which a self-managed
	// server changes directly. It is also what the refusal names on a
	// managed service other than RDS; where such a service drives
	// wal_level from a switch of its own, the operator sets that switch.
	CopySwapSettingWALLevel CopySwapSetting = "wal_level"
	// CopySwapSettingRDSLogicalReplication is the parameter-group switch
	// that drives wal_level on Aurora and RDS, where wal_level cannot be
	// set directly. Both are static and take effect after a restart.
	CopySwapSettingRDSLogicalReplication CopySwapSetting = "rds.logical_replication"
	// CopySwapSettingMaxReplicationSlots is the cluster-wide slot limit.
	CopySwapSettingMaxReplicationSlots CopySwapSetting = "max_replication_slots"
	// CopySwapSettingMaxWALSenders is the cluster-wide WAL sender limit.
	CopySwapSettingMaxWALSenders CopySwapSetting = "max_wal_senders"
)

// CopySwapEnvironment states what the run needs from the cluster and what
// the caller knows about it that the server cannot report.
type CopySwapEnvironment struct {
	// LogicalDecoding is whether the run captures changes through a
	// replication slot. When true the server must have wal_level =
	// logical, a free replication slot unless the run resumes one that
	// holds its own (Held.Slot), and a free WAL sender for each of the
	// route's two replication connections; a quiesced run has no such
	// need.
	LogicalDecoding bool
	// FreeDiskBytes is the free space on the volume the database writes
	// to, as the caller measured it — PostgreSQL has no function that
	// reports it. A value that is not positive is refused as unmeasured
	// rather than treated as unlimited.
	FreeDiskBytes int64
	// SlotLagCeilingBytes is the WAL, in bytes, a run that decodes WAL lets
	// its slot retain before it stops: the ceiling the caller's catch-up
	// will enforce. Zero is DefaultSlotLagCeiling, the catch-up's own
	// default, and a negative value is refused. A run that decodes WAL needs
	// the ceiling free on the volume beside the shadow copy, so it is added
	// to the disk requirement; a quiesced run holds no slot, and the value
	// is ignored.
	SlotLagCeilingBytes int64
	// MaxPartitions is the most leaf partitions a partition tree's run may
	// copy (CopySwapCausePartitionCount). Zero is DefaultMaxPartitions, and
	// a negative value is refused. Only CheckCopySwapTree reads it; a plain
	// table has no partitions to count.
	MaxPartitions int
	// Held is what a stopped run that this run resumes already holds on
	// the volume, which the free space the caller measured already
	// excludes; the disk check requires only what is left to grow. The
	// zero value is a fresh run and discounts nothing.
	Held CopySwapHeld
}

// CopySwapHeld is the space a stopped copy-and-swap run already occupies on
// the volume when the run being checked resumes it: the shadow it built so
// far and the WAL its replication slot retains, or that its swap has
// already committed. Every field must be read from the server, never from
// a checkpoint row, and a figure that could not be read is zero, so the
// check discounts no more than the volume truly holds. A negative figure
// is refused.
type CopySwapHeld struct {
	// ShadowBytes is the shadow table's total size (heap, indexes, TOAST)
	// as the server reports it.
	ShadowBytes int64
	// RetainedWALBytes is the WAL the stopped run's slot retains, from its
	// restart position to the server's write position. It is counted only
	// for a run that decodes WAL; a quiesced run holds no slot.
	RetainedWALBytes int64
	// Slot reports that a logical slot of this database under the name the
	// route derives for the target exists for the stopped run, whatever
	// WAL the server can measure for it or whether it is lost. The run
	// that resumes takes no slot beyond it: a clean resume reopens its
	// stream on that slot, and a reconcile drops it before it creates the
	// replacement under the same name. So the slot headroom check asks
	// such a run for no free slot; with Slot false it asks for one. It is
	// counted only for a run that decodes WAL.
	//
	// Under SwapCommitted, Slot is read differently: it says the finish
	// has a slot to drop, which takes one WAL sender and no free slot,
	// and with Slot false the finish takes neither. Only
	// MeasureResumeHeld in package schemachange should set it.
	Slot bool
	// SwapCommitted reports that the catalog shows the stopped run's swap
	// committed: the shadow already bears the table's name, so the run
	// being checked only finishes it — drops the slot, drops the retained
	// source or (under KeepOld) takes the write fence off it, and records
	// the change done. That run builds no shadow and decodes no WAL, so
	// the disk check removes the whole requirement: neither the copy's
	// headroom nor the slot lag ceiling is asked; and the owner is asked
	// for USAGE on the schema, which dropping the retained source needs,
	// but not CREATE. Nor is a free replication slot asked, and a run that
	// decodes WAL is asked one free WAL sender while its slot stands
	// (Slot) and none once it is gone. Only MeasureResumeHeld in package
	// schemachange should set it. The target it admits reports
	// FinishesCommittedSwap, and a run on it that would do anything but
	// finish that swap is refused before it writes.
	SwapCommitted bool
}

// DefaultSlotLagCeiling is the slot lag ceiling, in bytes, a catch-up
// enforces when its caller sets none (decode.DefaultSlotLagCeiling is this
// value). It lives here so the disk check counts the same default without
// importing the package that enforces it.
const DefaultSlotLagCeiling int64 = 1 << 30

// DefaultMaxPartitions is the leaf ceiling a tree's run enforces when its
// caller sets none. The swap locks every partition of both trees in one
// transaction and renames each partition and its indexes there, and every
// lock it holds fills a slot of the server's shared lock table
// (max_locks_per_transaction times the connection limit). The ceiling
// counts leaves only: the sub-partitioned partitions and every partition
// index are locked too and not counted, so a tree of many indexed leaves
// can need more locks than the default table holds even under the
// ceiling. It is a size policy, not a measured bound on the swap's locks.
const DefaultMaxPartitions = 256

// CopySwapEnvironmentError reports that the cluster or the volume cannot
// carry a copy-and-swap of the proven target. Setting names the server
// setting that admits the run once changed; Detail names the measured fact
// that decided it.
type CopySwapEnvironmentError struct {
	// Cause is the environment fact that triggered the refusal.
	Cause CopySwapRefusalCause
	// Setting is the server setting the operator must change, or the zero
	// value when no setting is involved (the volume is simply too full).
	Setting CopySwapSetting
	// Detail is the measurement behind the cause.
	Detail string
	// The disk figures a measured disk-headroom refusal was decided on, and
	// zero for every other refusal: the free space the caller passed, the
	// space required for the shadow copy (copySwapDiskHeadroomFactor times
	// the table, more than the shadow itself takes), and, for a run that
	// decodes WAL, the effective slot lag ceiling counted beside it. The
	// ceiling is zero only for a quiesced run.
	FreeDiskBytes       int64
	RequiredShadowBytes int64
	SlotLagCeilingBytes int64
	// The part of each requirement a resumed run already holds, discounted
	// from it (CopySwapEnvironment.Held): the shadow built so far, at most
	// RequiredShadowBytes, and the WAL the stopped run's slot retains, at
	// most SlotLagCeilingBytes and zero for a quiesced run. Both are zero
	// for a fresh run. The space the run was refused for is
	// RequiredShadowBytes − HeldShadowBytes + SlotLagCeilingBytes −
	// HeldWALBytes.
	HeldShadowBytes int64
	HeldWALBytes    int64
}

// Error implements the error interface.
func (e *CopySwapEnvironmentError) Error() string {
	return fmt.Sprintf("copy-and-swap refuses the environment (%s): %s", e.Cause, e.Detail)
}

// copySwapEnvironmentFacts is one snapshot of every cluster fact the
// environment check decides on, gathered in a single round trip.
type copySwapEnvironmentFacts struct {
	copySwapDecodingFacts
	totalBytes int64
}

// copySwapDecodingFacts are the cluster facts a run that decodes WAL is
// decided on: settings, cluster-wide slot and WAL sender occupancy, and the
// slots carrying the target's derived name. None of them is a fact about
// the table's relation, so PreviewCopySwapEnvironment reads them without
// the shape proof.
type copySwapDecodingFacts struct {
	walLevel            string
	rdsParameterPresent bool
	maxReplicationSlots int64
	usedSlots           int64
	maxWALSenders       int64
	usedWALSenders      int64
	// slotName is the name the route derives for the target's slot, and
	// foreignSlots counts replication slots carrying it that are not this
	// database's logical slot.
	slotName     string
	foreignSlots int64
}

// CheckCopySwapEnvironment verifies that the table's owner, whom every
// writing step runs as, holds USAGE and CREATE on the table's schema —
// USAGE alone for a run that only finishes a committed swap
// (env.Held.SwapCommitted), which creates nothing there — a
// *PrivilegeError naming the owner when it does not — and that the
// cluster and the volume can carry a copy-and-swap of the proven shape:
// when the run decodes WAL,
// logical decoding is enabled, no other database holds the slot name the
// route derives for the target, and a slot — unless a resumed run already
// holds its own (env.Held.Slot) — and the WAL senders for the route's two
// replication connections are free (a run that only finishes a committed
// swap is asked no slot, and one WAL sender only while its slot stands, to
// drop it); in every run the
// caller-measured free disk covers the shadow copy, and in a run that
// decodes WAL it covers the slot lag ceiling beside it. A run
// that decodes WAL must present a shape whose privilege proof verified
// replication access, or it is a proof mismatch, as is a pool on any
// database other than the one the shape was proven in. On success it mints the
// CopySwapTarget — the only way one is minted — recording the run mode it
// was verified for; a refusal of the cluster or the volume is a
// *CopySwapEnvironmentError. The owner's access is decided first: no
// setting the operator changes lets the owner build the shadow. The reads are
// pg_catalog-qualified, so the result does not depend on the pool's
// search_path; the pool should still come from dbconn.NewPool, which bounds
// every session's timeouts.
func CheckCopySwapEnvironment(ctx context.Context, pool *pgxpool.Pool, shape CopySwapShape, env CopySwapEnvironment) (CopySwapTarget, error) {
	if shape.zero() {
		return CopySwapTarget{}, fmt.Errorf("%w: zero copy-and-swap shape", ErrCopySwapProofMismatch)
	}
	if env.LogicalDecoding && !shape.LogicalDecoding() {
		return CopySwapTarget{}, fmt.Errorf("%w: the run decodes WAL but the shape's privilege proof did not verify replication access", ErrCopySwapProofMismatch)
	}
	// A run that only finishes a committed swap creates nothing in the
	// schema: it drops the retained source as the owner, which needs USAGE
	// alone. Under KeepOld, and when the retained source is already gone,
	// nothing runs as the owner, but this check runs before the Runner's
	// options are known and before it finds the retained source missing,
	// so every finish is asked.
	hint := ownerBuildHint
	if env.Held.SwapCommitted {
		hint = ownerFinishHint
	}
	if err := checkOwnerSchema(ctx, pool, shape.OwnerRole(), shape.Schema(), shape.Table(), !env.Held.SwapCommitted, hint); err != nil {
		return CopySwapTarget{}, err
	}
	facts, err := gatherCopySwapEnvironmentFacts(ctx, pool, shape)
	if err != nil {
		return CopySwapTarget{}, err
	}
	// INV: ST-6 — enablement, headroom, and disk are decided before any
	// write, from live settings and a live size, never from assumptions.
	if refusal := refuseCopySwapEnvironment(facts, env); refusal != nil {
		return CopySwapTarget{}, refusal
	}
	return CopySwapTarget{copySwapShape: shape.copySwapShape, decodesWAL: env.LogicalDecoding, finishOnly: env.Held.SwapCommitted}, nil
}

// refuseCopySwapEnvironment decides the first cause that puts the facts
// outside what the run needs, or nil when the environment is sufficient.
// Enablement is decided before the slot name, the slot name before
// capacity, and capacity before disk, so the refusal names the change the
// operator must make first.
func refuseCopySwapEnvironment(f copySwapEnvironmentFacts, env CopySwapEnvironment) *CopySwapEnvironmentError {
	if env.LogicalDecoding {
		for _, refuse := range copySwapDecodingChecks() {
			if refusal := refuse(f.copySwapDecodingFacts, env.Held); refusal != nil {
				return refusal
			}
		}
	}
	return refuseCopySwapDisk(f, env)
}

// copySwapDecodingChecks are the checks a run that decodes WAL must pass, in
// the order the environment check decides them: enablement, then the slot
// name, then slot and WAL sender capacity. Each returns its refusal, or nil
// when the facts, and what a resumed run already holds, satisfy it.
func copySwapDecodingChecks() []func(copySwapDecodingFacts, CopySwapHeld) *CopySwapEnvironmentError {
	return []func(copySwapDecodingFacts, CopySwapHeld) *CopySwapEnvironmentError{
		refuseLogicalDecoding,
		refuseSlotCollision,
		refuseSlotHeadroom,
		refuseWALSenderHeadroom,
	}
}

func refuseSlotCollision(f copySwapDecodingFacts, _ CopySwapHeld) *CopySwapEnvironmentError {
	if f.foreignSlots == 0 {
		return nil
	}
	return &CopySwapEnvironmentError{
		Cause:  CopySwapCauseSlotCollision,
		Detail: fmt.Sprintf("replication slot %s already exists and is not this database's logical slot; the route can neither share nor drop it", f.slotName),
	}
}

// refuseSlotHeadroom refuses a cluster with no free replication slot for a
// run that will create one. A resumed run whose own slot already exists
// (CopySwapHeld.Slot) creates none beyond it, since that slot is counted
// among those in use: a clean resume reopens the stream on it, and a
// reconcile drops it before it creates the replacement. A run that only
// finishes a committed swap (CopySwapHeld.SwapCommitted) creates no slot
// at all: at most it drops the one the stopped run left.
func refuseSlotHeadroom(f copySwapDecodingFacts, held CopySwapHeld) *CopySwapEnvironmentError {
	if held.Slot {
		return nil
	}
	if held.SwapCommitted {
		return nil
	}
	if free := f.maxReplicationSlots - f.usedSlots; free >= 1 {
		return nil
	}
	return &CopySwapEnvironmentError{
		Cause:   CopySwapCauseSlotHeadroom,
		Setting: CopySwapSettingMaxReplicationSlots,
		Detail:  fmt.Sprintf("%d of max_replication_slots = %d are in use; one free slot is required", f.usedSlots, f.maxReplicationSlots),
	}
}

// refuseWALSenderHeadroom refuses a cluster without the free WAL senders
// the run's replication connections need (walSendersNeeded).
func refuseWALSenderHeadroom(f copySwapDecodingFacts, held CopySwapHeld) *CopySwapEnvironmentError {
	need := walSendersNeeded(held)
	if free := f.maxWALSenders - f.usedWALSenders; free >= need {
		return nil
	}
	detail := fmt.Sprintf("%d of max_wal_senders = %d are in use; %d free WAL senders are required: the run holds one at a time, first to create the slot and later to decode its stream, and the second is headroom",
		f.usedWALSenders, f.maxWALSenders, need)
	if held.SwapCommitted {
		detail = fmt.Sprintf("%d of max_wal_senders = %d are in use; %d free WAL sender is required: the run only finishes a committed swap, and drops the replication slot the stopped run left over one replication connection",
			f.usedWALSenders, f.maxWALSenders, need)
	}
	return &CopySwapEnvironmentError{
		Cause:   CopySwapCauseSlotHeadroom,
		Setting: CopySwapSettingMaxWALSenders,
		Detail:  detail,
	}
}

// walSendersNeeded is how many free WAL senders a run that decodes WAL
// needs: copySwapWALSenders for a run that creates or streams a slot, one
// for a run that only finishes a committed swap and drops the slot the
// stopped run left, and none for such a run whose slot is already gone,
// since dropping a slot that does not exist dials no replication
// connection.
func walSendersNeeded(held CopySwapHeld) int64 {
	if !held.SwapCommitted {
		return copySwapWALSenders
	}
	if held.Slot {
		return 1
	}
	return 0
}

// refuseLogicalDecoding refuses a server whose wal_level is not logical,
// naming the setting that enables logical decoding on it: the RDS parameter
// where the server carries it, because wal_level cannot be set directly
// there; wal_level itself everywhere else. A managed service other than RDS
// that drives wal_level from a switch of its own is not detected, so the
// refusal names wal_level there too.
func refuseLogicalDecoding(f copySwapDecodingFacts, _ CopySwapHeld) *CopySwapEnvironmentError {
	if f.walLevel == walLevelLogical {
		return nil
	}
	if f.rdsParameterPresent {
		return &CopySwapEnvironmentError{
			Cause:   CopySwapCauseLogicalDecodingUnavailable,
			Setting: CopySwapSettingRDSLogicalReplication,
			Detail:  fmt.Sprintf("wal_level is %s; set rds.logical_replication = 1 in the parameter group (a static parameter, applied by reboot) so that wal_level = logical", f.walLevel),
		}
	}
	return &CopySwapEnvironmentError{
		Cause:   CopySwapCauseLogicalDecodingUnavailable,
		Setting: CopySwapSettingWALLevel,
		Detail:  fmt.Sprintf("wal_level is %s; set wal_level = logical (a restart-only setting)", f.walLevel),
	}
}

// copySwapDecodingFactsColumns selects copySwapDecodingFacts in field order,
// with $1 the derived slot name: the settings, the cluster-wide slot and WAL
// sender counts, and the slots of that name that are not this database's
// logical slot. They read settings and the replication views only, never a
// relation, so they take no lock on the table or the shadow.
//
// INV: CO-9 — operators are qualified too; IS DISTINCT FROM resolves =
// through the search_path, so a physical slot (NULL database) is matched
// with an explicit IS NULL and a qualified <>.
const copySwapDecodingFactsColumns = `
		       pg_catalog.current_setting('wal_level')::pg_catalog.text,
		       pg_catalog.current_setting('rds.logical_replication', true) IS NOT NULL,
		       pg_catalog.current_setting('max_replication_slots')::bigint,
		       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_replication_slots),
		       pg_catalog.current_setting('max_wal_senders')::bigint,
		       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_stat_replication),
		       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_replication_slots s
		         WHERE s.slot_name OPERATOR(pg_catalog.=) $1
		           AND (s.database IS NULL
		             OR s.database OPERATOR(pg_catalog.<>) pg_catalog.current_database()))`

// gatherCopySwapEnvironmentFacts snapshots the settings, the slot and WAL
// sender occupancy, the slots carrying the target's derived name, and the
// proven table's total size in one query: its own relation plus, for a
// partition tree's root, which stores nothing itself, every partition
// under it at any depth, as CheckTable sums a tree. Occupancy counts every slot
// and every WAL sender on the cluster, whatever database owns it, because
// the limits are cluster-wide. A slot of the derived name counts as a
// collision unless it is a logical slot of this database — that one is the
// route's own, left by an earlier run for the reaper or the resume path.
// The size is read only when the pool is on the shape's database: a
// database cloned from a template keeps the template's relation OIDs, so
// the OID alone would resolve on the clone and the slot verdict would be
// decided against the wrong database. Every catalog name is
// pg_catalog-qualified so the facts resolve to the real catalog whatever
// search_path the session carries.
func gatherCopySwapEnvironmentFacts(ctx context.Context, pool *pgxpool.Pool, shape CopySwapShape) (copySwapEnvironmentFacts, error) {
	const q = `SELECT ` + copySwapDecodingFactsColumns + `,
		       (SELECT pg_catalog.pg_total_relation_size(c.oid) OPERATOR(pg_catalog.+)
		               (SELECT COALESCE(pg_catalog.sum(pg_catalog.pg_total_relation_size(p.relid)), 0)
		                  FROM pg_catalog.pg_partition_tree(c.oid::pg_catalog.regclass) p
		                 WHERE p.relid OPERATOR(pg_catalog.<>) c.oid)::bigint
		          FROM pg_catalog.pg_class c
		         WHERE c.oid OPERATOR(pg_catalog.=) $2 AND pg_catalog.current_database() OPERATOR(pg_catalog.=) $3)`
	var f copySwapEnvironmentFacts
	f.slotName = shape.DecodingName()
	var totalBytes *int64
	err := pool.QueryRow(ctx, q, f.slotName, shape.oid, shape.database).Scan(
		&f.walLevel, &f.rdsParameterPresent, &f.maxReplicationSlots, &f.usedSlots, &f.maxWALSenders, &f.usedWALSenders, &f.foreignSlots, &totalBytes)
	if err != nil {
		return copySwapEnvironmentFacts{}, fmt.Errorf("gather copy-and-swap environment facts for %s: %w", qualifiedName(shape.Schema(), shape.Table()), err)
	}
	if totalBytes == nil {
		return copySwapEnvironmentFacts{}, fmt.Errorf("%w: relation OID %d does not exist in database %s on this pool", ErrCopySwapProofMismatch, shape.oid, shape.database)
	}
	f.totalBytes = *totalBytes
	return f, nil
}
