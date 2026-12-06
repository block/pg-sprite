package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rowCheck reads the rule a step on the plain table schema.orders checks,
// with a limit of 20.
func rowCheck(t *testing.T, schema, sql, validatedDef string) RowCheck {
	t.Helper()
	return tableRowCheck(t, RowTable{Schema: schema, Table: "orders"}, sql, validatedDef)
}

// tableRowCheck reads the rule a step on table checks, with a limit of 20.
func tableRowCheck(t *testing.T, table RowTable, sql, validatedDef string) RowCheck {
	t.Helper()
	check, ok, err := StepRowCheck(table, sql, validatedDef, 20)
	require.NoError(t, err)
	require.True(t, ok, "step %q checks no rule", sql)
	return check
}

// A unique index build is refused by two rows with the same key. The finder
// groups the key, leaving out rows whose key holds a NULL, which duplicate
// nothing. An index on a plain table covers its own rows and not those of a
// table that inherits from it, so the finder reads the table ONLY.
func TestStepRowCheckUniqueIndex(t *testing.T) {
	check := rowCheck(t, "app", `CREATE UNIQUE INDEX CONCURRENTLY orders_ref_key ON app.orders (ref)`, "")
	assert.Equal(t, RowCheck{
		Rule:       RowRuleUnique,
		Constraint: "orders_ref_key",
		Finder:     "SELECT ref, count(*) FROM ONLY app.orders WHERE ref IS NOT NULL GROUP BY 1 HAVING count(*) > 1 LIMIT 20",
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
	assert.Equal(t, "SELECT lower(name), 2, count(*) FROM ONLY app.orders WHERE lower(name) IS NOT NULL AND 2 IS NOT NULL AND deleted_at IS NULL GROUP BY 1, 2 HAVING count(*) > 1 LIMIT 20", check.Finder)
}

// An element's explicit collation decides which values are equal, so the
// finder groups under it: under a case-insensitive collation "Ada" and
// "ada" are duplicates.
func TestStepRowCheckUniqueIndexKeepsAnElementsCollation(t *testing.T) {
	check := rowCheck(t, "app", `CREATE UNIQUE INDEX CONCURRENTLY orders_name_key ON app.orders (name COLLATE app.case_insensitive)`, "")
	assert.Equal(t, "SELECT name COLLATE app.case_insensitive, count(*) FROM ONLY app.orders WHERE name COLLATE app.case_insensitive IS NOT NULL GROUP BY 1 HAVING count(*) > 1 LIMIT 20", check.Finder)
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
		Finder:     "SELECT ref, region, count(*) FROM ONLY app.orders GROUP BY 1, 2 HAVING count(*) > 1 LIMIT 20",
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
		Finder:     "SELECT c.user_id FROM ONLY app.orders c WHERE c.user_id IS NOT NULL AND NOT EXISTS (SELECT FROM app.users p WHERE p.id = c.user_id) LIMIT 20",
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

// The plan records the schema of a validated foreign key's parent, so an
// unqualified parent of a table outside public is read in that schema, the
// table's own or public, and the finder queries that table.
func TestStepRowCheckForeignKeyToARecordedParentSchema(t *testing.T) {
	for _, tt := range []struct {
		name, parentSchema, parent string
	}{
		{name: "in the table's own schema", parentSchema: "app", parent: "app.users"},
		{name: "in public", parentSchema: "public", parent: "public.users"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := tableRowCheck(t, RowTable{Schema: "app", Table: "orders", ParentSchema: tt.parentSchema},
				`ALTER TABLE app.orders VALIDATE CONSTRAINT orders_user_fkey`, "FOREIGN KEY (user_id) REFERENCES users(id) NOT VALID")
			assert.Equal(t, RowCheck{
				Rule:       RowRuleForeignKey,
				Constraint: "orders_user_fkey",
				Parent:     tt.parent,
				Finder:     "SELECT c.user_id FROM ONLY app.orders c WHERE c.user_id IS NOT NULL AND NOT EXISTS (SELECT FROM " + tt.parent + " p WHERE p.id = c.user_id) LIMIT 20",
			}, check)
		})
	}
}

// The recorded parent schema describes the definition a VALIDATE CONSTRAINT
// validates, so a step that adds a foreign key reads its own SQL alone, and
// an unqualified parent there still depends on the search path.
func TestStepRowCheckAddedForeignKeyIgnoresTheRecordedParentSchema(t *testing.T) {
	check := tableRowCheck(t, RowTable{Schema: "app", Table: "orders", ParentSchema: "public"},
		`ALTER TABLE app.orders ADD CONSTRAINT orders_user_fkey FOREIGN KEY (user_id) REFERENCES users (id)`, "")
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
		Finder:     "SELECT c.a, c.b FROM ONLY public.orders c WHERE num_nulls(c.a, c.b) BETWEEN 1 AND 1 OR (c.a IS NOT NULL AND c.b IS NOT NULL AND NOT EXISTS (SELECT FROM public.pairs p WHERE p.x = c.a AND p.y = c.b)) LIMIT 20",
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
		_, ok, err := StepRowCheck(RowTable{Schema: "app", Table: "orders"}, sql, "", 20)
		require.NoError(t, err, sql)
		assert.False(t, ok, sql)
	}
}

// SQL that is not one statement is an error, not a step that checks nothing.
func TestStepRowCheckRefusesSQLThatIsNotOneStatement(t *testing.T) {
	orders := RowTable{Schema: "app", Table: "orders"}
	_, _, err := StepRowCheck(orders, "SELECT 1; SELECT 2", "", 20)
	require.ErrorIs(t, err, ErrNotOneStatement)
	_, _, err = StepRowCheck(orders, "CREATE UNIQUE INDEX", "", 20)
	require.Error(t, err)
}

// A limit that lists no rows is an error rather than a finder without one.
func TestStepRowCheckRefusesALimitThatIsNotPositive(t *testing.T) {
	for _, limit := range []int{0, -1} {
		_, _, err := StepRowCheck(RowTable{Schema: "app", Table: "orders"}, `ALTER TABLE app.orders ALTER COLUMN total SET NOT NULL`, "", limit)
		require.ErrorContains(t, err, "is not positive", limit)
	}
}

// A validated definition the grammar cannot read, such as the NOT NULL
// constraint PostgreSQL 18 prints for a NOT VALID NOT NULL, is an error
// rather than a step that checks nothing.
func TestStepRowCheckRefusesAValidatedDefinitionItCannotRead(t *testing.T) {
	_, _, err := StepRowCheck(RowTable{Schema: "app", Table: "orders"}, `ALTER TABLE app.orders VALIDATE CONSTRAINT orders_total_not_null`, "NOT NULL total NOT VALID", 20)
	require.Error(t, err)
}

// A primary key makes its columns NOT NULL as well as unique, so it refuses
// a row with a NULL in its key beside a duplicated one. The finder lists
// both, each key once.
func TestStepRowCheckPrimaryKeyListsNullKeys(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders ADD PRIMARY KEY (ref, region)`, "")
	assert.Equal(t, RowCheck{
		Rule:   RowRuleUnique,
		Finder: "SELECT ref, region, count(*) FROM ONLY app.orders GROUP BY 1, 2 HAVING count(*) > 1 OR num_nulls(ref, region) > 0 LIMIT 20",
	}, check)
}

// A key on a partitioned table covers every partition, so its finder reads
// the whole table. So does a unique index built ON ONLY the partitioned
// table, since the partitioned build that follows attaches an index on every
// partition, and those builds are where the rows break it.
func TestStepRowCheckKeyOnAPartitionedTable(t *testing.T) {
	orders := RowTable{Schema: "app", Table: "orders", Partitioned: true}
	check := tableRowCheck(t, orders, `CREATE UNIQUE INDEX orders_ref_key ON app.orders (region, ref)`, "")
	assert.Equal(t, "SELECT region, ref, count(*) FROM app.orders WHERE region IS NOT NULL AND ref IS NOT NULL GROUP BY 1, 2 HAVING count(*) > 1 LIMIT 20", check.Finder)
	check = tableRowCheck(t, orders, `ALTER TABLE app.orders VALIDATE CONSTRAINT orders_user_fkey`, "FOREIGN KEY (user_id) REFERENCES app.users(id) NOT VALID")
	assert.Equal(t, "SELECT c.user_id FROM app.orders c WHERE c.user_id IS NOT NULL AND NOT EXISTS (SELECT FROM app.users p WHERE p.id = c.user_id) LIMIT 20", check.Finder)

	check = tableRowCheck(t, orders, `CREATE UNIQUE INDEX orders_ref_key ON ONLY app.orders (region, ref)`, "")
	assert.Equal(t, "SELECT region, ref, count(*) FROM app.orders WHERE region IS NOT NULL AND ref IS NOT NULL GROUP BY 1, 2 HAVING count(*) > 1 LIMIT 20", check.Finder)
}

// A CHECK or NOT NULL reaches the tables that inherit from this one unless
// the step says ONLY or the CHECK is NO INHERIT; then it covers the table's
// own rows alone, and so does the finder.
func TestStepRowCheckRuleOnTheTablesOwnRows(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders ADD CONSTRAINT orders_total_check CHECK (total > 0) NO INHERIT`, "")
	assert.Equal(t, "SELECT * FROM ONLY app.orders WHERE NOT total > 0 LIMIT 20", check.Finder)
	check = rowCheck(t, "app", `ALTER TABLE ONLY app.orders ALTER COLUMN total SET NOT NULL`, "")
	assert.Equal(t, "SELECT * FROM ONLY app.orders WHERE total IS NULL LIMIT 20", check.Finder)
	check = rowCheck(t, "app", `ALTER TABLE app.orders VALIDATE CONSTRAINT orders_total_check`, "CHECK ((total > 0)) NO INHERIT NOT VALID")
	assert.Equal(t, "SELECT * FROM ONLY app.orders WHERE NOT total > 0 LIMIT 20", check.Finder)
}

// An exclusion constraint's operators define which rows conflict, which no
// plain comparison reproduces, so its rule is named without a finder.
func TestStepRowCheckExclusionConstraintHasNoFinder(t *testing.T) {
	check := rowCheck(t, "app", `ALTER TABLE app.orders ADD CONSTRAINT orders_no_overlap EXCLUDE USING gist (during WITH &&)`, "")
	assert.Equal(t, RowCheck{Rule: RowRuleExclusion, Constraint: "orders_no_overlap"}, check)
}

// Mixed-case and reserved names are quoted in the finder, and a parent the
// definition qualifies with another schema keeps that schema.
func TestStepRowCheckQuotesNamesAndKeepsAParentsSchema(t *testing.T) {
	orders := RowTable{Schema: "Sales", Table: "Orders"}
	check := tableRowCheck(t, orders, `CREATE UNIQUE INDEX orders_order_key ON "Sales"."Orders" ("order")`, "")
	assert.Equal(t, `SELECT "order", count(*) FROM ONLY "Sales"."Orders" WHERE "order" IS NOT NULL GROUP BY 1 HAVING count(*) > 1 LIMIT 20`, check.Finder)
	check = tableRowCheck(t, orders, `ALTER TABLE "Sales"."Orders" VALIDATE CONSTRAINT orders_user_fkey`, `FOREIGN KEY ("User") REFERENCES auth.users(id) NOT VALID`)
	assert.Equal(t, "auth.users", check.Parent)
	assert.Equal(t, `SELECT c."User" FROM ONLY "Sales"."Orders" c WHERE c."User" IS NOT NULL AND NOT EXISTS (SELECT FROM auth.users p WHERE p.id = c."User") LIMIT 20`, check.Finder)
}
