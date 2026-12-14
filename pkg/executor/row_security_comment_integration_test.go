package executor_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// commentedNotes is the fixture's file with "Read notes" carrying comment,
// a SQL literal written as the file would write it.
func (f supabaseNotes) commentedNotes(comment string) string {
	return f.live() + fmt.Sprintf(`
 COMMENT ON POLICY "Read notes" ON notes IS %s;`, comment)
}

// quoted returns a role name as an identifier the SQL under test can name.
func quoted(role string) string {
	return pgx.Identifier{role}.Sanitize()
}

// readNotesComment returns the comment on "Read notes", nil when it has none.
func (f supabaseNotes) readNotesComment(t *testing.T) *string {
	t.Helper()
	actual, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)
	for _, p := range actual.RowSecurity.Policies {
		if p.Name == "Read notes" {
			return p.Comment
		}
	}
	require.FailNow(t, `no "Read notes" policy`)
	return nil
}

// A comment states nothing about access, so changing only a policy's
// comment comments on the policy and leaves the policy itself, and its
// catalog row, as it is.
func TestExecuteRowSecurityCommentOnlyEditCommentsOnThePolicy(t *testing.T) {
	f := supabaseNotesFixture(t)
	_, err := applyRLS(t, f.pool, f.schema, f.commentedNotes(`'Everyone signed in reads notes'`))
	require.NoError(t, err)
	before := f.policyOIDs(t)
	edited := f.commentedNotes(`'Signed-in users read every note'`)

	plan := f.preview(t, edited)
	assert.Equal(t, []string{
		`COMMENT ON POLICY "Read notes" ON ` + f.target() + ` IS E'Signed-in users read every note'`,
	}, plan.Statements)

	report, err := applyRLS(t, f.pool, f.schema, edited)
	require.NoError(t, err)
	assert.Equal(t, plan.Statements, report.Statements)
	assert.Equal(t, before, f.policyOIDs(t))
	comment := f.readNotesComment(t)
	require.NotNil(t, comment)
	assert.Equal(t, "Signed-in users read every note", *comment)
	assert.Empty(t, f.preview(t, edited).Statements)
}

// A file that no longer comments on a policy removes the comment with IS
// NULL, which is how PostgreSQL drops a comment.
func TestExecuteRowSecurityDroppedCommentPlansIsNull(t *testing.T) {
	f := supabaseNotesFixture(t)
	_, err := applyRLS(t, f.pool, f.schema, f.commentedNotes(`'Everyone signed in reads notes'`))
	require.NoError(t, err)
	before := f.policyOIDs(t)

	plan := f.preview(t, f.live())
	assert.Equal(t, []string{
		`COMMENT ON POLICY "Read notes" ON ` + f.target() + ` IS NULL`,
	}, plan.Statements)

	_, err = applyRLS(t, f.pool, f.schema, f.live())
	require.NoError(t, err)
	assert.Equal(t, before, f.policyOIDs(t))
	assert.Nil(t, f.readNotesComment(t))
}

// The comment is rendered as an escaped string literal, so a quote and a
// backslash reach the catalog as the file wrote them.
func TestExecuteRowSecurityCommentWithAQuoteRoundTrips(t *testing.T) {
	f := supabaseNotesFixture(t)
	_, err := applyRLS(t, f.pool, f.schema, f.commentedNotes(`'Everyone signed in reads notes'`))
	require.NoError(t, err)
	edited := f.commentedNotes(`E'Owner''s notes; see C:\\notes'`)

	plan := f.preview(t, edited)
	assert.Equal(t, []string{
		`COMMENT ON POLICY "Read notes" ON ` + f.target() + ` IS E'Owner''s notes; see C:\\notes'`,
	}, plan.Statements)

	_, err = applyRLS(t, f.pool, f.schema, edited)
	require.NoError(t, err)
	comment := f.readNotesComment(t)
	require.NotNil(t, comment)
	assert.Equal(t, `Owner's notes; see C:\notes`, *comment)
	assert.Empty(t, f.preview(t, edited).Statements)
}

// A policy whose predicate changes is dropped and created again, and the
// create carries the new comment, even when the comment changes too.
func TestExecuteRowSecurityCommentAndUsingEditReplacesThePolicy(t *testing.T) {
	f := supabaseNotesFixture(t)
	_, err := applyRLS(t, f.pool, f.schema, f.commentedNotes(`'Everyone signed in reads notes'`))
	require.NoError(t, err)
	before := f.policyOIDs(t)
	edited := fmt.Sprintf(`CREATE TABLE notes (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE notes ENABLE ROW LEVEL SECURITY;
 CREATE POLICY "Read notes" ON notes
     FOR SELECT
     TO %[2]s
     USING (owner_id = 7);
 COMMENT ON POLICY "Read notes" ON notes IS 'Signed-in users read their own notes';
 CREATE POLICY "Insert own notes" ON notes
     FOR INSERT
     TO %[2]s
     WITH CHECK (owner_id = 7);
 CREATE POLICY "Update own notes" ON notes
     FOR UPDATE
     TO %[2]s
     USING (owner_id = 7);
 CREATE POLICY "No anon" ON notes
     AS RESTRICTIVE
     FOR ALL
     TO %[1]s
     USING (false);`, quoted(f.anon), quoted(f.authenticated))

	plan := f.preview(t, edited)
	assert.Equal(t, []string{
		`DROP POLICY "Read notes" ON ` + f.target(),
		`CREATE POLICY "Read notes" ON ` + f.target() + `
    AS PERMISSIVE FOR SELECT TO ` + quoted(f.authenticated) + `
    USING ((owner_id = 7))`,
		`COMMENT ON POLICY "Read notes" ON ` + f.target() + ` IS E'Signed-in users read their own notes'`,
	}, plan.Statements)

	_, err = applyRLS(t, f.pool, f.schema, edited)
	require.NoError(t, err)
	assert.NotEqual(t, before["Read notes"], f.policyOIDs(t)["Read notes"])
	comment := f.readNotesComment(t)
	require.NotNil(t, comment)
	assert.Equal(t, "Signed-in users read their own notes", *comment)
}

// The reviewed plan leaves the comment on "Read notes" alone. Once another
// session changes that comment, the plan under the lock comments on the
// policy too, so the run refuses the review instead of running SQL nobody
// read.
func TestReviewedRowSecurityRefusesAfterAConcurrentCommentEdit(t *testing.T) {
	f := supabaseNotesFixture(t)
	file := f.commentedNotes(`'Everyone signed in reads notes'`)
	_, err := applyRLS(t, f.pool, f.schema, file)
	require.NoError(t, err)
	forced := file + `
 ALTER TABLE notes FORCE ROW LEVEL SECURITY;`
	plan := f.preview(t, forced)
	_, err = f.pool.Exec(t.Context(), `COMMENT ON POLICY "Read notes" ON `+f.target()+`
     IS 'Edited by another session'`)
	require.NoError(t, err)
	before, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)

	desired, err := statement.ParseDesiredWithRowSecurity(forced)
	require.NoError(t, err)
	report, err := executor.ExecuteReviewedRowSecurity(t.Context(), f.pool, f.schema, desired, plan.Statements, supabaseNotesBudget)
	require.ErrorIs(t, err, executor.ErrRowSecurityPlanChanged)
	assert.Equal(t, executor.RowSecurityReport{}, report)
	after, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)
	assert.Equal(t, before, after, "nothing changes when the review is refused")
}
