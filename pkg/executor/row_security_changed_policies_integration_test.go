package executor_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// supabaseNotes is a notes table shaped the way Supabase projects write
// row security: permissive policies for signed-in users and a restrictive
// policy that denies anonymous callers every row.
type supabaseNotes struct {
	pool   *pgxpool.Pool
	schema string
	// anon and authenticated stand in for Supabase's roles of those names.
	// Roles are cluster-wide, so each test gets its own pair.
	anon, authenticated string
}

// supabaseNotesFixture creates the notes table in a database of the test's
// own (see rlsFixture) and applies the file supabaseNotesLive returns.
func supabaseNotesFixture(t *testing.T) supabaseNotes {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := supabaseNotes{pool: pool, schema: testutil.NewSchema(t, pool)}
	f.anon, f.authenticated = f.schema+"_anon", f.schema+"_authenticated"
	for _, role := range []string{f.anon, f.authenticated} {
		quoted := pgx.Identifier{role}.Sanitize()
		_, err := pool.Exec(t.Context(), "CREATE ROLE "+quoted)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+quoted+"; DROP ROLE "+quoted)
			require.NoError(t, err)
		})
	}
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.notes (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );`, f.schema))
	require.NoError(t, err)
	_, err = applyRLS(t, pool, f.schema, f.live())
	require.NoError(t, err)
	return f
}

// live is the file the fixture applies: three permissive policies for
// authenticated and a restrictive one that leaves anon no rows.
func (f supabaseNotes) live() string {
	return fmt.Sprintf(`CREATE TABLE notes (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE notes ENABLE ROW LEVEL SECURITY;
 CREATE POLICY "Read notes" ON notes
     FOR SELECT
     TO %[2]s
     USING (true);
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
     USING (false);`, pgx.Identifier{f.anon}.Sanitize(), pgx.Identifier{f.authenticated}.Sanitize())
}

// openToAnon is live with "No anon" removed and anon added to "Read notes":
// one policy changed, one removed, two left as they are.
func (f supabaseNotes) openToAnon() string {
	return fmt.Sprintf(`CREATE TABLE notes (
     id bigint PRIMARY KEY,
     owner_id bigint NOT NULL
 );
 ALTER TABLE notes ENABLE ROW LEVEL SECURITY;
 CREATE POLICY "Read notes" ON notes
     FOR SELECT
     TO %[2]s, %[1]s
     USING (true);
 CREATE POLICY "Insert own notes" ON notes
     FOR INSERT
     TO %[2]s
     WITH CHECK (owner_id = 7);
 CREATE POLICY "Update own notes" ON notes
     FOR UPDATE
     TO %[2]s
     USING (owner_id = 7);`, pgx.Identifier{f.anon}.Sanitize(), pgx.Identifier{f.authenticated}.Sanitize())
}

func (f supabaseNotes) target() string {
	return pgx.Identifier{f.schema, "notes"}.Sanitize()
}

func (f supabaseNotes) preview(t *testing.T, sql string) executor.RowSecurityPlan {
	t.Helper()
	desired, err := statement.ParseDesiredWithRowSecurity(sql)
	require.NoError(t, err)
	plan, err := executor.PreviewRowSecurity(t.Context(), f.pool, f.schema, desired, supabaseNotesBudget)
	require.NoError(t, err)
	return plan
}

// policyOIDs returns each of the notes table's policies by name with its
// pg_policy OID, which a drop and create changes and nothing else does.
func (f supabaseNotes) policyOIDs(t *testing.T) map[string]uint32 {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT polname::text, oid::bigint
 FROM pg_policy
 WHERE polrelid = $1::regclass`, f.target())
	require.NoError(t, err)
	oids := make(map[string]uint32)
	for rows.Next() {
		var name string
		var oid int64
		require.NoError(t, rows.Scan(&name, &oid))
		oids[name] = uint32(oid)
	}
	require.NoError(t, rows.Err())
	return oids
}

var supabaseNotesBudget = executor.Budget{LockTimeout: time.Second, StatementTimeout: 5 * time.Second}

// Removing the restrictive policy and adding anon to the SELECT policy
// drops and creates only those two: a reviewer reads one removal and one
// change, and the two policies the file keeps as they are stay the same
// catalog rows. The whole change still commits in one transaction.
func TestExecuteRowSecurityReplacesOnlyChangedPolicies(t *testing.T) {
	f := supabaseNotesFixture(t)
	before := f.policyOIDs(t)
	require.Len(t, before, 4)

	plan := f.preview(t, f.openToAnon())
	assert.Equal(t, []string{
		`DROP POLICY "No anon" ON ` + f.target(),
		`DROP POLICY "Read notes" ON ` + f.target(),
		`CREATE POLICY "Read notes" ON ` + f.target() + `
    AS PERMISSIVE FOR SELECT TO ` + pgx.Identifier{f.anon}.Sanitize() + `, ` + pgx.Identifier{f.authenticated}.Sanitize() + `
    USING (true)`,
	}, plan.Statements)

	report, err := applyRLS(t, f.pool, f.schema, f.openToAnon())
	require.NoError(t, err)
	assert.Equal(t, plan.Statements, report.Statements)
	after := f.policyOIDs(t)
	require.Len(t, after, 3)
	assert.Equal(t, before["Insert own notes"], after["Insert own notes"])
	assert.Equal(t, before["Update own notes"], after["Update own notes"])
	assert.NotEqual(t, before["Read notes"], after["Read notes"])
	actual, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)
	assert.Equal(t, []string{f.anon, f.authenticated}, actual.RowSecurity.Policies[1].Roles)

	assert.Empty(t, f.preview(t, f.openToAnon()).Statements, "a fresh plan after the change is empty")
}

// A file that matches the table plans no statement at all.
func TestPreviewRowSecurityUnchangedFilePlansNothing(t *testing.T) {
	f := supabaseNotesFixture(t)
	assert.Empty(t, f.preview(t, f.live()).Statements)
}

// Forcing row security changes a table setting and no policy, so the plan
// is that one statement and every policy keeps its catalog row.
func TestExecuteRowSecurityForceOnlyPlansTheSetting(t *testing.T) {
	f := supabaseNotesFixture(t)
	before := f.policyOIDs(t)
	forced := f.live() + `
 ALTER TABLE notes FORCE ROW LEVEL SECURITY;`

	plan := f.preview(t, forced)
	assert.Equal(t, []string{`ALTER TABLE ` + f.target() + ` FORCE ROW LEVEL SECURITY`}, plan.Statements)

	report, err := applyRLS(t, f.pool, f.schema, forced)
	require.NoError(t, err)
	assert.Equal(t, plan.Statements, report.Statements)
	assert.Equal(t, before, f.policyOIDs(t))
	assert.Empty(t, f.preview(t, forced).Statements)
}

// A comment added to "Read notes" and nothing else plans the bare COMMENT ON
// POLICY: the policy keeps its catalog row, and the convergence check
// accepts the result. Taking the comment out again plans IS NULL.
func TestExecuteRowSecurityCommentOnlyKeepsThePolicy(t *testing.T) {
	f := supabaseNotesFixture(t)
	before := f.policyOIDs(t)
	commented := f.live() + `
 COMMENT ON POLICY "Read notes" ON notes IS 'signed-in users read every note';`

	plan := f.preview(t, commented)
	assert.Equal(t, []string{`COMMENT ON POLICY "Read notes" ON ` + f.target() + ` IS E'signed-in users read every note'`}, plan.Statements)
	report, err := applyRLS(t, f.pool, f.schema, commented)
	require.NoError(t, err)
	assert.Equal(t, plan.Statements, report.Statements)
	assert.Equal(t, before, f.policyOIDs(t))
	actual, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)
	require.NotNil(t, actual.RowSecurity.Policies[2].Comment)
	assert.Equal(t, "signed-in users read every note", *actual.RowSecurity.Policies[2].Comment)

	uncommented := f.preview(t, f.live())
	assert.Equal(t, []string{`COMMENT ON POLICY "Read notes" ON ` + f.target() + ` IS NULL`}, uncommented.Statements)
	_, err = applyRLS(t, f.pool, f.schema, f.live())
	require.NoError(t, err)
	assert.Equal(t, before, f.policyOIDs(t))
	assert.Empty(t, f.preview(t, f.live()).Statements)
}

// The reviewed plan leaves "Update own notes" alone. Once another session
// edits that policy, the plan under the lock replaces it too, so the run
// refuses the review instead of running SQL nobody read.
func TestReviewedRowSecurityRefusesAnEditToAPolicyThePlanKept(t *testing.T) {
	f := supabaseNotesFixture(t)
	plan := f.preview(t, f.openToAnon())
	_, err := f.pool.Exec(t.Context(), `ALTER POLICY "Update own notes" ON `+f.target()+`
     USING (owner_id = 8)`)
	require.NoError(t, err)
	before, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)

	desired, err := statement.ParseDesiredWithRowSecurity(f.openToAnon())
	require.NoError(t, err)
	report, err := executor.ExecuteReviewedRowSecurity(t.Context(), f.pool, f.schema, desired, plan.Statements, supabaseNotesBudget)
	require.ErrorIs(t, err, executor.ErrRowSecurityPlanChanged)
	assert.Equal(t, executor.RowSecurityReport{}, report)
	after, err := schemadiff.Introspect(t.Context(), f.pool, f.schema, "notes")
	require.NoError(t, err)
	assert.Equal(t, before, after, "no policy changes when the review is refused")
}
