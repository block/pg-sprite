package executor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A read that covered nothing of a table has no foreign key columns and no
// missing one; it fails closed rather than return an empty column list.
func TestFKColumnsReadFailsClosedWhenNothingWasRead(t *testing.T) {
	_, err := columnsRead[int16]{}.of(partitionNode{oid: 1, schema: "app", name: "events"}, columnsForForeignKey)

	require.ErrorIs(t, err, ErrInvariantViolation)
}

// The batched foreign key column read gives each column's attribute number
// in the foreign key's order, which need not be the table's, and records
// the first requested column the table does not have, by name, so the
// table is refused rather than proven with one column fewer. The events
// fixture's columns are id (1), created_at (2), and payload (3).
func TestFKColumnsReadFindsAttnumsAndRefusesAMissingColumn(t *testing.T) {
	withPartitionedKeyServer(t, func(t *testing.T, newFixture func(t *testing.T) keyFixture) {
		t.Run("columns in the foreign key's order", func(t *testing.T) {
			f := newFixture(t)
			f.events(t)

			read, attnums, err := f.readParentFKColumns(t, []string{"payload", "id"})

			require.NoError(t, err)
			assert.Equal(t, []int16{3, 1}, attnums)
			assert.Equal(t, columnsRead[int16]{columns: []int16{3, 1}}, read)
		})

		t.Run("a column the table does not have", func(t *testing.T) {
			f := newFixture(t)
			f.events(t)

			read, attnums, err := f.readParentFKColumns(t, []string{"id", "nope"})

			assert.Equal(t, columnsRead[int16]{columns: []int16{1}, lacksColumn: true, missing: "nope"}, read)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrInvariantViolation, "a missing column is the request's, not a broken invariant")
			assert.Nil(t, attnums)
		})

		// One call reads every table by its own OID, so a table numbered
		// differently from events, here by a dropped column and another
		// column order, gets its own attribute numbers, and its dropped
		// column is read as missing.
		t.Run("tables numbered differently in one call", func(t *testing.T) {
			f := newFixture(t)
			f.events(t)
			f.exec(t, `
				CREATE TABLE %[1]s.archive (
					gone int,
					payload text,
					id bigint
				);
				ALTER TABLE %[1]s.archive DROP COLUMN gone`)
			events := parentNodeOf(indexTarget{tableOID: f.oid(t, "events"), schema: f.schema, table: "events"})
			archive := partitionNode{oid: f.oid(t, "archive"), schema: f.schema, name: "archive"}
			nodes := []partitionNode{events, archive}

			reads, err := readFKColumnsOf(t.Context(), f.begin(t), nodes, []string{"payload", "id"})

			require.NoError(t, err)
			assert.Equal(t, columnsRead[int16]{columns: []int16{3, 1}}, reads[events.oid])
			assert.Equal(t, columnsRead[int16]{columns: []int16{2, 3}}, reads[archive.oid])

			reads, err = readFKColumnsOf(t.Context(), f.begin(t), nodes, []string{"id", "gone"})

			require.NoError(t, err)
			assert.Equal(t, columnsRead[int16]{columns: []int16{1}, lacksColumn: true, missing: "gone"}, reads[events.oid])
			assert.Equal(t, columnsRead[int16]{columns: []int16{3}, lacksColumn: true, missing: "gone"}, reads[archive.oid])
		})

		// A column name is at most 63 bytes, so a 64-byte name matches no
		// column; the server is never asked to take it as a name, which it
		// would refuse with SQLSTATE 42622 rather than read it as missing.
		t.Run("a name too long to be a column name", func(t *testing.T) {
			f := newFixture(t)
			f.events(t)
			long := strings.Repeat("c", 64)

			read, attnums, err := f.readParentFKColumns(t, []string{"id", long})

			assert.Equal(t, columnsRead[int16]{columns: []int16{1}, lacksColumn: true, missing: long}, read)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrInvariantViolation, "a missing column is the request's, not a broken invariant")
			assert.Nil(t, attnums)
		})

		// The first missing column in the foreign key's order is the one
		// refused: nope comes before the over-long name, so nope is named.
		t.Run("a column the table does not have before a name too long", func(t *testing.T) {
			f := newFixture(t)
			f.events(t)

			read, _, err := f.readParentFKColumns(t, []string{"id", "nope", strings.Repeat("c", 64)})

			assert.Equal(t, columnsRead[int16]{columns: []int16{1}, lacksColumn: true, missing: "nope"}, read)
			require.Error(t, err)
		})
	})
}

// readParentFKColumns reads the named foreign key columns of the events
// table with the batched read, and returns the read and what of makes of it.
func (f keyFixture) readParentFKColumns(t *testing.T, names []string) (columnsRead[int16], []int16, error) {
	t.Helper()
	parent := parentNodeOf(indexTarget{tableOID: f.oid(t, "events"), schema: f.schema, table: "events"})
	reads, err := readFKColumnsOf(t.Context(), f.begin(t), []partitionNode{parent}, names)
	require.NoError(t, err)
	attnums, err := reads[parent.oid].of(parent, columnsForForeignKey)
	return reads[parent.oid], attnums, err
}
