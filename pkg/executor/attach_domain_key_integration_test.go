package executor

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the online attach under a parent partitioned by a column
// of a domain type. The server's partition constraint compares the key with
// its base type's operators against constants of the domain, and a CHECK
// that casts its values to the domain holds a domain coercion rather than a
// constant, which the server's implication proof does not read. The proofs
// therefore cast the bound's values to the domain's base type, and the
// ATTACH scans neither the new table nor the DEFAULT partition.

// requireAttachesWithoutScanning runs the online attach of attachSQL under
// parent on a session at client_min_messages = debug1 and asserts the
// ATTACH found both proofs implied the partition constraints, scanned
// neither table, and left no proof behind. Every notice from the first
// "implied" one on is the ATTACH's; the scans before it are the proofs'
// validations.
func (f attachProofFixture) requireAttachesWithoutScanning(t *testing.T, parent, table, defaultTable, attachSQL, wantBound string) {
	t.Helper()
	pool, notices := f.debugPool(t)
	rep, err := f.attachOnlineTo(t, parent, pool, attachSQL, attachFlowOptions, RunStep{})
	require.NoError(t, err)
	assert.True(t, rep.Attached)

	got := notices()
	implied := fmt.Sprintf("partition constraint for table %q is implied by existing constraints", table)
	start := slices.Index(got, implied)
	require.GreaterOrEqual(t, start, 0, "the ATTACH did not find the table's proof implied its bound; notices: %q", got)
	requireNoScan(t, got[start:], table, defaultTable)

	assert.Equal(t, wantBound, f.partitionBound(t, table))
	assert.Empty(t, f.proofConstraints(t, table))
	assert.Empty(t, f.proofConstraints(t, defaultTable))
}

// A range key of a domain over date: the proofs cast '2027-01-01' and
// '2028-01-01' to date, the constants the partition constraint compares
// against, and the DEFAULT partition's row from 2030 stays there.
func TestAttachPartitionOnlineProvesARangeKeyOfADomain(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.ledger_day AS date
				CHECK (VALUE >= '2000-01-01');
			CREATE TABLE %[1]s.ledger (
				id bigint,
				day %[1]s.ledger_day
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.ledger_default PARTITION OF %[1]s.ledger DEFAULT;
			INSERT INTO %[1]s.ledger VALUES (1, '2030-06-01');
			CREATE TABLE %[1]s.ledger_2027 (
				id bigint,
				day %[1]s.ledger_day
			);
			INSERT INTO %[1]s.ledger_2027 VALUES (2, '2027-03-01')`)

		f.requireAttachesWithoutScanning(t, "ledger", "ledger_2027", "ledger_default", `ALTER TABLE %[1]s.ledger
			ATTACH PARTITION ledger_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
			"FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')")
	})
}

// A two-column range key whose second column is a domain over date: the
// proofs cast 'eu' to text, the plain column's type, and the dates to date,
// each at its own position, and the ATTACH scans neither table.
func TestAttachPartitionOnlineProvesAMultiColumnRangeKeyWithADomainColumn(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.ledger_day AS date
				CHECK (VALUE >= '2000-01-01');
			CREATE TABLE %[1]s.ledger (
				region text,
				day %[1]s.ledger_day,
				id bigint
			) PARTITION BY RANGE (region, day);
			CREATE TABLE %[1]s.ledger_default PARTITION OF %[1]s.ledger DEFAULT;
			INSERT INTO %[1]s.ledger VALUES ('us', '2030-06-01', 1);
			CREATE TABLE %[1]s.ledger_eu_2027 (
				region text,
				day %[1]s.ledger_day,
				id bigint
			);
			INSERT INTO %[1]s.ledger_eu_2027 VALUES ('eu', '2027-03-01', 2)`)

		f.requireAttachesWithoutScanning(t, "ledger", "ledger_eu_2027", "ledger_default", `ALTER TABLE %[1]s.ledger
			ATTACH PARTITION ledger_eu_2027
			FOR VALUES FROM ('eu', '2027-01-01') TO ('eu', '2028-01-01')`,
			"FOR VALUES FROM ('eu', '2027-01-01') TO ('eu', '2028-01-01')")
	})
}

// A range key of a domain over a domain over date: the proofs cast to date,
// the base type at the bottom of the chain.
func TestAttachPartitionOnlineProvesARangeKeyOfADomainOverADomain(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.ledger_day AS date
				CHECK (VALUE >= '2000-01-01');
			CREATE DOMAIN %[1]s.recent_day AS %[1]s.ledger_day
				CHECK (VALUE < '2100-01-01');
			CREATE TABLE %[1]s.ledger (
				id bigint,
				day %[1]s.recent_day
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.ledger_default PARTITION OF %[1]s.ledger DEFAULT;
			INSERT INTO %[1]s.ledger VALUES (1, '2030-06-01');
			CREATE TABLE %[1]s.ledger_2027 (
				id bigint,
				day %[1]s.recent_day
			);
			INSERT INTO %[1]s.ledger_2027 VALUES (2, '2027-03-01')`)

		f.requireAttachesWithoutScanning(t, "ledger", "ledger_2027", "ledger_default", `ALTER TABLE %[1]s.ledger
			ATTACH PARTITION ledger_2027
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
			"FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')")
	})
}

// A list key of a domain over varchar(10): the proofs cast 'eu' and 'uk' to
// character varying(10), the domain's base type with its length, and the
// DEFAULT partition's 'us' row stays there.
func TestAttachPartitionOnlineProvesAListKeyOfADomain(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.region AS varchar(10)
				CHECK (VALUE <> '');
			CREATE TABLE %[1]s.accounts (
				id bigint,
				region %[1]s.region
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.accounts_default PARTITION OF %[1]s.accounts DEFAULT;
			INSERT INTO %[1]s.accounts VALUES (1, 'us');
			CREATE TABLE %[1]s.accounts_europe (
				id bigint,
				region %[1]s.region
			);
			INSERT INTO %[1]s.accounts_europe VALUES (2, 'eu'), (3, 'uk')`)

		f.requireAttachesWithoutScanning(t, "accounts", "accounts_europe", "accounts_default", `ALTER TABLE %[1]s.accounts
			ATTACH PARTITION accounts_europe
			FOR VALUES IN ('eu', 'uk')`,
			"FOR VALUES IN ('eu', 'uk')")
	})
}

// A list key of a domain over a domain over varchar(10), with one value:
// the proofs cast 'jp' to character varying(10), the inner domain's base
// type and length.
func TestAttachPartitionOnlineProvesAListKeyOfADomainOverADomain(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.region AS varchar(10)
				CHECK (VALUE <> '');
			CREATE DOMAIN %[1]s.asia_region AS %[1]s.region;
			CREATE TABLE %[1]s.accounts (
				id bigint,
				region %[1]s.asia_region
			) PARTITION BY LIST (region);
			CREATE TABLE %[1]s.accounts_default PARTITION OF %[1]s.accounts DEFAULT;
			INSERT INTO %[1]s.accounts VALUES (1, 'kr');
			CREATE TABLE %[1]s.accounts_japan (
				id bigint,
				region %[1]s.asia_region
			);
			INSERT INTO %[1]s.accounts_japan VALUES (2, 'jp')`)
		const attachJapan = `ALTER TABLE %[1]s.accounts
			ATTACH PARTITION accounts_japan
			FOR VALUES IN ('jp')`

		check, exclusion, err := f.derive(t, attachJapan)
		require.NoError(t, err)
		assert.Equal(t, `"region" IS NOT NULL`+
			` AND "region" OPERATOR("pg_catalog".=) ANY (ARRAY[CAST('jp' AS character varying(10))])`, check)
		assert.Equal(t, `NOT ("region" OPERATOR("pg_catalog".=) ANY (ARRAY[CAST('jp' AS character varying(10))]))`, exclusion)

		f.requireAttachesWithoutScanning(t, "accounts", "accounts_japan", "accounts_default", attachJapan,
			"FOR VALUES IN ('jp')")
	})
}

// A bound value the domain's CHECK rejects can never attach, so it is
// refused as unprovable before any proof is added, though its base type
// would accept it.
func TestAttachPartitionOnlineRefusesABoundValueTheKeyDomainRejects(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.ledger_day AS date
				CHECK (VALUE >= '2000-01-01');
			CREATE TABLE %[1]s.ledger (
				id bigint,
				day %[1]s.ledger_day
			) PARTITION BY RANGE (day);
			CREATE TABLE %[1]s.ledger_default PARTITION OF %[1]s.ledger DEFAULT;
			CREATE TABLE %[1]s.ledger_old (
				id bigint,
				day %[1]s.ledger_day
			)`)

		rep, err := f.attachOnlineTo(t, "ledger", f.pool, `ALTER TABLE %[1]s.ledger
			ATTACH PARTITION ledger_old
			FOR VALUES FROM ('1990-01-01') TO ('2001-01-01')`, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachBoundUnprovable)
		assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
		assert.Empty(t, rep.Steps)
		f.requireNothingAdded(t, "ledger_old")
		assert.Empty(t, f.proofConstraints(t, "ledger_default"))
	})
}

// A key of a domain over a composite type is refused as a composite key is:
// IS NOT NULL on a row value tests every field, and the server's partition
// constraint tests the value itself. Nothing is added to either table.
func TestAttachPartitionOnlineRefusesAKeyOfADomainOverAComposite(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE TYPE %[1]s.version AS (
				major integer,
				minor integer
			);
			CREATE DOMAIN %[1]s.release AS %[1]s.version;
			CREATE TABLE %[1]s.builds (
				id bigint,
				release %[1]s.release
			) PARTITION BY RANGE (release);
			CREATE TABLE %[1]s.builds_default PARTITION OF %[1]s.builds DEFAULT;
			CREATE TABLE %[1]s.builds_v1 (
				id bigint,
				release %[1]s.release
			)`)

		rep, err := f.attachOnlineTo(t, "builds", f.pool, `ALTER TABLE %[1]s.builds
			ATTACH PARTITION builds_v1
			FOR VALUES FROM ('(1,0)') TO ('(2,0)')`, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachBoundUnprovable)
		assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
		assert.Empty(t, rep.Steps)
		f.requireNothingAdded(t, "builds_v1")
		assert.Empty(t, f.proofConstraints(t, "builds_default"))
	})
}
