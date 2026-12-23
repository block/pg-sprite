package executor_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
)

func purgeQuarantine(t *testing.T, pool *pgxpool.Pool, schema, table, quarantine string) error {
	t.Helper()
	return executor.ExecutePurgeQuarantine(t.Context(), pool, schema, table, quarantine, dropTableBudget, executor.DefaultRetryPolicy())
}

// rowCount counts the rows a scan of schema.table reads, its partitions'
// and inheritance children's included.
func rowCount(t *testing.T, pool *pgxpool.Pool, schema, table string) int {
	t.Helper()
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(),
		fmt.Sprintf(`SELECT count(*) FROM %s.%s`, schema, table)).Scan(&rows))
	return rows
}

// A purge drops the quarantined table with everything that went into the
// quarantine with it, and then the quarantine schema:
//
//	CREATE TABLE t (
//	    id   serial PRIMARY KEY,
//	    a    int,
//	    b    int,
//	    note text
//	);
//	CREATE INDEX t_a_idx ON t (a);
//	CREATE STATISTICS t_ab ON a, b FROM t;
//
// The owned sequence, the indexes, the TOAST table the text column gets,
// the row type, and the statistics object all go with the table, so none
// refuses the purge.
func TestExecutePurgeQuarantineDropsTheTableAndTheSchema(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
			id   serial PRIMARY KEY,
			a    int,
			b    int,
			note text
		);
		CREATE INDEX t_a_idx ON %[1]s.t (a);
		CREATE STATISTICS %[1]s.t_ab ON a, b FROM %[1]s.t;
		INSERT INTO %[1]s.t (a, b, note) VALUES (1, 2, 'kept until the purge')`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)
	require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))

	require.NoError(t, purgeQuarantine(t, pool, schema, "t", quarantine))
	assert.False(t, schemaExists(t, pool, quarantine), "the quarantine schema is gone")
	var statistics int
	// Other tests on a shared server have their own t_ab, so only this
	// test's two schemas are counted.
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*) FROM pg_statistic_ext s JOIN pg_namespace n ON n.oid = s.stxnamespace
		WHERE n.nspname IN ($1, $2) AND s.stxname = 't_ab'`, schema, quarantine).Scan(&statistics))
	assert.Equal(t, 0, statistics, "the statistics object went with the table")
}

// Another table someone made in the quarantine schema since the quarantine
// is not the purge's to drop, so the purge is refused naming it, and
// nothing is dropped: the quarantined table, the other table, and the
// schema all stay.
//
//	-- quarantine t, then:
//	CREATE TABLE quarantine.notes (body text);
func TestExecutePurgeQuarantineRefusesASchemaHoldingAnotherObject(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY
		)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)
	require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.notes (
			body text
		)`, quarantine))
	require.NoError(t, err)

	err = purgeQuarantine(t, pool, schema, "t", quarantine)
	require.ErrorIs(t, err, executor.ErrQuarantineNotEmpty)
	assert.ErrorContains(t, err, "table "+quarantine+".notes", "the refusal names the object")
	assert.Equal(t, executor.CodeQuarantineNotEmpty, executor.OutcomeCode(err))
	assert.True(t, relationExists(t, pool, quarantine, "t"), "the quarantined table stays")
	assert.True(t, relationExists(t, pool, quarantine, "notes"), "the other table stays")
}

// A view in another schema that reads the quarantined table depends on
// it, and DROP TABLE without CASCADE refuses to drop the table under it,
// as a reviewed table drop is refused (SQLSTATE 2BP01). The purge reports
// the same dropped-table-has-dependents outcome, and nothing is dropped.
//
//	-- quarantine t, then:
//	CREATE VIEW reports.t_ids AS SELECT id FROM quarantine.t;
func TestExecutePurgeQuarantineRefusesATableAViewReads(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id int PRIMARY KEY
		)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)
	require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE VIEW %[1]s.t_ids AS SELECT id FROM %[2]s.t`, schema, quarantine))
	require.NoError(t, err)

	err = purgeQuarantine(t, pool, schema, "t", quarantine)
	require.ErrorIs(t, err, executor.ErrDroppedTableHasDependents)
	assert.Equal(t, executor.CodeDroppedTableHasDependents, executor.OutcomeCode(err))
	assert.True(t, relationExists(t, pool, quarantine, "t"), "the quarantined table stays")
	assert.True(t, relationExists(t, pool, schema, "t_ids"), "the view stays")
	assert.True(t, schemaExists(t, pool, quarantine), "the quarantine schema stays")
}

// A quarantined table attached as a partition of a live table during
// retention holds rows that table reads, and DROP TABLE drops a partition
// without CASCADE. The purge refuses it, as a reviewed table drop refuses a
// partition, and the live table keeps its rows.
//
//	CREATE TABLE events (id int, day int) PARTITION BY RANGE (day);
//	CREATE TABLE t (id int, day int);
//	INSERT INTO t VALUES (1, 5), (2, 6);
//	-- quarantine t, then:
//	ALTER TABLE events ATTACH PARTITION quarantine.t FOR VALUES FROM (0) TO (10);
func TestExecutePurgeQuarantineRefusesATablePartitionedIntoALiveTable(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id  int,
			day int
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.t (
			id  int,
			day int
		);
		INSERT INTO %[1]s.t VALUES (1, 5), (2, 6)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)
	require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		ALTER TABLE %s.events ATTACH PARTITION %s.t FOR VALUES FROM (0) TO (10)`, schema, quarantine))
	require.NoError(t, err)

	err = purgeQuarantine(t, pool, schema, "t", quarantine)
	require.ErrorIs(t, err, executor.ErrDroppedTableHasParent)
	assert.Equal(t, executor.CodeDroppedTableHasParent, executor.OutcomeCode(err))
	assert.Equal(t, 2, rowCount(t, pool, schema, "events"), "the live table keeps its rows")
	assert.True(t, schemaExists(t, pool, quarantine), "the quarantine schema stays")
}

// A quarantined table made an inheritance child of a live table during
// retention holds rows a scan of that table reads, and DROP TABLE drops an
// inheritance child without CASCADE. The purge refuses it, and the live
// table keeps reading the rows.
//
//	CREATE TABLE base (id int);
//	CREATE TABLE t (id int);
//	INSERT INTO t VALUES (1), (2);
//	-- quarantine t, then:
//	ALTER TABLE quarantine.t INHERIT base;
func TestExecutePurgeQuarantineRefusesAnInheritanceChildOfALiveTable(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.base (
			id int
		);
		CREATE TABLE %[1]s.t (
			id int
		);
		INSERT INTO %[1]s.t VALUES (1), (2)`, schema))
	require.NoError(t, err)
	quarantine := schema + "_q1"
	dropSchemaAtCleanup(t, pool, quarantine)
	require.NoError(t, quarantineTable(t, pool, schema, "t", plannedTableDefinition(t, pool, schema, "t"), quarantine))
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.t INHERIT %s.base`, quarantine, schema))
	require.NoError(t, err)

	err = purgeQuarantine(t, pool, schema, "t", quarantine)
	require.ErrorIs(t, err, executor.ErrDroppedTableHasParent)
	assert.Equal(t, 2, rowCount(t, pool, schema, "base"), "the live table keeps reading the rows")
	assert.True(t, relationExists(t, pool, quarantine, "t"), "the quarantined table stays")
}
