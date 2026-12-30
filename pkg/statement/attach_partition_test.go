package statement_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// A range bound reads as the grammar parsed it: the tables as spelled, and
// each value a constant, MINVALUE, or MAXVALUE.
func TestAttachedPartitionReadsARangeBound(t *testing.T) {
	got, ok, err := statement.AttachedPartition(`
		ALTER TABLE app.events
			ATTACH PARTITION app.events_2027_01
			FOR VALUES FROM (MINVALUE, 5) TO ('2027-02-01', MAXVALUE)`)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, statement.AttachPartition{
		ParentSchema: "app", Parent: "events", Schema: "app", Name: "events_2027_01",
		Bound: statement.PartitionBound{
			Strategy: statement.PartitionByRange,
			Lower:    []statement.BoundDatum{{Kind: statement.BoundMinValue}, {Kind: statement.BoundValue, Value: "5"}},
			Upper:    []statement.BoundDatum{{Kind: statement.BoundValue, Value: "2027-02-01"}, {Kind: statement.BoundMaxValue}},
		},
	}, got)
}

// A list bound keeps NULL apart from the constants, and a negative number,
// a decimal, and a boolean keep the text the grammar read; a cast or a
// function call is an expression whose value the statement does not fix.
func TestAttachedPartitionReadsListValues(t *testing.T) {
	got, ok, err := statement.AttachedPartition(`
		ALTER TABLE events
			ATTACH PARTITION events_misc
			FOR VALUES IN (NULL, -3, 1.50, true, 'eu', 'us'::text, lower('X'))`)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []statement.BoundDatum{
		{Kind: statement.BoundNull},
		{Kind: statement.BoundValue, Value: "-3"},
		{Kind: statement.BoundValue, Value: "1.50"},
		{Kind: statement.BoundValue, Value: "true"},
		{Kind: statement.BoundValue, Value: "eu"},
		{Kind: statement.BoundExpression},
		{Kind: statement.BoundExpression},
	}, got.Bound.List)
	assert.Equal(t, statement.PartitionByList, got.Bound.Strategy)
	assert.Empty(t, got.ParentSchema)
}

func TestAttachedPartitionReadsHashAndDefaultBounds(t *testing.T) {
	got, ok, err := statement.AttachedPartition(`
		ALTER TABLE app.accounts
			ATTACH PARTITION app.accounts_p3
			FOR VALUES WITH (MODULUS 8, REMAINDER 3)`)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, statement.PartitionBound{Strategy: statement.PartitionByHash, Modulus: 8, Remainder: 3}, got.Bound)

	got, ok, err = statement.AttachedPartition(`ALTER TABLE app.events ATTACH PARTITION app.events_default DEFAULT`)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, statement.PartitionBound{Default: true}, got.Bound)
}

// A partition's bound as pg_get_expr prints it reads as the same bound the
// statement would carry; text that is not one whole bound is refused.
func TestPrintedPartitionBound(t *testing.T) {
	for _, tc := range []struct {
		printed string
		want    statement.PartitionBound
	}{
		{
			printed: `FOR VALUES FROM ('2027-01-01') TO (MAXVALUE)`,
			want: statement.PartitionBound{
				Strategy: statement.PartitionByRange,
				Lower:    []statement.BoundDatum{{Kind: statement.BoundValue, Value: "2027-01-01"}},
				Upper:    []statement.BoundDatum{{Kind: statement.BoundMaxValue}},
			},
		},
		{
			printed: `FOR VALUES IN (NULL, 'eu')`,
			want: statement.PartitionBound{
				Strategy: statement.PartitionByList,
				List:     []statement.BoundDatum{{Kind: statement.BoundNull}, {Kind: statement.BoundValue, Value: "eu"}},
			},
		},
		{
			printed: `FOR VALUES WITH (modulus 8, remainder 3)`,
			want:    statement.PartitionBound{Strategy: statement.PartitionByHash, Modulus: 8, Remainder: 3},
		},
		{printed: `DEFAULT`, want: statement.PartitionBound{Default: true}},
	} {
		got, err := statement.PrintedPartitionBound(tc.printed)
		require.NoError(t, err, tc.printed)
		assert.Equal(t, tc.want, got, tc.printed)
	}

	for _, printed := range []string{
		``,
		`FOR VALUES IN ('eu'); DROP TABLE app.events`,
	} {
		_, err := statement.PrintedPartitionBound(printed)
		assert.Error(t, err, printed)
	}
}

func TestAttachedPartitionIgnoresOtherStatements(t *testing.T) {
	for _, sql := range []string{
		`ALTER TABLE app.events DETACH PARTITION app.events_2024`,
		`ALTER TABLE app.events ADD COLUMN note text`,
		`CREATE TABLE app.events_2027_01 PARTITION OF app.events FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')`,
	} {
		_, ok, err := statement.AttachedPartition(sql)
		require.NoError(t, err, sql)
		assert.False(t, ok, sql)
	}
}

// A partition key as pg_get_partkeydef prints it: columns by name, a plain
// expression as the server printed it, even one the deparser cannot print
// back as it parsed, such as an element of an array built from the row,
// and an explicit COLLATE or operator class flagged.
func TestPartitionKeyReadsColumnsAndExpressions(t *testing.T) {
	strategy, elems, err := statement.PartitionKey(`RANGE (tenant_id, "Day", ((a + b)), lower(name), date_trunc('day'::text, ts), ((ARRAY[a, b])[1]))`)
	require.NoError(t, err)
	assert.Equal(t, statement.PartitionByRange, strategy)
	assert.Equal(t, []statement.PartitionKeyElem{
		{Column: "tenant_id"},
		{Column: "Day"},
		{Expression: "((a + b))"},
		{Expression: "lower(name)"},
		{Expression: "date_trunc('day'::text, ts)"},
		{Expression: "((ARRAY[a, b])[1])"},
	}, elems)

	strategy, elems, err = statement.PartitionKey(`LIST (region COLLATE "C" text_pattern_ops)`)
	require.NoError(t, err)
	assert.Equal(t, statement.PartitionByList, strategy)
	assert.Equal(t, []statement.PartitionKeyElem{{Column: "region", Collated: true, OpClass: true}}, elems)
}

// A collated key expression the deparser cannot print back, such as an
// element of an array built from the row, is refused with its own sentinel.
func TestPartitionKeyRefusesACollatedExpressionTheDeparserCannotRoundTrip(t *testing.T) {
	_, _, err := statement.PartitionKey(`RANGE (((ARRAY[word, word])[1]) COLLATE "C")`)
	require.ErrorIs(t, err, statement.ErrKeyExpressionRendering)
	assert.NotErrorIs(t, err, statement.ErrConversionRendering)
}

// A plain key expression as PartitionKey reads it renders through the
// deparser as a key with a COLLATE or operator class reads: the printed
// parentheses go, and the deparser's own spelling comes in.
func TestDeparsedKeyExpression(t *testing.T) {
	for printed, want := range map[string]string{
		"((a + b))":            "a + b",
		"((created_at)::date)": "created_at::date",
		"lower(name)":          "lower(name)",
		"(CASE WHEN (a > 0) THEN 'p'::text ELSE 'n'::text END)": "CASE WHEN a > 0 THEN 'p'::text ELSE 'n'::text END",
	} {
		got, err := statement.DeparsedKeyExpression(printed)
		require.NoError(t, err, printed)
		assert.Equal(t, want, got, printed)
	}
	_, err := statement.DeparsedKeyExpression("((ARRAY[a, b])[1])")
	require.ErrorIs(t, err, statement.ErrKeyExpressionRendering)
}

// A key expression that names a COLLATE or an operator class keeps its
// text: the grammar holds the clause apart from the expression's node, so
// Expression is the expression alone and the clause is only flagged.
func TestPartitionKeyReadsAnExpressionThatNamesACollationOrOperatorClass(t *testing.T) {
	strategy, elems, err := statement.PartitionKey(`RANGE (lower(word) COLLATE "C", lower(path) text_pattern_ops, ((a + b)) COLLATE app."Ordered" app.text_ops)`)
	require.NoError(t, err)
	assert.Equal(t, statement.PartitionByRange, strategy)
	assert.Equal(t, []statement.PartitionKeyElem{
		{Expression: "lower(word)", Collated: true},
		{Expression: "lower(path)", OpClass: true},
		{Expression: "a + b", Collated: true, OpClass: true},
	}, elems)
}
