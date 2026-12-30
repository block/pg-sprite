package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// desiredShapeCausesWire is the part of migrate --desired --json a host
// reads to branch on every copy-and-swap shape cause.
type desiredShapeCausesWire struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	Class   string `json:"class"`
	Cause   string `json:"cause"`
	Causes  []struct {
		Cause    string `json:"cause"`
		Class    string `json:"class"`
		Detail   string `json:"detail"`
		NextStep string `json:"next_step"`
		Advisory bool   `json:"advisory"`
	} `json:"causes"`
	Verdicts []json.RawMessage `json:"verdicts"`
}

// runDesiredRefused runs cmd, which must end in a refusal, and returns its
// JSON result both as the host's wire shape and as the typed result.
func runDesiredRefused(t *testing.T, cmd *MigrateCmd) (desiredShapeCausesWire, migrate.DesiredResult) {
	t.Helper()
	var out strings.Builder
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var wire desiredShapeCausesWire
	require.NoError(t, json.Unmarshal([]byte(out.String()), &wire))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	return wire, result
}

// shapeCausesFixture gives table, already created in schema, the shapes
// copy-and-swap does not carry beyond its own definition: FORCE ROW LEVEL
// SECURITY under a policy, an updated_at trigger, and a publication feeding
// change data capture. It returns the publication's name, which is per
// database, so it takes the schema's.
func shapeCausesFixture(t *testing.T, pool *pgxpool.Pool, schema, table string) string {
	t.Helper()
	publication := schema + "_pub"
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %[1]s.%[2]s ENABLE ROW LEVEL SECURITY;
		ALTER TABLE %[1]s.%[2]s FORCE ROW LEVEL SECURITY;
		CREATE POLICY own_rows ON %[1]s.%[2]s USING (owner_name = current_user);
		CREATE FUNCTION %[1]s.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.updated_at := now();
			RETURN NEW;
		END $$;
		CREATE TRIGGER %[2]s_set_updated_at
			BEFORE UPDATE ON %[1]s.%[2]s
			FOR EACH ROW EXECUTE FUNCTION %[1]s.set_updated_at();
		CREATE PUBLICATION %[3]s FOR TABLE %[1]s.%[2]s`, schema, table, publication))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `DROP PUBLICATION IF EXISTS `+publication)
		assert.NoError(t, err)
	})
	return publication
}

// A desired file that widens a column routes the retype to copy-and-swap,
// whose preflight refuses the whole plan at admission for the table's
// shape: FORCE ROW LEVEL SECURITY, a trigger, and a publication. The JSON
// result lists all three under causes, each with its class, the objects
// behind it, and its next step, so a host branches on every cause without
// parsing detail. cause and class stay the first cause's, FORCE ROW LEVEL
// SECURITY, which the preflight decides before any dependent. The file
// declares no row security, so the plan leaves the table's policies alone.
// The server decodes WAL, so the environment preview finds nothing to list
// after the shape causes.
func TestMigrateDesiredCopySwapShapeRefusalListsEveryCause(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.ledger (
			id         bigint PRIMARY KEY,
			owner_name text NOT NULL,
			amount     integer,
			updated_at timestamptz
		)`, schema))
	require.NoError(t, err)
	publication := shapeCausesFixture(t, pool, schema, "ledger")

	wire, _ := runDesiredRefused(t, desiredCommand(t, url, schema, `CREATE TABLE ledger (
 id bigint PRIMARY KEY,
 owner_name text NOT NULL,
 amount bigint,
 updated_at timestamptz
 );`, "--copy-and-swap", "--free-disk", "1TiB"))

	assert.Equal(t, "refused", wire.Outcome)
	assert.Equal(t, "copy-and-swap-refused", wire.Reason)
	assert.Equal(t, "capability-boundary", wire.Class)
	assert.Equal(t, "copy-and-swap-force-rls", wire.Cause, "the primary cause is unchanged")
	assert.Empty(t, wire.Verdicts, "whole-plan admission runs no statement")
	require.Len(t, wire.Causes, 3)

	rls, trigger, pub := wire.Causes[0], wire.Causes[1], wire.Causes[2]
	assert.Equal(t, "copy-and-swap-force-rls", rls.Cause)
	assert.Equal(t, "capability-boundary", rls.Class)
	assert.Equal(t, "the table has FORCE ROW LEVEL SECURITY; the owner-run copier would be subject to its policies", rls.Detail)
	assert.Contains(t, rls.NextStep, "copy-and-swap doesn't copy a table with FORCE ROW LEVEL SECURITY yet")

	assert.Equal(t, "copy-and-swap-triggers", trigger.Cause)
	assert.Equal(t, "capability-boundary", trigger.Class)
	assert.Equal(t, "the table has 1 user trigger (ledger_set_updated_at)", trigger.Detail)
	assert.Contains(t, trigger.NextStep, "trigger ledger_set_updated_at is on this table")

	assert.Equal(t, "copy-and-swap-publication-member", pub.Cause)
	assert.Equal(t, "capability-boundary", pub.Class)
	assert.Equal(t, "1 publication other than the engine's own publishes the table: "+publication, pub.Detail)
	assert.Contains(t, pub.NextStep, "publication "+publication+" publishes this table")
}

// A desired-state dry run reads a partitioned table's copy-and-swap
// refusal at admission, as the run does, and its JSON result carries the
// same causes: here FORCE ROW LEVEL SECURITY first, then the trigger and
// the publication. The tree check admits a root as a partitioned table, so
// no cause names it one. The dry run opens the route with
// --copy-and-swap as the run does, so the two report the same result,
// causes included. The server decodes WAL, so neither lists an advisory
// environment cause.
func TestMigrateDesiredDryRunListsEveryCopySwapShapeCauseLikeTheRun(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id         bigint PRIMARY KEY,
			owner_name text NOT NULL,
			note       text,
			updated_at timestamptz
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events
			FOR VALUES FROM (0) TO (1000000)`, schema))
	require.NoError(t, err)
	shapeCausesFixture(t, pool, schema, "events")
	desired := `CREATE TABLE events (
 id bigint PRIMARY KEY,
 owner_name text NOT NULL,
 note varchar(10),
 updated_at timestamptz
 ) PARTITION BY RANGE (id);`

	dryWire, dryRun := runDesiredRefused(t, desiredCommand(t, url, schema, desired, "--dry-run", "--copy-and-swap"))
	_, applied := runDesiredRefused(t, desiredCommand(t, url, schema, desired, "--copy-and-swap", "--free-disk", "1TiB"))

	assert.Equal(t, verdict.Cause(preflight.CopySwapCauseForceRLS), dryRun.Cause, "the primary cause is unchanged")
	causes := make([]string, len(dryWire.Causes))
	for i, c := range dryWire.Causes {
		causes[i] = c.Cause
	}
	assert.Equal(t, []string{
		"copy-and-swap-force-rls",
		"copy-and-swap-triggers",
		"copy-and-swap-publication-member",
	}, causes)
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
}
