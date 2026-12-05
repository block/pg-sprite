package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/progress"
)

// These tests run the foreign key step on a table to attach that is itself
// partitioned: it gives the table a validated foreign key of each of the
// parent's, which reaches every partition below it, and the ATTACH that
// follows adopts them and creates no foreign key of its own. Before
// PostgreSQL 18 the partitioned foreign key build gives it; from 18 the
// table's own ADD FOREIGN KEY ... NOT VALID and VALIDATE do.

// paymentsFKByRegion is paymentsFKParent's parent with payments_2027
// partitioned by region into two plain tables, none with a foreign key.
const paymentsFKByRegion = `
	CREATE TABLE %[1]s.accounts (
		id bigint PRIMARY KEY
	);
	INSERT INTO %[1]s.accounts VALUES (1), (2);
	CREATE TABLE %[1]s.payments (
		id bigint NOT NULL,
		paid date NOT NULL,
		region text NOT NULL,
		account_id bigint,
		CONSTRAINT payments_account_fk FOREIGN KEY (account_id)
			REFERENCES %[1]s.accounts (id) ON DELETE CASCADE
	) PARTITION BY RANGE (paid);
	CREATE TABLE %[1]s.payments_2027 (
		id bigint NOT NULL,
		paid date NOT NULL,
		region text NOT NULL,
		account_id bigint
	) PARTITION BY LIST (region);
	CREATE TABLE %[1]s.payments_2027_eu PARTITION OF %[1]s.payments_2027
		FOR VALUES IN ('eu');
	CREATE TABLE %[1]s.payments_2027_us PARTITION OF %[1]s.payments_2027
		FOR VALUES IN ('us');
	INSERT INTO %[1]s.payments_2027 VALUES
		(1, '2027-03-01', 'eu', 1),
		(2, '2027-04-01', 'us', 2)`

// The step adds the table's foreign key under the derived name, validated
// on the table and on both partitions. A rerun finds it. The ATTACH then
// adopts the table's foreign key into the parent's, by OID, and creates no
// foreign key of its own on any table of the tree.
func TestEnsureAttachForeignKeysGivesAPartitionedTableTheForeignKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		parent, table := f.parentOID(t, "payments"), f.standalonePartitioned(t, "payments_2027")
		name := derivedPartitionIndexName("payments_account_fk", table.oid)

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "payments_account_fk", results[0].parentFK)
		assert.Equal(t, leafFKAdded, results[0].action)
		assert.Equal(t, name, results[0].constraint)
		got := f.tableFKs(t, "payments_2027")
		assert.Equal(t, map[string]tableFK{name: {oid: results[0].constraintOID, validated: true}}, got)
		for _, leaf := range []string{"payments_2027_eu", "payments_2027_us"} {
			fks := f.tableFKs(t, leaf)
			require.Len(t, fks, 1, leaf)
			for _, fk := range fks {
				assert.True(t, fk.validated, "%s's foreign key is validated", leaf)
				assert.True(t, fk.adopted, "%s's foreign key is the table's copy", leaf)
			}
		}

		again, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, again, 1)
		assert.Equal(t, leafFKFound, again[0].action)
		assert.Equal(t, results[0].constraintOID, again[0].constraintOID)

		before := map[string]map[string]tableFK{}
		for _, rel := range []string{"payments_2027", "payments_2027_eu", "payments_2027_us"} {
			before[rel] = f.tableFKs(t, rel)
		}
		f.attach(t, `ALTER TABLE %[1]s.payments
			ATTACH PARTITION %[1]s.payments_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		for rel, fks := range before {
			after := f.tableFKs(t, rel)
			require.Len(t, after, len(fks), "the attach created no foreign key on %s", rel)
			for fkName, fk := range fks {
				assert.Equal(t, fk.oid, after[fkName].oid, "%s on %s is the foreign key the step gave it", fkName, rel)
				assert.True(t, after[fkName].adopted, "%s on %s is adopted", fkName, rel)
			}
		}
	})
}

// A row of a partition references an account that does not exist. The
// table's foreign key cannot be validated and the step fails typed. The
// partition holding the row keeps its foreign key NOT VALID, enforced for
// new rows. Before PostgreSQL 18 the table itself gets no foreign key,
// since the build adds it only once every leaf is validated; from 18 the
// table's foreign key stays NOT VALID. Either way the table has no
// validated foreign key for the attach to adopt.
func TestEnsureAttachForeignKeysFailsTypedOnARowOfAPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		f.exec(t, `INSERT INTO %[1]s.payments_2027 VALUES (3, '2027-05-01', 'us', 99)`)
		table := f.standalonePartitioned(t, "payments_2027")

		_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), table, attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyViolation)
		requireOneFK(t, f.tableFKs(t, "payments_2027_us"), false, "the partition holding the row")
		if f.serverMajor(t) < 18 {
			assert.Empty(t, f.tableFKs(t, "payments_2027"), "the table gets its foreign key only once every leaf is validated")
			return
		}
		requireOneFK(t, f.tableFKs(t, "payments_2027"), false, "the table")
	})
}

// requireOneFK requires fks to hold exactly one foreign key, validated as
// want says.
func requireOneFK(t *testing.T, fks map[string]tableFK, validated bool, what string) {
	t.Helper()
	require.Len(t, fks, 1, "%s has one foreign key", what)
	for name, fk := range fks {
		assert.Equal(t, validated, fk.validated, "%s's foreign key %s validated", what, name)
	}
}

// Once the violating row is gone, a rerun resumes: it validates what the
// failed run left NOT VALID, adds nothing a second time, and leaves the
// table and both partitions with one validated foreign key each.
func TestEnsureAttachForeignKeysResumesAPartitionedTableAfterTheViolationIsFixed(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		f.exec(t, `INSERT INTO %[1]s.payments_2027 VALUES (3, '2027-05-01', 'us', 99)`)
		parent, table := f.parentOID(t, "payments"), f.standalonePartitioned(t, "payments_2027")

		_, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyViolation)
		left := f.tableFKs(t, "payments_2027_us")

		f.exec(t, `DELETE FROM %[1]s.payments_2027 WHERE id = 3`)
		results, err := ensureAttachForeignKeys(t.Context(), f.pool, parent, table, attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		for _, rel := range []string{"payments_2027", "payments_2027_eu", "payments_2027_us"} {
			requireOneFK(t, f.tableFKs(t, rel), true, rel)
		}
		for name, fk := range f.tableFKs(t, "payments_2027_us") {
			assert.Equal(t, left[name].oid, fk.oid, "the rerun validated the foreign key the failed run left on the partition")
		}
	})
}

// The table already has a validated foreign key of the parent's definition
// under a name of its own, as a partitioned table detached from a parent
// keeps its foreign keys. The attach adopts it as it stands, so the step
// finds it and adds nothing, on every major.
func TestEnsureAttachForeignKeysTakesAPartitionedTablesOwnForeignKeyUnderAnotherName(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		f.exec(t, `ALTER TABLE %[1]s.payments_2027
			ADD CONSTRAINT my_account_fk FOREIGN KEY (account_id)
			REFERENCES %[1]s.accounts (id) ON DELETE CASCADE`)
		before := f.tableFKs(t, "payments_2027")

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), f.standalonePartitioned(t, "payments_2027"), attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, leafFKFound, results[0].action)
		assert.Equal(t, "my_account_fk", results[0].constraint)
		assert.Equal(t, before["my_account_fk"].oid, results[0].constraintOID)
		assert.Equal(t, before, f.tableFKs(t, "payments_2027"), "nothing was added")
	})
}

// A parent with two foreign keys of different definitions gives the table
// both, each validated on the table and on every partition, and the ATTACH
// adopts both.
func TestEnsureAttachForeignKeysGivesAPartitionedTableEachOfTwoForeignKeys(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		f.exec(t, `
			CREATE TABLE %[1]s.merchants (
				id bigint PRIMARY KEY
			);
			INSERT INTO %[1]s.merchants VALUES (7);
			ALTER TABLE %[1]s.payments ADD COLUMN merchant_id bigint;
			ALTER TABLE %[1]s.payments_2027 ADD COLUMN merchant_id bigint;
			UPDATE %[1]s.payments_2027 SET merchant_id = 7;
			ALTER TABLE %[1]s.payments
				ADD CONSTRAINT payments_merchant_fk FOREIGN KEY (merchant_id)
				REFERENCES %[1]s.merchants (id)`)

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), f.standalonePartitioned(t, "payments_2027"), attachProofTestBudget, nil, 0, nil)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, []string{"payments_account_fk", "payments_merchant_fk"}, []string{results[0].parentFK, results[1].parentFK})
		for _, rel := range []string{"payments_2027", "payments_2027_eu", "payments_2027_us"} {
			fks := f.tableFKs(t, rel)
			require.Len(t, fks, 2, rel)
			for name, fk := range fks {
				assert.True(t, fk.validated, "%s's foreign key %s is validated", rel, name)
			}
		}
		f.attach(t, `ALTER TABLE %[1]s.payments
			ATTACH PARTITION %[1]s.payments_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		assert.Len(t, f.tableFKs(t, "payments_2027"), 2, "the attach created no foreign key of its own")
	})
}

// Before PostgreSQL 18 the step hands the run's tracker and step to the
// partitioned foreign key build: every statement reports as the run's
// step, the last the table's own ADD FOREIGN KEY, and the partitions add no
// steps to the run's total. From 18 the leaf step reports through started
// instead.
func TestEnsureAttachForeignKeysReportsAPartitionedBuildAsTheRunsStep(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		if major := f.serverMajor(t); !partitionedFKBuildNeeded(major) {
			t.Skipf("PostgreSQL %d adds the foreign key without the build", major)
		}
		f.exec(t, paymentsFKByRegion)
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		tracker.Start(4, progress.OperationAdmitting)

		_, err = ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), f.standalonePartitioned(t, "payments_2027"), attachProofTestBudget, tracker, 2, nil)
		require.NoError(t, err)
		snapshot, err := tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 2, snapshot.Step, "the build reports as the run's step")
		assert.Equal(t, 4, snapshot.TotalSteps, "the partitions add no steps to the run")
		assert.Contains(t, snapshot.Detail.Statement, "FOREIGN KEY", "the last statement is the table's ADD FOREIGN KEY")
	})
}

// The partitioned foreign key build resolves the table and the referenced
// table by name. When a caller passes the OIDs it resolved and proved, a
// different table renamed into either name is refused before any foreign
// key is added.
func TestRunPartitionedFKRefusesATableOrReferencedTableRenamedIntoPlace(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		if major := newFixture(t).serverMajor(t); !partitionedFKBuildNeeded(major) {
			t.Skipf("PostgreSQL %d refuses the build before it resolves anything", major)
		}
		spec := func(f attachProofFixture, name string) partitionedFKSpec {
			return partitionedFKSpec{name: name, columns: []string{"account_id"},
				refSchema: f.schema, refTable: "accounts", refColumns: []string{"id"},
				onUpdate: "a", onDelete: "c", match: "s"}
		}

		t.Run("the table", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, paymentsFKByRegion)
			resolved := f.standalonePartitioned(t, "payments_2027")
			ref := f.standalone(t, "accounts")
			f.exec(t, `ALTER TABLE %[1]s.payments_2027 RENAME TO payments_2027_moved;
				CREATE TABLE %[1]s.payments_2027 (
					id bigint NOT NULL,
					paid date NOT NULL,
					region text NOT NULL,
					account_id bigint
				) PARTITION BY LIST (region);
				CREATE TABLE %[1]s.payments_2027_eu2 PARTITION OF %[1]s.payments_2027
					FOR VALUES IN ('eu')`)
			req := partitionedFKRequest{schema: f.schema, table: "payments_2027", spec: spec(f, "fk_moved"),
				tableOID: resolved.oid, refOID: ref.oid}

			_, err := runPartitionedFK(t.Context(), f.pool, req, attachProofTestBudget, nil, 0)
			require.ErrorIs(t, err, ErrInvariantViolation)
			assert.Empty(t, f.tableFKs(t, "payments_2027_eu2"), "nothing was added to the replacement")
		})

		t.Run("the referenced table", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, paymentsFKByRegion)
			table := f.standalonePartitioned(t, "payments_2027")
			resolved := f.standalone(t, "accounts")
			f.exec(t, `ALTER TABLE %[1]s.accounts RENAME TO accounts_moved;
				CREATE TABLE %[1]s.accounts (
					id bigint PRIMARY KEY
				)`)
			req := partitionedFKRequest{schema: f.schema, table: "payments_2027", spec: spec(f, "fk_moved"),
				tableOID: table.oid, refOID: resolved.oid}

			_, err := runPartitionedFK(t.Context(), f.pool, req, attachProofTestBudget, nil, 0)
			require.ErrorIs(t, err, ErrInvariantViolation)
			for _, rel := range []string{"payments_2027", "payments_2027_eu", "payments_2027_us"} {
				assert.Empty(t, f.tableFKs(t, rel), "nothing was added to %s", rel)
			}
		})
	})
}

// A table to attach whose partition is itself partitioned. From PostgreSQL
// 18 the table's NOT VALID foreign key reaches every level and is
// validated; before 18 the partitioned foreign key build takes only leaves
// directly under its table, so the step refuses it typed and adds nothing.
func TestEnsureAttachForeignKeysOnATwoLevelPartitionedTable(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		f.exec(t, `
			CREATE TABLE %[1]s.payments_2027_apac PARTITION OF %[1]s.payments_2027
				FOR VALUES IN ('au', 'nz')
				PARTITION BY LIST (region);
			CREATE TABLE %[1]s.payments_2027_au PARTITION OF %[1]s.payments_2027_apac
				FOR VALUES IN ('au');
			INSERT INTO %[1]s.payments_2027 VALUES (3, '2027-05-01', 'au', 1)`)
		table := f.standalonePartitioned(t, "payments_2027")

		results, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), table, attachProofTestBudget, nil, 0, nil)
		if major := f.serverMajor(t); major < 18 {
			require.ErrorIs(t, err, ErrPartitionedForeignKeySubPartitioned, fmt.Sprintf("PostgreSQL %d", major))
			assert.Empty(t, f.tableFKs(t, "payments_2027"))
			assert.Empty(t, f.tableFKs(t, "payments_2027_au"))
			return
		}
		require.NoError(t, err)
		require.Len(t, results, 1)
		fks := f.tableFKs(t, "payments_2027_au")
		require.Len(t, fks, 1)
		for _, fk := range fks {
			assert.True(t, fk.validated, "the leaf two levels down carries the foreign key, validated")
		}
	})
}
