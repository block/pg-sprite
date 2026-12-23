package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// These tests run the online attach under a parent that is itself a
// partition, with the ancestor's partition key in each shape the online
// attach proves on a parent of its own: the parent's constraint is rendered
// from each ancestor's key and bound as a bound proof is, so an ancestor's
// key names its collation and type as the parent's would, and the ATTACH
// scans nothing. An ancestor key the attach cannot prove is refused before
// anything is added.

// A root keyed by region COLLATE "C", or by the expression lower(region)
// COLLATE "C": the server's partition constraint of orders_eu compares
// under "C", so the table's proof must too. The expression is read from the
// root's parse tree, as a parent's own key expression is.
func TestAttachPartitionOnlineUnderAnAncestorKeyedByACollatedKeyScansNothing(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		for _, tc := range []struct{ name, key string }{
			{"collated column", `region COLLATE "C"`},
			{"collated expression", `lower(region) COLLATE "C"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.exec(t, `
					CREATE TABLE %[1]s.orders (
						id bigint NOT NULL,
						region text NOT NULL,
						day date NOT NULL
					) PARTITION BY LIST (`+tc.key+`);
					CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
						FOR VALUES IN ('eu')
						PARTITION BY RANGE (day);
					CREATE TABLE %[1]s.orders_eu_2027_01 (
						id bigint NOT NULL,
						region text NOT NULL,
						day date NOT NULL
					);
					INSERT INTO %[1]s.orders_eu_2027_01 VALUES (1, 'eu', '2027-01-15')`)

				f.requireAttachedWithoutScanning(t, "orders_eu", "orders_eu_2027_01", attachOrdersEU202701,
					"FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')")
			})
		}
	})
}

// A root keyed by a column of a domain over text: the ancestor's key is
// proven through the domain's base type, as a parent's own would be.
func TestAttachPartitionOnlineUnderAnAncestorKeyedByADomainScansNothing(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.region_code AS text;
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region %[1]s.region_code NOT NULL,
				day date NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_eu_2027_01 (
				id bigint NOT NULL,
				region %[1]s.region_code NOT NULL,
				day date NOT NULL
			);
			INSERT INTO %[1]s.orders_eu_2027_01 VALUES (1, 'eu', '2027-01-15')`)

		f.requireAttachedWithoutScanning(t, "orders_eu", "orders_eu_2027_01", attachOrdersEU202701,
			"FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')")
	})
}

// A root partitioned by hash: the parent's constraint is the server's own
// hash test over the root, which the table's proof carries.
func TestAttachPartitionOnlineUnderAHashAncestorScansNothing(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY HASH (id);
			CREATE TABLE %[1]s.orders_h0 PARTITION OF %[1]s.orders
				FOR VALUES WITH (MODULUS 2, REMAINDER 0)
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_h0_2027 (
				id bigint NOT NULL,
				day date NOT NULL
			)`)

		f.requireAttachedWithoutScanning(t, "orders_h0", "orders_h0_2027", `ALTER TABLE %[1]s.orders_h0
			ATTACH PARTITION %[1]s.orders_h0_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
			"FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')")
	})
}

// A root partitioned by a two-column range: the parent's constraint is the
// root's range over both columns.
func TestAttachPartitionOnlineUnderAMultiColumnRangeAncestorScansNothing(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.readings (
				site int NOT NULL,
				slot int NOT NULL,
				kind text NOT NULL
			) PARTITION BY RANGE (site, slot);
			CREATE TABLE %[1]s.readings_1 PARTITION OF %[1]s.readings
				FOR VALUES FROM (1, 0) TO (2, 0)
				PARTITION BY LIST (kind);
			CREATE TABLE %[1]s.readings_1_temp (
				site int NOT NULL,
				slot int NOT NULL,
				kind text NOT NULL
			);
			INSERT INTO %[1]s.readings_1_temp VALUES (1, 5, 'temp')`)

		f.requireAttachedWithoutScanning(t, "readings_1", "readings_1_temp", `ALTER TABLE %[1]s.readings_1
			ATTACH PARTITION %[1]s.readings_1_temp
			FOR VALUES IN ('temp')`,
			"FOR VALUES IN ('temp')")
	})
}

// A root keyed by a column under a nondeterministic collation, which the
// attach cannot prove on a parent of its own, is refused for an ancestor
// too, typed, before anything is added.
func TestAttachPartitionOnlineRefusesAnAncestorKeyUnderANondeterministicCollation(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE COLLATION %[1]s.case_insensitive (
				provider = icu,
				locale = 'und-u-ks-level2',
				deterministic = false
			);
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region text COLLATE %[1]s.case_insensitive NOT NULL,
				day date NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_eu_2027_01 (
				id bigint NOT NULL,
				region text COLLATE %[1]s.case_insensitive NOT NULL,
				day date NOT NULL
			)`)

		rep, err := f.attachOnlineTo(t, "orders_eu", f.pool, attachOrdersEU202701, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachBoundUnprovable)
		assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
		assert.False(t, rep.Attached)
		f.requireNothingAdded(t, "orders_eu_2027_01")
	})
}

// orders_eu has no partition yet, so its DEFAULT partition's own constraint
// is empty and the server's is orders_eu's constraint alone; the table's
// proof is that constraint.
func TestAttachPartitionOnlineAttachesTheOnlyPartitionOfASubPartitionedParentAsDefault(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.orders_eu_rest (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			);
			INSERT INTO %[1]s.orders_eu_rest VALUES (1, 'eu', '2027-03-01')`)

		f.requireDefaultAttachedWithoutAScan(t, "orders_eu", "orders_eu_rest", `ALTER TABLE %[1]s.orders_eu
			ATTACH PARTITION %[1]s.orders_eu_rest
			DEFAULT`)
	})
}

// The online create of a partition under orders_eu creates the table and
// attaches it under the same proof as an attach does.
func TestCreatePartitionOnlineUnderASubPartitionedParent(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.orders (
				id bigint NOT NULL,
				region text NOT NULL,
				day date NOT NULL
			) PARTITION BY LIST (region COLLATE "C");
			CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders
				FOR VALUES IN ('eu')
				PARTITION BY RANGE (day)`)
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "orders_eu", preflight.NoSizeLimit)
		require.NoError(t, err)

		rep, err := CreatePartitionOnline(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, fmt.Sprintf(`CREATE TABLE %[1]s.orders_eu_2027_01
			PARTITION OF %[1]s.orders_eu
			FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')`, f.schema), attachFlowOptions)
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')", f.partitionBound(t, "orders_eu_2027_01"))
		assert.Empty(t, f.proofConstraints(t, "orders_eu_2027_01"))
	})
}
