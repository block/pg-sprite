package preflight_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// proveExpressions runs the expression proof for alter against the
// fixture's t, with its schema substituted for %[1]s, and fails the test
// if a probe waited on a lock.
func (f rewriteFixture) proveExpressions(t *testing.T, alter string) preflight.ExpressionProof {
	t.Helper()
	sql := fmt.Sprintf(alter, f.schema)
	_, err := statement.ParseOne(sql)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	start := time.Now()
	proof, err := preflight.ProveExpressions(ctx, f.pool, f.schema, "t", sql)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), probeDeadline/2, "a probe waited on a lock")
	return proof
}

// orEmpty returns m, or an empty map when m is nil.
func orEmpty(m map[string]bool) map[string]bool {
	if m == nil {
		return map[string]bool{}
	}
	return m
}

// The server decides whether a SET DEFAULT or an added CHECK stores an
// expression that runs only built-in code. One that reaches a user's
// function, a domain's input, or a built-in that reads a whole table
// stays unproven, so the statement stays under the size ceiling.
func TestProveExpressionsAsTheServerDecides(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `ALTER TABLE %[1]s.t ADD COLUMN level %[1]s.tier, ADD COLUMN label %[1]s.plain_text`)

	cases := []struct {
		name     string
		alter    string
		defaults map[string]bool
		checks   map[string]bool
		why      string
	}{
		{
			name:     "constant default on text",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN note SET DEFAULT ''`,
			defaults: map[string]bool{"note": true},
			why:      "a text literal runs only the built-in input",
		},
		{
			name:     "stable built-in default",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN note SET DEFAULT current_user`,
			defaults: map[string]bool{"note": true},
			why:      "current_user is built in and reads no table",
		},
		{
			name:     "enum default",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN level SET DEFAULT 'free'`,
			defaults: map[string]bool{"level": true},
			why:      "an enum's input reads only the catalog",
		},
		{
			name:     "default on a domain column",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN label SET DEFAULT 'x'`,
			defaults: map[string]bool{"label": false},
			why:      "coercing to a user-defined type runs code the user wrote",
		},
		{
			name:     "user function default",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN id SET DEFAULT %[1]s.one()`,
			defaults: map[string]bool{"id": false},
			why:      "a user's function can read any table",
		},
		{
			name:     "default that reads a table through a built-in",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN note SET DEFAULT table_to_xml('%[1]s.t'::regclass, true, false, '')::text`,
			defaults: map[string]bool{"note": false},
			why:      "table_to_xml reads every row of t when the default is evaluated",
		},
		{
			name:   "built-in CHECK NOT VALID",
			alter:  `ALTER TABLE %[1]s.t ADD CONSTRAINT note_len CHECK (length(note) < 100) NOT VALID`,
			checks: map[string]bool{"note_len": true},
			why:    "length() is built in",
		},
		{
			name:   "unnamed built-in CHECK",
			alter:  `ALTER TABLE %[1]s.t ADD CHECK (id > 0) NOT VALID`,
			checks: map[string]bool{"": true},
			why:    "an unnamed CHECK is keyed by the empty name",
		},
		{
			name:   "CHECK NOT VALID calling a user function",
			alter:  `ALTER TABLE %[1]s.t ADD CONSTRAINT positive CHECK (%[1]s.one() > 0) NOT VALID`,
			checks: map[string]bool{"positive": false},
			why:    "a user's function runs while the constraint is added",
		},
		{
			name:     "every subcommand of one statement",
			alter:    `ALTER TABLE %[1]s.t ALTER COLUMN note SET DEFAULT '', ALTER COLUMN id SET DEFAULT %[1]s.one(), ADD CONSTRAINT note_len CHECK (length(note) < 100) NOT VALID`,
			defaults: map[string]bool{"note": true, "id": false},
			checks:   map[string]bool{"note_len": true},
			why:      "each subcommand is probed alone",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proof := f.proveExpressions(t, tc.alter)
			assert.Equal(t, orEmpty(tc.defaults), orEmpty(proof.DefaultsRunNoUserCode), tc.why)
			assert.Equal(t, orEmpty(tc.checks), orEmpty(proof.ChecksRunNoUserCode), tc.why)
		})
	}

	var defaults int
	require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf(
		`SELECT count(*) FROM pg_attrdef WHERE adrelid = '%s.t'::regclass`, f.schema)).Scan(&defaults))
	assert.Zero(t, defaults, "the probes left the live table untouched")
}

// A statement that sets no default and adds no CHECK, a rename among
// them, proves nothing and fails nothing.
func TestProveExpressionsOfAStatementWithNone(t *testing.T) {
	f := newRewriteFixture(t)
	for _, alter := range []string{
		`ALTER TABLE %[1]s.t RENAME COLUMN note TO memo`,
		`ALTER TABLE %[1]s.t ALTER COLUMN note DROP DEFAULT`,
	} {
		proof := f.proveExpressions(t, alter)
		assert.Empty(t, proof.DefaultsRunNoUserCode, alter)
		assert.Empty(t, proof.ChecksRunNoUserCode, alter)
	}
}

// A probe that cannot read the live table's definition at once, here
// because another session holds ACCESS EXCLUSIVE on it, proves nothing:
// the subcommand stays unproven rather than the proof waiting or failing.
func TestProveExpressionsLeavesALockedTableUnproven(t *testing.T) {
	f := newRewriteFixture(t)
	f.holdAccessExclusive(t)

	proof := f.proveExpressions(t, `ALTER TABLE %[1]s.t ALTER COLUMN note SET DEFAULT '', ADD CONSTRAINT note_len CHECK (length(note) < 100) NOT VALID`)
	assert.Equal(t, map[string]bool{"note": false}, proof.DefaultsRunNoUserCode)
	assert.Equal(t, map[string]bool{"note_len": false}, proof.ChecksRunNoUserCode)
}

// Two statements that add CHECKs under the same name are proven only when
// both are.
func TestExpressionProofMergeKeepsACheckProvenOnlyWhenBothAre(t *testing.T) {
	p := preflight.ExpressionProof{ChecksRunNoUserCode: map[string]bool{"c": true, "d": true}}
	p.Merge(preflight.ExpressionProof{
		DefaultsRunNoUserCode: map[string]bool{"note": true},
		ChecksRunNoUserCode:   map[string]bool{"c": false},
	})
	assert.Equal(t, map[string]bool{"c": false, "d": true}, p.ChecksRunNoUserCode)
	assert.Equal(t, map[string]bool{"note": true}, p.DefaultsRunNoUserCode)
}

// CheckedColumns names the columns a CHECK reads, since changing such a
// column's type re-checks every row.
func TestCheckedColumns(t *testing.T) {
	f := newRewriteFixture(t)
	columns, err := preflight.CheckedColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Empty(t, columns)

	f.exec(t, `ALTER TABLE %[1]s.t ADD CONSTRAINT note_set CHECK (note <> '')`)
	columns, err = preflight.CheckedColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"note": true}, columns)
}

// ValidatedNotNullColumns names a column only once a validated CHECK
// (col IS NOT NULL) covers every row: a NOT VALID one leaves rows the
// server has never checked, so SET NOT NULL would still scan.
func TestValidatedNotNullColumns(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `ALTER TABLE %[1]s.t ADD CONSTRAINT note_not_null CHECK (note IS NOT NULL) NOT VALID`)
	columns, err := preflight.ValidatedNotNullColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Empty(t, columns, "a NOT VALID check proves nothing about existing rows")

	f.exec(t, `ALTER TABLE %[1]s.t VALIDATE CONSTRAINT note_not_null`)
	columns, err = preflight.ValidatedNotNullColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"note": true}, columns)
}

// On a partitioned table every partition must carry the validated check,
// since SET NOT NULL on the parent scans each partition that lacks one.
func TestValidatedNotNullColumnsNeedsEveryPartition(t *testing.T) {
	f := newRewriteFixture(t)
	f.exec(t, `CREATE TABLE %[1]s.p (id bigint, note text) PARTITION BY RANGE (id)`)
	f.exec(t, `CREATE TABLE %[1]s.p1 PARTITION OF %[1]s.p FOR VALUES FROM (0) TO (10)`)
	f.exec(t, `CREATE TABLE %[1]s.p2 PARTITION OF %[1]s.p FOR VALUES FROM (10) TO (20)`)
	f.exec(t, `ALTER TABLE %[1]s.p1 ADD CONSTRAINT note_not_null CHECK (note IS NOT NULL)`)
	columns, err := preflight.ValidatedNotNullColumns(t.Context(), f.pool, f.schema, "p")
	require.NoError(t, err)
	assert.Empty(t, columns, "p2 and the parent lack the check")

	f.exec(t, `ALTER TABLE %[1]s.p ADD CONSTRAINT note_not_null_all CHECK (note IS NOT NULL)`)
	columns, err = preflight.ValidatedNotNullColumns(t.Context(), f.pool, f.schema, "p")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"note": true}, columns)
}

// NotNullColumns names a column once it is NOT NULL, since SET NOT NULL on
// it then changes nothing. The primary key's column is NOT NULL from the
// start.
func TestNotNullColumns(t *testing.T) {
	f := newRewriteFixture(t)
	columns, err := preflight.NotNullColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"id": true}, columns)

	f.exec(t, `ALTER TABLE %[1]s.t ALTER COLUMN note SET NOT NULL`)
	columns, err = preflight.NotNullColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"id": true, "note": true}, columns)
}

// Before PostgreSQL 18 an inheritance child can drop the NOT NULL it
// inherited, and SET NOT NULL on the parent then reaches the child and
// reads its rows, so the parent's column does not count as NOT NULL. From
// PostgreSQL 18 the child cannot drop it.
func TestNotNullColumnsNeedsEveryInheritanceChild(t *testing.T) {
	f := newRewriteFixture(t)
	major, err := dbconn.ServerMajor(t.Context(), f.pool)
	require.NoError(t, err)
	if major >= 18 {
		t.Skip("PostgreSQL 18 refuses to drop a NOT NULL a child inherits")
	}
	f.exec(t, `
		CREATE TABLE %[1]s.parent (
			id   bigint NOT NULL,
			note text NOT NULL
		)`)
	f.exec(t, `CREATE TABLE %[1]s.child () INHERITS (%[1]s.parent)`)
	columns, err := preflight.NotNullColumns(t.Context(), f.pool, f.schema, "parent")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"id": true, "note": true}, columns)

	f.exec(t, `ALTER TABLE %[1]s.child ALTER COLUMN note DROP NOT NULL`)
	columns, err = preflight.NotNullColumns(t.Context(), f.pool, f.schema, "parent")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"id": true}, columns, "the child allows NULL in note")
}

// From PostgreSQL 18 a NOT NULL can be added NOT VALID: the column is marked
// NOT NULL, but existing rows were never checked, and SET NOT NULL validates
// it by reading every row. Such a column does not count as NOT NULL.
func TestNotNullColumnsLeavesOutANotValidNotNull(t *testing.T) {
	f := newRewriteFixture(t)
	major, err := dbconn.ServerMajor(t.Context(), f.pool)
	require.NoError(t, err)
	if major < 18 {
		t.Skip("NOT VALID NOT NULL constraints arrived in PostgreSQL 18")
	}
	f.exec(t, `ALTER TABLE %[1]s.t ADD CONSTRAINT note_not_null NOT NULL note NOT VALID`)
	columns, err := preflight.NotNullColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"id": true}, columns)

	f.exec(t, `ALTER TABLE %[1]s.t VALIDATE CONSTRAINT note_not_null`)
	columns, err = preflight.NotNullColumns(t.Context(), f.pool, f.schema, "t")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"id": true, "note": true}, columns)
}
