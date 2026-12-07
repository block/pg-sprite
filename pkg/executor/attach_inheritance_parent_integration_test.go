package executor

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover a table to attach that is a plain table with inheritance
// children. PostgreSQL's ATTACH refuses an inheritance parent as a
// partition, so the online attach refuses it before it gives the table, or
// the children that would inherit what it adds, anything.

// inheritanceParents lists the tables the table inherits from, by name.
func (f attachProofFixture) inheritanceParents(t *testing.T, table string) []string {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT inhparent::regclass::text FROM pg_catalog.pg_inherits
		WHERE inhrelid = $1::regclass ORDER BY 1`, pgx.Identifier{f.schema, table}.Sanitize())
	require.NoError(t, err)
	parents, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return parents
}

// The attach of orders_2027, which a plain table inherits from, is refused
// before the table is given anything: no bound proof on it or on the child
// that would inherit it, no NOT NULL, index, or foreign key, and no proof on
// the DEFAULT partition. The child still inherits from orders_2027, and the
// dry run's admission refuses the table the same way.
func TestAttachPartitionOnlineRefusesATableWithInheritanceChildren(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)
		f.exec(t, `
			CREATE TABLE %[1]s.orders_2027_archive ()
				INHERITS (%[1]s.orders_2027);
			INSERT INTO %[1]s.orders_2027_archive VALUES
				(4, '2027-04-01', 'eu', 1, 10)`)
		before := map[string][]string{}
		for _, table := range []string{"orders_2027", "orders_2027_archive", "orders_default"} {
			before[table] = f.partitionCatalog(t, table)
		}

		rep, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Empty(t, rep.Steps)
		assert.False(t, rep.Attached)
		f.requireNothingAdded(t, "orders_2027")
		f.requireNothingAdded(t, "orders_2027_archive")
		assert.Empty(t, f.proofConstraints(t, "orders_default"))
		for table, catalog := range before {
			assert.Equal(t, catalog, f.partitionCatalog(t, table), "the catalog of %s changed", table)
		}
		assert.Equal(t, []string{f.schema + ".orders_2027"}, f.inheritanceParents(t, "orders_2027_archive"))

		_, err = AdmitAttachPartition(t.Context(), f.pool, fmt.Sprintf(attachOrders2027Online, f.schema), true)
		assert.ErrorIs(t, err, ErrAttachPartitionTable)
	})
}

// The online create, resuming over an empty standalone events_2027 that a
// plain table inherits from, is refused the same way, although the rows it
// would refuse are the child's, which the create's own emptiness check of
// the table alone does not see. The table keeps only what it was found
// with, and the child keeps its row and its parent.
func TestCreatePartitionOnlineRefusesATableWithInheritanceChildren(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `
			CREATE TABLE %[1]s.events_2027 (
				LIKE %[1]s.events
				INCLUDING DEFAULTS
				INCLUDING GENERATED
				INCLUDING STORAGE
				INCLUDING COMPRESSION
				INCLUDING CONSTRAINTS
			);
			CREATE TABLE %[1]s.events_2027_archive ()
				INHERITS (%[1]s.events_2027);
			INSERT INTO %[1]s.events_2027_archive (id, day, total)
				VALUES (5, '2027-02-01', 3)`)
		before := map[string][]string{}
		for _, table := range []string{"events_2027", "events_2027_archive", "events_default"} {
			before[table] = f.partitionCatalog(t, table)
		}

		rep, err := f.createOnline(t, createEvents2027Online)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		// The run found the table under the name; it added nothing to it.
		assert.Equal(t, []AttachPartitionStep{{Kind: AttachPartitionStepTable, Name: "events_2027", Action: "found"}}, rep.Steps)
		assert.False(t, rep.Attached)
		assert.Empty(t, f.partitionBound(t, "events_2027"))
		assert.Empty(t, f.proofConstraints(t, "events_2027"))
		assert.Empty(t, f.proofConstraints(t, "events_2027_archive"))
		assert.Empty(t, f.proofConstraints(t, "events_default"))
		for table, catalog := range before {
			assert.Equal(t, catalog, f.partitionCatalog(t, table), "the catalog of %s changed", table)
		}
		assert.Equal(t, []string{f.schema + ".events_2027"}, f.inheritanceParents(t, "events_2027_archive"))
		var rows int
		require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf("SELECT count(*) FROM ONLY %s",
			pgx.Identifier{f.schema, "events_2027_archive"}.Sanitize())).Scan(&rows))
		assert.Equal(t, 1, rows)
	})
}
