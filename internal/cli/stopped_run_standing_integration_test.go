package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here stop a copy-and-swap run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// in verifying, add a column to orders by hand,
//
//	ALTER TABLE orders ADD COLUMN gift_note text
//
// and run the same migrate --json again. The shadow was built before the
// column existed, so the resume is refused as resume-source-changed, and
// the verdict's standing_run names what the stopped run leaves for a
// wrapper of --json to warn on: the shadow, the hold on the source, and
// the row's phase, read against the row the run left.

// refuseResumeOverAddedColumn adds gift_note to the fixture's orders by
// hand and runs the stopped retype again through migrate --json, returning
// the refused verdict.
func refuseResumeOverAddedColumn(t *testing.T, f discardFixture, blockWrites bool) verdict.Verdict {
	t.Helper()
	f.exec(t, `
		ALTER TABLE %s.orders
			ADD COLUMN gift_note text`)
	cmd := f.migrateCmd(blockWrites)
	cmd.JSON = true
	var out strings.Builder
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused, out.String())
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v), out.String())
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeSourceChanged), v.Cause, v.Detail)
	return v
}

// A live run holds a replication slot, which retains WAL on the server
// until a restart or a discard drops it; standing_run names that slot and
// its publication, and the refusal left both standing.
func TestMigrateJSONNamesTheSlotAStoppedLiveRunLeaves(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, false)
	require.NotEmpty(t, stopped.SlotName, "a live run names its slot")

	v := refuseResumeOverAddedColumn(t, f, false)
	assert.Equal(t, &verdict.StandingRun{
		Shadow:      pgx.Identifier{f.schema, stopped.ShadowTable}.Sanitize(),
		Hold:        verdict.StandingHoldSlot,
		Slot:        stopped.SlotName,
		Publication: pgx.Identifier{stopped.PublicationName}.Sanitize(),
		Phase:       "verifying",
	}, v.StandingRun)
	assert.False(t, v.WritesBlocked, "a live run places no write fence")
	assert.True(t, slotPresent(t, f.pool, stopped.SlotName), "the refusal left the stopped run's slot")
	assert.True(t, publicationPresent(t, f.pool, stopped.PublicationName), "the refusal left the stopped run's publication")
}

// A run that blocked writes holds the write fence instead, which refuses
// every write to orders; standing_run names the fence and no slot, and
// writes_blocked says the catalog shows the fence still standing.
func TestMigrateJSONNamesTheWriteFenceAStoppedBlockedWritesRunLeaves(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	require.Empty(t, stopped.SlotName, "a run that blocked writes holds no slot")

	v := refuseResumeOverAddedColumn(t, f, true)
	assert.Equal(t, &verdict.StandingRun{
		Shadow: pgx.Identifier{f.schema, stopped.ShadowTable}.Sanitize(),
		Hold:   verdict.StandingHoldWriteFence,
		Phase:  "verifying",
	}, v.StandingRun)
	assert.True(t, v.WritesBlocked, "the stopped run's fence still stands")
	var fenced *pgconn.PgError
	require.ErrorAs(t, f.insertOrder(t, 1001), &fenced, "the refusal left the write fence on orders")
	assert.Equal(t, "55006", fenced.Code)
}
