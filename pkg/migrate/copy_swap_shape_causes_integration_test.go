package migrate

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A table with three shapes copy-and-swap does not carry — FORCE ROW LEVEL
// SECURITY, an updated_at trigger, and a publication feeding change data
// capture — is refused by one run that names all three, each with its next
// step, so the operator does not learn them one run at a time. The verdict's
// own cause and class are still the first cause's, FORCE ROW LEVEL SECURITY,
// which the preflight decides before any dependent, so a consumer that reads
// only those sees what it saw before.
func TestCopyAndSwapRefusalReportsEveryShapeCauseInOneRun(t *testing.T) {
	f := newCopySwapFixture(t)
	f.exec(t, `
		CREATE TABLE {schema}.rls188 (
			id         bigint PRIMARY KEY,
			owner_name text NOT NULL,
			amount     integer,
			updated_at timestamptz
		)`)
	f.exec(t, `ALTER TABLE {schema}.rls188 ENABLE ROW LEVEL SECURITY`)
	f.exec(t, `ALTER TABLE {schema}.rls188 FORCE ROW LEVEL SECURITY`)
	f.exec(t, `CREATE POLICY own_rows ON {schema}.rls188 USING (owner_name = current_user)`)
	f.exec(t, `
		CREATE FUNCTION {schema}.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.updated_at := now();
			RETURN NEW;
		END $$`)
	f.exec(t, `
		CREATE TRIGGER rls188_set_updated_at
			BEFORE UPDATE ON {schema}.rls188
			FOR EACH ROW EXECUTE FUNCTION {schema}.set_updated_at()`)
	// Publication names are per database, which the fixture's schemas
	// share, so the publication takes the schema's name.
	publication := f.schema + "_pub188"
	f.exec(t, `CREATE PUBLICATION `+publication+` FOR TABLE {schema}.rls188`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DROP PUBLICATION IF EXISTS `+publication)
		assert.NoError(t, err)
	})

	opts := f.options()
	opts.CopySwap.BlockWrites = f.schema + ".rls188"
	v, err := f.run(t, `ALTER TABLE {schema}.rls188 ALTER COLUMN amount TYPE bigint`, opts)
	require.NoError(t, err, "a refusal is a verdict, not an error")

	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseForceRLS), v.Cause)

	var wire struct {
		Cause  string `json:"cause"`
		Causes []struct {
			Cause    string `json:"cause"`
			Class    string `json:"class"`
			Detail   string `json:"detail"`
			NextStep string `json:"next_step"`
		} `json:"causes"`
	}
	encoded, err := v.JSON()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(encoded), &wire))
	require.Len(t, wire.Causes, 3)
	assert.Equal(t, wire.Cause, wire.Causes[0].Cause, "the first listed cause is the verdict's own")

	rls, trigger, pub := wire.Causes[0], wire.Causes[1], wire.Causes[2]
	assert.Equal(t, "copy-and-swap-force-rls", rls.Cause)
	assert.Equal(t, "capability-boundary", rls.Class)
	assert.Contains(t, rls.NextStep, "copy-and-swap doesn't copy a table with FORCE ROW LEVEL SECURITY yet")

	assert.Equal(t, "copy-and-swap-triggers", trigger.Cause)
	assert.Equal(t, "capability-boundary", trigger.Class)
	assert.Equal(t, "the table has 1 user trigger (rls188_set_updated_at)", trigger.Detail)
	assert.Contains(t, trigger.NextStep, "copy-and-swap doesn't carry triggers yet, and trigger rls188_set_updated_at is on this table")

	assert.Equal(t, "copy-and-swap-publication-member", pub.Cause)
	assert.Equal(t, "capability-boundary", pub.Class)
	assert.Equal(t, "1 publication other than the engine's own publishes the table: "+publication, pub.Detail)
	assert.Contains(t, pub.NextStep, "publication "+publication+" publishes this table")

	assert.Contains(t, v.Detail, "copy-and-swap refuses the table shape for 3 reasons")
}
