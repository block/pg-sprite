package migrate

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// newReplicaCopySwapFixture is newCopySwapFixture on a server of the test's
// own at wal_level = replica, which cannot host a logical slot: a shared
// PG_DSN server may run with logical decoding on.
func newReplicaCopySwapFixture(t *testing.T, serverURL string) copySwapFixture {
	t.Helper()
	cfg := dbconn.Config{URL: serverURL, MaxConnsFloor: CopySwapMinConns(copier.Options{})}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return copySwapFixture{cfg: cfg, pool: pool, schema: testutil.NewSchema(t, pool)}
}

// copySwapWireCause is one entry of a verdict's causes as its JSON carries
// it, so the tests read the contract a consumer reads.
type copySwapWireCause struct {
	Cause    string `json:"cause"`
	Class    string `json:"class"`
	Detail   string `json:"detail"`
	NextStep string `json:"next_step"`
	Advisory bool   `json:"advisory"`
}

func wireCauses(t *testing.T, v verdict.Verdict) []copySwapWireCause {
	t.Helper()
	encoded, err := v.JSON()
	require.NoError(t, err)
	var wire struct {
		Causes []copySwapWireCause `json:"causes"`
	}
	require.NoError(t, json.Unmarshal([]byte(encoded), &wire))
	return wire.Causes
}

// The environment check needs the shape proof, so it runs only once the
// table's shape passes. A table refused for its shape on a server that
// cannot decode WAL would otherwise take two runs to learn both: the
// trigger first, then, after the trigger is dealt with, that a live run
// needs wal_level = logical, a setting that takes a server restart. On
// wal_level = replica:
//
//   - a live run on a table with a trigger is refused for the trigger, its
//     verdict's own cause, and also lists the missing logical decoding,
//     marked advisory, read without the proof;
//   - the same run with the table's writes blocked decodes no WAL, so it
//     lists the trigger alone;
//   - a live run on a table whose shape passes meets the proof-gated
//     environment refusal itself, with no causes list.
func TestCopyAndSwapShapeRefusalPreviewsTheEnvironment(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=replica")

	createAudited := func(t *testing.T, f copySwapFixture) {
		t.Helper()
		f.exec(t, `
			CREATE TABLE {schema}.audited (
				id         bigint PRIMARY KEY,
				amount     integer,
				updated_at timestamptz
			)`)
		f.exec(t, `
			CREATE FUNCTION {schema}.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				NEW.updated_at := now();
				RETURN NEW;
			END $$`)
		f.exec(t, `
			CREATE TRIGGER audited_set_updated_at
				BEFORE UPDATE ON {schema}.audited
				FOR EACH ROW EXECUTE FUNCTION {schema}.set_updated_at()`)
	}

	t.Run("live run lists the trigger, then the missing logical decoding as advisory", func(t *testing.T) {
		f := newReplicaCopySwapFixture(t, serverURL)
		createAudited(t, f)
		opts := f.options()
		opts.CopySwap.BlockWrites = ""

		v, err := f.run(t, `ALTER TABLE {schema}.audited ALTER COLUMN amount TYPE bigint`, opts)
		require.NoError(t, err, "a refusal is a verdict, not an error")
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), v.Cause, "the shape cause stays the verdict's own")
		assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)

		causes := wireCauses(t, v)
		require.Len(t, causes, 2)
		trigger, decoding := causes[0], causes[1]
		assert.Equal(t, "copy-and-swap-triggers", trigger.Cause)
		assert.False(t, trigger.Advisory, "the shape check decided the trigger")

		assert.Equal(t, "copy-and-swap-logical-decoding-unavailable", decoding.Cause)
		assert.Equal(t, "environmental", decoding.Class)
		assert.True(t, decoding.Advisory, "the environment check did not run; a preview found it")
		assert.Equal(t, "wal_level is replica; set wal_level = logical (a restart-only setting)", decoding.Detail)
		assert.Contains(t, decoding.NextStep, "set wal_level = logical, which takes effect only after a server restart")
		assert.Contains(t, decoding.NextStep, "the full environment check runs once the table's shape passes")

		assert.Contains(t, v.Detail, "a preview of the environment check, which runs once the shape passes, also found: copy-and-swap-logical-decoding-unavailable")
	})

	t.Run("run with the table's writes blocked lists the trigger alone", func(t *testing.T) {
		f := newReplicaCopySwapFixture(t, serverURL)
		createAudited(t, f)
		opts := f.options()
		opts.CopySwap.BlockWrites = f.schema + ".audited"

		v, err := f.run(t, `ALTER TABLE {schema}.audited ALTER COLUMN amount TYPE bigint`, opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCauseTriggers), v.Cause)

		causes := wireCauses(t, v)
		require.Len(t, causes, 1, "an offline run decodes no WAL, so it needs no logical decoding")
		assert.Equal(t, "copy-and-swap-triggers", causes[0].Cause)
		assert.False(t, causes[0].Advisory)
		assert.NotContains(t, v.Detail, "a preview of the environment check")
	})

	t.Run("live run on a table whose shape passes meets the environment refusal itself", func(t *testing.T) {
		f := newReplicaCopySwapFixture(t, serverURL)
		f.createOrders(t)
		opts := f.options()
		opts.CopySwap.BlockWrites = ""

		v, err := f.run(t, `ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`, opts)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCauseLogicalDecodingUnavailable), v.Cause)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, "copy-and-swap refuses the environment (copy-and-swap-logical-decoding-unavailable): wal_level is replica; set wal_level = logical (a restart-only setting)", v.Detail)
		assert.Empty(t, v.Causes, "an environment refusal carries no causes list")
	})
}
