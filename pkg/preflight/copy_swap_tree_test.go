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
	assert.NoError(t, copySwapTreeShapeError(treeRootShape(), "events"))
}

// The tree check drops only the partitioned cause: a root with another
// cause is refused for that one. A capability boundary leads an
// environmental cause, so the primary is what the operator can't fix.
func TestCopySwapTreeShapeRefusesARootForItsOtherCauses(t *testing.T) {
	f := treeRootShape()
	f.otherOwnerPartitions = []string{"app.events_2025 owned by archiver"}
	f.pkType = "uuid"
	err := copySwapTreeShapeError(f, "events")
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, CopySwapCausePKUnsupported, shapeErr.Cause)
	var causes []CopySwapRefusalCause
	for _, c := range shapeErr.Causes {
		causes = append(causes, c.Cause)
	}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCausePKUnsupported, CopySwapCausePartitionOwner}, causes)
}

// A partition and an inheritance parent are tree members but not a
// declarative root, so they keep the partitioned cause beside their own.
func TestCopySwapTreeShapeRefusesATreeMemberThatIsNotTheRoot(t *testing.T) {
	partition := supportedCopySwapShape()
	partition.isPartition = true
	partition.partitionRoot = "app.events"
	err := copySwapTreeShapeError(partition, "events_2025")
	assert.Equal(t, CopySwapCausePartitioned, CopySwapRefusalCauseOf(err))
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, CopySwapCausePartitionTarget, shapeErr.Causes[1].Cause)

	inheritance := supportedCopySwapShape()
	inheritance.hasSubclass = true
	assert.Equal(t, CopySwapCausePartitioned, CopySwapRefusalCauseOf(copySwapTreeShapeError(inheritance, "events")))
}

// A table in no tree is not the tree check's: CheckCopySwap proves it.
func TestCopySwapTreeShapeRefusesAPlainTable(t *testing.T) {
	plain := supportedCopySwapShape()
	plain.schema = "app"
	err := copySwapTreeShapeError(plain, "orders")
	assert.ErrorIs(t, err, ErrNotPartitionTree)
	assert.Empty(t, CopySwapRefusalCauseOf(err), "not a shape refusal")
}
