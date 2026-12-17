package executor

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// These tests read whether the online attach's ATTACH skipped its scans
// from the report. The server says so only in DEBUG1 notices, which the
// attach collects on the ATTACH's own session; the fixture's pool asks for
// no notices, so every scan reported here was read by the attach itself.

// A plain key beside a DEFAULT partition: both proofs are validated before
// the ATTACH, which skips the scan of the table and of the DEFAULT
// partition. A rerun finds the table attached, runs no ATTACH, and reports
// no scan.
func TestAttachPartitionOnlineReportsBothScansSkipped(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, ordersAttachParent)

		rep, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, AttachScanSkipped, rep.TableScan)
		assert.Equal(t, AttachScanSkipped, rep.DefaultScan)

		again, err := f.attachOnline(t, f.pool, attachOrders2027Online, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.False(t, again.Attached)
		assert.Empty(t, again.TableScan)
		assert.Empty(t, again.DefaultScan)
	})
}

// A parent with no DEFAULT partition: the table's scan is skipped, and
// there is no DEFAULT partition for the ATTACH to scan.
func TestAttachPartitionOnlineReportsNoDefaultPartitionToScan(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.readings (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.readings_2026 PARTITION OF %[1]s.readings
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.readings_2027 (
				id bigint,
				day date
			);
			INSERT INTO %[1]s.readings_2027 VALUES (1, '2027-03-01')`)

		rep, err := f.attachOnlineTo(t, "readings", f.pool, `ALTER TABLE %[1]s.readings
			ATTACH PARTITION readings_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, AttachScanSkipped, rep.TableScan)
		assert.Equal(t, AttachScanNoDefaultPartition, rep.DefaultScan)
	})
}

// A DEFAULT partition attached to a parent with no other partition has no
// partition constraint: the server checks nothing and reports nothing, and
// the attach reports the table's scan skipped, with no other DEFAULT
// partition to scan.
func TestAttachPartitionOnlineReportsADefaultPartitionWithNothingToCheckAsSkipped(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.readings (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.readings_rest (
				id bigint,
				day date
			);
			INSERT INTO %[1]s.readings_rest VALUES (1, '2027-03-01')`)

		rep, err := f.attachOnlineTo(t, "readings", f.pool, `ALTER TABLE %[1]s.readings
			ATTACH PARTITION readings_rest DEFAULT`, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, "DEFAULT", rep.Bound)
		assert.Equal(t, AttachScanSkipped, rep.TableScan)
		assert.Equal(t, AttachScanNoDefaultPartition, rep.DefaultScan)
	})
}

// The online create attaches the table it created through the same step,
// so it reports the same scans: both skipped beside the DEFAULT partition.
func TestCreatePartitionOnlineReportsBothScansSkipped(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)

		rep, err := f.createOnline(t, createEvents2027Online)
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, AttachScanSkipped, rep.TableScan)
		assert.Equal(t, AttachScanSkipped, rep.DefaultScan)
	})
}

// The ATTACH's session, run without the flow's proofs, shows what a proof
// the server does not accept looks like to the attach: the server reports
// no skipped scan for a table without a proof, and the attach reads that
// table's scan as not skipped. With a proof on the new table alone, the
// same session reads the table's scan as skipped and the DEFAULT
// partition's as not. The table's pool asks for no notices; the session
// asks for them itself.
func TestAttachSessionReadsAScanTheServerDidNotSkip(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		const parent = `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
			CREATE TABLE %[1]s.events_2027_01 (
				id bigint NOT NULL,
				day date
			)`
		const attachJanuary = `ALTER TABLE %[1]s.events
			ATTACH PARTITION %[1]s.events_2027_01
			FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')`

		t.Run("without proofs both scans run", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, parent)

			notices := f.attachOnItsOwnSession(t, attachJanuary)
			assert.Equal(t, AttachScanNotSkipped, attachScanOf(notices, attachTableImpliedPrefix, "events_2027_01"))
			assert.Equal(t, AttachScanNotSkipped, attachScanOf(notices, attachDefaultImpliedPrefix, "events_default"))
		})

		t.Run("with the table's proof alone only the DEFAULT partition is scanned", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, parent)
			check, _, err := f.derive(t, attachJanuary)
			require.NoError(t, err)
			f.prove(t, "events_2027_01", "attach_bound", check)

			notices := f.attachOnItsOwnSession(t, attachJanuary)
			assert.Equal(t, AttachScanSkipped, attachScanOf(notices, attachTableImpliedPrefix, "events_2027_01"))
			assert.Equal(t, AttachScanNotSkipped, attachScanOf(notices, attachDefaultImpliedPrefix, "events_default"))
		})
	})
}

// attachOnItsOwnSession runs attachSQL, with %[1]s standing for the
// fixture's schema, as the attach step runs its ATTACH: on a session of its
// own opened from the fixture's pool (collectAttachNotices), asking for the
// scan notices right before it (askForScanNotices). It returns the notices
// the session received.
func (f attachProofFixture) attachOnItsOwnSession(t *testing.T, attachSQL string) []string {
	t.Helper()
	st, err := statement.ParseOne(fmt.Sprintf(attachSQL, f.schema))
	require.NoError(t, err)
	notices, err := collectAttachNotices(t.Context(), f.pool, func(session *pgx.Conn) error {
		return executeBoundedAttemptAs(t.Context(), session, st, attachFlowOptions.Attach, []string{f.schema}, "", askForScanNotices, nil)
	})
	require.NoError(t, err)
	return notices
}
