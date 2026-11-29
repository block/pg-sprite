package diffplan_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// foreignSchemaPool returns a pool, a fresh target schema, and a second
// schema standing for one no plan manages, such as a hosting platform's
// auth schema, holding a users table the target's tables reference.
func foreignSchemaPool(t *testing.T) (*pgxpool.Pool, string, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	auth := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.users (
			id uuid PRIMARY KEY,
			email text NOT NULL
		)`, auth))
	require.NoError(t, err)
	return pool, schema, auth
}

// profilesFile is a desired profiles table whose id references the users
// table in the auth schema.
func profilesFile(auth string) string {
	return fmt.Sprintf(`
CREATE TABLE profiles (
    id uuid PRIMARY KEY REFERENCES %s.users (id) ON DELETE CASCADE,
    username text
);`, auth)
}

// planProfiles plans the desired file against the schema, letting foreign
// keys reach the listed schemas.
func planProfiles(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, desired string, foreign []string) (plan.Report, error) {
	t.Helper()
	return diffplan.Plan(ctx, pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, desired), ForeignKeySchemas: foreign})
}

// A new table whose foreign key references a table in a schema the request
// lets the plan reach is created with the reference as the file wrote it.
// Without that schema in the request, the same file is refused before
// anything is planned, and so is a file that qualifies a reference with the
// target schema itself.
func TestPlanNewTableWithForeignKeyIntoAnotherSchema(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)

	report, err := planProfiles(t, t.Context(), pool, schema, profilesFile(auth), []string{auth})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	assert.Contains(t, report.Statements[0].SQL, fmt.Sprintf("REFERENCES %s.users (id) ON DELETE CASCADE", auth))

	_, err = planProfiles(t, t.Context(), pool, schema, profilesFile(auth), nil)
	require.ErrorIs(t, err, schemadiff.ErrForeignKeySchemaNotAllowed)
	assert.ErrorContains(t, err, fmt.Sprintf("schema %q is not one this plan may reach (list it in ForeignKeySchemas, or pass --foreign-key-schema)", auth))

	_, err = planProfiles(t, t.Context(), pool, schema, fmt.Sprintf(`
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    owner uuid REFERENCES %s.profiles (id)
);`, schema), []string{auth, schema})
	require.ErrorIs(t, err, schemadiff.ErrForeignKeySchemaNotAllowed)
	assert.ErrorContains(t, err, "leave it unqualified")
}

// A schema the target is read with on its path, public behind any other
// target, is refused even when the request lists it: the live definition
// prints a reference there unqualified, as if the table were the target's.
func TestPlanForeignKeyIntoASchemaOnTheReadPathIsRefused(t *testing.T) {
	pool, schema, _ := foreignSchemaPool(t)
	_, err := planProfiles(t, t.Context(), pool, schema, `
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    owner uuid REFERENCES public.users (id)
);`, []string{"public"})
	require.ErrorIs(t, err, schemadiff.ErrForeignKeySchemaNotAllowed)
	assert.ErrorContains(t, err, `schema "public" is on the path the table is read under`)
}

// A live table whose foreign key into the other schema the file declares
// plans nothing: the scratch build binds the reference to a stand-in in a
// schema of its own and prints it under the referenced schema's name, as
// the live definition does.
func TestPlanForeignKeyIntoAnotherSchemaMatchingLivePlansNothing(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.profiles (
			id uuid PRIMARY KEY REFERENCES %s.users (id) ON DELETE CASCADE,
			username text
		)`, schema, auth))
	require.NoError(t, err)

	report, err := planProfiles(t, t.Context(), pool, schema, profilesFile(auth), []string{auth})
	require.NoError(t, err)
	assert.Empty(t, report.Statements)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
}

// A foreign key into the other schema that the file adds to a live table
// runs as ADD CONSTRAINT ... NOT VALID naming the referenced schema, then
// VALIDATE CONSTRAINT, and its REFERENCES privilege is checked on the table
// in that schema.
func TestPlanAddForeignKeyIntoAnotherSchemaRunsAsNotValidThenValidate(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.profiles (
			id uuid PRIMARY KEY,
			username text
		)`, schema))
	require.NoError(t, err)

	report, err := planProfiles(t, t.Context(), pool, schema, profilesFile(auth), []string{auth})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, schemadiff.ChangeAddForeignKey, st.Kind)
	assert.Equal(t, router.DispositionExecute, st.Disposition)
	require.Len(t, st.ExecSQL, 2)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %[1]s.profiles ADD CONSTRAINT profiles_id_fkey FOREIGN KEY (id) REFERENCES %[2]s.users (id) ON DELETE CASCADE NOT VALID", schema, auth), st.ExecSQL[0])
	assert.Equal(t, fmt.Sprintf(`ALTER TABLE "%s"."profiles" VALIDATE CONSTRAINT "profiles_id_fkey"`, schema), st.ExecSQL[1])
}

// A live foreign key into a schema the request lets the plan reach is one a
// file can declare, so a file that leaves it out plans its drop as a
// destructive change that runs once acknowledged, not as a refusal.
func TestPlanDropOfAForeignKeyIntoAReachableSchemaRuns(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.profiles (
			id uuid PRIMARY KEY REFERENCES %s.users (id) ON DELETE CASCADE,
			username text
		)`, schema, auth))
	require.NoError(t, err)

	report, err := planProfiles(t, t.Context(), pool, schema, `
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    username text
);`, []string{auth})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, schemadiff.ChangeDropForeignKey, st.Kind)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.profiles DROP CONSTRAINT profiles_id_fkey", schema), st.SQL)
	assert.True(t, st.Destructive)
	assert.Equal(t, router.DispositionExecute, st.Disposition)
	require.NotNil(t, st.Drops)
	assert.Equal(t, fmt.Sprintf("FOREIGN KEY (id) REFERENCES %s.users(id) ON DELETE CASCADE", auth), st.Drops.Definition)
}

// Planning a foreign key into the other schema never locks the live
// referenced table: a session writing to it holds ROW EXCLUSIVE, which the
// SHARE ROW EXCLUSIVE a foreign key takes on its referenced table would
// wait behind, and the plan completes all the same.
func TestPlanForeignKeyIntoAnotherSchemaNeverLocksTheReferencedTable(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	writer, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writer.Rollback(context.WithoutCancel(t.Context()))) })
	_, err = writer.Exec(t.Context(), fmt.Sprintf("INSERT INTO %s.users (id, email) VALUES (gen_random_uuid(), 'a@example.com')", auth))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	report, err := planProfiles(t, ctx, pool, schema, profilesFile(auth), []string{auth})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
}

// The stand-in copies the referenced table's live columns and keys, so a
// file whose key references a column the live table holds without a unique
// constraint, or a column it lacks, is refused at plan time with the
// server's own cause, not when the run validates the key.
func TestPlanForeignKeyIntoAnotherSchemaChecksTheLiveKey(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)

	_, err := planProfiles(t, t.Context(), pool, schema, fmt.Sprintf(`
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    email text REFERENCES %s.users (email)
);`, auth), []string{auth})
	require.ErrorIs(t, err, schemadiff.ErrDesiredStatementRejected)
	assert.ErrorContains(t, err, "no unique constraint matching given keys")

	_, err = planProfiles(t, t.Context(), pool, schema, fmt.Sprintf(`
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    handle text REFERENCES %s.users (handle)
);`, auth), []string{auth})
	require.ErrorIs(t, err, schemadiff.ErrDesiredStatementRejected)
	assert.ErrorContains(t, err, `"handle"`)

	_, err = planProfiles(t, t.Context(), pool, schema, fmt.Sprintf(`
CREATE TABLE profiles (
    id uuid PRIMARY KEY REFERENCES %s.accounts (id)
);`, auth), []string{auth})
	require.ErrorIs(t, err, schemadiff.ErrReferencedTableNotFound)
}

// A live table with a foreign key into the other schema renders, with the
// option naming that schema, as a file whose reference is qualified, and
// that file plans nothing against the table it came from. Without the
// option, rendering refuses the key as before.
func TestRenderForeignKeyIntoAnotherSchemaRoundTrips(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.profiles (
			id uuid PRIMARY KEY REFERENCES %s.users (id) ON DELETE CASCADE,
			username text
		)`, schema, auth))
	require.NoError(t, err)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "profiles")
	require.NoError(t, err)

	_, err = schemadiff.RenderWith(live, schemadiff.RenderOptions{ForeignKeys: true})
	require.Error(t, err)
	assert.ErrorContains(t, err, "references a table in another schema")

	file, err := schemadiff.RenderWith(live, schemadiff.RenderOptions{ForeignKeys: true, ForeignKeySchemas: []string{auth}})
	require.NoError(t, err)
	assert.Contains(t, file, fmt.Sprintf("REFERENCES %s.users(id) ON DELETE CASCADE", auth))

	report, err := planProfiles(t, t.Context(), pool, schema, file, []string{auth})
	require.NoError(t, err)
	assert.Empty(t, report.Statements)
}

// requireUndeclarableDrop asserts the report's only statement is the drop of
// a live foreign key the file cannot declare, shown for review and refused.
func requireUndeclarableDrop(t *testing.T, report plan.Report, schema, constraint string) {
	t.Helper()
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, schemadiff.ChangeDropForeignKey, st.Kind)
	assert.Equal(t, fmt.Sprintf("ALTER TABLE %s.profiles DROP CONSTRAINT %s", schema, constraint), st.SQL)
	assert.Equal(t, router.DispositionRefuse, st.Disposition)
	assert.Equal(t, verdict.ReasonDeclarativeForeignKey, st.Reason)
	assert.Equal(t, verdict.CauseUndeclarableForeignKey, st.RefusalCause)
	assert.Empty(t, st.ExecSQL)
	assert.Equal(t, router.DispositionRefuse, report.Disposition)
}

// A live key into public, which the target is read with on its path, cannot
// be declared even when the request lists public, since the file may not
// reference a schema on the read path. A file that leaves the key out plans
// its drop, and the drop is refused rather than run, so listing public never
// turns a key its author had no way to keep into a destructive drop.
func TestPlanDropOfALiveForeignKeyIntoTheReadPathIsRefusedWhenListed(t *testing.T) {
	pool, schema, _ := foreignSchemaPool(t)
	users := "users_" + schema
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE public.%[2]s (id uuid PRIMARY KEY);
		CREATE TABLE %[1]s.profiles (
			id uuid PRIMARY KEY CONSTRAINT profiles_id_fkey REFERENCES public.%[2]s (id),
			username text
		)`, schema, users))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("DROP TABLE IF EXISTS %s.profiles, public.%s", schema, users))
	})

	report, err := planProfiles(t, t.Context(), pool, schema, `
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    username text
);`, []string{"public"})
	require.NoError(t, err)
	requireUndeclarableDrop(t, report, schema, "profiles_id_fkey")
}

// A live key into the auth schema cannot be declared when the request lists
// only another schema, so a file that leaves it out plans its drop and the
// drop is refused.
func TestPlanDropOfALiveForeignKeyIntoAnUnlistedSchemaIsRefused(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	other := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.profiles (
			id uuid PRIMARY KEY CONSTRAINT profiles_id_fkey REFERENCES %s.users (id),
			username text
		)`, schema, auth))
	require.NoError(t, err)

	report, err := planProfiles(t, t.Context(), pool, schema, `
CREATE TABLE profiles (
    id uuid PRIMARY KEY,
    username text
);`, []string{other})
	require.NoError(t, err)
	requireUndeclarableDrop(t, report, schema, "profiles_id_fkey")
}

// A table can reference a users table in its own schema and the users table
// in the auth schema at once. The two references bind to separate copies, so
// a file that declares both against a live table that has both plans
// nothing, and adding the auth key beside a live key into the target's own
// users table adds only that key, naming the auth schema.
func TestPlanForeignKeysIntoTheTargetAndAnotherSchemaAtOnce(t *testing.T) {
	pool, schema, auth := foreignSchemaPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (id uuid PRIMARY KEY);
		CREATE TABLE %[1]s.profiles (
			id uuid PRIMARY KEY CONSTRAINT profiles_id_fkey REFERENCES %[1]s.users (id),
			account uuid
		)`, schema))
	require.NoError(t, err)
	both := fmt.Sprintf(`
CREATE TABLE profiles (
    id uuid PRIMARY KEY CONSTRAINT profiles_id_fkey REFERENCES users (id),
    account uuid CONSTRAINT profiles_account_fkey REFERENCES %s.users (id)
);`, auth)

	report, err := planProfiles(t, t.Context(), pool, schema, both, []string{auth})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	add := fmt.Sprintf("ALTER TABLE %s.profiles ADD CONSTRAINT profiles_account_fkey FOREIGN KEY (account) REFERENCES %s.users (id)", schema, auth)
	assert.Equal(t, add, report.Statements[0].SQL)
	assert.Equal(t, []string{
		add + " NOT VALID",
		fmt.Sprintf(`ALTER TABLE "%s"."profiles" VALIDATE CONSTRAINT "profiles_account_fkey"`, schema),
	}, report.Statements[0].ExecSQL)
	assert.Equal(t, router.DispositionExecute, report.Disposition)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"ALTER TABLE %s.profiles ADD CONSTRAINT profiles_account_fkey FOREIGN KEY (account) REFERENCES %s.users (id)", schema, auth))
	require.NoError(t, err)
	report, err = planProfiles(t, t.Context(), pool, schema, both, []string{auth})
	require.NoError(t, err)
	assert.Empty(t, report.Statements)
}
