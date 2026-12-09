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
}

// A statement without comments is returned as ParseOne returns it, with
// CommentsRemoved false; "--" inside a string literal is not a comment.
func TestParseOneRemovingCommentsKeepsAnUncommentedStatement(t *testing.T) {
	const sql = `ALTER TABLE public.t ADD COLUMN note text DEFAULT '-- not a comment'`
	st, err := ParseOneRemovingComments(sql)
	require.NoError(t, err)
	assert.False(t, st.CommentsRemoved())
	assert.Equal(t, sql, st.SQL())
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
