package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The ATTACH's scan is read as skipped only from the one notice the server
// sends for the relation itself. A notice naming another relation, or one
// per partition of a partitioned table whose own constraints did not imply
// the bound, leaves it not skipped, as does a notice of the other kind.
func TestAttachScanOfPinsTheNoticeToTheRelation(t *testing.T) {
	const table = `partition constraint for table "orders_2027" is implied by existing constraints`
	const deflt = `updated partition constraint for default partition "orders_default" is implied by existing constraints`

	assert.Equal(t, AttachScanSkipped, attachScanOf([]string{`verifying table "orders_default"`, table}, attachTableImpliedPrefix, "orders_2027"))
	assert.Equal(t, AttachScanSkipped, attachScanOf([]string{table, deflt}, attachDefaultImpliedPrefix, "orders_default"))

	assert.Equal(t, AttachScanNotSkipped, attachScanOf(nil, attachTableImpliedPrefix, "orders_2027"))
	assert.Equal(t, AttachScanNotSkipped, attachScanOf([]string{table}, attachTableImpliedPrefix, "orders_2028"))
	assert.Equal(t, AttachScanNotSkipped, attachScanOf([]string{deflt}, attachTableImpliedPrefix, "orders_default"))
	assert.Equal(t, AttachScanNotSkipped, attachScanOf([]string{
		table,
		`partition constraint for table "orders_2027_q2" is implied by existing constraints`,
	}, attachTableImpliedPrefix, "orders_2027"), "two notices of the kind are the partitions', not the table's")
}
