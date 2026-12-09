package statement

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file holding one CREATE SEQUENCE is admitted through the sequence front
// door: it offers the sequence as planner input with PostgreSQL's defaults
// filled in, and no table. A start value too large for the parser's integer
// node, as a version counter's is, reads exactly.
func TestParseDesiredFileAdmitsASequenceFile(t *testing.T) {
	file, err := ParseDesiredFile("-- the search indexer's version\nCREATE SEQUENCE search_index_version AS BIGINT START WITH 10000000000000000;\n")
	require.NoError(t, err)

	sequence, ok := file.Sequence()
	require.True(t, ok)
	_, isSchema := file.Schema()
	_, isEnum := file.EnumType()
	assert.False(t, isSchema)
	assert.False(t, isEnum)
	assert.Empty(t, file.Table())
	assert.Equal(t, "search_index_version", sequence.Name())
	assert.Equal(t, SequenceParams{
		DataType: "bigint", Start: 10000000000000000, Min: 1, Max: math.MaxInt64, Increment: 1, Cache: 1,
	}, sequence.Params())
	want := []string{"CREATE SEQUENCE search_index_version AS bigint START 10000000000000000"}
	assert.Equal(t, want, statementSQL(sequence.Statements()))
	assert.Equal(t, want, statementSQL(file.Statements()))
}

// A CREATE SEQUENCE the engine does not run as a plain sequence create is
// catalog work: an option that ties the sequence to something else, a form
// that does not create a lasting sequence, or values PostgreSQL refuses.
// Through the sequence door each is refused with ErrSequenceOption.
func TestParseDesiredFileRefusesASequenceItDoesNotCreate(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"owned by", "CREATE SEQUENCE s OWNED BY t.id"},
		{"if not exists", "CREATE SEQUENCE IF NOT EXISTS s"},
		{"temporary", "CREATE TEMPORARY SEQUENCE s"},
		{"unlogged", "CREATE UNLOGGED SEQUENCE s"},
		{"a type no sequence has", "CREATE SEQUENCE s AS numeric"},
		{"zero increment", "CREATE SEQUENCE s INCREMENT 0"},
		{"start below the minimum", "CREATE SEQUENCE s MINVALUE 10 START 5"},
		{"maximum beyond the type", "CREATE SEQUENCE s AS smallint MAXVALUE 40000"},
		{"minimum not below the maximum", "CREATE SEQUENCE s MINVALUE 5 MAXVALUE 5"},
		{"zero cache", "CREATE SEQUENCE s CACHE 0"},
		{"an option given twice", "CREATE SEQUENCE s START 1 START 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ParseOne(tc.sql)
			require.NoError(t, err)
			assert.Equal(t, KindCatalogWork, st.Kind())

			_, err = ParseDesiredFile(tc.sql)
			require.ErrorIs(t, err, ErrSequenceOption)
		})
	}
}

// A sequence file holds its CREATE SEQUENCE and nothing else. A statement
// another desired file holds is refused as belonging in a file of its own,
// and a qualified name is refused as every desired file refuses one. A file
// that also declares a table stays a table file, which refuses the
// sequence.
func TestParseDesiredFileRefusesASequenceFileThatHoldsMore(t *testing.T) {
	_, err := ParseDesiredFile("CREATE SEQUENCE a; CREATE SEQUENCE b")
	var fileErr *SequenceFileError
	require.ErrorAs(t, err, &fileErr)
	assert.Equal(t, "CREATE SEQUENCE b", fileErr.SQL)
	assert.Equal(t, DeclaredSequence, fileErr.Object)
	require.ErrorIs(t, err, ErrSequenceAlone)

	_, err = ParseDesiredFile("CREATE SEQUENCE a; CREATE INDEX ON t (x)")
	require.ErrorIs(t, err, ErrSequenceAlone)

	_, err = ParseDesiredFile("CREATE SEQUENCE a; CREATE VIEW v AS SELECT 1")
	var disallowed *DisallowedStatementError
	require.ErrorAs(t, err, &disallowed)
	assert.False(t, errors.Is(err, ErrSequenceAlone))

	_, err = ParseDesiredFile("CREATE SEQUENCE app.a")
	require.ErrorIs(t, err, ErrQualifiedName)

	file, err := ParseDesiredFile("CREATE TABLE t (id bigint PRIMARY KEY); CREATE SEQUENCE a")
	require.Error(t, err)
	_, ok := file.Sequence()
	assert.False(t, ok)
}

// SequenceOf reads the sequence a planned CREATE SEQUENCE declares, so a
// caller holding the statement needs no file.
func TestSequenceOf(t *testing.T) {
	st, err := ParseOne("CREATE SEQUENCE s START 7")
	require.NoError(t, err)
	seq, ok := SequenceOf(st)
	require.True(t, ok)
	assert.Equal(t, "s", seq.Name())
	assert.Equal(t, int64(7), seq.Params().Start)

	qualified, err := ParseOne("CREATE SEQUENCE app.s")
	require.NoError(t, err)
	_, ok = SequenceOf(qualified)
	assert.False(t, ok)

	other, err := ParseOne("CREATE INDEX ON t (x)")
	require.NoError(t, err)
	_, ok = SequenceOf(other)
	assert.False(t, ok)
}
