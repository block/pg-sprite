package cli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here drive `pg-sprite discard SCHEMA.TABLE` for a table that
// no longer exists: a run stopped, and then someone dropped its table with
//
//	DROP TABLE orders CASCADE
//
// which takes an offline run's write fence with it but leaves the shadow,
// a live run's slot and publication, and the checkpoint row. The discard
// finds them by the table's name and drops them. They use the fixture of
// discard_integration_test.go.

// dropOrders drops the fixture table the way an operator gives up on it.
func (f discardFixture) dropOrders(t *testing.T) {
	t.Helper()
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
}

// An offline run stopped while it verifies, whose table was then dropped,
// leaves its shadow and its row; the fence went with the table. Discard
// drops the shadow and deletes the row, and reports no fence.
func TestDiscardOfADroppedTableDropsTheOfflineRunsShadowAndRow(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	f.dropOrders(t)
	require.True(t, f.relationPresent(t, stopped.ShadowTable), "DROP TABLE leaves the shadow")

	report, err := runDiscard(t, f.url, f.table())
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         f.table(),
		Outcome:       discardOutcomeDiscarded,
		RowPhase:      "verifying",
		Shadow:        stopped.ShadowTable,
	}, report)
	assert.False(t, f.relationPresent(t, stopped.ShadowTable))
	_, found := f.row(t)
	assert.False(t, found, "the checkpoint row is deleted")
}

// A live run stopped while it catches up, whose table was then dropped,
// leaves its shadow, its replication slot and publication, and its row.
// Discard drops all four: the slot's name comes from the table's name, so
// the table need not exist to find it.
func TestDiscardOfADroppedTableDropsTheLiveRunsShadowSlotAndRow(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseCatchingUp, false)
	f.dropOrders(t)
	require.True(t, slotPresent(t, f.pool, stopped.SlotName), "DROP TABLE leaves the slot")
	require.True(t, publicationPresent(t, f.pool, stopped.PublicationName), "DROP TABLE leaves the publication")

	report, err := runDiscard(t, f.url, f.table())
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         f.table(),
		Outcome:       discardOutcomeDiscarded,
		RowPhase:      "catching_up",
		Shadow:        stopped.ShadowTable,
		Slot:          stopped.SlotName,
		Publication:   stopped.PublicationName,
	}, report)
	assert.False(t, slotPresent(t, f.pool, stopped.SlotName), "the slot no longer holds WAL")
	assert.False(t, publicationPresent(t, f.pool, stopped.PublicationName))
	assert.False(t, f.relationPresent(t, stopped.ShadowTable))
	_, found := f.row(t)
	assert.False(t, found, "the checkpoint row is deleted")
}

// A table under the shadow's name that is not the run's shadow — the
// operator dropped the shadow and the source, then made a table of that
// name — is not the discard's to drop: the row's proof records the shadow
// the run built, and this is another relation. The discard is refused as
// shadow-foreign-relation with exit 2, and the table and the row stand.
func TestDiscardOfADroppedTableRefusesARelationThatIsNotTheRunsShadow(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	f.dropOrders(t)
	f.exec(t, `DROP TABLE %s.`+stopped.ShadowTable)
	f.exec(t, `
		CREATE TABLE %s.`+stopped.ShadowTable+` (
			id int PRIMARY KEY
		)`)

	report, err := runDiscard(t, f.url, f.table())
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, discardOutcomeRefused, report.Outcome)
	assert.Equal(t, string(schemachange.CauseForeignRelation), report.Cause)
	assert.Empty(t, report.Shadow)
	assert.Empty(t, report.RowPhase)
	assert.True(t, f.relationPresent(t, stopped.ShadowTable), "the other table stands")
	row, found := f.row(t)
	require.True(t, found, "the row stands")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)
}

// A view made under the dropped table's name is not a table, so the name
// resolves to the run left behind, but it is not gone either: the discard
// is refused as relation-exists with exit 2 and a report, and the shadow
// and the row stand.
func TestDiscardOfADroppedTableRefusesAViewUnderItsName(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	f.dropOrders(t)
	f.exec(t, `CREATE VIEW %s.orders AS SELECT 1 AS id`)

	report, err := runDiscard(t, f.url, f.table())
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, discardOutcomeRefused, report.Outcome)
	assert.Equal(t, discardCauseRelationExists, report.Cause)
	assert.True(t, f.relationPresent(t, stopped.ShadowTable), "the shadow stands")
	row, found := f.row(t)
	require.True(t, found, "the row stands")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)
}

// A name no table bears and no run left anything under still fails with
// exit 1 and no report, as a mistyped name does: nothing says a run was
// ever there, so it is not read as nothing to discard.
func TestDiscardOfADroppedTableWithNothingLeftFails(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgres(t))
	f.dropOrders(t)
	cmd := &DiscardCmd{DBFlags: DBFlags{URL: f.url}, Table: f.table()}
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	assert.ErrorIs(t, err, preflight.ErrTableNotFound)
	assert.NotErrorIs(t, err, verdict.ErrRefused)
	assert.Empty(t, out.String())
}
