package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The preview reports every decoding fact that falls short, not only the
// first: a replica-level server with a foreign slot of the derived name, no
// free slot, and no free WAL sender gets four advisories, in the order the
// environment check decides them, each with the setting to change and the
// note that the full check runs once the shape passes.
func TestPreviewCopySwapDecodingReportsEveryShortfall(t *testing.T) {
	facts, _ := sufficientCopySwapEnvironment()
	f := facts.copySwapDecodingFacts
	f.walLevel = "replica"
	f.foreignSlots = 1
	f.usedSlots = f.maxReplicationSlots
	f.usedWALSenders = f.maxWALSenders

	advisories, err := previewCopySwapDecoding(f)
	require.NoError(t, err)
	require.Len(t, advisories, 4)

	type entry struct {
		Cause   CopySwapRefusalCause
		Setting CopySwapSetting
	}
	var got []entry
	for _, a := range advisories {
		got = append(got, entry{a.Cause, a.Setting})
		assert.NotEmpty(t, a.Detail, a.Cause)
		assert.Contains(t, a.NextStep, "run the change with the table's writes blocked", a.Cause)
		assert.Contains(t, a.NextStep, copySwapPreviewNote, a.Cause)
	}
	assert.Equal(t, []entry{
		{CopySwapCauseLogicalDecodingUnavailable, CopySwapSettingWALLevel},
		{CopySwapCauseSlotCollision, ""},
		{CopySwapCauseSlotHeadroom, CopySwapSettingMaxReplicationSlots},
		{CopySwapCauseSlotHeadroom, CopySwapSettingMaxWALSenders},
	}, got)
	assert.Equal(t, "wal_level is replica; set wal_level = logical (a restart-only setting)", advisories[0].Detail,
		"the advisory's detail is the environment refusal's own")
	assert.Contains(t, advisories[1].NextStep, "drop replication slot "+f.slotName)
}

// Where the server carries the RDS parameter, the logical decoding advisory
// names it, as the environment refusal does.
func TestPreviewCopySwapDecodingNamesTheRDSParameter(t *testing.T) {
	facts, _ := sufficientCopySwapEnvironment()
	f := facts.copySwapDecodingFacts
	f.walLevel = "replica"
	f.rdsParameterPresent = true

	advisories, err := previewCopySwapDecoding(f)
	require.NoError(t, err)
	require.Len(t, advisories, 1)
	assert.Equal(t, CopySwapCauseLogicalDecodingUnavailable, advisories[0].Cause)
	assert.Equal(t, CopySwapSettingRDSLogicalReplication, advisories[0].Setting)
	assert.Contains(t, advisories[0].NextStep, "set rds.logical_replication = 1 in the parameter group")
}

// A server that can carry a decoding run gets no advisory.
func TestPreviewCopySwapDecodingIsEmptyForASufficientServer(t *testing.T) {
	facts, _ := sufficientCopySwapEnvironment()
	advisories, err := previewCopySwapDecoding(facts.copySwapDecodingFacts)
	require.NoError(t, err)
	assert.Empty(t, advisories)
}

// A run that blocks the table's writes decodes no WAL, so the preview has
// nothing to ask of the server and reads nothing: the nil pool is never
// touched.
func TestPreviewCopySwapEnvironmentReadsNothingForAQuiescedRun(t *testing.T) {
	advisories, err := PreviewCopySwapEnvironment(t.Context(), nil, "public", "orders", false)
	require.NoError(t, err)
	assert.Empty(t, advisories)
}
