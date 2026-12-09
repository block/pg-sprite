package executor

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the online attach under a parent whose foreign key
// references a partitioned table. PostgreSQL then puts beside the parent's
// foreign key one more per referenced partition (events_account_id_fkey1
// for accounts_p1, events_account_id_fkey2 for accounts_p2), each a child
// of it; the ATTACH clones those from the parent's own key, so readiness
// asks the table only for that one.

// eventsWithPartitionedAccountsParent is eventsWithAccountsParent with
// accounts partitioned in two, and events_2027 already carrying the
// parent's foreign key, validated, so the ATTACH has it to adopt.
const eventsWithPartitionedAccountsParent = eventsAndPartitionedAccounts + `;
	ALTER TABLE %[1]s.events_2027
		ADD CONSTRAINT events_2027_account_id_fkey
		FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)`

// eventsAndPartitionedAccounts is eventsWithPartitionedAccountsParent
// before events_2027 is given the parent's foreign key.
const eventsAndPartitionedAccounts = `
	CREATE TABLE %[1]s.accounts (
		id bigint PRIMARY KEY
	) PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.accounts_p1 PARTITION OF %[1]s.accounts FOR VALUES FROM (0) TO (1000);
	CREATE TABLE %[1]s.accounts_p2 PARTITION OF %[1]s.accounts FOR VALUES FROM (1000) TO (2000);
	INSERT INTO %[1]s.accounts VALUES (1), (2), (3), (1500);
	CREATE TABLE %[1]s.events (
		id bigint NOT NULL,
		day date NOT NULL,
		account_id bigint REFERENCES %[1]s.accounts (id)
	) PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
	INSERT INTO %[1]s.events VALUES (1, '2030-06-01', 1);
	CREATE TABLE %[1]s.events_2027 (
		account_id bigint,
		id bigint NOT NULL,
		day date NOT NULL
	);
	INSERT INTO %[1]s.events_2027 VALUES (2, 2, '2027-03-01'), (1500, 3, '2027-09-01')`

// The table carries the parent's foreign key to the partitioned accounts,
// and with it PostgreSQL's copies for accounts_p1 and accounts_p2. The step
// attaches it, adopting the table's own key, and does not ask the table for
// the parent's per-partition copies, which the ATTACH clones.
func TestAttachPartitionOnlineUnderAForeignKeyToAPartitionedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsWithPartitionedAccountsParent)
		target := f.attachTarget(t)

		res, err := attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, 0, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, attachPartitionAttached, res.action)
		assert.Equal(t, events2027Bound, f.partitionBound(t, "events_2027"))
		_, parentFK := f.foreignKeyOf(t, "events_2027", "events_2027_account_id_fkey")
		assert.NotZero(t, parentFK, "the table's foreign key is attached to the parent's")
	})
}

// The foreign key step, like the manual path, gives the table its key NOT
// VALID and then validates it. Before PostgreSQL 18 that leaves the
// table's per-partition copies, events_2027_account_id_fkey1 and
// events_2027_account_id_fkey2, NOT VALID. Readiness asks the table only
// for the parent's own key, not for its copies, and the table's own key is
// validated, so the step attaches, and the ATTACH leaves no NOT VALID
// foreign key on the table.
func TestAttachPartitionOnlineAdoptsAKeyToAPartitionedTableAddedNotValidThenValidated(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAndPartitionedAccounts)
		f.exec(t, `
			ALTER TABLE %[1]s.events_2027
				ADD CONSTRAINT events_2027_account_id_fkey
				FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)
				NOT VALID;
			ALTER TABLE %[1]s.events_2027
				VALIDATE CONSTRAINT events_2027_account_id_fkey`)

		res, err := attachPartitionOnline(t.Context(), f.pool, f.attachTarget(t), attachPartitionBudget, 0, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, attachPartitionAttached, res.action)
		_, parentFK := f.foreignKeyOf(t, "events_2027", "events_2027_account_id_fkey")
		assert.NotZero(t, parentFK, "the table's foreign key is attached to the parent's")
		var notValid int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_catalog.pg_constraint
			WHERE conrelid = $1::regclass AND contype = 'f' AND NOT convalidated`,
			qualifiedName(f.schema, "events_2027")).Scan(&notValid))
		assert.Zero(t, notValid)
	})
}

// A table without the parent's foreign key to the partitioned accounts is
// refused, and the key readiness asks for is the parent's own,
// events_account_id_fkey, not one of PostgreSQL's per-partition copies of
// it, which the ATTACH clones.
func TestAttachPartitionOnlineRefusesATableWithoutTheKeyToAPartitionedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsAndPartitionedAccounts)
		target := f.attachTarget(t)

		_, err := attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, 0, nil, nil)
		require.ErrorIs(t, err, errAttachForeignKeyNotReady)
		assert.Empty(t, f.partitionBound(t, "events_2027"))

		facts, err := readAttachTableFacts(t.Context(), f.pool, target)
		require.NoError(t, err)
		var asked []string
		for _, k := range facts.parentFKs {
			asked = append(asked, k.name)
		}
		assert.Equal(t, []string{"events_account_id_fkey"}, asked)
	})
}

// eventsWithSubPartitionedAccountsParent is eventsWithPartitionedAccountsParent
// with accounts_p1 itself partitioned, into accounts_p1a and accounts_p1b.
const eventsWithSubPartitionedAccountsParent = `
	CREATE TABLE %[1]s.accounts (
		id bigint PRIMARY KEY
	) PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.accounts_p1 PARTITION OF %[1]s.accounts
		FOR VALUES FROM (0) TO (1000)
		PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.accounts_p1a PARTITION OF %[1]s.accounts_p1 FOR VALUES FROM (0) TO (500);
	CREATE TABLE %[1]s.accounts_p1b PARTITION OF %[1]s.accounts_p1 FOR VALUES FROM (500) TO (1000);
	CREATE TABLE %[1]s.accounts_p2 PARTITION OF %[1]s.accounts FOR VALUES FROM (1000) TO (2000);
	INSERT INTO %[1]s.accounts VALUES (1), (2), (600), (1500);
	CREATE TABLE %[1]s.events (
		id bigint NOT NULL,
		day date NOT NULL,
		account_id bigint REFERENCES %[1]s.accounts (id)
	) PARTITION BY RANGE (day);
	CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
	INSERT INTO %[1]s.events VALUES (1, '2030-06-01', 1);
	CREATE TABLE %[1]s.events_2027 (
		account_id bigint,
		id bigint NOT NULL,
		day date NOT NULL
	);
	INSERT INTO %[1]s.events_2027 VALUES (2, 2, '2027-03-01'), (600, 3, '2027-06-01'), (1500, 4, '2027-09-01');
	ALTER TABLE %[1]s.events_2027
		ADD CONSTRAINT events_2027_account_id_fkey
		FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)`

// The parent's foreign key references accounts, whose accounts_p1 is
// partitioned in turn. The step waits out a reader of a leaf under it,
// which the ATTACH locks ACCESS EXCLUSIVE, and a reader of accounts_p1
// alone, which the ATTACH locks ACCESS EXCLUSIVE from PostgreSQL 15 and on
// 14 only against writers, where the step still waits for it. Progress
// names accounts, the table the foreign key references.
func TestAttachPartitionOnlineWaitsOutReadersBelowASubPartitionedReferencedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		t.Run("a reader of a leaf", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsWithSubPartitionedAccountsParent)
			f.attachWaitsOutAHolderOn(t, f.attachTarget(t), "accounts_p1a", "ACCESS SHARE", "accounts")
		})

		t.Run("a reader of the partitioned partition alone", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, eventsWithSubPartitionedAccountsParent)
			target := f.attachTarget(t)
			release, holderPID := f.holdOnlyLock(t, "accounts_p1", "ACCESS SHARE")
			f.attachWaitsOut(t, target, release, holderPID, "accounts")
		})
	})
}

// event_notes is partitioned and its foreign key references the parent, so
// the ATTACH locks it at most SHARE ROW EXCLUSIVE and does not lock its
// partitions. A reader of a partition of event_notes conflicts with
// neither, so the step attaches without waiting for it, on every major,
// PostgreSQL 14 included, where only a table the parent's key references
// has the readers of its partitions waited for.
func TestAttachPartitionOnlineDoesNotWaitForAReaderOfAPartitionOfAReferencingTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL,
				PRIMARY KEY (id, day)
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
			CREATE TABLE %[1]s.events_2027 (
				id bigint NOT NULL,
				day date NOT NULL,
				PRIMARY KEY (id, day)
			);
			INSERT INTO %[1]s.events_2027 VALUES (2, '2027-03-01');
			CREATE TABLE %[1]s.event_notes (
				event_id bigint NOT NULL,
				event_day date NOT NULL,
				note text,
				FOREIGN KEY (event_id, event_day) REFERENCES %[1]s.events (id, day)
			) PARTITION BY RANGE (event_day);
			CREATE TABLE %[1]s.event_notes_all PARTITION OF %[1]s.event_notes DEFAULT`)
		target := f.attachTarget(t)
		release, _ := f.holdLock(t, "event_notes_all", "ACCESS SHARE")
		f.attachDoesNotWait(t, target, release,
			"the step waited for a reader of a partition of a table whose key references the parent")
	})
}

// attachDoesNotWait runs the step with a holder wait while a lock release
// ends is held, and requires it to attach without waiting for that holder,
// well inside the wait it was given; otherwise it fails with msg.
func (f attachProofFixture) attachDoesNotWait(t *testing.T, target attachPartitionTarget, release func(), msg string) {
	t.Helper()
	defer release()
	type outcome struct {
		res attachPartitionResult
		err error
	}
	done := make(chan outcome, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		res, err := attachPartitionOnline(t.Context(), f.pool, target, attachPartitionBudget, time.Minute, nil, nil)
		done <- outcome{res, err}
	})
	attachDeadline := time.After(15 * time.Second)
	select {
	case got := <-done:
		require.NoError(t, got.err)
		assert.Equal(t, attachPartitionAttached, got.res.action)
	case <-attachDeadline:
		release()
		t.Fatal(msg)
	}
}

// A reader holds accounts_p1, a partition of the accounts the parent's
// foreign key references. The ATTACH takes ACCESS EXCLUSIVE on every
// partition of accounts on every major, so the step waits the reader out
// outside the lock queue, and progress names accounts, the table the
// foreign key references.
func TestAttachPartitionOnlineWaitsOutAReaderOfAPartitionOfTheReferencedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsWithPartitionedAccountsParent)
		f.attachWaitsOutAHolderOn(t, f.attachTarget(t), "accounts_p1", "ACCESS SHARE", "accounts")
	})
}

// A reader holds the partitioned accounts alone (LOCK TABLE ONLY), none of
// its partitions. From PostgreSQL 15 the ATTACH takes ACCESS EXCLUSIVE on
// the root too, so the step waits the reader out and progress names
// accounts. On PostgreSQL 14 it locks the root only against writers, so the
// reader does not block it, and the step attaches without waiting for it,
// well inside the holder wait it was given.
func TestAttachPartitionOnlineWaitsForAReaderOfThePartitionedReferencedRootFromPostgreSQL15(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsWithPartitionedAccountsParent)
		target := f.attachTarget(t)
		release, holderPID := f.holdOnlyLock(t, "accounts", "ACCESS SHARE")
		if f.serverMajor(t) > 14 {
			f.attachWaitsOut(t, target, release, holderPID, "accounts")
			return
		}
		f.attachDoesNotWait(t, target, release,
			"the step waited for a reader of the root that the ATTACH does not conflict with on PostgreSQL 14")
	})
}

// holdOnlyLock is holdLock on table alone, none of its partitions.
func (f attachProofFixture) holdOnlyLock(t *testing.T, table, mode string) (release func(), pid uint32) {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "LOCK TABLE ONLY "+pgx.Identifier{f.schema, table}.Sanitize()+" IN "+mode+" MODE")
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()::oid").Scan(&pid))
	var once sync.Once
	release = func() {
		once.Do(func() {
			assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context())))
		})
	}
	t.Cleanup(release)
	return release, pid
}
