package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rowCheck reads the rule a step on app.orders checks, with a limit of 20.
func rowCheck(t *testing.T, schema, sql, validatedDef string) RowCheck {
	t.Helper()
	check, ok, err := StepRowCheck(schema, "orders", sql, validatedDef, 20)
	require.NoError(t, err)
	require.True(t, ok, "step %q checks no rule", sql)
	return check
}

// A unique index build is refused by two rows with the same key. The finder
// groups the key, leaving out rows whose key holds a NULL, which duplicate
// nothing.
func TestStepRowCheckUniqueIndex(t *testing.T) {
	check := rowCheck(t, "app", `CREATE UNIQUE INDEX CONCURRENTLY orders_ref_key ON app.orders (ref)`, "")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleUnique,
		Constraint: "orders_ref_key",
		Finder:     "SELECT ref, count(*) FROM app.orders WHERE ref IS NOT NULL GROUP BY 1 HAVING count(*) > 1 LIMIT 20",
	}, check)
}

// A partial index over an expression and a constant groups by position, so
// the constant is grouped as a value instead of being read as the second
// select item, and the predicate limits the rows to the ones it covers.
func TestStepRowCheckUniqueIndexOnAnExpressionAndAConstant(t *testing.T) {
	check := rowCheck(t, "app", `
		CREATE UNIQUE INDEX CONCURRENTLY orders_lower_name_key
		ON app.orders (lower(name), (2))
		WHERE deleted_at IS NULL`, "")
	assert.Equal(t, "SELECT lower(name), 2, count(*) FROM app.orders WHERE lower(name) IS NOT NULL AND 2 IS NOT NULL AND deleted_at IS NULL GROUP BY 1, 2 HAVING count(*) > 1 LIMIT 20", check.Finder)
}

// An element's explicit collation decides which values are equal, so the
// finder groups under it: under a case-insensitive collation "Ada" and
// "ada" are duplicates.
func TestStepRowCheckUniqueIndexKeepsAnElementsCollation(t *testing.T) {
	check := rowCheck(t, "app", `CREATE UNIQUE INDEX CONCURRENTLY orders_name_key ON app.orders (name COLLATE app.case_insensitive)`, "")
	assert.Equal(t, "SELECT name COLLATE app.case_insensitive, count(*) FROM app.orders WHERE name COLLATE app.case_insensitive IS NOT NULL GROUP BY 1 HAVING count(*) > 1 LIMIT 20", check.Finder)
}

// An operator class can define its own equality, which a plain GROUP BY does
// not reproduce, so the rule is named without a finder.
func TestStepRowCheckUniqueIndexWithAnOperatorClassHasNoFinder(t *testing.T) {
	check := rowCheck(t, "app", `CREATE UNIQUE INDEX CONCURRENTLY orders_name_key ON app.orders (name text_pattern_ops)`, "")
	assert.Equal(t, RowCheck{Rule: RowRuleUnique, Constraint: "orders_name_key"}, check)
}

// A unique key that treats NULLs as equal counts a NULL key as a duplicate.
func TestStepRowCheckUniqueConstraintWithNullsNotDistinct(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders ADD CONSTRAINT orders_ref_key UNIQUE NULLS NOT DISTINCT (ref, region)`, "")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleUnique,
		Constraint: "orders_ref_key",
		Finder:     "SELECT ref, region, count(*) FROM app.orders GROUP BY 1, 2 HAVING count(*) > 1 LIMIT 20",
	}, check)
}

// A CHECK is broken only by a row that makes it false. The finder keeps the
// expression as the deparser prints it, literal spacing and concatenation
// included.
func TestStepRowCheckCheckConstraint(t *testing.T) {
	check := rowCheck(t, "app", `
		ALTER TABLE app.orders
		ADD CONSTRAINT orders_note_check CHECK (name <> 'a  b' AND note || 'x' <> 'y')`, "")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleCheck,
		Constraint: "orders_note_check",
		Finder:     "SELECT * FROM app.orders WHERE NOT (name <> 'a  b' AND (note || 'x') <> 'y') LIMIT 20",
	}, check)
}

// The CHECK (col IS NOT NULL) a plan validates ahead of SET NOT NULL is that
// column's NOT NULL rule. A VALIDATE CONSTRAINT names only the constraint,
// so the definition the catalog prints stands in for it.
func TestStepRowCheckValidatingTheNotNullHelper(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders VALIDATE CONSTRAINT orders_total_not_null`, "CHECK ((total IS NOT NULL)) NOT VALID")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleNotNull,
		Constraint: "orders_total_not_null",
		Column:     "total",
		Finder:     "SELECT * FROM app.orders WHERE total IS NULL LIMIT 20",
	}, check)
}

// SET NOT NULL is refused by a row holding NULL in the column.
func TestStepRowCheckSetNotNull(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders ALTER COLUMN total SET NOT NULL`, "")
	assert.Equal(t, RowCheck{
		Rule:   RowRuleNotNull,
		Column: "total",
		Finder: "SELECT * FROM app.orders WHERE total IS NULL LIMIT 20",
	}, check)
}

// Validating a foreign key is refused by a row whose key matches no parent
// row. A row whose key holds a NULL is checked against no parent.
func TestStepRowCheckValidatingAForeignKey(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders VALIDATE CONSTRAINT orders_user_fkey`, "FOREIGN KEY (user_id) REFERENCES app.users(id) NOT VALID")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleForeignKey,
		Constraint: "orders_user_fkey",
		Parent:     "app.users",
		Finder:     "SELECT c.user_id FROM app.orders c WHERE c.user_id IS NOT NULL AND NOT EXISTS (SELECT FROM app.users p WHERE p.id = c.user_id) LIMIT 20",
	}, check)
}

// An unqualified parent of a table outside public resolves on the table's
// schema and then public, so which table it names depends on the search
// path. The parent is named without a finder rather than with one that
// could query the wrong table.
func TestStepRowCheckForeignKeyToAnUnqualifiedParentHasNoFinder(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders VALIDATE CONSTRAINT orders_user_fkey`, "FOREIGN KEY (user_id) REFERENCES users(id) NOT VALID")
	assert.Equal(t, RowCheck{Rule: RowRuleForeignKey, Constraint: "orders_user_fkey", Parent: "users"}, check)
}

// In public the search path is public alone, so an unqualified parent is
// known. Under MATCH FULL a key that is only partly NULL is refused for
// that alone, so the finder lists those rows beside the ones whose parent
// is missing.
func TestStepRowCheckMatchFullForeignKey(t *testing.T) {
	check := rowCheck(t, "public", `ALTER TABLE public.orders VALIDATE CONSTRAINT orders_pair_fkey`, "FOREIGN KEY (a, b) REFERENCES pairs(x, y) MATCH FULL NOT VALID")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleForeignKey,
		Constraint: "orders_pair_fkey",
		Parent:     "public.pairs",
		MatchFull:  true,
		Finder:     "SELECT c.a, c.b FROM public.orders c WHERE num_nulls(c.a, c.b) BETWEEN 1 AND 1 OR (c.a IS NOT NULL AND c.b IS NOT NULL AND NOT EXISTS (SELECT FROM public.pairs p WHERE p.x = c.a AND p.y = c.b)) LIMIT 20",
	}, check)
}

// A step that adds no rule it checks against existing rows reports false: a
// constraint added NOT VALID checks no existing row, an attach takes over an
// index already built, and a type change re-checks only rules the table
// already had.
func TestStepRowCheckStepsThatCheckNoNewRule(t *testing.T) {
	for _, sql := range []string{
		`ALTER TABLE app.orders ADD CONSTRAINT orders_total_check CHECK (total > 0) NOT VALID`,
		`ALTER TABLE app.orders ADD CONSTRAINT orders_ref_key UNIQUE USING INDEX orders_ref_key`,
		`ALTER TABLE app.orders ALTER COLUMN total TYPE bigint`,
		`CREATE INDEX CONCURRENTLY orders_ref_idx ON app.orders (ref)`,
		`ALTER TABLE app.orders VALIDATE CONSTRAINT orders_total_check`,
	} {
		_, ok, err := StepRowCheck("app", "orders", sql, "", 20)
		require.NoError(t, err, sql)
		assert.False(t, ok, sql)
	}
}

// SQL that is not one statement is an error, not a step that checks nothing.
func TestStepRowCheckRefusesSQLThatIsNotOneStatement(t *testing.T) {
	_, _, err := StepRowCheck("app", "orders", "SELECT 1; SELECT 2", "", 20)
	require.ErrorIs(t, err, ErrNotOneStatement)
	_, _, err = StepRowCheck("app", "orders", "CREATE UNIQUE INDEX", "", 20)
	require.Error(t, err)
}
