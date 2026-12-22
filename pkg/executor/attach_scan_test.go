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

// The scan facts the server records override the notices: a table with no
// partition constraint was checked against nothing, and a notice that a
// partition named as the table or as the DEFAULT partition could have sent
// is not read as theirs.
func TestAttachScansWeighTheNoticesAgainstTheScanFacts(t *testing.T) {
	target := attachPartitionTarget{
		bound: attachProof{tableOID: 1, table: "orders_2027"},
		deflt: attachProof{tableOID: 2, table: "orders_default"},
	}
	both := []string{
		`partition constraint for table "orders_2027" is implied by existing constraints`,
		`updated partition constraint for default partition "orders_default" is implied by existing constraints`,
	}

	table, deflt := target.scans(both, attachScanFacts{partitionConstraint: true})
	assert.Equal(t, AttachScanSkipped, table)
	assert.Equal(t, AttachScanSkipped, deflt)

	table, deflt = target.scans(both, attachScanFacts{partitionConstraint: true, tableNameBelow: true, defaultNameBelow: true})
	assert.Equal(t, AttachScanNotSkipped, table, "a partition below the table may have sent the table's notice")
	assert.Equal(t, AttachScanNotSkipped, deflt, "a partition below the DEFAULT partition may have sent its notice")

	table, _ = target.scans(nil, attachScanFacts{partitionConstraint: false})
	assert.Equal(t, AttachScanSkipped, table, "a table with no partition constraint is checked against nothing")

	_, deflt = attachPartitionTarget{bound: target.bound}.scans(both, attachScanFacts{partitionConstraint: true})
	assert.Equal(t, AttachScanNoDefaultPartition, deflt)
}
