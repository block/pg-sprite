package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// typeFit reads the type-fit rule a step on public.orders checks, with a
// limit of 20.
func typeFit(t *testing.T, sql, liveType string) RowCheck {
	t.Helper()
	check, ok, err := StepTypeFit(RowTable{Schema: "public", Table: "orders"}, sql, liveType, 20)
	require.NoError(t, err)
	require.True(t, ok, "step %q from %q checks no type fit", sql, liveType)
	return check
}

// noTypeFit asserts a step on public.orders checks no type-fit rule.
func noTypeFit(t *testing.T, sql, liveType string) {
	t.Helper()
	_, ok, err := StepTypeFit(RowTable{Schema: "public", Table: "orders"}, sql, liveType, 20)
	require.NoError(t, err)
	assert.False(t, ok, "step %q from %q checks a type fit", sql, liveType)
}

// Narrowing a string column to varchar(n) keeps a value whose excess is
// trailing spaces, which PostgreSQL drops, and refuses any other value
// longer than n. The finder reads the table and the tables that inherit from
// it, since the change reaches them too.
func TestStepTypeFitNarrowingAStringColumn(t *testing.T) {
	check := typeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, "text")
	assert.Equal(t, RowRuleTypeFit, check.Rule)
	assert.Equal(t, "status", check.Column)
	assert.Equal(t, "varchar(4)", check.Type)
	assert.Equal(t, `SELECT * FROM public.orders WHERE length(rtrim(status::text, ' ')) > 4 LIMIT 20`, check.Finder)

	for _, live := range []string{"character varying", "character varying(32)", "character(8)"} {
		check := typeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, live)
		assert.Equal(t, "varchar(4)", check.Type, live)
	}
	check = typeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE char(4)`, "text")
	assert.Equal(t, "char(4)", check.Type)
}

// A column whose every live value already fits checks nothing: a string type
// no longer than the new bound, or a widening.
func TestStepTypeFitWideningChecksNothing(t *testing.T) {
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, "character varying(4)")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(40)`, "character(8)")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE text`, "character varying(4)")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(14,2)`, "numeric(12,2)")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(12,2)`, "integer")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN id TYPE bigint`, "integer")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN id TYPE integer`, "smallint")
}

// Narrowing a numeric column rounds each value to the new scale and refuses
// one whose absolute value is then 10^(p-s) or more. NaN fits; an infinity
// does not.
func TestStepTypeFitNarrowingANumericColumn(t *testing.T) {
	check := typeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(6,2)`, "numeric(12,2)")
	assert.Equal(t, "total", check.Column)
	assert.Equal(t, "numeric(6, 2)", check.Type)
	assert.Equal(t, `SELECT * FROM public.orders WHERE total <> 'NaN' AND abs(round(total::numeric, 2)) >= 1e4 LIMIT 20`, check.Finder)

	typeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(6,2)`, "numeric")
	// Rounding to fewer places can carry a value with as many integer digits
	// into one more: 9999.995 rounds to 10000.00.
	typeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(6,2)`, "numeric(7,3)")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(6,2)`, "numeric(5,2)")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN total TYPE numeric(6,2)`, "numeric(6,3)")
}

// Converting an integer column to numeric refuses a value with more integer
// digits than the new type keeps. An integer column has no NaN to leave out.
func TestStepTypeFitIntegerToNumeric(t *testing.T) {
	check := typeFit(t, `ALTER TABLE orders ALTER COLUMN qty TYPE numeric(6,2)`, "integer")
	assert.Equal(t, `SELECT * FROM public.orders WHERE abs(round(qty::numeric, 2)) >= 1e4 LIMIT 20`, check.Finder)
	typeFit(t, `ALTER TABLE orders ALTER COLUMN qty TYPE numeric(4)`, "smallint")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN qty TYPE numeric(5)`, "smallint")
	// A negative scale rounds to tens, and 32767 rounds to 32770, which
	// numeric(4,-1) still holds.
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN qty TYPE numeric(4,-1)`, "smallint")
	typeFit(t, `ALTER TABLE orders ALTER COLUMN qty TYPE numeric(3,-1)`, "smallint")
}

// Narrowing an integer column refuses a value out of the new type's range.
func TestStepTypeFitNarrowingAnIntegerColumn(t *testing.T) {
	check := typeFit(t, `ALTER TABLE orders ALTER COLUMN id TYPE integer`, "bigint")
	assert.Equal(t, "integer", check.Type)
	assert.Equal(t, `SELECT * FROM public.orders WHERE id NOT BETWEEN -2147483648 AND 2147483647 LIMIT 20`, check.Finder)

	check = typeFit(t, `ALTER TABLE orders ALTER COLUMN id TYPE int2`, "integer")
	assert.Equal(t, "smallint", check.Type)
	assert.Equal(t, `SELECT * FROM public.orders WHERE id NOT BETWEEN -32768 AND 32767 LIMIT 20`, check.Finder)
}

// A step whose conversion the bound does not decide checks nothing: a USING
// clause, an array, a user type, a conversion between other families, a
// statement with more than one operation, and a live type the parser does
// not know.
func TestStepTypeFitOtherStepsCheckNothing(t *testing.T) {
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4) USING left(status, 4)`, "text")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN tags TYPE varchar(4)[]`, "text[]")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE app.short_text`, "text")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, "integer")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, `"app"."long_text"`)
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4), ALTER COLUMN note TYPE varchar(4)`, "text")
	noTypeFit(t, `ALTER TABLE orders ADD COLUMN note text`, "")
	noTypeFit(t, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, "")
}

// A step on a schema-qualified, mixed-case table reads the table as the
// statement names it, quoted.
func TestStepTypeFitQuotesTheTable(t *testing.T) {
	check, ok, err := StepTypeFit(RowTable{Schema: "Shop", Table: "Orders"}, `ALTER TABLE "Shop"."Orders" ALTER COLUMN "Status" TYPE varchar(4)`, "text", 5)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "Status", check.Column)
	assert.Equal(t, `SELECT * FROM "Shop"."Orders" WHERE length(rtrim("Status"::text, ' ')) > 4 LIMIT 5`, check.Finder)
}

// A limit that is not positive and SQL that is not one statement are errors.
func TestStepTypeFitRejectsBadInput(t *testing.T) {
	_, _, err := StepTypeFit(RowTable{Schema: "public", Table: "orders"}, `ALTER TABLE orders ALTER COLUMN status TYPE varchar(4)`, "text", 0)
	require.Error(t, err)
	_, _, err = StepTypeFit(RowTable{Schema: "public", Table: "orders"}, `ALTER TABLE orders ALTER COLUMN`, "text", 20)
	require.Error(t, err)
}
