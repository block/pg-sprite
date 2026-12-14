package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// directoryReportForTest mirrors the --json document of a directory diff,
// with each file's result decoded as the single-file document it is.
type directoryReportForTest struct {
	FormatVersion int    `json:"format_version"`
	Directory     string `json:"directory"`
	Files         []struct {
		Path    string          `json:"path"`
		Kind    desiredKind     `json:"kind"`
		Outcome desiredOutcome  `json:"outcome"`
		Result  json.RawMessage `json:"result"`
		Error   string          `json:"error"`
	} `json:"files"`
	Summary desiredTally `json:"summary"`
}

// A desired directory is diffed in one run: the enum type file is planned
// first though its path sorts after the tables', the two table files follow
// in path order, and the seed file no kind admits comes last with its typed
// refusal as its verdict, while the other files are still diffed. The
// refusal makes the run exit 2; leaving the seeds out with --exclude makes
// the same directory exit 0. Nothing is changed in the database.
func TestDiffDesiredDirectoryReportsAVerdictPerFile(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
CREATE TYPE %[1]s.order_status AS ENUM ('new', 'shipped');
CREATE TABLE %[1]s.customers (
    id bigint PRIMARY KEY,
    email text NOT NULL
);
CREATE TABLE %[1]s.orders (
    id bigint PRIMARY KEY,
    status %[1]s.order_status NOT NULL
);`, schema))
	require.NoError(t, err)

	// The type file adds the label 'paid'; customers matches the live
	// table; orders adds a note column; the seed file holds an INSERT,
	// which no desired-file kind admits.
	root := writeDesiredTree(t, map[string]string{
		"types/order_status.sql": "CREATE TYPE order_status AS ENUM ('new', 'paid', 'shipped');\n",
		"tables/customers.sql": `CREATE TABLE customers (
    id bigint PRIMARY KEY,
    email text NOT NULL
);
`,
		"tables/orders.sql": `CREATE TABLE orders (
    id bigint PRIMARY KEY,
    status order_status NOT NULL,
    note text
);
`,
		"seeds/customers.sql": "INSERT INTO customers (id, email) VALUES (1, 'a@example.com');\n",
	})
	diff := &DiffCmd{
		URL:          url,
		SessionFlags: SessionFlags{LockTimeout: 3 * time.Second, StatementTimeout: 30 * time.Second},
		Desired:      root,
		Schema:       schema,
		JSON:         true,
	}

	var out strings.Builder
	err = diff.run(t.Context(), &out)
	code, _ := exitStatus(err)
	assert.Equal(t, verdict.ExitCodeRefused, code, "the refused seed file is the run's worst outcome")

	var report directoryReportForTest
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, desiredDirectoryFormatVersion, report.FormatVersion)
	assert.Equal(t, root, report.Directory)
	assert.Equal(t, desiredTally{Files: 4, Changes: 2, NoChanges: 1, Refused: 1}, report.Summary)
	require.Len(t, report.Files, 4)
	type fileVerdict struct {
		Path    string
		Kind    desiredKind
		Outcome desiredOutcome
	}
	var verdicts []fileVerdict
	for _, f := range report.Files {
		verdicts = append(verdicts, fileVerdict{f.Path, f.Kind, f.Outcome})
		assert.Empty(t, f.Error, f.Path)
	}
	assert.Equal(t, []fileVerdict{
		{filepath.Join(root, "types", "order_status.sql"), desiredKindEnumType, desiredOutcomeChanges},
		{filepath.Join(root, "tables", "customers.sql"), desiredKindTable, desiredOutcomeNoChanges},
		{filepath.Join(root, "tables", "orders.sql"), desiredKindTable, desiredOutcomeChanges},
		{filepath.Join(root, "seeds", "customers.sql"), desiredKindUnsupported, desiredOutcomeRefused},
	}, verdicts)

	// Each result is the document diff --json prints for that file alone.
	var typePlan, customersPlan, ordersPlan plan.Report
	require.NoError(t, json.Unmarshal(report.Files[0].Result, &typePlan))
	require.Len(t, typePlan.Statements, 1)
	assert.Equal(t, fmt.Sprintf("ALTER TYPE %s.order_status ADD VALUE 'paid' BEFORE 'shipped'", schema), typePlan.Statements[0].SQL)
	require.NoError(t, json.Unmarshal(report.Files[1].Result, &customersPlan))
	assert.Equal(t, "customers", customersPlan.Table)
	assert.Empty(t, customersPlan.Statements)
	require.NoError(t, json.Unmarshal(report.Files[2].Result, &ordersPlan))
	require.Len(t, ordersPlan.Statements, 1)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.orders ADD COLUMN note text", schema), ordersPlan.Statements[0].SQL)
	var seedVerdict verdict.Verdict
	require.NoError(t, json.Unmarshal(report.Files[3].Result, &seedVerdict))
	assert.Equal(t, verdict.OutcomeRefused, seedVerdict.Outcome)

	live, err := schemadiff.IntrospectEnumType(t.Context(), pool, schema, "order_status")
	require.NoError(t, err)
	assert.Equal(t, []string{"new", "shipped"}, live.Labels, "diff changes nothing")

	diff.Exclude = []string{"seeds"}
	out.Reset()
	require.NoError(t, diff.run(t.Context(), &out), "with the seeds left out every file is admitted and none refused")
	report = directoryReportForTest{}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, desiredTally{Files: 3, Changes: 2, NoChanges: 1}, report.Summary)
}
