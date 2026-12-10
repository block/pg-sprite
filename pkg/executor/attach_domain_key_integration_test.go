package executor

import (
	"fmt"
	"slices"
	"strings"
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

// A hash key of a domain over bigint: the proof is satisfies_hash_partition
// over the column, which hashes the domain's value with its base type's
// hash function as the server's partition constraint does, so the ATTACH
// finds the new table's proof implied its bound and scans nothing. A hash
// parent has no DEFAULT partition, so there is no exclusion to prove.
func TestAttachPartitionOnlineProvesAHashKeyOfADomain(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.account_id AS bigint
				CHECK (VALUE > 0);
			CREATE TABLE %[1]s.ledger (
				account %[1]s.account_id,
				amount bigint
			) PARTITION BY HASH (account);
			CREATE TABLE %[1]s.ledger_r1 PARTITION OF %[1]s.ledger
				FOR VALUES WITH (MODULUS 2, REMAINDER 1);
			CREATE TABLE %[1]s.ledger_r0 (
				account %[1]s.account_id,
				amount bigint
			)`)
		// Only the rows that hash to remainder 0 under the parent's own
		// partitioning can go in the new partition.
		f.exec(t, `
			INSERT INTO %[1]s.ledger_r0
			SELECT g, 1
			  FROM pg_catalog.generate_series(1, 50) g
			 WHERE pg_catalog.satisfies_hash_partition('%[1]s.ledger'::pg_catalog.regclass, 2, 0, g::%[1]s.account_id)`)
		const attachR0 = `ALTER TABLE %[1]s.ledger
			ATTACH PARTITION ledger_r0
			FOR VALUES WITH (MODULUS 2, REMAINDER 0)`

		check, exclusion, err := f.derive(t, attachR0)
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf(`pg_catalog.satisfies_hash_partition(CAST('%s.ledger' AS pg_catalog.regclass), 2, 0, "account")`, f.schema), check)
		assert.Empty(t, exclusion, "a hash parent has no DEFAULT partition")

		pool, notices := f.debugPool(t)
		rep, err := f.attachOnlineTo(t, "ledger", pool, attachR0, attachFlowOptions, RunStep{})
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		got := notices()
		implied := `partition constraint for table "ledger_r0" is implied by existing constraints`
		start := slices.Index(got, implied)
		require.GreaterOrEqual(t, start, 0, "the ATTACH did not find the table's proof implied its bound; notices: %q", got)
		requireNoScan(t, got[start:], "ledger_r0")
		assert.Equal(t, "FOR VALUES WITH (modulus 2, remainder 0)", f.partitionBound(t, "ledger_r0"))
		assert.Empty(t, f.proofConstraints(t, "ledger_r0"))
	})
}

// A hash key of a domain over a composite type is refused as a range key
// of one is, before any proof is added. The reason a composite key is
// refused, that the proof's IS NOT NULL on a row value tests every field,
// does not reach a hash proof, which carries no IS NOT NULL; the refusal
// still applies because the composite guard runs for every strategy before
// the hash path. This pins that the guard sits ahead of the strategy split,
// so relaxing composite keys for hash is a change this test must follow.
func TestAttachPartitionOnlineRefusesAHashKeyOfADomainOverAComposite(t *testing.T) {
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
			) PARTITION BY HASH (release);
			CREATE TABLE %[1]s.builds_r1 PARTITION OF %[1]s.builds
				FOR VALUES WITH (MODULUS 2, REMAINDER 1);
			CREATE TABLE %[1]s.builds_r0 (
				id bigint,
				release %[1]s.release
			)`)

		rep, err := f.attachOnlineTo(t, "builds", f.pool, `ALTER TABLE %[1]s.builds
			ATTACH PARTITION builds_r0
			FOR VALUES WITH (MODULUS 2, REMAINDER 0)`, attachFlowOptions, RunStep{})
		require.ErrorIs(t, err, errAttachBoundUnprovable)
		assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
		assert.False(t, rep.Attached)
		assert.Empty(t, rep.Steps)
		f.requireNothingAdded(t, "builds_r0")
	})
}

// A list key of a domain over integer is relabeled: the key's type, the
// domain, is not its operator class's input type, integer. With up to 100
// values the implication proof tests them one by one, but past that it
// matches the array whole, and the CHECK's array, coerced to integer,
// never equals the server's array of the domain. So a list of 101 values
// is refused as unprovable before any proof is added, rather than added
// and then scanned by the ATTACH.
func TestAttachPartitionOnlineRefusesAListOfMoreThan100ValuesUnderARelabeledDomainKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, salesByStoreDomain)

		f.requireRefusedAsUnprovable(t, "sales", "sales_first", "sales_default", `ALTER TABLE %[1]s.sales
			ATTACH PARTITION sales_first
			FOR VALUES IN (`+storeList(101, "%d")+`)`)
	})
}

// The other side of the boundary: a list of 100 values under the same
// relabeled domain key is the most the implication proof tests one by one,
// so the attach proves it and the ATTACH scans neither the new table nor
// the DEFAULT partition, whose store 500 lies outside the list.
func TestAttachPartitionOnlineProvesAListOf100ValuesUnderARelabeledDomainKey(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, salesByStoreDomain)
		f.exec(t, `
			INSERT INTO %[1]s.sales VALUES (1, 500);
			INSERT INTO %[1]s.sales_first VALUES (2, 7), (3, 100)`)

		f.requireAttachesWithoutScanning(t, "sales", "sales_first", "sales_default", `ALTER TABLE %[1]s.sales
			ATTACH PARTITION sales_first
			FOR VALUES IN (`+storeList(100, "%d")+`)`,
			"FOR VALUES IN ("+storeList(100, "'%d'")+")")
	})
}

// salesByStoreDomain is a list-partitioned sales table whose key is a
// domain over integer, with a DEFAULT partition, and sales_first, a table
// of the same columns to attach.
const salesByStoreDomain = `
	CREATE DOMAIN %[1]s.store_id AS integer
		CHECK (VALUE > 0);
	CREATE TABLE %[1]s.sales (
		id bigint,
		store %[1]s.store_id
	) PARTITION BY LIST (store);
	CREATE TABLE %[1]s.sales_default PARTITION OF %[1]s.sales DEFAULT;
	CREATE TABLE %[1]s.sales_first (
		id bigint,
		store %[1]s.store_id
	)`

// storeList is the stores 1 to n as a list bound's values, each written
// with format: "%d" for the SQL, "'%d'" for the server's rendering of a
// domain-typed bound, which quotes every value.
func storeList(n int, format string) string {
	values := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		values = append(values, fmt.Sprintf(format, i))
	}
	return strings.Join(values, ", ")
}

// A range key of a domain over text that declares COLLATE "C": the key
// partitions under "C", and the proofs' constants, cast to the base type
// text, take the key's collation from the column they are compared with,
// so they compare under "C" too. 'B' sorts before 'a' in "C", so the
// DEFAULT partition's 'B' lies outside the new range and its exclusion
// holds, where under a linguistic collation it would fall inside.
func TestAttachPartitionOnlineProvesARangeKeyOfACollatedDomain(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, `
			CREATE DOMAIN %[1]s.word AS text
				COLLATE "C";
			CREATE TABLE %[1]s.words (
				id bigint,
				word %[1]s.word
			) PARTITION BY RANGE (word);
			CREATE TABLE %[1]s.words_default PARTITION OF %[1]s.words DEFAULT;
			INSERT INTO %[1]s.words VALUES (1, 'B'), (2, 'zebra');
			CREATE TABLE %[1]s.words_a_to_m (
				id bigint,
				word %[1]s.word
			);
			INSERT INTO %[1]s.words_a_to_m VALUES (3, 'apple'), (4, 'lemon')`)
		// The control: under the database's default collation 'B' falls
		// inside the new range, so constants compared under it would not
		// prove the DEFAULT partition's exclusion. It needs a server whose
		// default collation is linguistic; one initialized with the C locale
		// fails here, by name, rather than passing without proving anything.
		var inside bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT 'B'::text >= 'a' AND 'B'::text < 'm'`).Scan(&inside))
		require.True(t, inside, "the test needs a default collation other than C")

		f.requireAttachesWithoutScanning(t, "words", "words_a_to_m", "words_default", `ALTER TABLE %[1]s.words
			ATTACH PARTITION words_a_to_m
			FOR VALUES FROM ('a') TO ('m')`,
			"FOR VALUES FROM ('a') TO ('m')")
	})
}
