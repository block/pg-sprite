package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// extensionDatabase returns a pool on a throwaway database of its own and
// that database's URL. An extension is installed per database, not per
// schema, so each test gets a database no other test installs into.
func extensionDatabase(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dbURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: dbURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, dbURL
}

// parseExtension parses a desired extension file.
func parseExtension(t *testing.T, sql string) statement.DesiredExtension {
	t.Helper()
	file, err := statement.ParseDesiredFile(sql)
	require.NoError(t, err)
	desired, ok := file.Extension()
	require.True(t, ok, "the file declares an extension")
	return desired
}

// installedExtension reads the schema and version of an installed
// extension; found is false when it is not installed.
func installedExtension(t *testing.T, pool *pgxpool.Pool, name string) (schema, version string, found bool) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
		SELECT n.nspname, e.extversion
		FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = $1`, name).Scan(&schema, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false
	}
	require.NoError(t, err, "read extension %s", name)
	return schema, version, true
}

// The file Buzz declares pgcrypto with, IF NOT EXISTS included, against a
// database without pgcrypto: the plan is one native CREATE EXTENSION that
// names the target schema, without IF NOT EXISTS, since it is derived only
// for a database that lacks the extension. The run installs pgcrypto there,
// and a second run finds nothing to do.
func TestRunDesiredExtensionInstallsAMissingExtension(t *testing.T) {
	pool, _ := extensionDatabase(t)
	schema := testutil.NewSchema(t, pool)
	desired := parseExtension(t, "CREATE EXTENSION IF NOT EXISTS pgcrypto;")

	report, err := diffplan.PlanExtension(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assert.Equal(t, "pgcrypto", report.Extension)
	assert.Equal(t, schema, report.Schema)
	assert.Empty(t, report.Table)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, fmt.Sprintf("CREATE EXTENSION pgcrypto SCHEMA %s", schema), st.SQL)
	assert.Equal(t, schemadiff.ChangeCreateExtension, st.Kind)
	assert.Equal(t, planner.RouteNative, st.Route)
	assert.Equal(t, router.BackendNative, st.Backend)
	assert.False(t, st.Destructive)

	res, err := migrate.RunDesiredExtension(t.Context(), pool,
		migrate.ExtensionRequest{Schema: schema, Desired: desired, ExpectedFingerprint: report.Fingerprint}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	require.Len(t, res.Verdicts, 1)
	assert.Contains(t, res.Verdicts[0].Detail, fmt.Sprintf("installed extension \"pgcrypto\" in schema %q", schema))
	installedIn, _, found := installedExtension(t, pool, "pgcrypto")
	require.True(t, found)
	assert.Equal(t, schema, installedIn)

	again, err := migrate.RunDesiredExtension(t.Context(), pool,
		migrate.ExtensionRequest{Schema: schema, Desired: desired}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
	assert.Empty(t, again.Plan.Statements)
	assert.Empty(t, again.Verdicts, "a converged run executes nothing")
	assert.Contains(t, again.Detail, "already converged")
}

// An installed extension satisfies a file that names neither a schema nor a
// version, wherever it lives: the plan is empty and the run executes
// nothing, IF NOT EXISTS or not.
func TestRunDesiredExtensionPlansNothingForAnInstalledExtension(t *testing.T) {
	pool, _ := extensionDatabase(t)
	installedSchema := testutil.NewSchema(t, pool)
	targetSchema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE EXTENSION pgcrypto SCHEMA %s", installedSchema))
	require.NoError(t, err)

	for _, file := range []string{
		"CREATE EXTENSION pgcrypto;",
		"CREATE EXTENSION IF NOT EXISTS pgcrypto;",
	} {
		desired := parseExtension(t, file)
		report, err := diffplan.PlanExtension(t.Context(), pool, targetSchema, desired)
		require.NoError(t, err, file)
		assert.Empty(t, report.Statements, file)

		res, err := migrate.RunDesiredExtension(t.Context(), pool,
			migrate.ExtensionRequest{Schema: targetSchema, Desired: desired}, runOptions())
		require.NoError(t, err, file)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, file)
		assert.Empty(t, res.Verdicts, file)
	}
	installedIn, _, _ := installedExtension(t, pool, "pgcrypto")
	assert.Equal(t, installedSchema, installedIn, "the extension was not moved")
}

// An installed extension at another version, or in another schema, than
// the file declares is refused as a capability boundary before anything
// runs: a plan never runs ALTER EXTENSION ... UPDATE or SET SCHEMA, so the
// extension stays as it was.
func TestRunDesiredExtensionRefusesAChangedExtension(t *testing.T) {
	pool, _ := extensionDatabase(t)
	installedSchema := testutil.NewSchema(t, pool)
	otherSchema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE EXTENSION pgcrypto SCHEMA %s", installedSchema))
	require.NoError(t, err)
	_, liveVersion, found := installedExtension(t, pool, "pgcrypto")
	require.True(t, found)
	require.NotEqual(t, "1.0", liveVersion, "the fixture installs pgcrypto's default version, which is newer than 1.0")

	tests := []struct {
		name   string
		file   string
		detail string
	}{
		{"another version", "CREATE EXTENSION pgcrypto VERSION '1.0';",
			fmt.Sprintf("version %s (file: 1.0)", liveVersion)},
		{"another schema", fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS pgcrypto SCHEMA %s;", otherSchema),
			fmt.Sprintf("schema %s (file: %s)", installedSchema, otherSchema)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := parseExtension(t, tt.file)
			_, err := diffplan.PlanExtension(t.Context(), pool, installedSchema, desired)
			var refusal *schemadiff.UnsupportedChangeError
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, schemadiff.CauseExtensionChanged, refusal.Cause)

			res, err := migrate.RunDesiredExtension(t.Context(), pool,
				migrate.ExtensionRequest{Schema: installedSchema, Desired: desired}, runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
			assert.Equal(t, verdict.ClassCapabilityBoundary, res.Class)
			assert.Contains(t, res.Detail, tt.detail)
			assert.Contains(t, res.Detail, "nothing was planned or executed")
			assert.Empty(t, res.Verdicts)
			schema, version, _ := installedExtension(t, pool, "pgcrypto")
			assert.Equal(t, installedSchema, schema)
			assert.Equal(t, liveVersion, version)
		})
	}
}

// An extension the server does not offer, or does not offer at the
// declared version, is refused as environmental before anything runs: its
// files must be installed on the server first.
func TestRunDesiredExtensionRefusesAnUnavailableExtension(t *testing.T) {
	pool, _ := extensionDatabase(t)
	schema := testutil.NewSchema(t, pool)
	tests := []struct {
		name      string
		file      string
		extension string
		detail    string
	}{
		{"not offered at all", "CREATE EXTENSION pg_sprite_no_such_extension;", "pg_sprite_no_such_extension",
			`the server offers no extension "pg_sprite_no_such_extension"`},
		{"not offered at the declared version", "CREATE EXTENSION pgcrypto VERSION '99.0';", "pgcrypto",
			`the server offers extension "pgcrypto" but not at version 99.0`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := parseExtension(t, tt.file)
			res, err := migrate.RunDesiredExtension(t.Context(), pool,
				migrate.ExtensionRequest{Schema: schema, Desired: desired}, runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
			assert.Equal(t, verdict.ClassEnvironmental, res.Class)
			assert.Contains(t, res.Detail, tt.detail)
			assert.Empty(t, res.Verdicts)
			_, _, found := installedExtension(t, pool, tt.extension)
			assert.False(t, found, "nothing was installed")
		})
	}
}

// earthdistance requires cube. A file that declares earthdistance in a
// database without cube is refused by design before anything runs, naming
// cube, rather than installing an extension no file declares.
func TestRunDesiredExtensionRefusesAMissingRequiredExtension(t *testing.T) {
	pool, _ := extensionDatabase(t)
	schema := testutil.NewSchema(t, pool)

	res, err := migrate.RunDesiredExtension(t.Context(), pool,
		migrate.ExtensionRequest{Schema: schema, Desired: parseExtension(t, "CREATE EXTENSION earthdistance;")}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ClassByDesign, res.Class)
	assert.Contains(t, res.Detail, "requires cube")
	_, _, found := installedExtension(t, pool, "earthdistance")
	assert.False(t, found)
	_, _, found = installedExtension(t, pool, "cube")
	assert.False(t, found)
}

// pgcrypto is a trusted extension, which a role may install with CREATE on
// the database. Without it the server refuses the CREATE EXTENSION, which
// rolls back, and the run reports an insufficient-privileges refusal with
// nothing installed. Once the grant is in place the same file installs the
// extension, owned by the role that ran it. Supabase installs the extensions
// it allows for any role, as its own superuser, so there the server refuses
// no role and the test has nothing to show.
func TestRunDesiredExtensionRefusesARoleTheServerRefuses(t *testing.T) {
	pool, dbURL := extensionDatabase(t)
	if installsExtensionsForAnyRole(t, pool) {
		t.Skip("the server installs allowed extensions for any role, so it refuses none")
	}
	schema := testutil.NewSchema(t, pool)
	const password = "extension-password"
	role := testutil.NewRole(t, pool, "LOGIN PASSWORD '"+password+"'")
	t.Cleanup(func() {
		// The role owns the extension it installs; drop it before the role.
		if _, err := pool.Exec(context.WithoutCancel(t.Context()), "DROP EXTENSION IF EXISTS pgcrypto"); err != nil {
			t.Logf("drop extension pgcrypto: %v", err)
		}
	})
	u, err := url.Parse(dbURL)
	require.NoError(t, err)
	u.User = url.UserPassword(role, password)
	engine, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
	require.NoError(t, err)
	t.Cleanup(engine.Close)
	desired := parseExtension(t, "CREATE EXTENSION IF NOT EXISTS pgcrypto;")

	res, err := migrate.RunDesiredExtension(t.Context(), engine,
		migrate.ExtensionRequest{Schema: schema, Desired: desired}, runOptions())
	require.NoError(t, err, "a refused grant is a refusal, not an error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, res.Detail)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, res.Reason)
	require.Len(t, res.Verdicts, 1)
	assert.Contains(t, res.Verdicts[0].Detail, "nothing was executed")
	_, _, found := installedExtension(t, pool, "pgcrypto")
	assert.False(t, found, "nothing was installed")

	database := u.Path[1:]
	_, err = pool.Exec(t.Context(), fmt.Sprintf("GRANT CREATE ON DATABASE %s TO %s",
		pgx.Identifier{database}.Sanitize(), pgx.Identifier{role}.Sanitize()))
	require.NoError(t, err)
	t.Cleanup(func() {
		// The grant is a dependency on the role too; revoke it before the
		// role is dropped.
		_, err := pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("REVOKE CREATE ON DATABASE %s FROM %s",
			pgx.Identifier{database}.Sanitize(), pgx.Identifier{role}.Sanitize()))
		if err != nil {
			t.Logf("revoke create on database from %s: %v", role, err)
		}
	})
	res, err = migrate.RunDesiredExtension(t.Context(), engine,
		migrate.ExtensionRequest{Schema: schema, Desired: desired}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	var owner string
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT pg_get_userbyid(extowner) FROM pg_extension WHERE extname = 'pgcrypto'").Scan(&owner))
	assert.Equal(t, role, owner)
}

// The imperative door takes a plain CREATE EXTENSION and refuses a second
// one for an installed extension as a collision, leaving it as it was.
// IF NOT EXISTS stays catalog work there: it would report success over an
// extension of any schema and version.
func TestRunCreatesAnExtension(t *testing.T) {
	pool, _ := extensionDatabase(t)
	schema := testutil.NewSchema(t, pool)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("CREATE EXTENSION pgcrypto SCHEMA %s", schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	installedIn, _, found := installedExtension(t, pool, "pgcrypto")
	require.True(t, found)
	assert.Equal(t, schema, installedIn)

	v, err = migrate.Run(t.Context(), pool, parseOne(t, "CREATE EXTENSION pgcrypto"), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCreateCollision, v.Reason)
	assert.Contains(t, v.Detail, "nothing was executed")

	v, err = migrate.Run(t.Context(), pool, parseOne(t, "CREATE EXTENSION IF NOT EXISTS citext"), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.OwnerDirectOperator, v.Owner)
}

// installsExtensionsForAnyRole reports whether the server is Supabase, whose
// supabase_admin role installs the extensions Supabase allows on behalf of
// any role and owns them.
func installsExtensionsForAnyRole(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	var found bool
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'supabase_admin')").Scan(&found))
	return found
}
