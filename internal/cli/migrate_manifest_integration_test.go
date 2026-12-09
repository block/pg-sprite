package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// parseManifestCommand writes files under a temporary schema directory,
// with schema.sql as the manifest, and parses migrate --manifest against it.
func parseManifestCommand(t *testing.T, url, schema string, files map[string]string, args ...string) (*MigrateCmd, error) {
	t.Helper()
	dir := t.TempDir()
	for name, sql := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(sql), 0o600))
	}
	root := New("test")
	parser, err := kong.New(root, kong.Vars{"version": "test"})
	require.NoError(t, err)
	argv := []string{"migrate", "--url", url, "--schema", schema, "--manifest", filepath.Join(dir, "schema.sql")}
	_, err = parser.Parse(append(argv, args...))
	return &root.Migrate, err
}

func manifestCommand(t *testing.T, url, schema string, files map[string]string, args ...string) *MigrateCmd {
	t.Helper()
	cmd, err := parseManifestCommand(t, url, schema, files, args...)
	require.NoError(t, err)
	return cmd
}

func manifestFiles() map[string]string {
	return map[string]string{
		"schema.sql":          "\\i types/mood.sql\n\\i tables/accounts.sql\n\\i tables/events.sql\n",
		"types/mood.sql":      "CREATE TYPE mood AS ENUM ('happy', 'sad');\n",
		"tables/accounts.sql": "CREATE TABLE accounts (id bigint PRIMARY KEY, mood mood NOT NULL);\n",
		"tables/events.sql":   "CREATE TABLE events (id bigint PRIMARY KEY, account_id bigint NOT NULL REFERENCES accounts (id));\n",
	}
}

// migrate --manifest converges every file in one run and prints each
// file's result under its path, and a second run reports every file
// converged with nothing to run. --json carries the same result.
func TestMigrateManifestConvergesAndReportsEachFile(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	var out strings.Builder
	require.NoError(t, manifestCommand(t, url, schema, manifestFiles()).run(t.Context(), &out))
	text := out.String()
	for _, path := range []string{"types/mood.sql", "tables/accounts.sql", "tables/events.sql"} {
		assert.Contains(t, text, path)
	}
	assert.Less(t, strings.Index(text, "types/mood.sql"), strings.Index(text, "tables/accounts.sql"), "files print in load order")
	assert.Contains(t, text, "every one of the 3 files converged")

	out.Reset()
	require.NoError(t, manifestCommand(t, url, schema, manifestFiles(), "--json").run(t.Context(), &out))
	var result migrate.ManifestResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	require.Len(t, result.Files, 3)
	for _, f := range result.Files {
		require.NotNil(t, f.Result, f.Path)
		assert.Empty(t, f.Result.Plan.Statements, "%s is already converged", f.Path)
	}
	assert.Contains(t, result.Detail, "running 0 planned statements")
}

// A manifest with a file the parser refuses exits 2 and prints that file's
// refusal; nothing ran.
func TestMigrateManifestRefusesAnUnsupportedFile(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	files := manifestFiles()
	files["schema.sql"] += "\\i views/live.sql\n"
	files["views/live.sql"] = "CREATE VIEW live AS SELECT 1 AS one;\n"

	var out strings.Builder
	err = manifestCommand(t, url, schema, files).run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Contains(t, out.String(), "views/live.sql")
	assert.Contains(t, out.String(), "views/live.sql is refused, so no file in the manifest ran")
}

// A manifest line the reader does not take fails before connecting, naming
// the manifest, the line, and why.
func TestMigrateManifestNamesTheLineItDoesNotTake(t *testing.T) {
	files := manifestFiles()
	files["schema.sql"] += "CREATE TABLE inline (id int);\n"
	err := manifestCommand(t, "postgres://localhost:1/none", "public", files).run(t.Context(), &strings.Builder{})
	require.ErrorIs(t, err, migrate.ErrManifestLine)
	assert.Contains(t, err.Error(), "schema.sql")
	assert.Contains(t, err.Error(), "line 4")
}

// Flags that tune one file's plan are refused with --manifest, pointing at
// --desired for that file.
func TestMigrateManifestRefusesPerFileFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--dry-run"},
		{"--allow-destructive", "public.accounts"},
		{"--expect-fingerprint", "sha256:00"},
	} {
		t.Run(args[0], func(t *testing.T) {
			_, err := parseManifestCommand(t, "postgres://localhost:1/none", "public", manifestFiles(), args...)
			require.EqualError(t, err, "migrate: "+args[0]+" cannot be combined with --manifest: run the file it applies to with --desired instead")
		})
	}
}
