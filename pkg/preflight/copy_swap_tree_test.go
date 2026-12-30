package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// treeRootShape is a declarative partition tree's root with nothing else
// the route refuses: CheckCopySwapShape refuses it for being partitioned
// alone.
func treeRootShape() copySwapShapeFacts {
	f := supportedCopySwapShape()
	f.relkind = "p"
	return f
}

// A root whose only cause is being partitioned is the tree check's to
// admit, though the plain check still refuses it.
func TestCopySwapTreeShapeAdmitsARootThePlainCheckRefuses(t *testing.T) {
	require.Equal(t, []CopySwapRefusalCause{CopySwapCausePartitioned}, causesOf(treeRootShape()))
	assert.NoError(t, copySwapTreeShapeError(treeRootShape(), "events", 0))
}

// The tree check drops only the partitioned cause: a root with another
// cause is refused for that one. A capability boundary leads an
// environmental cause, so the primary is what the operator can't fix.
func TestCopySwapTreeShapeRefusesARootForItsOtherCauses(t *testing.T) {
	f := treeRootShape()
	f.otherOwnerPartitions = []string{"app.events_2025 owned by archiver"}
	f.pkType = "uuid"
	err := copySwapTreeShapeError(f, "events", 0)
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, CopySwapCausePKUnsupported, shapeErr.Cause)
	var causes []CopySwapRefusalCause
	for _, c := range shapeErr.Causes {
		causes = append(causes, c.Cause)
	}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCausePKUnsupported, CopySwapCausePartitionOwner}, causes)
}

// treeCauseRaisedBy is the cause only the tree check decides, from the
// leaf count against the run's ceiling rather than from a fact alone; the
// shape test consults it to account for the whole enumerated set.
var treeCauseRaisedBy = map[CopySwapRefusalCause]struct{}{
	CopySwapCausePartitionCount: {},
}

// A tree may hold as many leaves as the ceiling and not one more; the
// count is refused under its own cause, with the count and the ceiling in
// the detail so the operator knows what to raise it to.
func TestCopySwapTreeShapeRefusesMoreLeavesThanTheCeiling(t *testing.T) {
	f := treeRootShape()
	f.leafPartitions = 3
	assert.NoError(t, copySwapTreeShapeError(f, "events", 3))

	err := copySwapTreeShapeError(f, "events", 2)
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	require.Len(t, shapeErr.Causes, 1)
	assert.Equal(t, CopySwapCausePartitionCount, shapeErr.Cause)
	assert.Equal(t, "the tree has 3 leaf partitions, more than the ceiling of 2", shapeErr.Detail)
	assert.Contains(t, shapeErr.Causes[0].NextStep, "raise the ceiling to at least 3")
}

// A ceiling of zero is DefaultMaxPartitions, so a tree of that many leaves
// is admitted and one more is refused against the default.
func TestCopySwapTreeShapeZeroCeilingIsTheDefault(t *testing.T) {
	f := treeRootShape()
	f.leafPartitions = DefaultMaxPartitions
	assert.NoError(t, copySwapTreeShapeError(f, "events", 0))

	f.leafPartitions = DefaultMaxPartitions + 1
	err := copySwapTreeShapeError(f, "events", 0)
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, CopySwapCausePartitionCount, shapeErr.Cause)
	assert.Equal(t, "the tree has 257 leaf partitions, more than the ceiling of 256", shapeErr.Detail)
}

// A negative ceiling is the caller's wiring error, refused whatever the
// tree holds rather than read as no limit.
func TestCopySwapTreeShapeRefusesANegativeCeiling(t *testing.T) {
	f := treeRootShape()
	f.leafPartitions = 1
	assert.Equal(t, CopySwapCausePartitionCount, CopySwapRefusalCauseOf(copySwapTreeShapeError(f, "events", -1)))
}

// The count is decided after every shape cause, so a root refused for its
// shape too leads with that cause, and the refusal names both.
func TestCopySwapTreeShapeDecidesTheLeafCountLast(t *testing.T) {
	f := treeRootShape()
	f.leafPartitions = 3
	f.pkType = "uuid"
	err := copySwapTreeShapeError(f, "events", 2)
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	var causes []CopySwapRefusalCause
	for _, c := range shapeErr.Causes {
		causes = append(causes, c.Cause)
	}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCausePKUnsupported, CopySwapCausePartitionCount}, causes)
}

// A partition and an inheritance parent are tree members but not a
// declarative root, so they keep the partitioned cause beside their own.
func TestCopySwapTreeShapeRefusesATreeMemberThatIsNotTheRoot(t *testing.T) {
	partition := supportedCopySwapShape()
	partition.isPartition = true
	partition.partitionRoot = "app.events"
	err := copySwapTreeShapeError(partition, "events_2025", 0)
	assert.Equal(t, CopySwapCausePartitioned, CopySwapRefusalCauseOf(err))
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, CopySwapCausePartitionTarget, shapeErr.Causes[1].Cause)

	inheritance := supportedCopySwapShape()
	inheritance.hasSubclass = true
	assert.Equal(t, CopySwapCausePartitioned, CopySwapRefusalCauseOf(copySwapTreeShapeError(inheritance, "events", 0)))
}

// A table in no tree is not the tree check's: CheckCopySwap proves it.
func TestCopySwapTreeShapeRefusesAPlainTable(t *testing.T) {
	plain := supportedCopySwapShape()
	plain.schema = "app"
	err := copySwapTreeShapeError(plain, "orders", 0)
	assert.ErrorIs(t, err, ErrNotPartitionTree)
	assert.Empty(t, CopySwapRefusalCauseOf(err), "not a shape refusal")
}
