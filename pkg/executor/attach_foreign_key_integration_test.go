package executor

import (
	"context"
	"maps"
	"slices"

	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// These tests run the foreign key step against the server: it gives a table
// every enforced foreign key of the partitioned parent, validated, before
// the attach, and the ATTACH that follows adopts those foreign keys instead
// of creating and validating its own.

// tableFK is one foreign key on a table.
type tableFK struct {
	oid       uint32
	validated bool
	// adopted is whether a parent's foreign key has adopted it.
	adopted bool
}

// tableFKs maps each foreign key on the table to its state.
func (f attachProofFixture) tableFKs(t *testing.T, table string) map[string]tableFK {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT conname, oid, convalidated, conparentid <> 0
		FROM pg_catalog.pg_constraint
		WHERE conrelid = $1::regclass AND contype = 'f'`, pgx.Identifier{f.schema, table}.Sanitize())
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]tableFK{}
	for rows.Next() {
		var name string
		var fk tableFK
		require.NoError(t, rows.Scan(&name, &fk.oid, &fk.validated, &fk.adopted))
		got[name] = fk
	}
	require.NoError(t, rows.Err())
	return got
}

// serverMajor is the fixture server's major version.
func (f attachProofFixture) serverMajor(t *testing.T) int {
	t.Helper()
	var major int
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int / 10000").Scan(&major))
	return major
}

// paymentsFKParent is a partitioned table with two foreign keys of
// different rules to two plain tables. payments_2027 is the table to
// attach, with no foreign key and rows that satisfy both.
const paymentsFKParent = `
	CREATE TABLE %[1]s.accounts (
		id bigint PRIMARY KEY
	);
	CREATE TABLE %[1]s.merchants (
		id bigint PRIMARY KEY
	);
	INSERT INTO %[1]s.accounts VALUES (1), (2);
	INSERT INTO %[1]s.merchants VALUES (10);
	CREATE TABLE %[1]s.payments (
		id bigint NOT NULL,
		paid date NOT NULL,
		account_id bigint,
		merchant_id bigint,
		CONSTRAINT payments_account_fk FOREIGN KEY (account_id)
			REFERENCES %[1]s.accounts (id) ON DELETE CASCADE,
		CONSTRAINT payments_merchant_fk FOREIGN KEY (merchant_id)
			REFERENCES %[1]s.merchants (id) DEFERRABLE INITIALLY DEFERRED
	) PARTITION BY RANGE (paid);
	CREATE TABLE %[1]s.payments_2026 PARTITION OF %[1]s.payments
		FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
	CREATE TABLE %[1]s.payments_2027 (
		id bigint NOT NULL,
		paid date NOT NULL,
		account_id bigint,
		merchant_id bigint
	);
	INSERT INTO %[1]s.payments_2027 VALUES
		(1, '2027-03-01', 1, 10),
		(2, '2027-04-01', 2, NULL)`

const attachPaymentsFK2027 = `ALTER TABLE %[1]s.payments
	ATTACH PARTITION %[1]s.payments_2027
	FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`

// From a table with no foreign key, the step adds both of the parent's NOT
// VALID and validates them. A rerun finds both and adds nothing. The ATTACH
// then adopts exactly those two, by OID, and creates no foreign key of its
// own, which it would have validated under its ACCESS EXCLUSIVE lock.
func TestEnsureAttachForeignKeysGivesTheTableEveryForeignKeyAndTheAttachAddsNone(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKParent)
		parent, table := f.parentOID(t, "payments"), f.standalone(t, "payments_2027")

		var ran []string
		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0,
			func(_ progress.Operation, sql string) { ran = append(ran, sql) })
		require.NoError(t, err)
		require.Len(t, results, 2)
		qualified := pgx.Identifier{f.schema, "payments_2027"}.Sanitize()
		accountFK := derivedPartitionIndexName("payments_account_fk", table.oid)
		merchantFK := derivedPartitionIndexName("payments_merchant_fk", table.oid)
		assert.Equal(t, "payments_account_fk", results[0].parentFK)
		assert.Equal(t, leafFKAdded, results[0].action)
		assert.Equal(t, accountFK, results[0].constraint)
		assert.Equal(t, "payments_merchant_fk", results[1].parentFK)
		assert.Equal(t, leafFKAdded, results[1].action)
		assert.Equal(t, merchantFK, results[1].constraint)
		accounts := pgx.Identifier{f.schema, "accounts"}.Sanitize()
		merchants := pgx.Identifier{f.schema, "merchants"}.Sanitize()
		assert.Equal(t, []string{
			"ALTER TABLE " + qualified + " ADD CONSTRAINT " + pgx.Identifier{accountFK}.Sanitize() +
				` FOREIGN KEY ("account_id") REFERENCES ` + accounts + ` ("id") MATCH SIMPLE ON UPDATE NO ACTION ON DELETE CASCADE NOT DEFERRABLE INITIALLY IMMEDIATE NOT VALID`,
			"ALTER TABLE " + qualified + " VALIDATE CONSTRAINT " + pgx.Identifier{accountFK}.Sanitize(),
			"ALTER TABLE " + qualified + " ADD CONSTRAINT " + pgx.Identifier{merchantFK}.Sanitize() +
				` FOREIGN KEY ("merchant_id") REFERENCES ` + merchants + ` ("id") MATCH SIMPLE ON UPDATE NO ACTION ON DELETE NO ACTION DEFERRABLE INITIALLY DEFERRED NOT VALID`,
			"ALTER TABLE " + qualified + " VALIDATE CONSTRAINT " + pgx.Identifier{merchantFK}.Sanitize(),
		}, ran)
		before := f.tableFKs(t, "payments_2027")
		assert.Equal(t, map[string]tableFK{
			accountFK:  {oid: results[0].constraintOID, validated: true},
			merchantFK: {oid: results[1].constraintOID, validated: true},
		}, before)

		again, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		for _, r := range again {
			assert.Equal(t, leafFKFound, r.action, "a rerun finds %s's foreign key", r.parentFK)
		}
		assert.Equal(t, before, f.tableFKs(t, "payments_2027"), "a rerun adds nothing")

		f.attach(t, attachPaymentsFK2027)
		after := f.tableFKs(t, "payments_2027")
		require.Len(t, after, 2, "the attach created no foreign key of its own")
		for name, fk := range after {
			assert.Equal(t, before[name].oid, fk.oid, "%s is the foreign key the step gave the table", name)
			assert.True(t, fk.adopted, "%s is adopted by the parent's foreign key", name)
		}
	})
}

// A NOT VALID foreign key of the definition the table already has, under a
// name of its own, is validated where it stands. Without the step, the
// attach before PostgreSQL 18 leaves it and adds a second foreign key it
// validates; from 18 it adopts it and validates it under its lock.
func TestEnsureAttachForeignKeysValidatesTheTablesOwnNotValidForeignKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKParent)
		f.exec(t, `
			ALTER TABLE %[1]s.payments_2027
				ADD CONSTRAINT my_account_fk FOREIGN KEY (account_id)
				REFERENCES %[1]s.accounts (id) ON DELETE CASCADE NOT VALID`)
		parent, table := f.parentOID(t, "payments"), f.standalone(t, "payments_2027")
		mine := f.tableFKs(t, "payments_2027")["my_account_fk"]
		require.False(t, mine.validated)

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, leafFKResult{action: leafFKValidated, constraint: "my_account_fk", constraintOID: mine.oid}, results[0].leafFKResult)

		f.attach(t, attachPaymentsFK2027)
		after := f.tableFKs(t, "payments_2027")
		require.Len(t, after, 2)
		assert.Equal(t, tableFK{oid: mine.oid, validated: true, adopted: true}, after["my_account_fk"])
	})
}

// A row whose account is missing fails the VALIDATE, typed. The foreign key
// stays NOT VALID on the table, refusing new orphan rows, and a rerun once
// the row is fixed validates it where it stands.
func TestEnsureAttachForeignKeysStopsOnAnOrphanRowAndResumes(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKParent)
		f.exec(t, `INSERT INTO %[1]s.payments_2027 VALUES (3, '2027-05-01', 99, NULL)`)
		parent, table := f.parentOID(t, "payments"), f.standalone(t, "payments_2027")
		accountFK := derivedPartitionIndexName("payments_account_fk", table.oid)

		_, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyViolation)
		fks := f.tableFKs(t, "payments_2027")
		require.Len(t, fks, 1, "the step stopped before the second foreign key")
		assert.False(t, fks[accountFK].validated)

		f.exec(t, `DELETE FROM %[1]s.payments_2027 WHERE id = 3`)
		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, leafFKValidated, results[0].action)
		assert.Equal(t, fks[accountFK].oid, results[0].constraintOID)
		assert.Equal(t, leafFKAdded, results[1].action)
	})
}

// A row whose merchant is missing fails the second foreign key's VALIDATE.
// The step returns the first foreign key's result with the error: that
// foreign key is on the table, validated, and stays.
func TestEnsureAttachForeignKeysReturnsTheEarlierResultsWithAFailure(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKParent)
		f.exec(t, `INSERT INTO %[1]s.payments_2027 VALUES (3, '2027-05-01', 1, 99)`)
		parent, table := f.parentOID(t, "payments"), f.standalone(t, "payments_2027")
		accountFK := derivedPartitionIndexName("payments_account_fk", table.oid)

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyViolation)
		assert.ErrorContains(t, err, "payments_merchant_fk")
		fks := f.tableFKs(t, "payments_2027")
		require.Len(t, results, 1, "the account foreign key was given before the merchant one failed")
		assert.Equal(t, attachForeignKeyResult{
			parentFK:     "payments_account_fk",
			leafFKResult: leafFKResult{action: leafFKAdded, constraint: accountFK, constraintOID: fks[accountFK].oid},
		}, results[0])
		assert.True(t, fks[accountFK].validated)
	})
}

// A parent can carry two foreign keys of one definition: PostgreSQL does
// not deduplicate them. The attach adopts the table's foreign key for one of
// them only and creates and validates a second for the other under its
// lock, and the leaf step cannot give the table two of one definition, so
// the step refuses the parent before it adds anything.
func TestEnsureAttachForeignKeysRefusesTwoParentForeignKeysOfOneDefinition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			);
			CREATE TABLE %[1]s.payments (
				id bigint NOT NULL,
				paid date NOT NULL,
				account_id bigint,
				CONSTRAINT payments_account_fk_a FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id),
				CONSTRAINT payments_account_fk_b FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)
			) PARTITION BY RANGE (paid);
			CREATE TABLE %[1]s.payments_2027 (
				id bigint NOT NULL,
				paid date NOT NULL,
				account_id bigint
			)`)
		_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), f.standalone(t, "payments_2027"), attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyConflict)
		assert.Empty(t, f.tableFKs(t, "payments_2027"), "nothing is added for a parent the step cannot satisfy")
	})
}

// Every refusal runs before the first ADD: a parent whose second foreign key
// references a partitioned table, which the step refuses for a table to
// attach that is itself partitioned, is refused before its first, supported
// one is added and validated, a scan the attach could not use.
func TestEnsureAttachForeignKeysRefusesBeforeBuildingAnEarlierOne(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			);
			CREATE TABLE %[1]s.ledgers (
				id bigint NOT NULL,
				region int NOT NULL,
				PRIMARY KEY (id, region)
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.ledgers_1 PARTITION OF %[1]s.ledgers FOR VALUES IN (1);
			CREATE TABLE %[1]s.cards (
				id bigint NOT NULL,
				issued date NOT NULL,
				account_id bigint,
				ledger_id bigint,
				ledger_region int,
				CONSTRAINT cards_account_fk FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id),
				CONSTRAINT cards_ledger_fk FOREIGN KEY (ledger_id, ledger_region) REFERENCES %[1]s.ledgers (id, region)
			) PARTITION BY RANGE (issued);
			CREATE TABLE %[1]s.cards_2027 (
				id bigint NOT NULL,
				issued date NOT NULL,
				account_id bigint,
				ledger_id bigint,
				ledger_region int
			) PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.cards_2027_low PARTITION OF %[1]s.cards_2027
				FOR VALUES FROM (0) TO (1000)`)
		_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "cards"), f.standalonePartitioned(t, "cards_2027"), attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyReferencedTable)
		assert.Empty(t, f.tableFKs(t, "cards_2027"), "the refused foreign key is refused before the supported one is built and validated")
	})
}

// From PostgreSQL 15 an ON DELETE SET NULL or SET DEFAULT can name the
// columns it clears. The step gives the table the parent's column list by
// column name: here the table declares its columns in another order, so
// account_id is the table's column 1 and the parent's column 3, and a list
// copied by number would name the table's id instead. The attach adopts the
// table's foreign key, which it picks without comparing the list, and the
// adopted foreign key clears account_id alone.
func TestEnsureAttachForeignKeysGivesTheTableAnOnDeleteColumnList(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); major < 15 {
			t.Skipf("PostgreSQL %d has no ON DELETE column list", major)
		}
		f.exec(t, `
			CREATE TABLE %[1]s.accounts (
				id bigint NOT NULL,
				region int NOT NULL,
				PRIMARY KEY (id, region)
			);
			INSERT INTO %[1]s.accounts VALUES (1, 7);
			CREATE TABLE %[1]s.cards (
				id bigint NOT NULL,
				issued date NOT NULL,
				account_id bigint,
				region int,
				CONSTRAINT cards_account_fk FOREIGN KEY (account_id, region)
					REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL (account_id)
			) PARTITION BY RANGE (issued);
			CREATE TABLE %[1]s.cards_2027 (
				account_id bigint,
				region int,
				id bigint NOT NULL,
				issued date NOT NULL
			);
			INSERT INTO %[1]s.cards_2027 VALUES (1, 7, 100, '2027-03-01')`)
		parent, table := f.parentOID(t, "cards"), f.standalone(t, "cards_2027")

		var ran []string
		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0,
			func(_ progress.Operation, sql string) { ran = append(ran, sql) })
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, leafFKAdded, results[0].action)
		require.NotEmpty(t, ran)
		assert.Contains(t, ran[0], `ON DELETE SET NULL ("account_id")`)

		// The online attach's check before the ATTACH reads the table's
		// foreign key, column list included, as the one the attach adopts.
		rep, err := f.attachOnlineTo(t, "cards", f.pool, `ALTER TABLE %[1]s.cards
			ATTACH PARTITION %[1]s.cards_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		require.True(t, rep.Attached)
		assert.Contains(t, rep.Steps, AttachPartitionStep{Kind: AttachPartitionStepForeignKey, Name: "cards_account_fk", Action: "found"})
		after := f.tableFKs(t, "cards_2027")
		require.Len(t, after, 1, "the attach created no foreign key of its own")
		assert.Equal(t, tableFK{oid: results[0].constraintOID, validated: true, adopted: true}, after[results[0].constraint])

		f.exec(t, `DELETE FROM %[1]s.accounts WHERE id = 1`)
		var accountID *int64
		var region *int
		require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT account_id, region FROM "+
			pgx.Identifier{f.schema, "cards_2027"}.Sanitize()).Scan(&accountID, &region))
		assert.Nil(t, accountID, "the delete clears account_id")
		require.NotNil(t, region)
		assert.Equal(t, 7, *region, "and leaves region, which the list does not name")
	})
}

// A parent that is itself a partition carries the foreign keys it inherited
// as children of its parent's, on another table. Those are foreign keys the
// attach gives the table, so the step gives them too.
func TestEnsureAttachForeignKeysOnASubPartitionedParent(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			);
			CREATE TABLE %[1]s.payments (
				id bigint NOT NULL,
				paid date NOT NULL,
				account_id bigint,
				CONSTRAINT payments_account_fk FOREIGN KEY (account_id) REFERENCES %[1]s.accounts (id)
			) PARTITION BY RANGE (paid);
			CREATE TABLE %[1]s.payments_2027 PARTITION OF %[1]s.payments
				FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')
				PARTITION BY RANGE (id);
			CREATE TABLE %[1]s.payments_2027_low (
				id bigint NOT NULL,
				paid date NOT NULL,
				account_id bigint
			)`)
		results, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments_2027"), f.standalone(t, "payments_2027_low"), attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1, "the foreign key payments_2027 inherited from payments is one the attach gives payments_2027_low")
		assert.Equal(t, "payments_account_fk", results[0].parentFK)
		assert.Equal(t, leafFKAdded, results[0].action)
	})
}

// From PostgreSQL 18 a partitioned table's foreign key can be NOT VALID or
// NOT ENFORCED. The attach still validates a new partition against a NOT
// VALID one, so the step gives the table that foreign key validated. It
// clones a NOT ENFORCED one without a scan, so the step leaves it to the
// attach.
func TestEnsureAttachForeignKeysOnANotValidAndANotEnforcedParentForeignKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); major < 18 {
			t.Skipf("PostgreSQL %d has no NOT VALID or NOT ENFORCED foreign key on a partitioned table", major)
		}
		f.exec(t, `
			CREATE TABLE %[1]s.accounts (
				id bigint PRIMARY KEY
			);
			INSERT INTO %[1]s.accounts VALUES (1);
			CREATE TABLE %[1]s.transfers (
				id bigint NOT NULL,
				sent date NOT NULL,
				from_id bigint,
				to_id bigint
			) PARTITION BY RANGE (sent);
			ALTER TABLE %[1]s.transfers
				ADD CONSTRAINT transfers_from_fk FOREIGN KEY (from_id)
				REFERENCES %[1]s.accounts (id) NOT VALID;
			ALTER TABLE %[1]s.transfers
				ADD CONSTRAINT transfers_to_fk FOREIGN KEY (to_id)
				REFERENCES %[1]s.accounts (id) NOT ENFORCED;
			CREATE TABLE %[1]s.transfers_2027 (
				id bigint NOT NULL,
				sent date NOT NULL,
				from_id bigint,
				to_id bigint
			);
			INSERT INTO %[1]s.transfers_2027 VALUES (1, '2027-03-01', 1, 99)`)
		parent, table := f.parentOID(t, "transfers"), f.standalone(t, "transfers_2027")

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1, "the NOT ENFORCED foreign key needs nothing")
		assert.Equal(t, "transfers_from_fk", results[0].parentFK)
		assert.Equal(t, leafFKAdded, results[0].action)

		f.attach(t, `ALTER TABLE %[1]s.transfers
			ATTACH PARTITION %[1]s.transfers_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		after := f.tableFKs(t, "transfers_2027")
		require.Len(t, after, 2, "the attach cloned only the NOT ENFORCED foreign key")
		assert.Equal(t, tableFK{oid: results[0].constraintOID, validated: true, adopted: true}, after[results[0].constraint])
	})
}

// entriesReferencingPartitionedLedgers is a parent whose foreign key
// references ledgers, partitioned by region. PostgreSQL puts beside
// entries_ledger_fk one more foreign key per partition of ledgers, which
// the step reads past. Each test adds the table to attach.
const entriesReferencingPartitionedLedgers = `
	CREATE TABLE %[1]s.ledgers (
		id bigint NOT NULL,
		region int NOT NULL,
		PRIMARY KEY (id, region)
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.ledgers_1 PARTITION OF %[1]s.ledgers FOR VALUES IN (1);
	CREATE TABLE %[1]s.ledgers_2 PARTITION OF %[1]s.ledgers FOR VALUES IN (2);
	INSERT INTO %[1]s.ledgers VALUES (10, 1), (20, 2);
	CREATE TABLE %[1]s.entries (
		id bigint NOT NULL,
		posted date NOT NULL,
		ledger_id bigint,
		ledger_region int,
		CONSTRAINT entries_ledger_fk FOREIGN KEY (ledger_id, ledger_region)
			REFERENCES %[1]s.ledgers (id, region)
	) PARTITION BY RANGE (posted)`

// A plain table to attach is given a foreign key to the partitioned ledgers
// like any other: added NOT VALID, then validated against rows in both of
// ledgers' partitions. Its ADD makes PostgreSQL's own copies of the key for
// ledgers_1 and ledgers_2, which the step neither adds nor counts; the
// ATTACH then adopts the table's key and adds none.
func TestEnsureAttachForeignKeysGivesAPlainTableAForeignKeyToAPartitionedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, entriesReferencingPartitionedLedgers+`;
			CREATE TABLE %[1]s.entries_2027 (
				id bigint NOT NULL,
				posted date NOT NULL,
				ledger_id bigint,
				ledger_region int
			);
			INSERT INTO %[1]s.entries_2027 VALUES (1, '2027-03-01', 10, 1), (2, '2027-04-01', 20, 2)`)

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "entries"), f.standalone(t, "entries_2027"), attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "entries_ledger_fk", results[0].parentFK)
		assert.Equal(t, leafFKAdded, results[0].action)
		added := f.tableFKs(t, "entries_2027")[results[0].constraint]
		assert.Equal(t, tableFK{oid: results[0].constraintOID, validated: true}, added)

		f.exec(t, `ALTER TABLE %[1]s.entries
			ATTACH PARTITION %[1]s.entries_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		after := f.tableFKs(t, "entries_2027")
		assert.Equal(t, tableFK{oid: results[0].constraintOID, validated: true, adopted: true}, after[results[0].constraint],
			"the ATTACH adopts the key the step added")
	})
}

// A row whose ledger is missing stops the step at the VALIDATE of the
// table's foreign key to the partitioned ledgers. Once the row is fixed, a
// rerun validates the key it added, and a third run finds it. Before the
// ATTACH, PostgreSQL 14 leaves its copies of the key for ledgers_1 and
// ledgers_2 NOT VALID, so the rerun reads past foreign keys of the same
// referenced table that are not the table's own.
func TestEnsureAttachForeignKeysResumesUnderAPartitionedReference(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, entriesReferencingPartitionedLedgers+`;
			CREATE TABLE %[1]s.entries_2027 (
				id bigint NOT NULL,
				posted date NOT NULL,
				ledger_id bigint,
				ledger_region int
			);
			INSERT INTO %[1]s.entries_2027 VALUES (1, '2027-03-01', 10, 1), (2, '2027-04-01', 99, 2)`)
		parent, table := f.parentOID(t, "entries"), f.standalone(t, "entries_2027")

		_, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyViolation)

		f.exec(t, `UPDATE %[1]s.entries_2027 SET ledger_id = 20 WHERE id = 2`)
		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, leafFKValidated, results[0].action)

		again, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, again, 1)
		assert.Equal(t, leafFKFound, again[0].action)
		assert.Equal(t, results[0].constraintOID, again[0].constraintOID)

		f.exec(t, `ALTER TABLE %[1]s.entries
			ATTACH PARTITION %[1]s.entries_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		assert.Equal(t, tableFK{oid: results[0].constraintOID, validated: true, adopted: true},
			f.tableFKs(t, "entries_2027")[results[0].constraint])
	})
}

// After the step, the ATTACH does not check the table's rows against the
// partitioned ledgers: a row whose ledger is missing, inserted with the
// table's triggers off so the key does not see it, attaches. Any validation
// scan in the ATTACH would fail on that row.
func TestAttachAfterTheStepScansNothingUnderAPartitionedReference(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, entriesReferencingPartitionedLedgers+`;
			CREATE TABLE %[1]s.entries_2027 (
				id bigint NOT NULL,
				posted date NOT NULL,
				ledger_id bigint,
				ledger_region int
			);
			INSERT INTO %[1]s.entries_2027 VALUES (1, '2027-03-01', 10, 1)`)

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "entries"), f.standalone(t, "entries_2027"), attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)

		f.exec(t, `ALTER TABLE %[1]s.entries_2027 DISABLE TRIGGER ALL;
			INSERT INTO %[1]s.entries_2027 VALUES (2, '2027-03-02', 777, 1);
			ALTER TABLE %[1]s.entries_2027 ENABLE TRIGGER ALL`)
		f.exec(t, `ALTER TABLE %[1]s.entries
			ATTACH PARTITION %[1]s.entries_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		assert.Equal(t, tableFK{oid: results[0].constraintOID, validated: true, adopted: true},
			f.tableFKs(t, "entries_2027")[results[0].constraint])
	})
}

// Foreign keys the step cannot give the table are refused, typed, before
// anything is added for them, and a table that is already a partition is
// not the standalone table the step works on.
func TestEnsureAttachForeignKeysRefusesAForeignKeyItCannotGive(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		// The attach picks the table's foreign key to adopt without
		// comparing the ON DELETE column list (PostgreSQL 15), so two parent
		// foreign keys that differ only in it are one definition to it: it
		// would adopt the table's foreign key for one of them only.
		t.Run("two foreign keys that differ only in their ON DELETE column list", func(t *testing.T) {
			f := newFixture(t)
			if major := f.serverMajor(t); major < 15 {
				t.Skipf("PostgreSQL %d has no ON DELETE column list", major)
			}
			f.exec(t, `
				CREATE TABLE %[1]s.accounts (
					id bigint NOT NULL,
					region int NOT NULL,
					PRIMARY KEY (id, region)
				);
				CREATE TABLE %[1]s.cards (
					id bigint NOT NULL,
					issued date NOT NULL,
					account_id bigint,
					region int,
					CONSTRAINT cards_account_fk FOREIGN KEY (account_id, region)
						REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL (account_id),
					CONSTRAINT cards_region_fk FOREIGN KEY (account_id, region)
						REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL (region)
				) PARTITION BY RANGE (issued);
				CREATE TABLE %[1]s.cards_2027 (
					id bigint NOT NULL,
					issued date NOT NULL,
					account_id bigint,
					region int
				)`)
			_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "cards"), f.standalone(t, "cards_2027"), attachProofTestBudget, nil, 0, nil)
			require.ErrorIs(t, err, ErrPartitionedForeignKeyConflict)
			assert.Empty(t, f.tableFKs(t, "cards_2027"))
		})

		// A foreign key the table already has that differs from the parent's
		// only in its column list is one the attach could adopt in place of
		// the one the step would add, so the step refuses it and adds nothing.
		t.Run("a table foreign key that differs only in its ON DELETE column list", func(t *testing.T) {
			f := newFixture(t)
			if major := f.serverMajor(t); major < 15 {
				t.Skipf("PostgreSQL %d has no ON DELETE column list", major)
			}
			f.exec(t, `
				CREATE TABLE %[1]s.accounts (
					id bigint NOT NULL,
					region int NOT NULL,
					PRIMARY KEY (id, region)
				);
				CREATE TABLE %[1]s.cards (
					id bigint NOT NULL,
					issued date NOT NULL,
					account_id bigint,
					region int,
					CONSTRAINT cards_account_fk FOREIGN KEY (account_id, region)
						REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL (account_id)
				) PARTITION BY RANGE (issued);
				CREATE TABLE %[1]s.cards_2027 (
					id bigint NOT NULL,
					issued date NOT NULL,
					account_id bigint,
					region int,
					CONSTRAINT cards_2027_account_fk FOREIGN KEY (account_id, region)
						REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL
				)`)
			_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "cards"), f.standalone(t, "cards_2027"), attachProofTestBudget, nil, 0, nil)
			require.ErrorIs(t, err, ErrPartitionedForeignKeyConflict)
			assert.Equal(t, []string{"cards_2027_account_fk"}, slices.Collect(maps.Keys(f.tableFKs(t, "cards_2027"))))
		})

		// The same foreign key NOT VALID is one the check before the ATTACH
		// counts as a candidate the attach may pick, and from PostgreSQL 18
		// the attach adopts a NOT VALID one and validates it under its
		// lock. A foreign key the step added beside it would never make the
		// table ready, so every rerun of the online attach would stop at
		// that check; the step refuses it instead, permanently, naming it,
		// and adds nothing.
		t.Run("a NOT VALID table foreign key that differs only in its ON DELETE column list", func(t *testing.T) {
			f := newFixture(t)
			if major := f.serverMajor(t); major < 15 {
				t.Skipf("PostgreSQL %d has no ON DELETE column list", major)
			}
			f.exec(t, `
				CREATE TABLE %[1]s.accounts (
					id bigint NOT NULL,
					region int NOT NULL,
					PRIMARY KEY (id, region)
				);
				CREATE TABLE %[1]s.cards (
					id bigint NOT NULL,
					issued date NOT NULL,
					account_id bigint,
					region int,
					CONSTRAINT cards_account_fk FOREIGN KEY (account_id, region)
						REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL (account_id)
				) PARTITION BY RANGE (issued);
				CREATE TABLE %[1]s.cards_2027 (
					id bigint NOT NULL,
					issued date NOT NULL,
					account_id bigint,
					region int
				);
				ALTER TABLE %[1]s.cards_2027
					ADD CONSTRAINT cards_2027_account_fk FOREIGN KEY (account_id, region)
					REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL NOT VALID`)
			before := f.tableFKs(t, "cards_2027")
			require.Len(t, before, 1)
			require.False(t, before["cards_2027_account_fk"].validated)

			for range 2 {
				_, err := f.attachOnlineTo(t, "cards", f.pool, `ALTER TABLE %[1]s.cards
					ATTACH PARTITION %[1]s.cards_2027
					FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, attachFlowOptions, RunStep{})
				require.ErrorIs(t, err, ErrPartitionedForeignKeyConflict)
				assert.Equal(t, CodePartitionedForeignKeyConflict, OutcomeCode(err))
				assert.True(t, OutcomeCode(err).Permanent(), "a rerun meets the same foreign key")
				assert.ErrorContains(t, err, "cards_2027_account_fk")
				assert.Equal(t, before, f.tableFKs(t, "cards_2027"), "no foreign key is added or validated")
				assert.Empty(t, f.partitionBound(t, "cards_2027"), "the table is not attached")
			}
		})

		// The parent has two foreign keys, and only the second meets a NOT
		// VALID table foreign key with another ON DELETE column list. The
		// step decides both before it adds either, so the refusal leaves the
		// first unadded too: the table keeps only its own foreign key.
		t.Run("the conflict on the parent's second foreign key adds nothing for the first", func(t *testing.T) {
			f := newFixture(t)
			if major := f.serverMajor(t); major < 15 {
				t.Skipf("PostgreSQL %d has no ON DELETE column list", major)
			}
			f.exec(t, `
				CREATE TABLE %[1]s.issuers (
					id bigint PRIMARY KEY
				);
				CREATE TABLE %[1]s.accounts (
					id bigint NOT NULL,
					region int NOT NULL,
					PRIMARY KEY (id, region)
				);
				CREATE TABLE %[1]s.cards (
					id bigint NOT NULL,
					issued date NOT NULL,
					issuer_id bigint,
					account_id bigint,
					region int,
					CONSTRAINT cards_issuer_fk FOREIGN KEY (issuer_id)
						REFERENCES %[1]s.issuers (id)
				) PARTITION BY RANGE (issued);
				ALTER TABLE %[1]s.cards
					ADD CONSTRAINT cards_account_fk FOREIGN KEY (account_id, region)
					REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL (account_id);
				CREATE TABLE %[1]s.cards_2027 (
					id bigint NOT NULL,
					issued date NOT NULL,
					issuer_id bigint,
					account_id bigint,
					region int
				);
				ALTER TABLE %[1]s.cards_2027
					ADD CONSTRAINT cards_2027_account_fk FOREIGN KEY (account_id, region)
					REFERENCES %[1]s.accounts (id, region) ON DELETE SET NULL NOT VALID`)
			before := f.tableFKs(t, "cards_2027")

			_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "cards"), f.standalone(t, "cards_2027"), attachProofTestBudget, nil, 0, nil)
			require.ErrorIs(t, err, ErrPartitionedForeignKeyConflict)
			assert.ErrorContains(t, err, "cards_2027_account_fk")
			assert.Equal(t, before, f.tableFKs(t, "cards_2027"), "the issuer foreign key is not added before the refusal")
		})

		// A foreign key to a partitioned table puts one more foreign key on
		// the referencing table per referenced partition. The step reads
		// past those and refuses the partitioned reference for a table to
		// attach that is itself partitioned, whose step may be the
		// partitioned foreign key build, which does not take one.
		t.Run("a partitioned table referencing a partitioned table", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, entriesReferencingPartitionedLedgers+`;
				CREATE TABLE %[1]s.entries_2027 (
					id bigint NOT NULL,
					posted date NOT NULL,
					ledger_id bigint,
					ledger_region int
				) PARTITION BY RANGE (id);
				CREATE TABLE %[1]s.entries_2027_low PARTITION OF %[1]s.entries_2027
					FOR VALUES FROM (0) TO (1000)`)
			var fks []parentForeignKey
			require.NoError(t, briefTx{pool: f.pool}.read(t.Context(), "read", func(ctx context.Context, q querier) error {
				var err error
				fks, err = readParentForeignKeys(ctx, q, f.parentOID(t, "entries"), f.serverMajor(t))
				return err
			}))
			require.Len(t, fks, 1, "the foreign key for ledgers_1 is read past")
			assert.Equal(t, "ledgers", fks[0].spec.refTable)

			_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "entries"), f.standalonePartitioned(t, "entries_2027"), attachProofTestBudget, nil, 0, nil)
			require.ErrorIs(t, err, ErrPartitionedForeignKeyReferencedTable)
			assert.ErrorContains(t, err, "entries_ledger_fk")
			assert.Empty(t, f.tableFKs(t, "entries_2027"))
		})

		t.Run("a table that is already a partition", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, paymentsFKParent)
			table := f.standalone(t, "payments_2027")
			f.exec(t, attachPaymentsFK2027)
			_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), table, attachProofTestBudget, nil, 0, nil)
			require.ErrorIs(t, err, ErrInvariantViolation)
		})
	})
}
