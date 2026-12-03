package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the online attach end to end on partition keys whose
// type, collation, or operator class decides whether the bound can be
// proven ahead of the ATTACH. A key the flow can prove attaches with the
// ATTACH scanning neither the table nor the DEFAULT partition, and leaves no
// proof CHECK on either; a key it cannot prove is refused, typed, before
// anything is added to either table.

// requireAttachesWithoutAScan runs the online attach of attachSQL under
// parent on a pool that collects the server's debug notices, and requires
// that it attached table under wantBound, that the ATTACH after the DEFAULT
// partition's proof was validated scanned neither table, and that neither
// table keeps a proof CHECK.
func (f attachProofFixture) requireAttachesWithoutAScan(t *testing.T, parent, table, defaultTable, attachSQL, wantBound string) {
	t.Helper()
	pool, notices := f.debugPool(t)
	rep, err := f.attachOnlineTo(t, parent, pool, attachSQL, attachFlowOptions, RunStep{})
	require.NoError(t, err)
	assert.True(t, rep.Attached)
	assert.Equal(t, wantBound, rep.Bound)
	got := notices()
	last := lastIndex(got, fmt.Sprintf("verifying table %q", defaultTable))
	require.GreaterOrEqual(t, last, 0, "the DEFAULT partition's proof was validated: %q", got)
	assert.Equal(t, []string{
		fmt.Sprintf("partition constraint for table %q is implied by existing constraints", table),
		fmt.Sprintf("updated partition constraint for default partition %q is implied by existing constraints", defaultTable),
	}, got[last+1:], "%q", got)
	assert.Equal(t, wantBound, f.partitionBound(t, table))
	assert.Empty(t, f.proofConstraints(t, table))
	assert.Empty(t, f.proofConstraints(t, defaultTable))
}

// requireRefusedAsUnprovable runs the online attach of attachSQL under
// parent and requires the bound-unprovable refusal, with nothing added to
// table or to the DEFAULT partition.
func (f attachProofFixture) requireRefusedAsUnprovable(t *testing.T, parent, table, defaultTable, attachSQL string) {
	t.Helper()
	rep, err := f.attachOnlineTo(t, parent, f.pool, attachSQL, attachFlowOptions, RunStep{})
	require.ErrorIs(t, err, errAttachBoundUnprovable)
	assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
	assert.False(t, rep.Attached)
	assert.Empty(t, rep.Steps)
	f.requireNothingAdded(t, table)
	assert.Empty(t, f.constraintNames(t, defaultTable))
}

// A key column declared COLLATE "C" partitions under that collation without
// the key naming it. The proofs compare under it too: 'B' sorts before 'a'
// in "C", so the DEFAULT partition's 'B' lies outside the new range and its
// exclusion holds, where under a linguistic collation it would fall inside.
func TestAttachPartitionOnlineProvesAKeyWithANonDefaultColumnCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				word text COLLATE "C"
			) PARTITION BY RANGE (word);
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'B'), (2, 'zebra');
			CREATE TABLE %[1]s.words_a_to_m (
				id bigint,
				word text COLLATE "C"
			);
			INSERT INTO %[1]s.words_a_to_m VALUES (3, 'apple'), (4, 'lemon')`)

		f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_a_to_m
			FOR VALUES FROM ('a') TO ('m')`,
			"FOR VALUES FROM ('a') TO ('m')")
	})
}

// A numeric(10,2) key takes its bound values at the column's typmod, so the
// server rounds the upper bound 100.005 to 100.01; the proofs, cast to the
// same type, imply the rounded bound.
func TestAttachPartitionOnlineProvesANumericKeyWithATypmod(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.invoices (
				id bigint,
				amount numeric(10,2)
			) PARTITION BY RANGE (amount);
			CREATE TABLE %[1]s.invoices_default PARTITION OF %[1]s.invoices DEFAULT;
			INSERT INTO %[1]s.invoices VALUES (1, 5000.00);
			CREATE TABLE %[1]s.invoices_small (
				id bigint,
				amount numeric(10,2)
			);
			INSERT INTO %[1]s.invoices_small VALUES (2, 0.00), (3, 100.00)`)

		f.requireAttachesWithoutAScan(t, "invoices", "invoices_small", "invoices_default", `ALTER TABLE %[1]s.invoices
			ATTACH PARTITION invoices_small
			FOR VALUES FROM (0) TO (100.005)`,
			"FOR VALUES FROM (0.00) TO (100.01)")
	})
}

// A key that names an operator class is refused rather than proven: the flow
// does not prove a key whose printed form names a collation or an operator
// class, so the run refuses it before it adds anything.
func TestAttachPartitionOnlineRefusesAKeyWithANonDefaultOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.paths (
				id bigint,
				path text
			) PARTITION BY RANGE (path text_pattern_ops);
			CREATE TABLE %[1]s.paths_default PARTITION OF %[1]s.paths DEFAULT;
			INSERT INTO %[1]s.paths VALUES (1, 'zz');
			CREATE TABLE %[1]s.paths_a (
				id bigint,
				path text
			);
			INSERT INTO %[1]s.paths_a VALUES (2, 'apple')`)

		f.requireRefusedAsUnprovable(t, "paths", "paths_a", "paths_default", `ALTER TABLE %[1]s.paths
			ATTACH PARTITION paths_a
			FOR VALUES FROM ('a') TO ('b')`)
	})
}

// An expression key whose default operator class is array_ops takes the
// pseudo-type anyarray, so the type its bound values take is not known from
// the catalog, and the run refuses it before it adds anything.
func TestAttachPartitionOnlineRefusesAnExpressionKeyOverAPseudoTypeOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.shipments (
				id bigint,
				region text
			) PARTITION BY LIST ((ARRAY[region]));
			CREATE TABLE %[1]s.shipments_default PARTITION OF %[1]s.shipments DEFAULT;
			INSERT INTO %[1]s.shipments VALUES (1, 'us');
			CREATE TABLE %[1]s.shipments_eu (
				id bigint,
				region text
			);
			INSERT INTO %[1]s.shipments_eu VALUES (2, 'eu')`)

		f.requireRefusedAsUnprovable(t, "shipments", "shipments_eu", "shipments_default", `ALTER TABLE %[1]s.shipments
			ATTACH PARTITION shipments_eu
			FOR VALUES IN ('{eu}')`)
	})
}
