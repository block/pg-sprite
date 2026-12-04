package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A SET TABLESPACE on a partitioned parent moves nothing, so the executed
// verdict names the tablespace, quoted, as the default for partitions
// created later, and its detail says the existing partitions stayed where
// they were. The detail is this renderer's own output, so the test reads
// its wording.
func TestDescribeParentTablespaceSaysNoExistingPartitionMoved(t *testing.T) {
	plan, err := planner.Classify("ALTER TABLE app.events SET TABLESPACE \"Archive\"",
		planner.Facts{Storage: planner.StoragePartitionedParent})
	require.NoError(t, err)
	v := verdict.Verdict{Outcome: verdict.OutcomeExecuted, Detail: "committed within budgets"}

	describeParentTablespace(&v, plan)

	assert.Equal(t, `"Archive"`, v.PartitionDefaultTablespace)
	assert.Equal(t, `committed within budgets; the partitioned table now records "Archive" as the tablespace `+
		`for partitions created later, and no existing partition or index was moved; `+
		`moving one is a SET TABLESPACE on that partition, a rewrite pg-sprite does not carry online`, v.Detail)
}

// Every other executed statement passes through the same renderer, so a plan
// that set no partition default leaves the verdict as it was.
func TestDescribeParentTablespaceLeavesAnOrdinaryVerdictAlone(t *testing.T) {
	plan, err := planner.Classify("ALTER TABLE app.events ADD COLUMN note text",
		planner.Facts{Storage: planner.StorageHeap})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Decisions)
	v := verdict.Verdict{Outcome: verdict.OutcomeExecuted, Detail: "committed within budgets"}

	describeParentTablespace(&v, plan)

	assert.Equal(t, verdict.Verdict{Outcome: verdict.OutcomeExecuted, Detail: "committed within budgets"}, v)
}
