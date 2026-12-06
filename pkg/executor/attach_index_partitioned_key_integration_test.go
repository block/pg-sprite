package executor

import (
	"strings"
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

// A parent's UNIQUE constraint is given to the table the same way as its
// primary key: the table gets a unique constraint of its own, which the
// attach adopts into the parent's.
func TestEnsureAttachIndexesGivesAPartitionedTableAUniqueConstraint(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, strings.Replace(keyedVisits,
			"CONSTRAINT visits_pkey PRIMARY KEY (id, day, region)",
			"CONSTRAINT visits_uniq UNIQUE (id, day, region)", 1))
		table := f.standalonePartitioned(t, "visits_2027")
		name := derivedPartitionIndexName("visits_uniq", table.oid)

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, attachIndexKeyed, results[0].action)
		assert.Equal(t, name, results[0].index)
		assert.Equal(t, []tableKey{{name: name}}, f.tableKeys(t, "visits_2027"))

		f.attach(t, attachVisits2027)
		assert.Equal(t, []tableKey{{name: name, adopted: true}}, f.tableKeys(t, "visits_2027"), "the parent's unique constraint adopted the table's")
	})
}

// A parent with a plain index and a key gets both on the table: the plain
// index through the partitioned index build, the key through the
// partitioned key build. The attach then builds nothing on any table of the
// tree.
func TestEnsureAttachIndexesGivesAPartitionedTableAnIndexAndAKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, keyedVisits)
		f.exec(t, `CREATE INDEX visits_region_idx ON %[1]s.visits (region)`)
		table := f.standalonePartitioned(t, "visits_2027")
		keyName := derivedPartitionIndexName("visits_pkey", table.oid)
		indexName := derivedPartitionIndexName("visits_region_idx", table.oid)

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		actions := map[string]attachIndexAction{}
		for _, r := range results {
			actions[r.parentIndex] = r.action
		}
		assert.Equal(t, map[string]attachIndexAction{"visits_pkey": attachIndexKeyed, "visits_region_idx": attachIndexBuilt}, actions)
		indexes := f.tableIndexes(t, "visits_2027")
		assert.Contains(t, indexes, keyName)
		assert.Contains(t, indexes, indexName)

		tree := []string{"visits_2027", "visits_2027_eu", "visits_2027_us"}
		before := map[string]map[string]attachedIndex{}
		for _, rel := range tree {
			before[rel] = f.tableIndexes(t, rel)
			require.Len(t, before[rel], 2, rel)
		}
		f.attach(t, attachVisits2027)
		for _, rel := range tree {
			after := f.tableIndexes(t, rel)
			require.Len(t, after, 2, "the attach built no index on %s", rel)
			for index, idx := range after {
				assert.Equal(t, before[rel][index].oid, idx.oid, "%s on %s is the index the step gave it", index, rel)
				assert.True(t, idx.attached, "%s on %s is attached", index, rel)
			}
		}
	})
}

// A run that stopped after giving the leaves their keys but before the
// table's own constraint resumes: the rerun finds each leaf's key under the
// name the build derives for it, reuses its index, and adds only the
// table's constraint.
func TestEnsureAttachIndexesResumesAKeyWhoseLeavesAreKeyed(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, keyedVisits)
		table := f.standalonePartitioned(t, "visits_2027")
		name := derivedPartitionIndexName("visits_pkey", table.oid)
		leaves := []string{"visits_2027_eu", "visits_2027_us"}
		for _, leaf := range leaves {
			leafName := derivedPartitionIndexName(name, f.tableOID(t, leaf))
			f.exec(t, `ALTER TABLE %[1]s.`+pgx.Identifier{leaf}.Sanitize()+`
				ADD CONSTRAINT `+pgx.Identifier{leafName}.Sanitize()+` PRIMARY KEY (id, day, region)`)
		}
		before := map[string]map[string]attachedIndex{}
		for _, leaf := range leaves {
			before[leaf] = f.tableIndexes(t, leaf)
		}

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, attachIndexKeyed, results[0].action)
		assert.Equal(t, []tableKey{{name: name}}, f.tableKeys(t, "visits_2027"))
		for _, leaf := range leaves {
			after := f.tableIndexes(t, leaf)
			require.Len(t, after, 1, leaf)
			for index, idx := range after {
				assert.Equal(t, before[leaf][index].oid, idx.oid, "%s on %s is the earlier run's index", index, leaf)
				assert.True(t, idx.attached, "%s on %s is attached to the table's key", index, leaf)
			}
		}
	})
}

// The partitioned key build resolves the table by name. When a caller
// passes the OID it resolved and proved, a different table renamed into
// that name is refused before anything is created on it.
func TestRunPartitionedKeyRefusesATableRenamedIntoTheResolvedOnesName(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, keyedVisits)
		resolved := f.standalonePartitioned(t, "visits_2027")
		f.exec(t, `ALTER TABLE %[1]s.visits_2027 RENAME TO visits_2027_moved;
			CREATE TABLE %[1]s.visits_2027 (
				id bigint NOT NULL,
				day date NOT NULL,
				region text NOT NULL
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.visits_2027_eu2 PARTITION OF %[1]s.visits_2027
				FOR VALUES IN ('eu')`)
		spec := partitionedKeySpec{
			kind:    partitionedPrimaryKey,
			name:    derivedPartitionIndexName("visits_pkey", resolved.oid),
			columns: []string{"id", "day", "region"},
		}
		req := partitionedKeyRequest{schema: f.schema, table: "visits_2027", spec: spec, tableOID: resolved.oid}

		_, err := runPartitionedKey(t.Context(), f.pool, req, attachIndexBudget, nil, 0)
		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Empty(t, f.tableKeys(t, "visits_2027"), "nothing was created on the replacement")
		assert.Empty(t, f.tableIndexes(t, "visits_2027"))
		assert.Empty(t, f.tableIndexes(t, "visits_2027_eu2"))
	})
}
