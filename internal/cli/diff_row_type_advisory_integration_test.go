package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A desired file that adds a column to documents: diff --json carries the
// row-type-change advisory for it and still exits 0 with an executable
// plan, and migrate --desired --dry-run --json carries the same advisory.
// The advisory tells the operator what the application's prepared
// statements will see; it changes no exit code.
func TestDiffAndDesiredDryRunReportRowTypeChangeForAnAddedColumn(t *testing.T) {
	url, schema, _ := desiredFixture(t)
	desired := `CREATE TABLE documents (
    id       int PRIMARY KEY,
    owner_id int NOT NULL,
    note     text
);`
	want := []schemadiff.Advisory{{Kind: schemadiff.AdvisoryRowTypeChange, Column: "note", Change: schemadiff.ColumnAdded}}

	diff := newDiffCmd(t, url, schema, desired)
	diff.JSON = true
	var out strings.Builder
	require.NoError(t, diff.run(t.Context(), &out), "the advisory does not refuse the plan")
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, schemadiff.ChangeAddColumn, report.Statements[0].Kind)
	assert.Equal(t, want, report.Advisories)

	dryRun := desiredCommand(t, url, schema, desired, "--dry-run")
	out.Reset()
	require.NoError(t, dryRun.run(t.Context(), &out), "the advisory does not refuse the dry run")
	var preview plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &preview))
	assert.Equal(t, router.DispositionExecute, preview.Disposition)
	assert.Equal(t, want, preview.Advisories)
}
