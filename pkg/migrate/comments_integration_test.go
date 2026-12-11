package migrate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Adding a column with a statement that carries a line comment executes
// natively when the statement is parsed with ParseOneRemovingComments: the
// comment is blanked out, the change runs as the uncommented statement
// does, and the verdict carries CommentsRemoved so a caller can tell the
// text that ran from the text it submitted. The same text parsed with
// ParseOne keeps its comment, and Run refuses it with ErrCommentLoss before
// anything runs, since reprinting it would discard the comment.
func TestRunAddsAColumnFromACommentedStatement(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.t (
			id bigint PRIMARY KEY
		)`, schema))
	require.NoError(t, err)
	alter := fmt.Sprintf(`ALTER TABLE %s.t -- why the note exists
    ADD COLUMN note text`, schema)

	kept, err := statement.ParseOne(alter)
	require.NoError(t, err)
	_, err = migrate.Run(t.Context(), pool, kept, migrate.DefaultOptions())
	require.ErrorIs(t, err, statement.ErrCommentLoss)
	assert.False(t, columnExists(t, pool, schema, "t", "note"), "the refused statement ran nothing")

	removed, err := statement.ParseOneRemovingComments(alter)
	require.NoError(t, err)
	v, err := migrate.Run(t.Context(), pool, removed, migrate.DefaultOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.True(t, v.CommentsRemoved)
	assert.Equal(t, schema+".t", v.Table)
	// The executed verdict names the statement as submitted, with neither
	// the comment nor the spaces that took its place.
	assert.Equal(t, "ALTER TABLE "+schema+".t ADD COLUMN note text", v.Statement)
	assert.True(t, columnExists(t, pool, schema, "t", "note"))
}
