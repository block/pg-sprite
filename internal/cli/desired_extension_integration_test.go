package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Buzz declares pgcrypto in a file of its own, with IF NOT EXISTS. Against
// a database without pgcrypto, diff prints a plan with one create-extension
// statement and installs nothing, migrate --desired installs it in the
// target schema, and diff then reports the extension converged in every
// format.
func TestDesiredExtensionFileDiffsAndConverges(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	const file = "-- gen_random_uuid() and digest()\nCREATE EXTENSION IF NOT EXISTS pgcrypto;\n"

	diff := newDiffCmd(t, url, schema, file)
	diff.JSON = true
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, plan.FormatVersion, report.FormatVersion)
	assert.Equal(t, "pgcrypto", report.Extension)
	assert.Empty(t, report.Table)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeCreateExtension, report.Statements[0].Kind)
	assert.Equal(t, fmt.Sprintf("CREATE EXTENSION pgcrypto SCHEMA %s", schema), report.Statements[0].SQL)
	_, err = schemadiff.IntrospectExtension(t.Context(), pool, "pgcrypto")
	require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange, "diff installs nothing")

	migrateCmd := desiredCommand(t, url, schema, file)
	out.Reset()
	require.NoError(t, migrateCmd.run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	assert.Len(t, result.Verdicts, 1)
	live, err := schemadiff.IntrospectExtension(t.Context(), pool, "pgcrypto")
	require.NoError(t, err)
	assert.Equal(t, schema, live.Schema)

	diff.JSON, diff.SQL = false, true
	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out))
	assert.Equal(t, "-- no changes: extension pgcrypto is installed with every attribute the file declares\n", out.String())

	diff.SQL = false
	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out))
	assert.Contains(t, out.String(), "extension pgcrypto")
	assert.Contains(t, out.String(), "no changes; the extension is installed with every attribute the file declares")
}

// An extension file that installs citext in an extensions schema, then a
// table file that names citext bare: --extension-schema resolves the table
// file's names as it always has, and has no effect on the extension file,
// whose plan is the same with the flag as without it.
func TestDesiredExtensionFileLeavesExtensionSchemaUnchanged(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), "CREATE SCHEMA extensions")
	require.NoError(t, err)
	schema := testutil.NewSchema(t, pool)
	const extensionFile = "CREATE EXTENSION citext SCHEMA extensions;\n"

	plans := make([]plan.Report, 2)
	for i, args := range [][]string{nil, {"--extension-schema", "extensions"}} {
		var out strings.Builder
		require.NoError(t, desiredCommand(t, url, schema, extensionFile, append([]string{"--dry-run"}, args...)...).run(t.Context(), &out))
		require.NoError(t, json.Unmarshal([]byte(out.String()), &plans[i]))
	}
	assert.Equal(t, plans[0].Statements, plans[1].Statements, "--extension-schema does not change an extension file's plan")
	assert.Equal(t, plans[0].Fingerprint, plans[1].Fingerprint)
	require.Len(t, plans[0].Statements, 1)
	assert.Equal(t, "CREATE EXTENSION citext SCHEMA extensions", plans[0].Statements[0].SQL)

	var out strings.Builder
	require.NoError(t, desiredCommand(t, url, schema, extensionFile, "--extension-schema", "extensions").run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	require.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)

	const table = `CREATE TABLE accounts (
 id int PRIMARY KEY,
 email citext NOT NULL
 );`
	out.Reset()
	require.NoError(t, desiredCommand(t, url, schema, table, "--extension-schema", "extensions").run(t.Context(), &out))
	result = migrate.DesiredResult{}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	require.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "accounts")
	require.NoError(t, err)
	require.Len(t, live.Columns, 2)
	assert.Equal(t, "extensions.citext", live.Columns[1].Type)
}
