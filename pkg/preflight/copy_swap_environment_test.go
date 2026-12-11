package preflight

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sufficientCopySwapEnvironment is a logical-decoding cluster with one free
// slot, exactly the free senders the route's replication connections need,
// and a volume holding exactly the required headroom for a 1 MiB table and
// a 1 MiB slot lag ceiling: every refusal below is one fact away from it.
func sufficientCopySwapEnvironment() (copySwapEnvironmentFacts, CopySwapEnvironment) {
	const tableBytes, ceilingBytes = 1 << 20, 1 << 20
	facts := copySwapEnvironmentFacts{
		copySwapDecodingFacts: copySwapDecodingFacts{
			walLevel:            "logical",
			maxReplicationSlots: 4,
			usedSlots:           3,
			maxWALSenders:       4,
			usedWALSenders:      4 - copySwapWALSenders,
			slotName:            CopySwapDecodingName("app", "public", "orders"),
		},
		totalBytes: tableBytes,
	}
	env := CopySwapEnvironment{
		LogicalDecoding:     true,
		FreeDiskBytes:       copySwapDiskHeadroomFactor*tableBytes + ceilingBytes,
		SlotLagCeilingBytes: ceilingBytes,
	}
	return facts, env
}

// environmentCauseRaisedBy flips one fact of the sufficient environment per
// environment cause; the shape test consults it to account for the whole
// enumerated set.
var environmentCauseRaisedBy = map[CopySwapRefusalCause]func(f *copySwapEnvironmentFacts, env *CopySwapEnvironment){
	CopySwapCauseLogicalDecodingUnavailable: func(f *copySwapEnvironmentFacts, _ *CopySwapEnvironment) { f.walLevel = "replica" },
	CopySwapCauseSlotCollision:              func(f *copySwapEnvironmentFacts, _ *CopySwapEnvironment) { f.foreignSlots = 1 },
	CopySwapCauseSlotHeadroom:               func(f *copySwapEnvironmentFacts, _ *CopySwapEnvironment) { f.usedSlots = f.maxReplicationSlots },
	CopySwapCauseDiskHeadroom:               func(_ *copySwapEnvironmentFacts, env *CopySwapEnvironment) { env.FreeDiskBytes-- },
}

// Every environment cause is one the environment decision actually raises,
// and the sufficient environment raises none.
func TestRefuseCopySwapEnvironmentRaisesEveryEnvironmentCause(t *testing.T) {
	for cause, flip := range environmentCauseRaisedBy {
		facts, env := sufficientCopySwapEnvironment()
		flip(&facts, &env)
		refusal := refuseCopySwapEnvironment(facts, env)
		require.NotNil(t, refusal, cause)
		assert.Equal(t, cause, refusal.Cause)
		assert.NotEmpty(t, refusal.Detail)
	}

	facts, env := sufficientCopySwapEnvironment()
	assert.Nil(t, refuseCopySwapEnvironment(facts, env))
}

// The setting a logical-decoding refusal names follows the server: where the
// RDS parameter exists wal_level cannot be set directly, so the refusal
// names rds.logical_replication; on any other server, Cloud SQL and
// self-managed alike, it names wal_level itself.
func TestRefuseCopySwapEnvironmentNamesTheSettingBehindWALLevel(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.walLevel = "replica"

	facts.rdsParameterPresent = false
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseLogicalDecodingUnavailable, refusal.Cause)
	assert.Equal(t, CopySwapSettingWALLevel, refusal.Setting)

	facts.rdsParameterPresent = true
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseLogicalDecodingUnavailable, refusal.Cause)
	assert.Equal(t, CopySwapSettingRDSLogicalReplication, refusal.Setting)
}

// The RDS parameter only decides which setting a decoding refusal names; a
// server that already has wal_level = logical is admitted whether or not
// the parameter exists.
func TestRefuseCopySwapEnvironmentIgnoresTheRDSParameterWhenDecodingIsEnabled(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.rdsParameterPresent = true
	assert.Nil(t, refuseCopySwapEnvironment(facts, env))
}

// A WAL sender shortage is the same capacity cause as a slot shortage: the
// route needs one slot and a sender for each of its replication
// connections, and either missing stops it. One free sender is a shortage
// — the slot's snapshot connection and the stream hold one each at the
// same time. The setting tells the causes apart, so an operator raises the
// limit that is actually exhausted.
func TestRefuseCopySwapEnvironmentCountsSendersAsSlotHeadroom(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.usedWALSenders = facts.maxWALSenders
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
	assert.Equal(t, CopySwapSettingMaxWALSenders, refusal.Setting)
	assert.NotEmpty(t, refusal.Detail)

	facts, env = sufficientCopySwapEnvironment()
	facts.usedWALSenders = facts.maxWALSenders - 1
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "one free sender is not enough for two replication connections")
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
	assert.Equal(t, CopySwapSettingMaxWALSenders, refusal.Setting)

	facts, env = sufficientCopySwapEnvironment()
	facts.usedSlots = facts.maxReplicationSlots
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
	assert.Equal(t, CopySwapSettingMaxReplicationSlots, refusal.Setting)
}

// A resume whose own slot still exists creates no slot beyond it: a clean
// resume reopens the stream on that slot, and a reconcile drops it before
// creating the replacement under the same name. So with every slot in use,
// that slot among them, the resume is admitted, while the same cluster
// refuses a run that holds no slot, since it must create one.
func TestRefuseCopySwapEnvironmentAsksNoFreeSlotOfAResumeHoldingItsOwn(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.usedSlots = facts.maxReplicationSlots
	env.Held = CopySwapHeld{Slot: true}
	assert.Nil(t, refuseCopySwapEnvironment(facts, env))

	env.Held = CopySwapHeld{}
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
	assert.Equal(t, CopySwapSettingMaxReplicationSlots, refusal.Setting)
}

// A held slot asks for no free replication slot, but the WAL senders are
// still counted: the held slot frees no sender.
func TestRefuseCopySwapEnvironmentStillCountsSendersForAResumeHoldingItsSlot(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.usedSlots = facts.maxReplicationSlots
	facts.usedWALSenders = facts.maxWALSenders
	env.Held = CopySwapHeld{Slot: true}
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
	assert.Equal(t, CopySwapSettingMaxWALSenders, refusal.Setting)
}

// A resume that only finishes a committed swap creates no slot and opens
// no stream: it drops the stopped run's slot over one replication
// connection, and drops nothing when that slot is already gone. So with
// every slot in use it is asked no free slot whether its own slot stands
// or not; it is asked one free WAL sender while the slot stands and none
// once it is gone. A run that does more than finish, on the same cluster,
// is still asked for both of the route's senders.
func TestRefuseCopySwapEnvironmentSizesAFinishOnlyResume(t *testing.T) {
	finishWithSlot := CopySwapHeld{SwapCommitted: true, Slot: true}
	finishSlotGone := CopySwapHeld{SwapCommitted: true}

	facts, env := sufficientCopySwapEnvironment()
	facts.usedSlots = facts.maxReplicationSlots
	facts.usedWALSenders = facts.maxWALSenders - 1
	env.Held = finishWithSlot
	assert.Nil(t, refuseCopySwapEnvironment(facts, env), "every slot in use and one free sender admit the finish that drops its slot")

	env.Held = finishSlotGone
	facts.usedWALSenders = facts.maxWALSenders
	assert.Nil(t, refuseCopySwapEnvironment(facts, env), "a finish whose slot is gone needs no slot and no sender")

	env.Held = finishWithSlot
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "the slot left to drop needs one free sender")
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
	assert.Equal(t, CopySwapSettingMaxWALSenders, refusal.Setting)

	facts.usedWALSenders = facts.maxWALSenders - 1
	env.Held = CopySwapHeld{Slot: true}
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "a resume that streams its slot still needs two free senders")
	assert.Equal(t, CopySwapSettingMaxWALSenders, refusal.Setting)
}

// A finish-only resume asks no free slot, but a foreign slot under the
// route's name is still refused as a collision: the finish's drop would
// refuse that slot as not its own.
func TestRefuseCopySwapEnvironmentStillRefusesAForeignSlotForAFinishOnlyResume(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.foreignSlots = 1
	env.Held = CopySwapHeld{SwapCommitted: true, Slot: true}
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotCollision, refusal.Cause)
}

// A quiesced run decodes nothing, so a replica-level cluster with no free
// slot is sufficient for it; disk headroom for the shadow is required
// either way.
func TestRefuseCopySwapEnvironmentSkipsDecodingFactsWithoutLogicalDecoding(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.walLevel = "replica"
	facts.usedSlots = facts.maxReplicationSlots
	env.LogicalDecoding = false
	env.FreeDiskBytes = facts.totalBytes * copySwapDiskHeadroomFactor
	assert.Nil(t, refuseCopySwapEnvironment(facts, env))

	env.FreeDiskBytes--
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
}

// Free disk the caller did not measure is refused rather than assumed
// unlimited, and the boundary is inclusive: exactly the required bytes pass.
// No server setting governs disk, so a disk refusal names none.
func TestRefuseCopySwapEnvironmentRequiresMeasuredDisk(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	for _, unmeasured := range []int64{0, -1} {
		env.FreeDiskBytes = unmeasured
		refusal := refuseCopySwapEnvironment(facts, env)
		require.NotNil(t, refusal, unmeasured)
		assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
		assert.Empty(t, refusal.Setting)
		assert.NotEmpty(t, refusal.Detail)
	}

	env.FreeDiskBytes = facts.totalBytes*copySwapDiskHeadroomFactor + env.SlotLagCeilingBytes
	require.Nil(t, refuseCopySwapEnvironment(facts, env))
}

// A live run's slot may retain up to its lag ceiling of WAL on the same
// volume the shadow fills, so the ceiling counts against the free disk
// beside the shadow: here the shadow fits alone but not with the ceiling,
// and the refusal carries both figures. An offline run holds no slot, so
// the same sizes admit it; and a ceiling near the int64 limit is refused
// rather than overflowing the sum into a pass.
func TestRefuseCopySwapEnvironmentCountsTheSlotLagCeilingForALiveRun(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	shadow := facts.totalBytes * copySwapDiskHeadroomFactor
	env.SlotLagCeilingBytes = 1 << 30
	env.FreeDiskBytes = shadow + 512<<20

	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "the shadow fits in the free space alone, but not with a 1 GiB ceiling beside it")
	assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
	assert.Empty(t, refusal.Setting)
	assert.Equal(t, shadow+512<<20, refusal.FreeDiskBytes)
	assert.Equal(t, shadow, refusal.RequiredShadowBytes)
	assert.Equal(t, int64(1<<30), refusal.SlotLagCeilingBytes)

	env.LogicalDecoding = false
	assert.Nil(t, refuseCopySwapEnvironment(facts, env), "an offline run holds no slot, so the ceiling is not counted")

	env.LogicalDecoding = true
	env.FreeDiskBytes = shadow + env.SlotLagCeilingBytes
	assert.Nil(t, refuseCopySwapEnvironment(facts, env), "exactly the shadow plus the ceiling is admitted")

	env.FreeDiskBytes = math.MaxInt64
	env.SlotLagCeilingBytes = math.MaxInt64
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "a ceiling the volume cannot hold beside the shadow is refused, not overflowed")
	assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
	assert.Equal(t, int64(math.MaxInt64), refusal.SlotLagCeilingBytes)
}

// A caller of the exported preflight that leaves the ceiling unset gets the
// default the catch-up will enforce counted, not a shadow-only check, and a
// negative ceiling is refused rather than read as no WAL.
func TestRefuseCopySwapEnvironmentCountsTheDefaultCeilingWhenNoneIsSet(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	shadow := facts.totalBytes * copySwapDiskHeadroomFactor
	env.SlotLagCeilingBytes = 0
	env.FreeDiskBytes = shadow

	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "an unset ceiling is the default, which does not fit beside the shadow")
	assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
	assert.Equal(t, DefaultSlotLagCeiling, refusal.SlotLagCeilingBytes)

	env.FreeDiskBytes = shadow + DefaultSlotLagCeiling
	assert.Nil(t, refuseCopySwapEnvironment(facts, env), "the shadow plus the default ceiling is admitted")

	env.SlotLagCeilingBytes = -5
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal, "a negative ceiling is refused, not counted as no WAL")
	assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
	assert.Zero(t, refusal.FreeDiskBytes, "a refused ceiling is not a measured disk refusal")
}

// A live run whose free space does not cover even the shadow is refused once
// for the whole requirement, so the operator who raises the free space to the
// figure named is not refused again for the ceiling. An offline run at the
// same size counts no ceiling.
func TestLiveRefusalBelowTheShadowNamesTheWholeRequirement(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	shadow := facts.totalBytes * copySwapDiskHeadroomFactor
	env.SlotLagCeilingBytes = 1 << 30
	env.FreeDiskBytes = shadow - 1

	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseDiskHeadroom, refusal.Cause)
	assert.Equal(t, shadow-1, refusal.FreeDiskBytes)
	assert.Equal(t, shadow, refusal.RequiredShadowBytes)
	assert.Equal(t, int64(1<<30), refusal.SlotLagCeilingBytes)

	env.LogicalDecoding = false
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, shadow-1, refusal.FreeDiskBytes)
	assert.Equal(t, shadow, refusal.RequiredShadowBytes)
	assert.Zero(t, refusal.SlotLagCeilingBytes, "an offline run holds no slot")
}

// Enablement is decided before the slot name, the slot name before
// capacity, and capacity before disk, so an operator fixes the setting
// that gates everything else first.
func TestRefuseCopySwapEnvironmentDecidesEnablementFirst(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.walLevel = "minimal"
	facts.foreignSlots = 1
	facts.usedSlots = facts.maxReplicationSlots
	env.FreeDiskBytes = 0
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseLogicalDecodingUnavailable, refusal.Cause)

	facts.walLevel = "logical"
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotCollision, refusal.Cause)

	facts.foreignSlots = 0
	refusal = refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotHeadroom, refusal.Cause)
}

// A slot collision is a name the route cannot take, not a setting the
// operator can raise, so the refusal names no setting; a quiesced run
// creates no slot and is not refused by one.
func TestRefuseCopySwapEnvironmentSlotCollisionNamesNoSetting(t *testing.T) {
	facts, env := sufficientCopySwapEnvironment()
	facts.foreignSlots = 1
	refusal := refuseCopySwapEnvironment(facts, env)
	require.NotNil(t, refusal)
	assert.Equal(t, CopySwapCauseSlotCollision, refusal.Cause)
	assert.Empty(t, refusal.Setting)
	assert.NotEmpty(t, refusal.Detail)

	env.LogicalDecoding = false
	assert.Nil(t, refuseCopySwapEnvironment(facts, env))
}
