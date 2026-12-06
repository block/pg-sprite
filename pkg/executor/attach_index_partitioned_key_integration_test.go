package executor

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the index step for a parent's PRIMARY KEY on a table to
// attach that is itself partitioned: the step gives the table a key
// constraint of its own through the partitioned key build, and the ATTACH
// that follows adopts it and builds no index anywhere in the table's tree.

// keyedVisits is partitioned by day with a primary key. visits_2027 is the
// table to attach, partitioned by region into two plain tables, with no
// index or key anywhere in its tree.
const keyedVisits = `
	CREATE TABLE %[1]s.visits (
		id bigint NOT NULL,
		day date NOT NULL,
		region text NOT NULL,
		CONSTRAINT visits_pkey PRIMARY KEY (id, day, region)
	) PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.visits_2027 (
		id bigint NOT NULL,
		day date NOT NULL,
		region text NOT NULL
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.visits_2027_eu PARTITION OF %[1]s.visits_2027
		FOR VALUES IN ('eu');
	CREATE TABLE %[1]s.visits_2027_us PARTITION OF %[1]s.visits_2027
		FOR VALUES IN ('us');
	INSERT INTO %[1]s.visits_2027 VALUES (1, '2027-01-02', 'eu'), (2, '2027-02-03', 'us')`

// tableKey is one key constraint of a table.
type tableKey struct {
	name string
	// adopted: the constraint is attached to a constraint of a parent.
	adopted bool
}

// tableKeys lists the table's primary key and unique constraints.
func (f attachProofFixture) tableKeys(t *testing.T, table string) []tableKey {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT conname, conparentid <> 0 FROM pg_catalog.pg_constraint
		WHERE conrelid = $1::regclass AND contype IN ('p', 'u') ORDER BY conname`, pgx.Identifier{f.schema, table}.Sanitize())
	require.NoError(t, err)
	defer rows.Close()
	var got []tableKey
	for rows.Next() {
		var c tableKey
		require.NoError(t, rows.Scan(&c.name, &c.adopted))
		got = append(got, c)
	}
	require.NoError(t, rows.Err())
	return got
}

// The step builds the table's key under the derived name: each leaf gets a
// unique index, built concurrently, and a primary key on it, which the
// table's own primary key adopts. A rerun finds the key. The ATTACH then
// adopts the table's key into the parent's and builds no index on any table
// of the tree.
func TestEnsureAttachIndexesGivesAPartitionedTableThePrimaryKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, keyedVisits)
		parent, table := f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027")
		name := derivedPartitionIndexName("visits_pkey", table.oid)

		results, err := ensureAttachIndexes(t.Context(), f.pool, parent, table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, attachIndexKeyed, results[0].action)
		assert.Equal(t, name, results[0].index)
		assert.Equal(t, f.tableIndexes(t, "visits_2027")[name].oid, results[0].indexOID)
		assert.Equal(t, []tableKey{{name: name}}, f.tableKeys(t, "visits_2027"))
		for _, leaf := range []string{"visits_2027_eu", "visits_2027_us"} {
			keys := f.tableKeys(t, leaf)
			require.Len(t, keys, 1, leaf)
			assert.True(t, keys[0].adopted, "%s's key is adopted by the table's", leaf)
		}

		again, err := ensureAttachIndexes(t.Context(), f.pool, parent, table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		assert.Equal(t, []attachIndexResult{{parentIndex: "visits_pkey", action: attachIndexFound, index: name, indexOID: results[0].indexOID}}, again)

		tree := []string{"visits_2027", "visits_2027_eu", "visits_2027_us"}
		before := map[string]map[string]attachedIndex{}
		for _, rel := range tree {
			before[rel] = f.tableIndexes(t, rel)
		}
		f.attach(t, attachVisits2027)
		for _, rel := range tree {
			after := f.tableIndexes(t, rel)
			require.Len(t, after, 1, "the attach built no index on %s", rel)
			for index, idx := range after {
				assert.Equal(t, before[rel][index].oid, idx.oid, "%s on %s is the index the step gave it", index, rel)
				assert.True(t, idx.attached, "%s on %s is attached", index, rel)
			}
		}
		assert.Equal(t, []tableKey{{name: name, adopted: true}}, f.tableKeys(t, "visits_2027"), "the parent's key adopted the table's")
	})
}

// A key the table already has, of the parent key's columns, is the one the
// attach adopts, so the step takes it and builds nothing.
func TestEnsureAttachIndexesTakesAKeyAPartitionedTableHas(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, keyedVisits)
		f.exec(t, `ALTER TABLE %[1]s.visits_2027 ADD CONSTRAINT visits_2027_pkey PRIMARY KEY (id, day, region)`)
		before := f.tableIndexes(t, "visits_2027")

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		assert.Equal(t, []attachIndexResult{{
			parentIndex: "visits_pkey", action: attachIndexFound, index: "visits_2027_pkey", indexOID: before["visits_2027_pkey"].oid,
		}}, results)
		assert.Equal(t, before, f.tableIndexes(t, "visits_2027"), "nothing was built")
	})
}

// A table to attach whose partition is itself partitioned. The partitioned
// key build gives every leaf at every level its key, and the
// sub-partitioned partition's own key adopts the ones below it, so the step
// gives the table its key as it does a one-level table.
func TestEnsureAttachIndexesGivesAKeyToATwoLevelPartitionedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.visits (
				id bigint NOT NULL,
				day date NOT NULL,
				region text NOT NULL,
				CONSTRAINT visits_pkey PRIMARY KEY (id, day, region)
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.visits_2027 (
				id bigint NOT NULL,
				day date NOT NULL,
				region text NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.visits_2027_eu PARTITION OF %[1]s.visits_2027
				FOR VALUES IN ('eu');
			CREATE TABLE %[1]s.visits_2027_us PARTITION OF %[1]s.visits_2027
				FOR VALUES IN ('us')
				PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.visits_2027_us_low PARTITION OF %[1]s.visits_2027_us
				FOR VALUES FROM (0) TO (100)`)

		table := f.standalonePartitioned(t, "visits_2027")
		name := derivedPartitionIndexName("visits_pkey", table.oid)

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, attachIndexKeyed, results[0].action)
		assert.Equal(t, name, results[0].index)
		assert.Equal(t, []tableKey{{name: name}}, f.tableKeys(t, "visits_2027"))
		for _, rel := range []string{"visits_2027_eu", "visits_2027_us", "visits_2027_us_low"} {
			keys := f.tableKeys(t, rel)
			require.Len(t, keys, 1, rel)
			assert.True(t, keys[0].adopted, "%s's key is adopted by the table above it", rel)
		}
	})
}
