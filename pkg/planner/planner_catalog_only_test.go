package planner_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
)

// catalogFacts is the live table t: a varchar(50) column v50, a
// numeric(10,2) column num, a text column txt, and an int column age, with
// no index, key, CHECK, or generated column reading any of them.
func catalogFacts() planner.Facts {
	return planner.Facts{
		ColumnTypes: map[string]string{
			"v50": "character varying(50)",
			"num": "numeric(10,2)",
			"txt": "text",
			"age": "integer",
		},
		KeyedColumns:   map[string]bool{},
		CheckedColumns: map[string]bool{},
	}
}

// classifyCatalog classifies the single-operation sql against f.
func classifyCatalog(t *testing.T, sql string, f planner.Facts) planner.Decision {
	t.Helper()
	plan, err := planner.Classify(sql, f)
	require.NoError(t, err)
	require.Len(t, plan.Decisions, 1)
	return plan.Decisions[0]
}

// A statement is catalog-only, and so costs the same on a table of any
// size, only when the server proved it: each shape below names the fact
// that proves it, and each negative is a statement that reads or rewrites
// the table, or runs a user's code under the lock, and so stays under the
// size ceiling.
func TestClassifyProvesCatalogOnlyByTheServersFacts(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		facts   func(planner.Facts) planner.Facts
		catalog bool
		why     string
	}{
		{
			name:    "stored built-in default",
			sql:     "ALTER TABLE t ADD COLUMN created timestamptz NOT NULL DEFAULT now()",
			facts:   withAddColumnProof("created", statement.AddColumnInPlace),
			catalog: true,
			why:     "now() is stored and evaluated once, running only built-in code",
		},
		{
			name:  "volatile default random()",
			sql:   "ALTER TABLE t ADD COLUMN r float8 DEFAULT random()",
			facts: withAddColumnProof("r", statement.AddColumnDefaultRewrites),
			why:   "a volatile default is computed for every row",
		},
		{
			name:  "volatile default clock_timestamp()",
			sql:   "ALTER TABLE t ADD COLUMN started timestamptz DEFAULT clock_timestamp()",
			facts: withAddColumnProof("started", statement.AddColumnDefaultRewrites),
			why:   "a volatile default is computed for every row",
		},
		{
			name:  "stored default that runs user code",
			sql:   "ALTER TABLE t ADD COLUMN once int DEFAULT one()",
			facts: withAddColumnProof("once", statement.AddColumnInPlaceRunsUserCode),
			why:   "a user's function, or a built-in that reads a table, runs under the lock",
		},
		{
			name:    "SET DEFAULT the server proved",
			sql:     "ALTER TABLE t ALTER COLUMN txt SET DEFAULT ''",
			facts:   withDefaultProof("txt", true),
			catalog: true,
			why:     "a text literal runs only the built-in input",
		},
		{
			name:  "SET DEFAULT through a user type or function",
			sql:   "ALTER TABLE t ALTER COLUMN txt SET DEFAULT one()::text",
			facts: withDefaultProof("txt", false),
			why:   "the server found user code in the default",
		},
		{
			name: "SET DEFAULT with no proof run",
			sql:  "ALTER TABLE t ALTER COLUMN txt SET DEFAULT ''",
			why:  "no proof proves nothing",
		},
		{
			name:    "CHECK NOT VALID with built-ins",
			sql:     "ALTER TABLE t ADD CONSTRAINT c CHECK (length(txt) < 100) NOT VALID",
			facts:   withCheckProof("c", true),
			catalog: true,
			why:     "NOT VALID checks no row and the expression runs only built-in code",
		},
		{
			name:  "CHECK NOT VALID calling a user function",
			sql:   "ALTER TABLE t ADD CONSTRAINT c CHECK (one() > 0) NOT VALID",
			facts: withCheckProof("c", false),
			why:   "the server found user code in the expression",
		},
		{
			name:    "FOREIGN KEY NOT VALID",
			sql:     "ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (age) REFERENCES u (id) NOT VALID",
			catalog: true,
			why:     "a NOT VALID key checks no row and runs no user code",
		},
		{
			name:    "widening an unread varchar",
			sql:     "ALTER TABLE t ALTER COLUMN v50 TYPE varchar(100)",
			catalog: true,
			why:     "a binary-coercible change no index, key, or CHECK reads keeps the stored values",
		},
		{
			name:    "raising numeric precision",
			sql:     "ALTER TABLE t ALTER COLUMN num TYPE numeric(12,2)",
			catalog: true,
			why:     "a larger precision at the same scale accepts every stored value",
		},
		{
			name: "widening a varchar a CHECK reads",
			sql:  "ALTER TABLE t ALTER COLUMN v50 TYPE varchar(100)",
			facts: func(f planner.Facts) planner.Facts {
				f.CheckedColumns = map[string]bool{"v50": true}
				return f
			},
			why: "the server checks the CHECK against every row again",
		},
		{
			name: "widening a varchar an index reads",
			sql:  "ALTER TABLE t ALTER COLUMN v50 TYPE varchar(100)",
			facts: func(f planner.Facts) planner.Facts {
				f.KeyedColumns = map[string]bool{"v50": true}
				return f
			},
			why: "an index on it may be rebuilt",
		},
		{
			name: "widening a varchar with no CHECK facts read",
			sql:  "ALTER TABLE t ALTER COLUMN v50 TYPE varchar(100)",
			facts: func(f planner.Facts) planner.Facts {
				f.CheckedColumns = nil
				return f
			},
			why: "an unread fact proves nothing",
		},
		{
			name: "narrowing a varchar",
			sql:  "ALTER TABLE t ALTER COLUMN v50 TYPE varchar(20)",
			why:  "every row is checked against the shorter length",
		},
		{
			name: "changing numeric scale",
			sql:  "ALTER TABLE t ALTER COLUMN num TYPE numeric(10,3)",
			why:  "a new scale rewrites every value",
		},
		{
			name: "text to a bounded varchar",
			sql:  "ALTER TABLE t ALTER COLUMN txt TYPE varchar(10)",
			why:  "every row is checked against the length",
		},
		{
			name: "SET NOT NULL over a validated check",
			sql:  "ALTER TABLE t ALTER COLUMN age SET NOT NULL",
			facts: func(f planner.Facts) planner.Facts {
				f.ValidatedNotNull = map[string]bool{"age": true}
				return f
			},
			catalog: true,
			why:     "a validated CHECK (age IS NOT NULL) proves no row holds NULL",
		},
		{
			name: "SET NOT NULL with only a NOT VALID check",
			sql:  "ALTER TABLE t ALTER COLUMN age SET NOT NULL",
			why:  "a NOT VALID check is not a validated one, so the server scans every row",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := catalogFacts()
			if tc.facts != nil {
				f = tc.facts(f)
			}
			d := classifyCatalog(t, tc.sql, f)
			assert.Equal(t, tc.catalog, d.ProvenCatalogOnly, tc.why)
		})
	}
}

// A forced statement can drop the validated check that would prove its SET
// NOT NULL. PostgreSQL runs the DROP CONSTRAINT first and then scans every
// row for the SET NOT NULL, so that operation is not catalog-only, and the
// statement stays under the size ceiling.
func TestClassifyDoesNotProveASetNotNullThatSharesAStatement(t *testing.T) {
	f := catalogFacts()
	f.ValidatedNotNull = map[string]bool{"age": true}
	plan, err := planner.Classify("ALTER TABLE t DROP CONSTRAINT t_age_nn, ALTER COLUMN age SET NOT NULL", f)
	require.NoError(t, err)
	require.Len(t, plan.Decisions, 2)
	setNotNull := plan.Decisions[1]
	assert.Equal(t, statement.OpSetNotNull, setNotNull.Kind)
	assert.False(t, setNotNull.ProvenCatalogOnly, "the facts were read before the statement drops the check")
}

// A statement the planner runs as a safer sequence is not catalog-only as a
// whole, since one step validates against every row, but the steps around
// that validation are, and the decision lists them so a size ceiling can
// let them through while the validation stays under it.
func TestClassifyListsTheCatalogOnlyStepsOfASequence(t *testing.T) {
	t.Run("SET NOT NULL", func(t *testing.T) {
		d := classifyCatalog(t, "ALTER TABLE s.t ALTER COLUMN age SET NOT NULL", catalogFacts())
		assert.False(t, d.ProvenCatalogOnly)
		require.Len(t, d.SaferSQL, 4)
		assert.Equal(t, []string{d.SaferSQL[0], d.SaferSQL[2], d.SaferSQL[3]}, d.CatalogOnlySteps,
			"every step but the VALIDATE")
	})

	t.Run("SET NOT NULL over a validated check", func(t *testing.T) {
		f := catalogFacts()
		f.ValidatedNotNull = map[string]bool{"age": true}
		d := classifyCatalog(t, "ALTER TABLE s.t ALTER COLUMN age SET NOT NULL", f)
		assert.True(t, d.ProvenCatalogOnly, "the statement as submitted reads no row")
		require.Len(t, d.SaferSQL, 4, "the sequence still runs, since the check may be gone by the apply")
		assert.Contains(t, d.SaferSQL[1], "VALIDATE CONSTRAINT")
		assert.Equal(t, []string{d.SaferSQL[0], d.SaferSQL[2], d.SaferSQL[3]}, d.CatalogOnlySteps,
			"every step but the VALIDATE, whatever the proof of the statement as submitted")
	})

	t.Run("SET NOT NULL with its helper already in place", func(t *testing.T) {
		f := catalogFacts()
		f.NotNullHelpers = map[string]bool{"age": true}
		d := classifyCatalog(t, "ALTER TABLE s.t ALTER COLUMN age SET NOT NULL", f)
		require.Len(t, d.SaferSQL, 3)
		assert.Contains(t, d.SaferSQL[0], "VALIDATE CONSTRAINT")
		assert.Equal(t, d.SaferSQL[1:], d.CatalogOnlySteps, "every step but the VALIDATE")
	})

	t.Run("CHECK the server proved", func(t *testing.T) {
		d := classifyCatalog(t, "ALTER TABLE t ADD CONSTRAINT c CHECK (age > 0)", withCheckProof("c", true)(catalogFacts()))
		assert.False(t, d.ProvenCatalogOnly)
		require.Len(t, d.SaferSQL, 2)
		assert.Equal(t, d.SaferSQL[:1], d.CatalogOnlySteps, "the NOT VALID add, not its validation")
	})

	t.Run("CHECK calling a user function", func(t *testing.T) {
		d := classifyCatalog(t, "ALTER TABLE t ADD CONSTRAINT c CHECK (one() > 0)", withCheckProof("c", false)(catalogFacts()))
		assert.Empty(t, d.CatalogOnlySteps)
	})

	t.Run("FOREIGN KEY", func(t *testing.T) {
		d := classifyCatalog(t, "ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (age) REFERENCES u (id)", catalogFacts())
		require.Len(t, d.SaferSQL, 2)
		assert.Equal(t, d.SaferSQL[:1], d.CatalogOnlySteps)
	})
}

func withAddColumnProof(column string, proof statement.AddColumnProof) func(planner.Facts) planner.Facts {
	return func(f planner.Facts) planner.Facts {
		f.AddColumnProofs = map[string]statement.AddColumnProof{column: proof}
		return f
	}
}

func withDefaultProof(column string, clean bool) func(planner.Facts) planner.Facts {
	return func(f planner.Facts) planner.Facts {
		f.DefaultsRunNoUserCode = map[string]bool{column: clean}
		return f
	}
}

func withCheckProof(name string, clean bool) func(planner.Facts) planner.Facts {
	return func(f planner.Facts) planner.Facts {
		f.ChecksRunNoUserCode = map[string]bool{name: clean}
		return f
	}
}
