package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// kept is what an ATTACH's session keeps of messages, received in order.
func kept(messages ...string) attachNotices {
	c := &attachNoticeCollector{}
	for _, m := range messages {
		c.keep(m)
	}
	return c.notices()
}

// The ATTACH's scan is read as skipped only from the one notice the server
// sends for the relation itself. A notice naming another relation, or one
// per partition of a partitioned table whose own constraints did not imply
// the bound, leaves it not skipped, as does a notice of the other kind.
func TestAttachScanOfPinsTheNoticeToTheRelation(t *testing.T) {
	const table = `partition constraint for table "orders_2027" is implied by existing constraints`
	const deflt = `updated partition constraint for default partition "orders_default" is implied by existing constraints`

	assert.Equal(t, AttachScanSkipped, attachScanOf(kept(`verifying table "orders_default"`, table).table, attachTableImpliedPrefix, "orders_2027"))
	assert.Equal(t, AttachScanSkipped, attachScanOf(kept(table, deflt).deflt, attachDefaultImpliedPrefix, "orders_default"))

	assert.Equal(t, AttachScanNotSkipped, attachScanOf(kept().table, attachTableImpliedPrefix, "orders_2027"))
	assert.Equal(t, AttachScanNotSkipped, attachScanOf(kept(table).table, attachTableImpliedPrefix, "orders_2028"))
	assert.Equal(t, AttachScanNotSkipped, attachScanOf(kept(deflt).table, attachTableImpliedPrefix, "orders_default"))
	assert.Equal(t, AttachScanNotSkipped, attachScanOf(kept(
		`partition constraint for table "orders_2027_q2" is implied by existing constraints`,
		table,
	).table, attachTableImpliedPrefix, "orders_2027"), "two notices of the kind are the partitions', not the table's, whichever comes first")
}

// The session keeps a count and the first message of each skipped-scan
// kind and nothing else, so the DEBUG1 messages of an ATTACH over a large
// tree cost no memory, and a table's notice among many of its partitions'
// still reads as not skipped.
func TestAttachNoticeCollectorKeepsOnlyTheSkippedScanNotices(t *testing.T) {
	const table = `partition constraint for table "orders_2027" is implied by existing constraints`
	messages := []string{table}
	for range 1000 {
		messages = append(messages,
			`verifying table "orders_2027_part"`,
			`partition constraint for table "orders_2027_part" is implied by existing constraints`)
	}

	got := kept(messages...)
	assert.Equal(t, impliedNotices{count: 1001, first: table}, got.table)
	assert.Equal(t, impliedNotices{}, got.deflt)
	assert.Equal(t, AttachScanNotSkipped, attachScanOf(got.table, attachTableImpliedPrefix, "orders_2027"))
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
	both := kept(
		`partition constraint for table "orders_2027" is implied by existing constraints`,
		`updated partition constraint for default partition "orders_default" is implied by existing constraints`,
	)

	table, deflt := target.scans(both, attachScanFacts{partitionConstraint: true})
	assert.Equal(t, AttachScanSkipped, table)
	assert.Equal(t, AttachScanSkipped, deflt)

	table, deflt = target.scans(both, attachScanFacts{partitionConstraint: true, tableNameBelow: true, defaultNameBelow: true})
	assert.Equal(t, AttachScanNotSkipped, table, "a partition below the table may have sent the table's notice")
	assert.Equal(t, AttachScanNotSkipped, deflt, "a partition below the DEFAULT partition may have sent its notice")

	table, _ = target.scans(kept(), attachScanFacts{partitionConstraint: false})
	assert.Equal(t, AttachScanSkipped, table, "a table with no partition constraint is checked against nothing")

	_, deflt = attachPartitionTarget{bound: target.bound}.scans(both, attachScanFacts{partitionConstraint: true})
	assert.Equal(t, AttachScanNoDefaultPartition, deflt)
}
