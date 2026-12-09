package migrate_test

import (
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// buzzLikeManifest is a schema directory in load order: an enum type and a
// sequence, then a table that uses the type, then a table with a foreign
// key to the first.
func buzzLikeManifest() fstest.MapFS {
	return fstest.MapFS{
		"schema.sql": {Data: []byte("-- load order\n\\i types/mood.sql\n\\i sequences/ticket.sql\n" +
			"\\i tables/accounts.sql\n\\i tables/events.sql\n")},
		"types/mood.sql":       {Data: []byte("CREATE TYPE mood AS ENUM ('happy', 'sad');\n")},
		"sequences/ticket.sql": {Data: []byte("CREATE SEQUENCE ticket AS bigint START 1000;\n")},
		"tables/accounts.sql": {Data: []byte("CREATE TABLE accounts (\n  id bigint PRIMARY KEY,\n  mood mood NOT NULL DEFAULT 'happy'\n);\n" +
			"CREATE INDEX accounts_mood_idx ON accounts (mood);\n")},
		"tables/events.sql": {Data: []byte("CREATE TABLE events (\n  id bigint PRIMARY KEY,\n" +
			"  account_id bigint NOT NULL REFERENCES accounts (id)\n);\n")},
	}
}

func runManifest(t *testing.T, pool *pgxpool.Pool, schema string, fsys fstest.MapFS) migrate.ManifestResult {
	t.Helper()
	m, err := migrate.ReadManifest(fsys, "schema.sql")
	require.NoError(t, err)
	result, err := migrate.RunManifest(t.Context(), pool, migrate.ManifestRequest{Schema: schema, Manifest: m}, runOptions())
	require.NoError(t, err)
	return result
}

func relationCount(t *testing.T, pool *pgxpool.Pool, schema string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1`, schema).Scan(&n))
	return n
}

// A manifest run on an empty schema converges every file in load order on
// one pool: the type and the sequence exist before the tables that need
// them, and the foreign key binds to the table created before it. A second
// run of the same manifest finds every file converged and runs nothing.
func TestRunManifestConvergesEveryFileInOrder(t *testing.T) {
	pool := enumPool(t)
	schema := testutil.NewSchema(t, pool)

	result := runManifest(t, pool, schema, buzzLikeManifest())
	require.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	paths := make([]string, 0, len(result.Files))
	for _, f := range result.Files {
		paths = append(paths, f.Path)
		require.NotNil(t, f.Result, f.Path)
		assert.Equal(t, verdict.OutcomeExecuted, f.Result.Outcome, "%s: %s", f.Path, f.Result.Detail)
		assert.NotEmpty(t, f.Result.Plan.Statements, "%s plans its create", f.Path)
	}
	assert.Equal(t, []string{"types/mood.sql", "sequences/ticket.sql", "tables/accounts.sql", "tables/events.sql"}, paths)
	assert.Contains(t, result.Detail, "every one of the 4 files converged")

	var references string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT confrelid::regclass::text FROM pg_catalog.pg_constraint
		WHERE conrelid = ($1 || '.events')::regclass AND contype = 'f'`, schema).Scan(&references))
	assert.Equal(t, schema+".accounts", references)
	assert.Equal(t, int64(1000), liveSequence(t, pool, schema, "ticket").start)

	again := runManifest(t, pool, schema, buzzLikeManifest())
	require.Equal(t, verdict.OutcomeExecuted, again.Outcome, again.Detail)
	for _, f := range again.Files {
		require.NotNil(t, f.Result, f.Path)
		assert.Empty(t, f.Result.Plan.Statements, "%s is already converged", f.Path)
	}
	assert.Contains(t, again.Detail, "running 0 planned statements")
}

// A file the parser refuses, or two files that declare one name, refuse
// the manifest before anything runs: the schema is left as it was, and the
// refusal names the file.
func TestRunManifestRefusesBeforeAnythingRuns(t *testing.T) {
	pool := enumPool(t)

	t.Run("a refused file", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		fsys := buzzLikeManifest()
		fsys["schema.sql"] = &fstest.MapFile{Data: append(fsys["schema.sql"].Data, []byte("\\i views/live.sql\n")...)}
		fsys["views/live.sql"] = &fstest.MapFile{Data: []byte("CREATE VIEW live AS SELECT 1 AS one;\n")}

		result := runManifest(t, pool, schema, fsys)
		assert.Equal(t, verdict.OutcomeRefused, result.Outcome)
		require.Len(t, result.Files, 1)
		assert.Equal(t, "views/live.sql", result.Files[0].Path)
		require.NotNil(t, result.Files[0].Refusal)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, result.Files[0].Refusal.Reason)
		assert.Equal(t, "views/live.sql is refused, so no file in the manifest ran", result.Detail)
		assert.Zero(t, relationCount(t, pool, schema), "nothing was created")
	})

	t.Run("one name in two files", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		fsys := buzzLikeManifest()
		fsys["schema.sql"] = &fstest.MapFile{Data: append(fsys["schema.sql"].Data, []byte("\\i tables/accounts_v2.sql\n")...)}
		fsys["tables/accounts_v2.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE accounts (id bigint PRIMARY KEY, note text);\n")}

		result := runManifest(t, pool, schema, fsys)
		assert.Equal(t, verdict.OutcomeRefused, result.Outcome)
		require.Len(t, result.Files, 1)
		require.NotNil(t, result.Files[0].Refusal)
		assert.Equal(t, "tables/accounts.sql and tables/accounts_v2.sql both declare accounts, and a name belongs to one file; "+
			"nothing was planned or executed", result.Files[0].Refusal.Detail)
		assert.Zero(t, relationCount(t, pool, schema), "nothing was created")
	})
}

// A file whose run is refused stops the manifest there: the files before
// it stay converged, the refused file's result says why, and the files
// after it do not run. Here a file drops a column a first run created,
// which a desired-state run never does without a pinned plan.
func TestRunManifestStopsAtTheFirstRefusedRun(t *testing.T) {
	pool := enumPool(t)
	schema := testutil.NewSchema(t, pool)
	require.Equal(t, verdict.OutcomeExecuted, runManifest(t, pool, schema, buzzLikeManifest()).Outcome)

	fsys := buzzLikeManifest()
	fsys["tables/accounts.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE accounts (id bigint PRIMARY KEY);\n")}
	fsys["tables/events.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE events (\n  id bigint PRIMARY KEY,\n" +
		"  account_id bigint NOT NULL REFERENCES accounts (id),\n  note text\n);\n")}

	result := runManifest(t, pool, schema, fsys)
	assert.Equal(t, verdict.OutcomeRefused, result.Outcome)
	require.Len(t, result.Files, 3, "the files after the refused one are not listed")
	refused := result.Files[2]
	assert.Equal(t, "tables/accounts.sql", refused.Path)
	require.NotNil(t, refused.Result)
	assert.Equal(t, verdict.ReasonDestructiveChange, refused.Result.Reason)
	assert.Contains(t, result.Detail, "tables/accounts.sql was refused")
	assert.Contains(t, result.Detail, "the 2 files before it converged, and the 1 file after it did not run")

	var notes int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_catalog.pg_attribute
		WHERE attrelid = ($1 || '.events')::regclass AND attname = 'note'`, schema).Scan(&notes))
	assert.Zero(t, notes, "the file after the refused one did not run")
}
