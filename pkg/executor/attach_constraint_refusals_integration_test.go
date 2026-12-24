package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// These tests attach a table with a column the parent declares NOT NULL
// that the constraint step cannot set NOT NULL without a scan. The step
// would refuse it only after the bound proof was added and validated; the
// attach reads it from the catalog and refuses it before it gives the table
// anything, and so does its dry run. Each attaches events_2027 to events
// with attachEvents2027Online.

// For a column of a composite type, IS NOT NULL is the row test, true only
// when every field is non-null, so no helper CHECK lets SET NOT NULL on p
// skip its scan. The table carries no proof, so a run that went ahead would
// first prove the bound.
func TestAttachPartitionOnlineRefusesANullableCompositeColumnBeforeAnyStep(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		err := f.requireNotNullRefusedBeforeAnyStep(t, `
			CREATE TYPE %[1]s.pair AS (
				a int,
				b int
			);
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				p %[1]s.pair NOT NULL,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
				FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
			CREATE TABLE %[1]s.events_2027 (
				id bigint,
				p %[1]s.pair,
				day date
			);
			INSERT INTO %[1]s.events_2027 VALUES (1, ROW(1, NULL)::%[1]s.pair, '2027-01-02')`,
			errAttachColumnRowType, "events_2027")
		assert.Equal(t, CodeAttachPartitionColumnRowType, OutcomeCode(err))
	})
}

// On PostgreSQL 18 a not-null constraint can be NOT VALID, and setting the
// column NOT NULL would validate it under ACCESS EXCLUSIVE. The table
// carries no proof, so a run that went ahead would first prove the bound.
func TestAttachPartitionOnlineRefusesANotValidNotNullBeforeAnyStep(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		// Each case attaches its own events_2027 to this parent, whose id
		// is NOT NULL, in a schema of its own.
		newEvents := func(t *testing.T) attachProofFixture {
			t.Helper()
			f := newFixture(t)
			f.skipBeforeNotValidNotNull(t)
			f.exec(t, `
				CREATE TABLE %[1]s.events (
					id bigint NOT NULL,
					day date
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
					FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`)
			return f
		}

		t.Run("on the table", func(t *testing.T) {
			err := newEvents(t).requireNotNullRefusedBeforeAnyStep(t, `
				CREATE TABLE %[1]s.events_2027 (
					id bigint,
					day date
				);
				ALTER TABLE %[1]s.events_2027
					ADD CONSTRAINT events_2027_id_not_null NOT NULL id NOT VALID`,
				errAttachNotNullNotValid, "events_2027")
			assert.Equal(t, CodeAttachPartitionNotNullNotValid, OutcomeCode(err))
		})

		// A table to attach that is itself partitioned is set NOT NULL
		// through every partition below it, so a NOT VALID not-null
		// constraint on one of its leaves is refused as one on the table
		// itself is, before anything is given to either.
		t.Run("on a partition below the table", func(t *testing.T) {
			err := newEvents(t).requireNotNullRefusedBeforeAnyStep(t, `
				CREATE TABLE %[1]s.events_2027 (
					id bigint,
					day date
				) PARTITION BY RANGE (day);
				CREATE TABLE %[1]s.events_2027_h1 PARTITION OF %[1]s.events_2027
					FOR VALUES FROM ('2027-01-01') TO ('2027-07-01');
				ALTER TABLE %[1]s.events_2027_h1
					ADD CONSTRAINT events_2027_h1_id_not_null NOT NULL id NOT VALID`,
				errAttachNotNullNotValid, "events_2027_h1")
			assert.Equal(t, CodeAttachPartitionNotNullNotValid, OutcomeCode(err))
		})
	})
}

// skipBeforeNotValidNotNull skips a test on a server older than
// PostgreSQL 18, which has no NOT VALID not-null constraint.
func (f attachProofFixture) skipBeforeNotValidNotNull(t *testing.T) {
	t.Helper()
	if major := f.serverMajor(t); major < 18 {
		t.Skipf("a NOT VALID not-null constraint needs PostgreSQL 18, have %d", major)
	}
}

// requireNotNullRefusedBeforeAnyStep creates the tables sql declares,
// attaches events_2027 to events, and asserts the attach refused it with
// want before any step, leaving no bound proof on proofless. It returns the
// attach's error.
func (f attachProofFixture) requireNotNullRefusedBeforeAnyStep(t *testing.T, sql string, want error, proofless string) error {
	t.Helper()
	f.exec(t, sql)
	err := f.requireRefusedBeforeAnyStep(t, "events", attachEvents2027Online, want)
	assert.Empty(t, f.checks(t, proofless), "no bound proof was left")
	return err
}
