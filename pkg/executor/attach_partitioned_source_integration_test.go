package executor

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// These tests run the proof and constraint steps on a table that is itself
// partitioned: each CHECK the steps add reaches every partition below it,
// validated, SET NOT NULL skips every partition's scan on the helper's
// proof, and the ATTACH that follows scans no partition of the table.

// paymentsSubPartitioned is paymentsParent's parent with a table to attach
// that is partitioned by currency, two levels deep. No partition carries
// the parent's CHECKs or NOT NULLs, and no row breaks them, so the attach
// refuses the table until the steps have run.
const paymentsSubPartitioned = `
	CREATE TABLE %[1]s.payments (
		id bigint NOT NULL,
		paid date NOT NULL,
		amount integer,
		currency text,
		CONSTRAINT payments_amount_positive CHECK (amount > 0),
		CONSTRAINT payments_currency_code CHECK (length(currency) = 3)
	) PARTITION BY RANGE (paid);
	CREATE TABLE %[1]s.payments_2027 (
		id bigint,
		paid date,
		amount integer,
		currency text
	) PARTITION BY LIST (currency);
	CREATE TABLE %[1]s.payments_2027_usd PARTITION OF %[1]s.payments_2027
		FOR VALUES IN ('USD');
	CREATE TABLE %[1]s.payments_2027_other PARTITION OF %[1]s.payments_2027 DEFAULT
		PARTITION BY RANGE (paid);
	CREATE TABLE %[1]s.payments_2027_other_h1 PARTITION OF %[1]s.payments_2027_other
		FOR VALUES FROM ('2027-01-01') TO ('2027-07-01');
	CREATE TABLE %[1]s.payments_2027_other_h2 PARTITION OF %[1]s.payments_2027_other
		FOR VALUES FROM ('2027-07-01') TO ('2028-01-01');
	INSERT INTO %[1]s.payments_2027 VALUES
		(1, '2027-01-02', 5, 'USD'),
		(2, '2027-03-04', 7, 'AUD'),
		(3, '2027-09-10', 9, 'EUR')`

// paymentsSubPartitionedTables is the table to attach and every partition
// below it.
var paymentsSubPartitionedTables = []string{
	"payments_2027", "payments_2027_usd", "payments_2027_other", "payments_2027_other_h1", "payments_2027_other_h2",
}

// The bound proof, both of the parent's CHECKs, and the NOT NULL helper go
// on the partitioned table and reach every partition below it, validated.
// SET NOT NULL proves each column on every table of the tree from the
// helper, which is then dropped from all of them. The attach, which refused
// the table before, then proves the bound from the validated proof and scans
// no leaf.
func TestEnsureAttachConstraintsGivesASubPartitionedTableTheParentsChecksAndNotNulls(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsSubPartitioned)
		_, err := f.pool.Exec(t.Context(), fmt.Sprintf(attachPayments2027, f.schema))
		require.Error(t, err, "the attach refuses the table without the parent's constraints")

		check, _, err := f.derive(t, attachPayments2027)
		require.NoError(t, err)
		bound := f.proofOn(t, attachProofBound, "payments_2027", check)
		res, err := ensureAttachProof(t.Context(), f.pool, bound, attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, attachProofAdded, res.action)

		pool, notices := noticePool(t, f.url)
		results, err := ensureAttachConstraints(t.Context(), pool, f.tableOID(t, "payments"), f.attachTable(t, "payments_2027"),
			attachProofTestBudget, 0, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, []attachConstraintResult{
			{check: "payments_amount_positive", action: attachConstraintAdded},
			{check: "payments_currency_code", action: attachConstraintAdded},
			{column: "id", action: attachConstraintSetNotNull},
			{column: "paid", action: attachConstraintSetNotNull},
		}, results)
		// Two columns on each of the five tables of the tree.
		assert.Equal(t, 10, provedNotNull(notices()), "every SET NOT NULL proved its column from the helper instead of scanning")

		for _, table := range paymentsSubPartitionedTables {
			assert.Equal(t, map[string]bool{
				bound.name():               true,
				"payments_amount_positive": true,
				"payments_currency_code":   true,
			}, f.checks(t, table), "%s carries the proofs, validated, and no helper", table)
			assert.True(t, f.notNull(t, table, "id"), table)
			assert.True(t, f.notNull(t, table, "paid"), table)
		}

		requireNoScan(t, f.attach(t, attachPayments2027), "payments_2027")
	})
}

// A row of a leaf two levels down breaks the parent's CHECK. The VALIDATE
// on the partitioned table scans that leaf too and fails typed, and the
// CHECK stays NOT VALID on the table and every partition below it,
// refusing new rows that break it.
func TestEnsureAttachConstraintsFailsTypedOnARowOfANestedLeaf(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsSubPartitioned)
		f.exec(t, `INSERT INTO %[1]s.payments_2027 VALUES (4, '2027-10-11', -1, 'NZD')`)

		_, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "payments"), f.attachTable(t, "payments_2027"),
			attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachProofViolation)
		for _, table := range paymentsSubPartitionedTables {
			assert.Equal(t, map[string]bool{"payments_amount_positive": false}, f.checks(t, table), table)
		}
	})
}

// On PostgreSQL 18 a leaf's not-null constraint can be NOT VALID while the
// partitioned table above it allows NULL. SET NOT NULL on the table would
// leave that constraint NOT VALID, so the step refuses the column before it
// adds the NOT NULL helper. The parent's CHECKs, given first, stay.
func TestEnsureAttachConstraintsRefusesANotValidNotNullOnANestedLeaf(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); major < 18 {
			t.Skipf("a NOT VALID not-null constraint needs PostgreSQL 18, have %d", major)
		}
		f.exec(t, paymentsSubPartitioned)
		f.exec(t, `ALTER TABLE %[1]s.payments_2027_other_h2
			ADD CONSTRAINT payments_2027_other_h2_id_not_null NOT NULL id NOT VALID`)

		_, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "payments"), f.attachTable(t, "payments_2027"),
			attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachNotNullNotValid)
		assert.Equal(t, map[string]bool{
			"payments_amount_positive": true,
			"payments_currency_code":   true,
		}, f.checks(t, "payments_2027_other_h2"), "the CHECKs, which go first, stay; no NOT NULL helper was added")
		assert.False(t, f.notNull(t, "payments_2027", "id"))
	})
}

// The leaf with the NOT VALID not-null declares its columns in another
// order than the table to attach, so the column is at another position
// there. The step matches the leaf's constraint to the column by name and
// refuses the column.
func TestEnsureAttachConstraintsRefusesANotValidNotNullOnALeafOfAnotherColumnOrder(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); major < 18 {
			t.Skipf("a NOT VALID not-null constraint needs PostgreSQL 18, have %d", major)
		}
		f.exec(t, paymentsSubPartitioned)
		f.exec(t, `
			CREATE TABLE %[1]s.payments_2027_gbp (
				currency text,
				paid date,
				amount integer,
				id bigint
			);
			ALTER TABLE %[1]s.payments_2027
				ATTACH PARTITION %[1]s.payments_2027_gbp FOR VALUES IN ('GBP');
			ALTER TABLE %[1]s.payments_2027_gbp
				ADD CONSTRAINT payments_2027_gbp_id_not_null NOT NULL id NOT VALID`)

		_, err := ensureAttachConstraints(t.Context(), f.pool, f.tableOID(t, "payments"), f.attachTable(t, "payments_2027"),
			attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachNotNullNotValid)
		assert.False(t, f.notNull(t, "payments_2027", "id"))
	})
}

// A leaf's NOT VALID not-null is added after the step read the column and
// before SET NOT NULL's transaction. The statement leaves that constraint
// NOT VALID, so the step reads it back under the statement's locks and
// rolls the statement back.
func TestSetAttachNotNullRefusesANotValidNotNullAddedOnALeafBeforeTheStatement(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); major < 18 {
			t.Skipf("a NOT VALID not-null constraint needs PostgreSQL 18, have %d", major)
		}
		f.exec(t, paymentsSubPartitioned)
		table := f.attachTable(t, "payments_2027")
		helper := table.proof(attachProofNotNull, "(id IS NOT NULL)", "")
		f.prove(t, "payments_2027", helper.name(), helper.expr)
		f.exec(t, `ALTER TABLE %[1]s.payments_2027_other_h2
			ADD CONSTRAINT payments_2027_other_h2_id_not_null NOT NULL id NOT VALID`)
		setSQL := "ALTER TABLE " + pgx.Identifier{f.schema, "payments_2027"}.Sanitize() + ` ALTER COLUMN "id" SET NOT NULL`

		err := setAttachNotNull(t.Context(), briefTx{pool: f.pool}, helper, "id", setSQL)
		require.ErrorIs(t, err, errAttachNotNullNotValid)
		assert.False(t, f.notNull(t, "payments_2027", "id"), "the statement is rolled back")
	})
}

// The DEFAULT partition is itself partitioned. Its exclusion proof goes on
// it and reaches its leaf, validated, and the attach that follows scans
// neither the new table nor that leaf.
func TestEnsureAttachProofProvesAPartitionedDefaultPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				region text,
				day date
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT
				PARTITION BY LIST (region);
			CREATE TABLE %[1]s.events_default_eu PARTITION OF %[1]s.events_default
				FOR VALUES IN ('eu');
			CREATE TABLE %[1]s.events_2027_01 (
				id bigint NOT NULL,
				region text,
				day date
			);
			INSERT INTO %[1]s.events VALUES (1, 'eu', '2026-12-31');
			INSERT INTO %[1]s.events_2027_01 VALUES (2, 'eu', '2027-01-15')`)
		check, exclusion, err := f.derive(t, attachJanuary)
		require.NoError(t, err)
		bound := f.proofOn(t, attachProofBound, "events_2027_01", check)
		def := f.proofOn(t, attachProofDefault, "events_default", exclusion)

		for _, p := range []attachProof{bound, def} {
			res, err := ensureAttachProof(t.Context(), f.pool, p, attachProofTestBudget, 0, nil, nil)
			require.NoError(t, err, p.kind)
			assert.Equal(t, attachProofAdded, res.action, p.kind)
		}
		assert.Equal(t, map[string]bool{def.name(): true}, f.checks(t, "events_default_eu"), "the leaf carries the proof, validated")

		requireNoScan(t, f.attach(t, attachJanuary), "events_2027_01", "events_default")
	})
}

// A view is not a table the proof can go on: the step refuses it typed, not
// as an engine breach.
func TestEnsureAttachProofRefusesAView(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsWithDefault)
		f.exec(t, `CREATE VIEW %[1]s.events_view AS SELECT id, day FROM %[1]s.events_2027_01`)
		check, _, err := f.derive(t, attachJanuary)
		require.NoError(t, err)
		p := f.proofOn(t, attachProofBound, "events_view", check)

		_, err = ensureAttachProof(t.Context(), f.pool, p, attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachProofTableKind)
		assert.NotErrorIs(t, err, ErrInvariantViolation, "a view is not an engine breach")
	})
}

// The server refuses the proof's lock on a foreign table, whose CHECK it
// does not enforce on the rows. The step returns that refusal typed, not as
// an engine breach.
func TestEnsureAttachProofRefusesAForeignTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		wrapper := pgx.Identifier{f.schema + "_fdw"}.Sanitize()
		t.Cleanup(func() {
			_, err := f.pool.Exec(context.WithoutCancel(t.Context()), "DROP FOREIGN DATA WRAPPER IF EXISTS "+wrapper+" CASCADE")
			assert.NoError(t, err, "drop the test's foreign-data wrapper")
		})
		f.exec(t, eventsWithDefault)
		f.exec(t, `
			CREATE FOREIGN DATA WRAPPER `+wrapper+`;
			CREATE SERVER `+wrapper+` FOREIGN DATA WRAPPER `+wrapper+`;
			CREATE FOREIGN TABLE %[1]s.events_remote (
				id bigint NOT NULL,
				day date
			) SERVER `+wrapper)
		check, _, err := f.derive(t, attachJanuary)
		require.NoError(t, err)
		p := f.proofOn(t, attachProofBound, "events_remote", check)

		_, err = ensureAttachProof(t.Context(), f.pool, p, attachProofTestBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachProofTableKind)
		assert.NotErrorIs(t, err, ErrInvariantViolation, "a foreign table is not an engine breach")
	})
}

// A reader holds a leaf two levels below the table to attach. The ADD of
// the proof locks that leaf too, so with a holder wait the step waits
// outside the lock queue for the reader, and progress names it. Once the
// reader ends, the step adds and validates the CHECK.
func TestEnsureAttachProofWaitsOutALongReaderOfANestedLeaf(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsSubPartitioned)
		check, _, err := f.derive(t, attachPayments2027)
		require.NoError(t, err)
		p := f.proofOn(t, attachProofBound, "payments_2027", check)
		pool := f.poolWithLockTimeout(t, 200*time.Millisecond)
		release, readerPID := f.holdLock(t, "payments_2027_other_h2", "ACCESS SHARE")
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)

		type outcome struct {
			res attachProofResult
			err error
		}
		done := make(chan outcome, 1)
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() {
			res, err := ensureAttachProof(t.Context(), pool, p, attachProofTestBudget, 10*time.Second, tracker, nil)
			done <- outcome{res, err}
		})

		var wait *progress.LockHolderWait
		reportDeadline := time.Now().Add(5 * time.Second)
		for wait == nil && time.Now().Before(reportDeadline) {
			snap, err := tracker.Progress(t.Context())
			require.NoError(t, err)
			wait = snap.Detail.LockHolderWait
			if wait == nil {
				time.Sleep(50 * time.Millisecond)
			}
		}
		require.NotNil(t, wait, "progress reports the wait")
		assert.Equal(t, readerPID, wait.PID)

		release()
		got := <-done
		require.NoError(t, got.err)
		assert.Equal(t, attachProofAdded, got.res.action)
		validated, exists := f.proofValidated(t, p)
		assert.True(t, exists && validated)
	})
}
