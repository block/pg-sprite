package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
// table's foreign key cannot be validated, the step fails typed, and the
// table is left without a validated foreign key, so the attach still
// refuses to adopt one.
func TestEnsureAttachForeignKeysFailsTypedOnARowOfAPartition(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, paymentsFKByRegion)
		f.exec(t, `INSERT INTO %[1]s.payments_2027 VALUES (3, '2027-05-01', 'us', 99)`)
		table := f.standalonePartitioned(t, "payments_2027")

		_, err := ensureAttachForeignKeys(t.Context(), f.pool, f.parentOID(t, "payments"), table, attachProofTestBudget, nil, 0, nil)
		require.ErrorIs(t, err, ErrPartitionedForeignKeyViolation)
		for _, fk := range f.tableFKs(t, "payments_2027") {
			assert.False(t, fk.validated, "no foreign key of the table is validated")
		}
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
