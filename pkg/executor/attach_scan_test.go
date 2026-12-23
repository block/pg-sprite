package executor

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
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

// The session keeps only the notices that say a scan was skipped, at most
// two of each kind, however many the server sends: other DEBUG1 messages
// are dropped, and a partitioned table's thousand partition notices keep
// the table's scan read as not skipped, as all of them would.
func TestAttachNoticesKeepAtMostTwoOfEachKind(t *testing.T) {
	collected := &attachNotices{}
	collected.add(nil, &pgconn.Notice{Message: `verifying table "orders_default"`})
	collected.add(nil, &pgconn.Notice{Message: `updated partition constraint for default partition "orders_default" is implied by existing constraints`})
	for i := range 1000 {
		collected.add(nil, &pgconn.Notice{Message: fmt.Sprintf(`partition constraint for table "orders_2027_%d" is implied by existing constraints`, i)})
	}

	assert.Equal(t, []string{
		`updated partition constraint for default partition "orders_default" is implied by existing constraints`,
		`partition constraint for table "orders_2027_0" is implied by existing constraints`,
		`partition constraint for table "orders_2027_1" is implied by existing constraints`,
	}, collected.all())
	assert.Equal(t, AttachScanNotSkipped, attachScanOf(collected.all(), attachTableImpliedPrefix, "orders_2027_0"))
	assert.Equal(t, AttachScanSkipped, attachScanOf(collected.all(), attachDefaultImpliedPrefix, "orders_default"))

	// The DEFAULT kind keeps its own count: the table flood has not used up
	// its second place, and its own flood stops after it.
	for i := range 3 {
		collected.add(nil, &pgconn.Notice{Message: fmt.Sprintf(`updated partition constraint for default partition "orders_default_%d" is implied by existing constraints`, i)})
	}
	assert.Len(t, collected.all(), 4)
	assert.Equal(t, `updated partition constraint for default partition "orders_default_0" is implied by existing constraints`, collected.all()[3])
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
