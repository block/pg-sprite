package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A line comment between two subcommands is blanked out: the statement
// keeps the same table, the same parse tree, and a deparsed form equal to
// the uncommented statement's, so it plans as if it had been submitted
// without the comment. Each comment byte becomes a space, so the text keeps
// its length and its line breaks.
func TestParseOneRemovingCommentsBlanksALineComment(t *testing.T) {
	submitted := `ALTER TABLE personal_read_frontiers
    ALTER COLUMN through_timestamp DROP NOT NULL,
    -- 'default' or 'muted'.
    ADD COLUMN state TEXT NOT NULL DEFAULT 'default',
    ADD COLUMN engaged_at TIMESTAMPTZ`
	uncommented := `ALTER TABLE personal_read_frontiers
    ALTER COLUMN through_timestamp DROP NOT NULL,
    ADD COLUMN state TEXT NOT NULL DEFAULT 'default',
    ADD COLUMN engaged_at TIMESTAMPTZ`

	st, err := ParseOneRemovingComments(submitted)
	require.NoError(t, err)
	assert.True(t, st.CommentsRemoved())
	assert.Equal(t, KindAlterTable, st.Kind())
	assert.Equal(t, "personal_read_frontiers", st.Table())
	assert.Len(t, st.SQL(), len(submitted))
	assert.NotContains(t, st.SQL(), "muted")
	require.NoError(t, CheckNoComments(st.SQL()))

	canonical, err := Canonical(st.SQL())
	require.NoError(t, err)
	want, err := Canonical(uncommented)
	require.NoError(t, err)
	assert.Equal(t, want, canonical)
}

// A block comment between the table and its subcommand is blanked out too,
// and a schema-qualified table stays qualified.
func TestParseOneRemovingCommentsBlanksABlockComment(t *testing.T) {
	st, err := ParseOneRemovingComments(`ALTER TABLE public.t /* why
  the note */ ADD COLUMN note text`)
	require.NoError(t, err)
	assert.True(t, st.CommentsRemoved())
	assert.Equal(t, "public", st.Schema())
	assert.Equal(t, "t", st.Table())
	assert.Equal(t, "ALTER TABLE public.t       \n              ADD COLUMN note text", st.SQL())
	assert.Equal(t, "ALTER TABLE public.t ADD COLUMN note text", st.Shown(),
		"a report shows the text without the spaces the comment left")
}

// A statement without comments is returned as ParseOne returns it, with
// CommentsRemoved false; "--" inside a string literal is not a comment.
func TestParseOneRemovingCommentsKeepsAnUncommentedStatement(t *testing.T) {
	const sql = `ALTER TABLE public.t ADD COLUMN note text DEFAULT '-- not a comment'`
	st, err := ParseOneRemovingComments(sql)
	require.NoError(t, err)
	assert.False(t, st.CommentsRemoved())
	assert.Equal(t, sql, st.SQL())
	assert.Equal(t, sql, st.Shown())
}

// ParseOne keeps the submitted text, comments and all, and does not report
// them removed: only the imperative front door's parse removes them.
func TestParseOneDoesNotRemoveComments(t *testing.T) {
	const sql = "ALTER TABLE public.t -- why\n ADD COLUMN note text"
	st, err := ParseOne(sql)
	require.NoError(t, err)
	assert.False(t, st.CommentsRemoved())
	assert.Equal(t, sql, st.SQL())
}

// The comments come from the PostgreSQL lexer, not a pattern: a comment
// marker inside a string literal, an escape string, a quoted identifier, or
// a dollar-quoted body is part of that token and stays, while a nested block
// comment goes whole and a comment holding multibyte text or ending in CRLF
// goes byte for byte. Each case has a real comment, holding the word
// "gone", beside the marker that must survive.
func TestParseOneRemovingCommentsBlanksOnlyTheLexersComments(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		kept string
	}{
		{
			name: "markers in a string literal",
			sql:  "ALTER TABLE public.t ADD COLUMN a text DEFAULT '-- kept /* kept */' -- gone",
			kept: "'-- kept /* kept */'",
		},
		{
			name: "a marker in an escape string",
			sql:  `ALTER TABLE public.t ADD COLUMN a text DEFAULT E'it\'s -- kept' /* gone */`,
			kept: `E'it\'s -- kept'`,
		},
		{
			name: "markers in a quoted identifier",
			sql:  `ALTER TABLE public.t ADD COLUMN "a--b/*c*/" text /* gone */`,
			kept: `"a--b/*c*/"`,
		},
		{
			name: "markers in a dollar-quoted body",
			sql:  "ALTER TABLE public.t ADD COLUMN a text DEFAULT $f$ -- kept $$ /* kept */ $f$ -- gone",
			kept: "$f$ -- kept $$ /* kept */ $f$",
		},
		{
			name: "a nested block comment",
			sql:  "ALTER TABLE public.t /* gone /* gone */ gone */ ADD COLUMN a text",
			kept: "ADD COLUMN a text",
		},
		{
			name: "multibyte text and a CRLF line end",
			sql:  "ALTER TABLE public.t -- gone é日本\r\n ADD COLUMN a text",
			kept: "\r\n ADD COLUMN a text",
		},
		{
			name: "a comment after the semicolon",
			sql:  "ALTER TABLE public.t ADD COLUMN a text; -- gone",
			kept: "ADD COLUMN a text;",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := ParseOneRemovingComments(tt.sql)
			require.NoError(t, err)
			assert.True(t, st.CommentsRemoved())
			assert.Len(t, st.SQL(), len(tt.sql))
			assert.Contains(t, st.SQL(), tt.kept)
			assert.NotContains(t, st.SQL(), "gone")
		})
	}
}

// A report shows a commented statement as submitted with each comment, and
// the whitespace around it, closed up to one space: the rest of the text,
// its other line breaks and the spaces inside a literal included, stays as
// written, and two comments in a row leave one space, not two.
func TestShownClosesUpEachComment(t *testing.T) {
	tests := []struct {
		name  string
		sql   string
		shown string
	}{
		{
			name:  "a leading comment",
			sql:   "-- add a column\nALTER TABLE public.t ADD COLUMN a text",
			shown: "ALTER TABLE public.t ADD COLUMN a text",
		},
		{
			name: "two comments in a row",
			sql: `ALTER TABLE public.t -- one
    -- two
    ADD COLUMN a text`,
			shown: "ALTER TABLE public.t ADD COLUMN a text",
		},
		{
			name: "a comment between subcommands",
			sql: `ALTER TABLE public.t
    ADD COLUMN a text, -- why
    ADD COLUMN b text`,
			shown: "ALTER TABLE public.t\n    ADD COLUMN a text, ADD COLUMN b text",
		},
		{
			name:  "a literal's spaces and markers",
			sql:   "ALTER TABLE public.t ADD COLUMN a text DEFAULT 'x  -- y' /* note */",
			shown: "ALTER TABLE public.t ADD COLUMN a text DEFAULT 'x  -- y'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := ParseOneRemovingComments(tt.sql)
			require.NoError(t, err)
			assert.Equal(t, tt.shown, st.Shown())
		})
	}
}

// Blanking keeps every byte but a comment's, so the submitted and blanked
// texts parse alike; text whose tree differs, as a lexer that misreported a
// comment's end would produce, is refused rather than run.
func TestCheckSameParseTreeRefusesAChangedTree(t *testing.T) {
	const submitted = "ALTER TABLE public.t ADD COLUMN a text -- note"
	require.NoError(t, checkSameParseTree(submitted, "ALTER TABLE public.t ADD COLUMN a text        "))
	err := checkSameParseTree(submitted, "ALTER TABLE public.t ADD COLUMN b text        ")
	require.ErrorIs(t, err, errCommentRemovalChangedTree)
}

// A comment the lexer cannot close is a scan or parse error, never a guess.
func TestParseOneRemovingCommentsRefusesAnUnterminatedComment(t *testing.T) {
	_, err := ParseOneRemovingComments("ALTER TABLE public.t ADD COLUMN note text /* never closed")
	require.Error(t, err)
}

func TestCheckNoComments(t *testing.T) {
	tests := []struct {
		name    string
		sql     string
		wantErr error
	}{
		{"no comments", "CREATE TABLE t (id int)", nil},
		{"line comment", "-- events table\nCREATE TABLE t (id int)", ErrCommentLoss},
		{"inline line comment", "CREATE TABLE t (\n  id int -- surrogate key\n)", ErrCommentLoss},
		{"block comment", "/* header */ CREATE TABLE t (id int)", ErrCommentLoss},
		{"comment inside a string literal is not a comment", "CREATE TABLE t (id int DEFAULT length('--'))", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckNoComments(tt.sql)
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}
