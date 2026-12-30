package cli

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The copy-and-swap environment check needs the shape proof, so it runs only
// once the table's shape passes. Desired-state execution takes no
// block-writes acknowledgement, so its run always decodes WAL: on a server at
// wal_level = replica, a plan refused whole for its table's shape would
// otherwise take two runs to learn that the server needs wal_level = logical,
// a setting that takes a restart. The refusal lists it after the shape
// causes, marked advisory, as a live migrate --alter run does.
//
//   - A desired file that widens a column of a table with an updated_at
//     trigger is refused at admission for the trigger, then lists the missing
//     logical decoding as advisory.
//   - The desired-state dry run reads the copy-and-swap shape of a partition
//     tree's root, which the tree check refuses for its composite key, and its
//     result, advisory cause included, is the run's.
func TestMigrateDesiredCopySwapShapeRefusalPreviewsTheEnvironment(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=replica")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	t.Run("run lists the trigger, then the missing logical decoding as advisory", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.audited (
				id         bigint PRIMARY KEY,
				amount     integer,
				updated_at timestamptz
			);
			CREATE FUNCTION %[1]s.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				NEW.updated_at := now();
				RETURN NEW;
			END $$;
			CREATE TRIGGER audited_set_updated_at
				BEFORE UPDATE ON %[1]s.audited
				FOR EACH ROW EXECUTE FUNCTION %[1]s.set_updated_at()`, schema))
		require.NoError(t, err)

		wire, result := runDesiredRefused(t, desiredCommand(t, url, schema, `CREATE TABLE audited (
 id bigint PRIMARY KEY,
 amount bigint,
 updated_at timestamptz
 );`, "--copy-and-swap", "--free-disk", "1TiB"))

		assert.Equal(t, "refused", wire.Outcome)
		assert.Equal(t, "copy-and-swap-refused", wire.Reason)
		assert.Equal(t, "copy-and-swap-triggers", wire.Cause, "the shape cause stays the result's own")
		assert.Equal(t, "capability-boundary", wire.Class)
		assert.Empty(t, wire.Verdicts, "whole-plan admission runs no statement")
		require.Len(t, wire.Causes, 2)

		trigger, decoding := wire.Causes[0], wire.Causes[1]
		assert.Equal(t, "copy-and-swap-triggers", trigger.Cause)
		assert.False(t, trigger.Advisory, "the shape check decided the trigger")

		assert.Equal(t, "copy-and-swap-logical-decoding-unavailable", decoding.Cause)
		assert.Equal(t, "environmental", decoding.Class)
		assert.True(t, decoding.Advisory, "the environment check did not run; a preview found it")
		assert.Equal(t, "wal_level is replica; set wal_level = logical (a restart-only setting)", decoding.Detail)
		assert.Contains(t, decoding.NextStep, "set wal_level = logical, which takes effect only after a server restart")
		assert.Contains(t, decoding.NextStep, "or run each planned statement with migrate --alter --block-writes "+schema+".audited",
			"the desired door takes no block-writes acknowledgement, so it names the imperative one")
		assert.Contains(t, decoding.NextStep, "the full environment check runs once the table's shape passes")

		assert.Contains(t, result.Detail, "a preview of the environment check, which runs once the shape passes, also found: copy-and-swap-logical-decoding-unavailable")
	})

	t.Run("dry run of a partitioned table reports the run's advisory cause", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.events (
				id      bigint NOT NULL,
				created date NOT NULL,
				note    text,
				PRIMARY KEY (id, created)
			) PARTITION BY RANGE (created);
			CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`, schema))
		require.NoError(t, err)
		desired := `CREATE TABLE events (
 id bigint NOT NULL,
 created date NOT NULL,
 note varchar(10),
 PRIMARY KEY (id, created)
 ) PARTITION BY RANGE (created);`

		dryWire, dryRun := runDesiredRefused(t, desiredCommand(t, url, schema, desired, "--dry-run", "--copy-and-swap"))
		_, applied := runDesiredRefused(t, desiredCommand(t, url, schema, desired, "--copy-and-swap", "--free-disk", "1TiB"))

		require.Len(t, dryWire.Causes, 2)
		assert.Equal(t, "copy-and-swap-pk-unsupported", dryWire.Causes[0].Cause)
		assert.False(t, dryWire.Causes[0].Advisory)
		assert.Equal(t, "copy-and-swap-logical-decoding-unavailable", dryWire.Causes[1].Cause)
		assert.True(t, dryWire.Causes[1].Advisory)
		assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
	})
}

// On a server that decodes WAL, a physical replication slot already holds the
// name the run's slot would take, which the run derives from the database,
// the plan's schema, and its table. A desired file that widens a column of a
// table with an updated_at trigger is refused for the trigger, and the
// refusal lists the slot collision as advisory, naming the slot to drop: the
// preview reads the plan's own schema and table.
func TestMigrateDesiredCopySwapShapeRefusalPreviewsASlotCollision(t *testing.T) {
	url := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.audited (
			id         bigint PRIMARY KEY,
			amount     integer,
			updated_at timestamptz
		);
		CREATE FUNCTION %[1]s.set_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.updated_at := now();
			RETURN NEW;
		END $$;
		CREATE TRIGGER audited_set_updated_at
			BEFORE UPDATE ON %[1]s.audited
			FOR EACH ROW EXECUTE FUNCTION %[1]s.set_updated_at()`, schema))
	require.NoError(t, err)
	var database string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_database()`).Scan(&database))
	slot := preflight.CopySwapDecodingName(database, schema, "audited")
	_, err = pool.Exec(t.Context(), `SELECT pg_create_physical_replication_slot($1)`, slot)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot($1)`, slot)
		if err != nil {
			t.Logf("drop replication slot %s: %v", slot, err)
		}
	})

	wire, _ := runDesiredRefused(t, desiredCommand(t, url, schema, `CREATE TABLE audited (
 id bigint PRIMARY KEY,
 amount bigint,
 updated_at timestamptz
 );`, "--copy-and-swap", "--free-disk", "1TiB"))

	assert.Equal(t, "copy-and-swap-triggers", wire.Cause, "the shape cause stays the result's own")
	require.Len(t, wire.Causes, 2)
	assert.Equal(t, "copy-and-swap-triggers", wire.Causes[0].Cause)
	assert.False(t, wire.Causes[0].Advisory)
	collision := wire.Causes[1]
	assert.Equal(t, "copy-and-swap-slot-collision", collision.Cause)
	assert.True(t, collision.Advisory)
	assert.Contains(t, collision.NextStep, "drop replication slot "+slot)
}
