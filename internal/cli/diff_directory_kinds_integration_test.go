package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// directoryDiffFixture starts a server and a fresh schema, and returns the
// URL, the schema, and a pool on it.
func directoryDiffFixture(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return url, testutil.NewSchema(t, pool), pool
}

// runDirectoryDiff runs diff --json over root and returns its document and
// the run's exit code.
func runDirectoryDiff(t *testing.T, url, schema, root string, foreignKeySchemas ...string) (directoryReportForTest, int) {
	t.Helper()
	diff := &DiffCmd{
		URL:              url,
		SessionFlags:     SessionFlags{LockTimeout: 3 * time.Second, StatementTimeout: 30 * time.Second},
		Desired:          root,
		Schema:           schema,
		ForeignKeySchema: foreignKeySchemas,
		JSON:             true,
	}
	var out strings.Builder
	err := diff.run(t.Context(), &out)
	code, _ := exitStatus(err)
	var report directoryReportForTest
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), "output: %s, error: %v", out.String(), err)
	return report, code
}

// A sequence file is a desired-file kind of its own, planned between the
// enum types and the tables: the schema has no search_index_version, so
// its file plans the CREATE SEQUENCE, as diff of that file alone does, and
// the run exits 0.
func TestDiffDesiredDirectoryDiffsASequenceFile(t *testing.T) {
	url, schema, _ := directoryDiffFixture(t)
	root := writeDesiredTree(t, map[string]string{
		"sequences/search_index_version.sql": "CREATE SEQUENCE search_index_version AS bigint START WITH 100;\n",
		"tables/documents.sql": `CREATE TABLE documents (
    id bigint PRIMARY KEY
);
`,
	})

	report, code := runDirectoryDiff(t, url, schema, root)
	assert.Equal(t, 0, code)
	assert.Equal(t, desiredTally{Files: 2, Changes: 2}, report.Summary)
	require.Len(t, report.Files, 2)
	assert.Equal(t, filepath.Join(root, "sequences", "search_index_version.sql"), report.Files[0].Path)
	assert.Equal(t, desiredKindSequence, report.Files[0].Kind)
	assert.Equal(t, desiredOutcomeChanges, report.Files[0].Outcome)
	var sequencePlan plan.Report
	require.NoError(t, json.Unmarshal(report.Files[0].Result, &sequencePlan))
	require.Len(t, sequencePlan.Statements, 1)
	assert.Equal(t, schemadiff.ChangeCreateSequence, sequencePlan.Statements[0].Kind)
	assert.Equal(t, desiredKindTable, report.Files[1].Kind)
}

// A partitions file is a desired-file kind of its own, planned after the
// tables. The live events parent has no partitions:
//
//	CREATE TABLE events (
//	    id bigint NOT NULL,
//	    created_at date NOT NULL,
//	    PRIMARY KEY (id, created_at)
//	) PARTITION BY RANGE (created_at);
//
// so its table file matches it, and the partitions file beside it plans
// the create of the January partition, as diff of that file alone does.
func TestDiffDesiredDirectoryDiffsAPartitionsFile(t *testing.T) {
	url, schema, pool := directoryDiffFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %s.events (
    id bigint NOT NULL,
    created_at date NOT NULL,
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);`, schema))
	require.NoError(t, err)
	root := writeDesiredTree(t, map[string]string{
		"a_partitions/events.sql": `CREATE TABLE events_2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
`,
		"tables/events.sql": `CREATE TABLE events (
    id bigint NOT NULL,
    created_at date NOT NULL,
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
`,
	})

	report, code := runDirectoryDiff(t, url, schema, root)
	assert.Equal(t, 0, code)
	assert.Equal(t, desiredTally{Files: 2, Changes: 1, NoChanges: 1}, report.Summary)
	require.Len(t, report.Files, 2)
	assert.Equal(t, desiredKindTable, report.Files[0].Kind)
	assert.Equal(t, desiredOutcomeNoChanges, report.Files[0].Outcome)
	partitions := report.Files[1]
	assert.Equal(t, filepath.Join(root, "a_partitions", "events.sql"), partitions.Path)
	assert.Equal(t, desiredKindPartitions, partitions.Kind)
	assert.Equal(t, desiredOutcomeChanges, partitions.Outcome)
	var partitionsPlan plan.Report
	require.NoError(t, json.Unmarshal(partitions.Result, &partitionsPlan))
	require.Len(t, partitionsPlan.Statements, 1)
	assert.Equal(t, schemadiff.ChangeCreatePartition, partitionsPlan.Statements[0].Kind)
}

// --foreign-key-schema applies to a directory's table files only. With it,
// the orders file's key into other.users is planned, and the enum type
// file beside it, which a single-file run refuses the flag for since it
// declares no foreign key, is planned too, so the run exits 0.
func TestDiffDesiredDirectoryAppliesForeignKeySchemaToTableFilesOnly(t *testing.T) {
	url, schema, pool := directoryDiffFixture(t)
	other := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TABLE %s.users (
    id bigint PRIMARY KEY
);`, other))
	require.NoError(t, err)
	root := writeDesiredTree(t, map[string]string{
		"types/order_status.sql": "CREATE TYPE order_status AS ENUM ('new', 'shipped');\n",
		"tables/orders.sql": fmt.Sprintf(`CREATE TABLE orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES %s.users (id)
);
`, other),
	})

	report, code := runDirectoryDiff(t, url, schema, root, other)
	assert.Equal(t, 0, code)
	assert.Equal(t, desiredTally{Files: 2, Changes: 2}, report.Summary)
	for _, f := range report.Files {
		assert.Empty(t, f.Error, f.Path)
	}
}

// Each file is planned against the live schema alone, never against what
// another file of the run declares. The schema is empty, so parent.sql
// plans its create, while child.sql, whose foreign key references parent,
// fails as diff of that file alone does: its entry carries the error and
// no result, and the run exits 1.
func TestDiffDesiredDirectoryPlansEachFileAgainstTheLiveSchemaAlone(t *testing.T) {
	url, schema, _ := directoryDiffFixture(t)
	root := writeDesiredTree(t, map[string]string{
		"parent.sql": `CREATE TABLE parent (
    id bigint PRIMARY KEY
);
`,
		"child.sql": `CREATE TABLE child (
    id bigint PRIMARY KEY,
    parent_id bigint NOT NULL REFERENCES parent (id)
);
`,
	})

	report, code := runDirectoryDiff(t, url, schema, root)
	assert.Equal(t, exitFailed, code)
	assert.Equal(t, desiredTally{Files: 2, Changes: 1, Errors: 1}, report.Summary)
	require.Len(t, report.Files, 2)
	child := report.Files[0]
	assert.Equal(t, filepath.Join(root, "child.sql"), child.Path)
	assert.Equal(t, desiredOutcomeError, child.Outcome)
	assert.NotEmpty(t, child.Error)
	assert.Empty(t, child.Result)
	assert.Equal(t, desiredOutcomeChanges, report.Files[1].Outcome)
}
