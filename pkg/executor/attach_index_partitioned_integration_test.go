package executor

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// These tests run the index step on a table to attach that is itself
// partitioned: it gives the table a valid partitioned index for each of the
// parent's indexes, through the partitioned index build, and the ATTACH that
// follows pairs them and builds no index anywhere in the table's tree.

// standalonePartitioned resolves a partitioned table that is not a
// partition yet.
func (f attachProofFixture) standalonePartitioned(t *testing.T, table string) partitionNode {
	t.Helper()
	return standalonePartitionedTable(f.standalone(t, table).oid, f.schema, table)
}

// visitsByRegion is partitioned by day with two indexes. visits_2027 is the
// table to attach, partitioned by region two levels deep, with no index
// anywhere in its tree: visits_2027_eu is a plain table, and visits_2027_us
// is split by id.
const visitsByRegion = `
	CREATE TABLE %[1]s.visits (
		id bigint NOT NULL,
		day date NOT NULL,
		region text NOT NULL,
		page text
	) PARTITION BY RANGE (day);
	CREATE INDEX visits_id_idx ON %[1]s.visits (id);
	CREATE INDEX visits_page_idx ON %[1]s.visits (lower(page));
	CREATE TABLE %[1]s.visits_2027 (
		id bigint NOT NULL,
		day date NOT NULL,
		region text NOT NULL,
		page text
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.visits_2027_eu PARTITION OF %[1]s.visits_2027
		FOR VALUES IN ('eu');
	CREATE TABLE %[1]s.visits_2027_us PARTITION OF %[1]s.visits_2027
		FOR VALUES IN ('us')
		PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.visits_2027_us_low PARTITION OF %[1]s.visits_2027_us
		FOR VALUES FROM (0) TO (100);
	CREATE TABLE %[1]s.visits_2027_us_high PARTITION OF %[1]s.visits_2027_us
		FOR VALUES FROM (100) TO (MAXVALUE);
	INSERT INTO %[1]s.visits_2027 VALUES
		(1, '2027-01-02', 'eu', '/Home'),
		(2, '2027-02-03', 'us', '/About'),
		(200, '2027-03-04', 'us', '/Home')`

const attachVisits2027 = `ALTER TABLE %[1]s.visits
	ATTACH PARTITION %[1]s.visits_2027
	FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`

// visits2027Tree is the table to attach and every partition below it.
var visits2027Tree = []string{"visits_2027", "visits_2027_eu", "visits_2027_us", "visits_2027_us_low", "visits_2027_us_high"}

// The step gives the partitioned table one partitioned index per parent
// index, under the derived name, valid because every partition below it has
// its index attached. The ATTACH then pairs them and builds no index on any
// table of the tree. A rerun before the attach finds both and builds
// nothing.
func TestEnsureAttachIndexesGivesAPartitionedTableValidPartitionedIndexes(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		parent, table := f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027")

		results, err := ensureAttachIndexes(t.Context(), f.pool, parent, table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		idName := derivedPartitionIndexName("visits_id_idx", table.oid)
		pageName := derivedPartitionIndexName("visits_page_idx", table.oid)
		require.Len(t, results, 2)
		assert.Equal(t, []attachIndexAction{attachIndexBuilt, attachIndexBuilt}, []attachIndexAction{results[0].action, results[1].action})
		assert.Equal(t, []string{idName, pageName}, []string{results[0].index, results[1].index})
		assert.True(t, f.indexValid(t, idName))
		assert.True(t, f.indexValid(t, pageName))
		for _, rel := range visits2027Tree {
			assert.Len(t, f.tableIndexes(t, rel), 2, "%s has both indexes", rel)
		}

		again, err := ensureAttachIndexes(t.Context(), f.pool, parent, table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		assert.Equal(t, []attachIndexAction{attachIndexFound, attachIndexFound}, []attachIndexAction{again[0].action, again[1].action})
		assert.Equal(t, results[0].indexOID, again[0].indexOID)

		before := map[string]map[string]attachedIndex{}
		for _, rel := range visits2027Tree {
			before[rel] = f.tableIndexes(t, rel)
		}
		f.attach(t, attachVisits2027)
		for _, rel := range visits2027Tree {
			after := f.tableIndexes(t, rel)
			require.Len(t, after, 2, "the attach built no index on %s", rel)
			for name, idx := range after {
				assert.Equal(t, before[rel][name].oid, idx.oid, "%s on %s is the index the step gave it", name, rel)
				assert.True(t, idx.attached, "%s on %s is attached", name, rel)
			}
		}
	})
}

// A stop can leave the table's partitioned index invalid under the derived
// name, with only some partitions' indexes attached. The attach would pass
// it over and build the parent's index on the whole tree, so the step
// resumes it: the same index, now valid.
func TestEnsureAttachIndexesResumesAPartitionedIndexAStopLeftInvalid(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		f.exec(t, `DROP INDEX %[1]s.visits_page_idx`)
		parent, table := f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027")
		name := derivedPartitionIndexName("visits_id_idx", table.oid)
		f.exec(t, fmt.Sprintf(`CREATE INDEX %s ON ONLY %%[1]s.visits_2027 (id)`, pgx.Identifier{name}.Sanitize()))
		f.exec(t, `CREATE INDEX visits_2027_eu_id ON %[1]s.visits_2027_eu (id)`)
		f.exec(t, fmt.Sprintf(`ALTER INDEX %%[1]s.%s ATTACH PARTITION %%[1]s.visits_2027_eu_id`, pgx.Identifier{name}.Sanitize()))
		require.False(t, f.indexValid(t, name))
		left := f.tableIndexes(t, "visits_2027")[name].oid

		results, err := ensureAttachIndexes(t.Context(), f.pool, parent, table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, attachIndexBuilt, results[0].action)
		assert.Equal(t, left, results[0].indexOID, "the index the stop left, resumed")
		assert.True(t, f.indexValid(t, name))
		assert.Equal(t, map[string]attachedIndex{"visits_2027_eu_id": {oid: f.tableIndexes(t, "visits_2027_eu")["visits_2027_eu_id"].oid, attached: true}},
			f.tableIndexes(t, "visits_2027_eu"), "the leaf's own index, attached before the stop, is kept")
	})
}

// A valid partitioned index of the table with the parent index's
// definition, under any name, is the one the attach pairs, so the step
// builds nothing for that parent index.
func TestEnsureAttachIndexesTakesAPartitionedIndexTheTableHas(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		f.exec(t, `DROP INDEX %[1]s.visits_page_idx`)
		f.exec(t, `CREATE INDEX visits_2027_by_id ON %[1]s.visits_2027 (id)`)
		before := f.tableIndexes(t, "visits_2027")

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		assert.Equal(t, []attachIndexResult{{
			parentIndex: "visits_id_idx", action: attachIndexFound, index: "visits_2027_by_id", indexOID: before["visits_2027_by_id"].oid,
		}}, results)
		assert.Equal(t, before, f.tableIndexes(t, "visits_2027"), "nothing was built")
	})
}

// The step does not build a parent's key constraint on a partitioned table:
// with none to pair, it refuses typed before building anything. A key the
// table already has, of the same columns, is the one the attach adopts, and
// the step takes it.
func TestEnsureAttachIndexesGivesAPartitionedTableOnlyAKeyItHas(t *testing.T) {
	const keyed = `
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
			FOR VALUES IN ('eu')`
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("no key on the table: refused, nothing built", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, keyed)

			_, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
			require.ErrorIs(t, err, errAttachIndexUnsupported)
			assert.Empty(t, f.tableIndexes(t, "visits_2027"))
			assert.Empty(t, f.tableIndexes(t, "visits_2027_eu"))
		})

		t.Run("the table has the key: taken", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, keyed+`;
				ALTER TABLE %[1]s.visits_2027 ADD CONSTRAINT visits_2027_pkey PRIMARY KEY (id, day, region)`)
			before := f.tableIndexes(t, "visits_2027")

			results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
			require.NoError(t, err)
			assert.Equal(t, []attachIndexResult{{
				parentIndex: "visits_pkey", action: attachIndexFound, index: "visits_2027_pkey", indexOID: before["visits_2027_pkey"].oid,
			}}, results)
		})
	})
}

// The partitioned index build's refusals reach the step: a unique index of
// the parent that does not hold a partition key of the table to attach
// could never be built on it, and a foreign table below the table can carry
// no index. Each is refused before anything is built.
func TestEnsureAttachIndexesRefusesWhatThePartitionedBuildRefuses(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("a unique index without the table's partition key", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, visitsByRegion)
			f.exec(t, `DROP INDEX %[1]s.visits_id_idx;
				DROP INDEX %[1]s.visits_page_idx;
				CREATE UNIQUE INDEX visits_id_day_key ON %[1]s.visits (id, day)`)

			_, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
			var keyErr *UniqueIndexPartitionKeyError
			require.ErrorAs(t, err, &keyErr)
			for _, rel := range visits2027Tree {
				assert.Empty(t, f.tableIndexes(t, rel), rel)
			}
		})

		t.Run("a foreign table below the table", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, visitsByRegion)
			f.exec(t, `CREATE FOREIGN DATA WRAPPER fdw_%[1]s`)
			t.Cleanup(func() {
				_, err := f.pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP FOREIGN DATA WRAPPER IF EXISTS fdw_%s CASCADE`, f.schema))
				assert.NoError(t, err)
			})
			f.exec(t, `CREATE SERVER srv_%[1]s FOREIGN DATA WRAPPER fdw_%[1]s;
				CREATE FOREIGN TABLE %[1]s.visits_2027_fx PARTITION OF %[1]s.visits_2027
					FOR VALUES IN ('fx') SERVER srv_%[1]s`)

			_, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
			require.ErrorIs(t, err, ErrForeignTablePartition)
			assert.Empty(t, f.tableIndexes(t, "visits_2027"))
		})
	})
}

// A primary key added to the parent after its plain indexes comes after
// them in OID order. The step still refuses the key the partitioned table
// lacks before it builds either plain index, since the refusal is known from
// the first read.
func TestEnsureAttachIndexesRefusesAPartitionedTablesMissingKeyBeforeBuildingAnyIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		f.exec(t, `ALTER TABLE %[1]s.visits ADD CONSTRAINT visits_pkey PRIMARY KEY (id, day, region)`)

		_, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, nil, 0, nil)
		require.ErrorIs(t, err, errAttachIndexUnsupported)
		for _, rel := range visits2027Tree {
			assert.Empty(t, f.tableIndexes(t, rel), "%s has no index", rel)
		}
	})
}

// A parent unique index that holds every partition key of the parent and
// of the table to attach, here (id, day, region), is built on the
// partitioned table as a valid unique partitioned index, and the ATTACH
// takes it.
func TestEnsureAttachIndexesGivesAPartitionedTableAUniqueIndexThatHoldsItsPartitionKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		f.exec(t, `DROP INDEX %[1]s.visits_id_idx;
			DROP INDEX %[1]s.visits_page_idx;
			CREATE UNIQUE INDEX visits_id_day_region_key ON %[1]s.visits (id, day, region)`)
		table := f.standalonePartitioned(t, "visits_2027")

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, attachIndexBuilt, results[0].action)
		name := derivedPartitionIndexName("visits_id_day_region_key", table.oid)
		assert.Equal(t, name, results[0].index)
		assert.True(t, f.indexValid(t, name))
		f.attachKeepsTheIndexes(t, "visits_2027", results, attachVisits2027)
	})
}

// Two parent indexes of one definition each get their own partitioned
// index on the table, under each one's derived name, and the ATTACH pairs
// each with its own.
func TestEnsureAttachIndexesGivesAPartitionedTableAnIndexForEachOfTwoIdenticalParentIndexes(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		f.exec(t, `DROP INDEX %[1]s.visits_page_idx;
			CREATE INDEX visits_id_idx_b ON %[1]s.visits (id)`)
		table := f.standalonePartitioned(t, "visits_2027")

		results, err := ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), table, attachIndexBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, []string{derivedPartitionIndexName("visits_id_idx", table.oid), derivedPartitionIndexName("visits_id_idx_b", table.oid)},
			[]string{results[0].index, results[1].index})
		f.attachKeepsTheIndexes(t, "visits_2027", results, attachVisits2027)
	})
}

// The step hands the run's tracker and step to the partitioned build: each
// partition's statements report as the run's step, and the partitions add
// no steps to the run's total.
func TestEnsureAttachIndexesReportsAPartitionedBuildAsTheRunsStep(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		f.exec(t, `DROP INDEX %[1]s.visits_page_idx`)
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		tracker.Start(4, progress.OperationAdmitting)

		_, err = ensureAttachIndexes(t.Context(), f.pool, f.parentOID(t, "visits"), f.standalonePartitioned(t, "visits_2027"), attachIndexBudget, tracker, 2, nil)
		require.NoError(t, err)
		snapshot, err := tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, snapshot.Step, "the build reports as the run's step")
		assert.Equal(t, 4, snapshot.TotalSteps, "the partitions add no steps to the run")
	})
}

// The partitioned build resolves the table by name. When a caller passes
// the OID it resolved and proved, a different table renamed into that name
// is refused before anything is created on it.
func TestRunPartitionedIndexRefusesATableRenamedIntoTheResolvedOnesName(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, visitsByRegion)
		resolved := f.standalonePartitioned(t, "visits_2027")
		f.exec(t, `ALTER TABLE %[1]s.visits_2027 RENAME TO visits_2027_moved;
			CREATE TABLE %[1]s.visits_2027 (
				id bigint NOT NULL,
				day date NOT NULL,
				region text NOT NULL,
				page text
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.visits_2027_eu2 PARTITION OF %[1]s.visits_2027
				FOR VALUES IN ('eu')`)
		name := derivedPartitionIndexName("visits_id_idx", resolved.oid)
		createSQL := fmt.Sprintf(`CREATE INDEX %s ON ONLY %s.visits_2027 (id)`, pgx.Identifier{name}.Sanitize(), pgx.Identifier{f.schema}.Sanitize())
		req := partitionedIndexRequest{schema: f.schema, table: "visits_2027", index: name, tableOID: resolved.oid}

		_, err := runPartitionedIndex(t.Context(), f.pool, req, createSQL, attachIndexBudget, nil, 0)
		require.ErrorIs(t, err, ErrInvariantViolation)
		assert.Empty(t, f.tableIndexes(t, "visits_2027"), "nothing was created on the replacement")
		assert.Empty(t, f.tableIndexes(t, "visits_2027_eu2"))
	})
}
