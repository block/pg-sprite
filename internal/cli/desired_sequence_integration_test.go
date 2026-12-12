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

// A sequence file for a sequence the schema lacks: diff prints a plan for
// the sequence with one create-sequence statement and creates nothing,
// migrate --desired creates it, and both then report the sequence converged
// in every format.
func TestDesiredSequenceFileDiffsAndConverges(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	const file = "-- the search indexer's version\nCREATE SEQUENCE search_index_version AS BIGINT START WITH 10000000000000000;\n"

	diff := newDiffCmd(t, url, schema, file)
	diff.JSON = true
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, plan.FormatVersion, report.FormatVersion)
	assert.Equal(t, "search_index_version", report.Sequence)
	assert.Empty(t, report.Table)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeCreateSequence, report.Statements[0].Kind)
	_, err = schemadiff.IntrospectSequence(t.Context(), pool, schema, "search_index_version")
	require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange, "diff creates nothing")

	migrateCmd := desiredCommand(t, url, schema, file)
	out.Reset()
	require.NoError(t, migrateCmd.run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	assert.Len(t, result.Verdicts, 1)
	live, err := schemadiff.IntrospectSequence(t.Context(), pool, schema, "search_index_version")
	require.NoError(t, err)
	assert.Equal(t, int64(10000000000000000), live.Params.Start)

	diff.JSON, diff.SQL = false, true
	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out))
	assert.Equal(t, fmt.Sprintf("-- no changes: sequence %s.search_index_version holds every parameter the file declares\n", schema), out.String())

	diff.SQL = false
	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out))
	assert.Contains(t, out.String(), fmt.Sprintf("sequence %s.search_index_version", schema))
	assert.Contains(t, out.String(), "no changes; the live sequence holds every parameter the file declares")
}

// A sequence file whose live sequence holds other parameters is refused
// before anything runs, exit 2, naming the parameter that differs.
func TestDesiredSequenceFileRefusesAChangedSequence(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE SEQUENCE %s.counter INCREMENT 2", schema))
	require.NoError(t, err)

	migrateCmd := desiredCommand(t, url, schema, "CREATE SEQUENCE counter;\n")
	var out strings.Builder
	err = migrateCmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Contains(t, out.String(), "increment 2 (file: 1)")
}
