package executor

import (
	"fmt"
	"strings"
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

// A key expression the deparser cannot print back as it parsed, such as an
// element of an array built from the row, is read through the deparser when
// the key names a COLLATE, because the grammar holds the clause inside the
// printed span. Its text cannot be proven, so the attach is refused as
// unprovable before it adds anything.
func TestAttachPartitionOnlineRefusesACollatedKeyExpressionTheDeparserCannotRoundTrip(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				word text
			) PARTITION BY RANGE ((((ARRAY[word, word])[1])) COLLATE "C");
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			CREATE TABLE %[1]s.words_a_to_m (
				id bigint,
				word text
			)`)
		f.requireRefusedAsUnprovable(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_a_to_m
			FOR VALUES FROM ('a') TO ('m')`)
	})
}

// A key expression the deparser cannot print back as it parsed, such as an
// element of an array built from the row, is read as the server printed it
// when the key names no COLLATE or operator class, so the attach proves it
// as it does any other key expression: the DEFAULT partition's 150 lies
// outside the new range, and neither table is scanned.
func TestAttachPartitionOnlineProvesAKeyExpressionTheDeparserCannotRoundTrip(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.readings (
				id bigint,
				level int
			) PARTITION BY RANGE (((ARRAY[level, level])[1]));
			CREATE TABLE %[1]s.readings_default PARTITION OF %[1]s.readings DEFAULT;
			INSERT INTO %[1]s.readings VALUES (1, 150);
			CREATE TABLE %[1]s.readings_low (
				id bigint,
				level int
			);
			INSERT INTO %[1]s.readings_low VALUES (2, 10), (3, 99)`)

		f.requireAttachesWithoutAScan(t, "readings", "readings_low", "readings_default", `ALTER TABLE %[1]s.readings
			ATTACH PARTITION readings_low
			FOR VALUES FROM (0) TO (100)`,
			"FOR VALUES FROM (0) TO (100)")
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

// A key that names the text_pattern_ops operator class partitions by its
// operators (~>=~, ~<~), which compare byte by byte; the proofs use those
// operators too, so the attach scans neither table. Byte by byte 'B' sorts
// before 'a', so the DEFAULT partition's 'B' lies outside the new range
// and its exclusion holds, where a linguistic comparison would put it
// inside.
func TestAttachPartitionOnlineProvesAKeyWithANonDefaultOperatorClass(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.paths (
				id bigint,
				path text
			) PARTITION BY RANGE (path text_pattern_ops);
			CREATE TABLE %[1]s.paths_default PARTITION OF %[1]s.paths DEFAULT;
			INSERT INTO %[1]s.paths VALUES (1, 'zz'), (3, 'B');
			CREATE TABLE %[1]s.paths_a (
				id bigint,
				path text
			);
			INSERT INTO %[1]s.paths_a VALUES (2, 'apple')`)

		f.requireAttachesWithoutAScan(t, "paths", "paths_a", "paths_default", `ALTER TABLE %[1]s.paths
			ATTACH PARTITION paths_a
			FOR VALUES FROM ('a') TO ('b')`,
			"FOR VALUES FROM ('a') TO ('b')")
	})
}

// A range key that names COLLATE "C" on a column of the database's own
// collation partitions under "C". The proofs compare under "C" too: 'B'
// sorts before 'a' in "C", so the DEFAULT partition's 'B' lies outside the
// new range and its exclusion holds, and the server takes both proofs.
func TestAttachPartitionOnlineProvesARangeKeyWithAnExplicitCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.words (
				id bigint,
				word text
			) PARTITION BY RANGE (word COLLATE "C");
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'B'), (2, 'zebra');
			CREATE TABLE %[1]s.words_a_to_m (
				id bigint,
				word text
			);
			INSERT INTO %[1]s.words_a_to_m VALUES (3, 'apple'), (4, 'lemon')`)

		f.requireAttachesWithoutAScan(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_a_to_m
			FOR VALUES FROM ('a') TO ('m')`,
			"FOR VALUES FROM ('a') TO ('m')")
	})
}

// A list key that names COLLATE "C" partitions under it, and the proofs
// compare under it too, for a short list and for one past the 100 values
// the server proves one by one, which it matches as a whole array instead.
func TestAttachPartitionOnlineProvesAListKeyWithAnExplicitCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("two values", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `
				CREATE TABLE %[1]s.tags (
					id bigint,
					name text
				) PARTITION BY LIST (name COLLATE "C");
				CREATE TABLE %[1]s.tags_default PARTITION OF %[1]s.tags DEFAULT;
				INSERT INTO %[1]s.tags VALUES (1, 'other');
				CREATE TABLE %[1]s.tags_ab (
					id bigint,
					name text
				);
				INSERT INTO %[1]s.tags_ab VALUES (2, 'a'), (3, 'b')`)

			f.requireAttachesWithoutAScan(t, "tags", "tags_ab", "tags_default", `ALTER TABLE %[1]s.tags
				ATTACH PARTITION tags_ab
				FOR VALUES IN ('a', 'b')`,
				"FOR VALUES IN ('a', 'b')")
		})
		t.Run("101 values", func(t *testing.T) {
			f := newFixture(t)
			values := make([]string, 0, 101)
			for i := range 101 {
				values = append(values, fmt.Sprintf("'customer_%d'", i))
			}
			f.exec(t, `
				CREATE TABLE %[1]s.accounts (
					id bigint,
					owner text
				) PARTITION BY LIST (owner COLLATE "C");
				CREATE TABLE %[1]s.accounts_default PARTITION OF %[1]s.accounts DEFAULT;
				INSERT INTO %[1]s.accounts VALUES (1, 'nobody');
				CREATE TABLE %[1]s.accounts_named (
					id bigint,
					owner text
				);
				INSERT INTO %[1]s.accounts_named VALUES (2, 'customer_7')`)

			f.requireAttachesWithoutAScan(t, "accounts", "accounts_named", "accounts_default", `ALTER TABLE %[1]s.accounts
				ATTACH PARTITION accounts_named
				FOR VALUES IN (`+strings.Join(values, ", ")+`)`,
				"FOR VALUES IN ("+strings.Join(values, ", ")+")")
		})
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
