package migrate

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A parent key the attach cannot give the table is a refusal only while no
// step has given the table anything. The index step refuses the same key
// again for one added to the parent since, after the bound proof was added,
// and that stop is a failed verdict, whose detail says the earlier steps'
// work stays rather than that nothing was executed. The error is the real
// one the attach's check returns for a DEFERRABLE key.
func TestOnlineAttachRefusesAnUnsupportedParentKeyOnlyBeforeAnyStep(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.rooms (
			room integer NOT NULL,
			day date NOT NULL,
			CONSTRAINT rooms_room_day_key UNIQUE (room, day) DEFERRABLE
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.rooms_2027 (
			room integer,
			day date
		)`, schema))
	require.NoError(t, err)
	attach := fmt.Sprintf(`ALTER TABLE %s.rooms
		ATTACH PARTITION rooms_2027
		FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)
	_, keyErr := executor.AdmitAttachPartition(t.Context(), pool, attach, false)
	require.Equal(t, executor.CodeAttachPartitionIndexUnsupported, executor.OutcomeCode(keyErr))

	r, refused := onlineAttachRunRefusal(keyErr, nil)
	require.True(t, refused, "before any step the key is refused")
	assert.Equal(t, verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), r)

	proved := []executor.AttachPartitionStep{{Kind: executor.AttachPartitionStepBoundProof, Name: "rooms_2027_bound", Action: "added"}}
	_, refused = onlineAttachRunRefusal(keyErr, proved)
	assert.False(t, refused, "after the bound proof was added the same stop is not a refusal")

	st, err := statement.ParseOne(attach)
	require.NoError(t, err)
	v := onlineAttachFailureVerdict(st, executor.AttachPartitionReport{}, keyErr)
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeAttachPartitionIndexUnsupported), v.Code)
	assert.Contains(t, v.Detail, "what earlier steps gave the table stays")
}
