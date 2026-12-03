package migrate_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

func parseDesired(t *testing.T, sql string) statement.DesiredSchema {
	t.Helper()
	ds, err := statement.ParseDesired(sql)
	require.NoError(t, err)
	return ds
}

// With CreateOwner set, the whole desired-state path — preflight, SET LOCAL
// ROLE per step, post-commit owner verification — runs as an engine role
// that is a NOINHERIT member of the owner: it can SET ROLE to the owner but
// holds none of the owner's privileges itself, which is the shape a gate
// keyed on inheritance would wrongly refuse. Every relation the run creates
// is owned by the owner, so the owner's default privileges reach the
// read-write role. The control half creates without an owner and proves the
// default is unchanged: the engine owns the table and the default privileges
// do not apply.
func TestRunDesiredCreatesAsOwnerAndAppliesDefaultPrivileges(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	const password = "create-owner-password"
	owner := testutil.NewRole(t, admin, "NOLOGIN")
	engineRole := testutil.NewRole(t, admin, "LOGIN NOINHERIT PASSWORD '"+password+"'")
	rw := testutil.NewRole(t, admin, "NOLOGIN")
	schema := testutil.NewSchema(t, admin)
	// ALTER DEFAULT PRIVILEGES FOR ROLE requires the privileges of that
	// role. The admin connection is not a superuser on every fixture
	// (Supabase's postgres role is not), so it takes membership first.
	// The grantee is spelled by name: the Supabase image crashes on
	// GRANT ... TO CURRENT_USER.
	var adminRole string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_user").Scan(&adminRole))
	_, err = admin.Exec(t.Context(), fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA %s TO %s;
GRANT %s TO %s;
GRANT %s TO %s;
ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA %s GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`,
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize(),
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{engineRole}.Sanitize(),
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{adminRole}.Sanitize(),
		pgx.Identifier{owner}.Sanitize(), pgx.Identifier{schema}.Sanitize(), pgx.Identifier{rw}.Sanitize()))
	require.NoError(t, err)
	t.Cleanup(func() {
		// Default privileges are a dependency that blocks DROP ROLE.
		_, err := admin.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(
			"ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA %s REVOKE ALL ON TABLES FROM %s",
			pgx.Identifier{owner}.Sanitize(), pgx.Identifier{schema}.Sanitize(), pgx.Identifier{rw}.Sanitize()))
		if err != nil {
			t.Logf("revoke default privileges for %s: %v", owner, err)
		}
	})
	// The plan builds the desired table in a scratch schema as the engine
	// role itself, so the engine role holds what every plan needs: USAGE on
	// the target schema and CREATE on the database.
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{engineRole}.Sanitize()))
	require.NoError(t, err)
	grantPlanPrivilege(t, admin, engineRole)
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	u.User = url.UserPassword(engineRole, password)
	engine, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
	require.NoError(t, err)
	t.Cleanup(engine.Close)

	desired := parseDesired(t, `CREATE TABLE t (
    id bigserial PRIMARY KEY,
    value text
);
CREATE INDEX t_value_idx ON t (value);`)
	// The checkpoint store exists, made by the admin, and the engine role
	// may not read it, as on a server other runs share: the create's check
	// for a stopped run then looks for the run's leftovers in the catalog,
	// on a schema the engine role holds no USAGE on of its own.
	store, err := checkpoint.NewStore(admin, checkpoint.Options{})
	require.NoError(t, err)
	require.NoError(t, store.Ensure(t.Context()))
	opts := runOptions()
	opts.CreateOwner = owner
	res, err := migrate.RunDesired(t.Context(), engine, migrate.DesiredRequest{Schema: schema, Desired: desired}, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	require.Len(t, res.Verdicts, 2)
	for _, relation := range []string{"t", "t_id_seq", "t_pkey", "t_value_idx"} {
		var actual string
		require.NoError(t, admin.QueryRow(t.Context(), `SELECT r.rolname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_roles r ON r.oid=c.relowner WHERE n.nspname=$1 AND c.relname=$2`, schema, relation).Scan(&actual))
		assert.Equal(t, owner, actual, relation)
	}
	var insert bool
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT has_table_privilege($1, quote_ident($2)||'.t', 'INSERT')`, rw, schema).Scan(&insert))
	assert.True(t, insert)

	controlSchema := testutil.NewSchema(t, admin)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s", pgx.Identifier{controlSchema}.Sanitize(), pgx.Identifier{engineRole}.Sanitize()))
	require.NoError(t, err)
	res, err = migrate.RunDesired(t.Context(), engine, migrate.DesiredRequest{Schema: controlSchema, Desired: desired}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	var controlOwner string
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT tableowner FROM pg_tables WHERE schemaname=$1 AND tablename='t'`, controlSchema).Scan(&controlOwner))
	assert.Equal(t, engineRole, controlOwner)
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT has_table_privilege($1, quote_ident($2)||'.t', 'INSERT')`, rw, controlSchema).Scan(&insert))
	assert.False(t, insert)
}

// RunDesired is the declarative execution loop: these tests drive the full
// plan-then-execute flow against a live database — convergence and its
// no-op re-run, the plan-time admission refusals, the fingerprint pin, and
// the committed-prefix shapes when execution stops partway.
func TestRunDesired(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	defer pool.Close()

	desiredSQL := `CREATE TABLE t (id int PRIMARY KEY, v text);
CREATE INDEX t_v_idx ON t (v);`

	t.Run("converges the live table and re-runs as a no-op", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}
		res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Equal(t, &migrate.Convergence{Status: migrate.ConvergenceVerified}, res.Convergence)
		require.Len(t, res.Verdicts, len(res.Plan.Statements),
			"every planned statement carries a verdict")
		for _, v := range res.Verdicts {
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		}

		var typ string
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT data_type FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'v'`, schema).Scan(&typ))
		assert.Equal(t, "text", typ)
		var indexValid bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT i.indisvalid FROM pg_index i
			 WHERE i.indexrelid = ($1 || '.t_v_idx')::regclass`, schema).Scan(&indexValid))
		assert.True(t, indexValid, "the index build must have completed and validated")

		// The convergence oracle: a second run derives an empty plan and
		// runs nothing.
		res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Empty(t, res.Plan.Statements, "the converged table plans no statements")
		assert.Empty(t, res.Verdicts)
		assert.Nil(t, res.Convergence, "a run with nothing to execute has no convergence to check")
	})

	t.Run("creates the greenfield table and re-runs as a no-op", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)

		req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}
		res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		require.NotNil(t, res.Plan.TableExists)
		assert.False(t, *res.Plan.TableExists, "the plan must record that the table was absent")
		require.Len(t, res.Verdicts, len(res.Plan.Statements),
			"every planned statement carries a verdict")
		for _, v := range res.Verdicts {
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
		}

		var typ string
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT data_type FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'v'`, schema).Scan(&typ))
		assert.Equal(t, "text", typ)
		var indexValid bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT i.indisvalid FROM pg_index i
			 WHERE i.indexrelid = ($1 || '.t_v_idx')::regclass`, schema).Scan(&indexValid))
		assert.True(t, indexValid, "the index build must have completed and validated")

		// The convergence oracle: a second run derives an empty plan and
		// runs nothing.
		res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Empty(t, res.Plan.Statements, "the created table plans no statements")
		assert.Empty(t, res.Verdicts)
	})

	// An adapter that builds one Options for both front doors carries the
	// imperative door's acknowledgements; the desired-state view of that
	// value clears them, so RunDesired runs the plan instead of rejecting
	// the first acknowledgement.
	t.Run("runs the desired-state view of a policy that carries every acknowledgement", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)
		target := schema + ".t"

		shared := runOptions()
		shared.Force = target
		shared.AcceptBlocking = target
		shared.AllowDestructive = target
		shared.CopySwap.Restart = target
		shared.CopySwap.BlockWrites = target
		req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}
		_, err = migrate.RunDesired(t.Context(), pool, req, shared)
		require.ErrorIs(t, err, migrate.ErrForceNotSupported, "the shared value itself is rejected")

		res, err := migrate.RunDesired(t.Context(), pool, req, shared.WithoutAcknowledgements())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Equal(t, &migrate.Convergence{Status: migrate.ConvergenceVerified}, res.Convergence)
	})

	t.Run("creates from an index-first desired file and re-runs as a no-op", func(t *testing.T) {
		// The index precedes its table in the file. Run 1 must still create
		// table-first, and run 2 — where the desired file replays on the
		// scratch schema — must converge rather than error on the index
		// referencing a table that does not exist yet.
		schema := testutil.NewSchema(t, pool)

		req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t,
			"CREATE INDEX t_v_idx ON t (v);\nCREATE TABLE t (id int PRIMARY KEY, v text);")}
		res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		require.Len(t, res.Verdicts, len(res.Plan.Statements))
		var indexValid bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT i.indisvalid FROM pg_index i
			 WHERE i.indexrelid = ($1 || '.t_v_idx')::regclass`, schema).Scan(&indexValid))
		assert.True(t, indexValid, "the index build must have completed and validated")

		// The convergence oracle: a second run derives an empty plan and
		// runs nothing.
		res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Empty(t, res.Plan.Statements, "the created table plans no statements")
		assert.Empty(t, res.Verdicts)
	})

	t.Run("refuses a desired file that declares one constraint twice", func(t *testing.T) {
		// One CREATE TABLE keeps only one of two identical UNIQUE
		// constraints, so the desired build would lack t_v_b. The run
		// refuses before planning anything rather than dropping the live
		// copy of the constraint the server left out.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.t (id int PRIMARY KEY, v text);
			ALTER TABLE %[1]s.t ADD CONSTRAINT t_v_a UNIQUE (v);
			ALTER TABLE %[1]s.t ADD CONSTRAINT t_v_b UNIQUE (v);`, schema))
		require.NoError(t, err)
		before, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t,
			`CREATE TABLE t (id int PRIMARY KEY, v text, CONSTRAINT t_v_a UNIQUE (v), CONSTRAINT t_v_b UNIQUE (v));`)}, runOptions())
		require.NoError(t, err, "a constraint declared twice is a refusal, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
		assert.Equal(t, verdict.ClassByDesign, res.Class)
		assert.Contains(t, res.Detail, `table "t", constraint "t_v_b"`)
		assert.Empty(t, res.Plan.Statements, "nothing was planned")
		assert.Empty(t, res.Verdicts, "nothing was attempted")

		after, err := schemadiff.Introspect(t.Context(), pool, schema, "t")
		require.NoError(t, err)
		assert.Equal(t, before, after, "the live table, both constraints included, is unchanged")
	})

	t.Run("refuses a create when a standalone type occupies the name", func(t *testing.T) {
		// A standalone type is not a table, so the plan is greenfield —
		// but the create would collide with the type's own composite name.
		// The absence check turns that into a typed whole-plan refusal.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TYPE %s.t AS ENUM ('a')", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}, runOptions())
		require.NoError(t, err, "an occupied name is a refusal, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonCreateCollision, res.Reason)
		assert.Empty(t, res.Verdicts, "nothing was attempted")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused plan must not create the table")
	})

	t.Run("refuses a greenfield create without schema CREATE", func(t *testing.T) {
		// The role precedes the schema so LIFO cleanup drops the schema —
		// and with it the grant the role depends on — before the role.
		const password = "desired-create-password"
		role := testutil.NewRole(t, pool, "LOGIN PASSWORD '"+password+"'")
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
			schema, pgx.Identifier{role}.Sanitize()))
		require.NoError(t, err)
		grantPlanPrivilege(t, pool, role)
		u, err := url.Parse(serverURL)
		require.NoError(t, err)
		u.User = url.UserPassword(role, password)
		engine, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: u.String()})
		require.NoError(t, err)
		defer engine.Close()

		res, err := migrate.RunDesired(t.Context(), engine,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}, runOptions())
		require.NoError(t, err, "a missing grant is a refusal, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, res.Reason)
		assert.Contains(t, res.Detail, "GRANT CREATE ON SCHEMA",
			"the refusal names the exact provisioning statement")
		assert.Empty(t, res.Verdicts, "nothing was attempted")
	})

	t.Run("refuses a create owner that is not a role on the server", func(t *testing.T) {
		// The owner is caller configuration, so a misspelling is decidable
		// before anything runs and is a refusal an operator can act on,
		// not a failed execution attempt.
		schema := testutil.NewSchema(t, pool)
		opts := runOptions()
		opts.CreateOwner = "no_such_owner_role"

		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}, opts)
		require.NoError(t, err, "a nonexistent owner is a refusal, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, res.Reason)
		assert.Contains(t, res.Detail, `"no_such_owner_role" does not exist`,
			"the refusal names the configured owner")
		assert.Empty(t, res.Verdicts, "nothing was attempted")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused plan must not create the table")
	})

	t.Run("refuses a desired PARTITION OF before anything runs", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %s.events (id int, at date, PRIMARY KEY (id, at)) PARTITION BY RANGE (at)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema: schema,
			Desired: parseDesired(t,
				"CREATE TABLE t PARTITION OF events FOR VALUES FROM ('2026-01-01') TO ('2026-02-01')"),
		}, runOptions())
		require.NoError(t, err, "a create-path admission refusal is a result, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
		assert.Equal(t, router.DispositionRefuse, res.Plan.Disposition,
			"the refusal is decided on the plan, before the create path is entered")
		assert.Contains(t, res.Detail, "is refused by the create path: "+executor.CreateShapePartitionOf.Description(),
			"the detail carries the create path's typed cause, not the echoed SQL alone")
		assert.Empty(t, res.Verdicts, "nothing was attempted")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused plan must not create the partition")
	})

	t.Run("refuses a statement the server rejects on the scratch schema", func(t *testing.T) {
		// An index on a column the file does not declare is a mistake in
		// the file: the server rejects it while the planner builds the
		// desired table, and the same file gets the same answer every time.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, legacy text)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY); CREATE INDEX t_legacy_idx ON t (legacy)"),
		}, runOptions())
		require.NoError(t, err, "a statement the server rejects is a refusal, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
		assert.Equal(t, verdict.ClassByDesign, res.Class)
		assert.Contains(t, res.Detail, `column "legacy" does not exist (SQLSTATE 42703)`)
		assert.Contains(t, res.Detail, "in: CREATE INDEX t_legacy_idx ON t USING btree (legacy)")
		assert.Empty(t, res.Verdicts, "nothing was attempted")
	})

	t.Run("refuses a desired set that claims one name twice before anything runs", func(t *testing.T) {
		// The plan SQL says nothing about why statement 2 is refused — the
		// cause is the collision with the implicit primary-key index name,
		// and the detail carries the create path's typed cause for it.
		schema := testutil.NewSchema(t, pool)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY); CREATE INDEX t_pkey ON t (id)"),
		}, runOptions())
		require.NoError(t, err, "a create-path admission refusal is a result, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
		assert.Contains(t, res.Detail, "planned statement 2 (")
		assert.Contains(t, res.Detail, "is refused by the create path: "+executor.CreateShapeDuplicateName.Description())
		assert.Empty(t, res.Verdicts, "nothing was attempted")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused plan must not create the table")
	})

	t.Run("refuses an occupied constraint-index name and preserves convergence", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.other (v int)", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE INDEX t_pkey ON %s.other (v)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}, runOptions())
		require.NoError(t, err, "a catalog collision is a refusal, not an execution failure")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonCreateCollision, res.Reason)
		assert.Empty(t, res.Verdicts, "no create step ran")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused set must not create the table")

		clean := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t,
			"CREATE TABLE clean (id int PRIMARY KEY, v text)")}
		res, err = migrate.RunDesired(t.Context(), pool, clean, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		res, err = migrate.RunDesired(t.Context(), pool, clean, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Empty(t, res.Plan.Statements, "a clean greenfield create converges on its second run")
	})

	t.Run("an index the server rejects is refused at plan and creates nothing", func(t *testing.T) {
		// An index on a column the table does not have passes the create
		// path's shape checks, but the plan builds the desired table on the
		// scratch schema first, where the server rejects the index, so the
		// plan is refused and the CREATE TABLE never runs.
		schema := testutil.NewSchema(t, pool)
		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, `
				CREATE TABLE t (id int PRIMARY KEY, v text);
				CREATE INDEX t_missing_idx ON t (missing);`)}, runOptions())
		require.NoError(t, err, "a statement the server rejects at plan is a refusal, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
		assert.Contains(t, res.Detail, `column "missing" does not exist`)
		assert.Empty(t, res.Verdicts, "nothing was attempted")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.False(t, exists, "the refused plan must not create the table")
	})

	t.Run("a check the rows break fails validation and names the server error", func(t *testing.T) {
		// The planner adds the check NOT VALID and validates it in a second
		// step, so the server rejects the rows at VALIDATE, after the add
		// committed. The failed verdict carries the server's SQLSTATE and
		// message, so a reader of the verdict alone learns why it failed.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %[1]s.t (id int PRIMARY KEY, v int NOT NULL); INSERT INTO %[1]s.t VALUES (1, 5)", schema))
		require.NoError(t, err)
		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t,
				`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL CONSTRAINT t_v_check CHECK (v > 6));`)}, runOptions())
		require.Error(t, err)
		assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
		require.Len(t, res.Verdicts, 1)
		v := res.Verdicts[0]
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeDataFault), v.Code, "the row the check rejects fails the validation on every rerun")
		assert.Equal(t, 2, v.FailedStep, "the add committed and the validation failed")
		assert.Contains(t, v.FailedStepSQL, "VALIDATE CONSTRAINT")
		assert.Equal(t, "23514", v.SQLState)
		assert.Equal(t, `check constraint "t_v_check" of relation "t" is violated by some row`, v.ServerError)
		assert.NotContains(t, v.ServerError, "Failing row", "the server's DETAIL line quotes row values and stays out of the verdict")
	})

	t.Run("a first-choice name taken inside the probe window fails step 1 and leaves the table", func(t *testing.T) {
		// The claimed-name probe passes because the name is free when it
		// looks; an event trigger then takes it as the CREATE TABLE begins,
		// so the server suffixes the constraint index. The CREATE TABLE has
		// committed by the time the executor can see that, so the verdict
		// is a failure at step 1 that says so — not a collision refusal
		// claiming nothing ran — and the table stays for the operator. A
		// rerun re-diffs the live table and refuses the constraint rename
		// as destructive; the operator's rename converges it.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.other (v int)", schema))
		require.NoError(t, err)
		testutil.RunDuringDDL(t, pool, testutil.DDLCommandStart, "CREATE TABLE", schema, "t",
			fmt.Sprintf("CREATE INDEX t_pkey ON %s.other (v)", schema))

		req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}
		res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.Error(t, err)
		assert.ErrorIs(t, err, executor.ErrCreateNameMismatch)
		assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
		require.Len(t, res.Verdicts, 1, "the failed create is the only verdict; nothing before it committed")
		assert.Equal(t, verdict.OutcomeFailed, res.Verdicts[0].Outcome)
		assert.Equal(t, string(executor.CodeCreateNameMismatch), res.Verdicts[0].Code)
		assert.Empty(t, res.Verdicts[0].SQLState, "the server accepted the CREATE TABLE; pg-sprite's own check failed it")
		assert.Empty(t, res.Verdicts[0].ServerError)
		assert.Contains(t, res.Verdicts[0].Statement, "CREATE TABLE")
		assert.Equal(t, 1, res.Verdicts[0].FailedStep, "a sequence stopped at its first step, not a run that never started one")
		assert.Contains(t, res.Verdicts[0].FailedStepSQL, "CREATE TABLE")
		assert.Contains(t, res.Verdicts[0].Detail, "committed and was not rolled back",
			"the verdict must not describe the step as rolled back")
		assert.Contains(t, res.Verdicts[0].Detail, `"t_pkey1"`, "the suffixed replacement is named for the operator")
		assert.Contains(t, res.Detail, "planned statement 1 of",
			"the disclosure places the failure at the first planned statement")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't')`, schema).Scan(&exists))
		assert.True(t, exists, "the executor never drops a table it has just created")

		// Retrying unchanged does not re-enter the create path: the live
		// table diffs against the desired file, and converging the
		// suffixed constraint onto its claimed name is a drop the planner
		// refuses as destructive, so nothing runs.
		res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonDestructiveChange, res.Reason)
		assert.Empty(t, res.Verdicts, "the destructive guard refuses before any statement runs")

		// The operator follows the code's remedy — free the first-choice
		// name and rename the suffixed relation onto it — and the front
		// door converges the remainder, then re-runs as a no-op.
		_, err = pool.Exec(t.Context(), fmt.Sprintf("DROP INDEX %s.t_pkey", schema))
		require.NoError(t, err)
		_, err = pool.Exec(t.Context(), fmt.Sprintf("ALTER INDEX %s.t_pkey1 RENAME TO t_pkey", schema))
		require.NoError(t, err)

		res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		require.Len(t, res.Plan.Statements, 1, "only the index the failed run never reached remains to converge")
		assert.Contains(t, res.Plan.Statements[0].SQL, "t_v_idx")

		res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Empty(t, res.Plan.Statements, "the repaired table plans no statements")
		assert.Empty(t, res.Verdicts)
	})

	t.Run("a table that cannot be read at its name after the create fails step 1 as unverified", func(t *testing.T) {
		// The CREATE TABLE commits, but an event trigger renamed the table
		// inside that same transaction, so the read of the names it owns
		// finds nothing at the claimed name. An unproven name set is not a
		// passing one: the verdict fails at step 1 under its own code, with
		// the read's cause in the chain, and the table stays where it was
		// moved for the operator.
		schema := testutil.NewSchema(t, pool)
		testutil.RunDuringDDL(t, pool, testutil.DDLCommandEnd, "CREATE TABLE", schema, "t",
			fmt.Sprintf("ALTER TABLE %s.t RENAME TO t_moved", schema))

		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}, runOptions())
		require.Error(t, err)
		assert.ErrorIs(t, err, executor.ErrCreateNamesUnverified)
		assert.NotErrorIs(t, err, executor.ErrCreateNameMismatch, "nothing was compared, so nothing mismatched")
		assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
		require.Len(t, res.Verdicts, 1, "the failed create is the only verdict; nothing before it committed")
		assert.Equal(t, verdict.OutcomeFailed, res.Verdicts[0].Outcome)
		assert.Equal(t, string(executor.CodeCreateNamesUnverified), res.Verdicts[0].Code)
		assert.Equal(t, 1, res.Verdicts[0].FailedStep)
		assert.Contains(t, res.Verdicts[0].FailedStepSQL, "CREATE TABLE")
		assert.Contains(t, res.Verdicts[0].Detail, "committed and was not rolled back",
			"the verdict must not describe the step as rolled back")
		assert.Contains(t, res.Verdicts[0].Detail, "unproven",
			"the verdict says the claims were not compared, not that they mismatched")

		var moved bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = 't_moved')`, schema).Scan(&moved))
		assert.True(t, moved, "the committed table stands under the name it was moved to")
	})

	t.Run("refuses a destructive plan and drops nothing", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %s.t (id int PRIMARY KEY, v text, extra int)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL)}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonDestructiveChange, res.Reason)
		assert.Empty(t, res.Verdicts, "a destructive plan refuses before any statement runs")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'extra')`, schema).Scan(&exists))
		assert.True(t, exists, "the live column the desired schema lacks must survive")
	})

	t.Run("refuses a plan that drops NOT NULL and keeps the guarantee", func(t *testing.T) {
		// Dropping NOT NULL discards the same guarantee as dropping the
		// equivalent constraint: the destructive guard must stop the plan
		// before anything runs, and the live guarantee must survive.
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %s.t (id int PRIMARY KEY, v text NOT NULL)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY, v text)"),
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonDestructiveChange, res.Reason)
		assert.Empty(t, res.Verdicts, "the guard refuses before any statement runs")

		var notNull bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT is_nullable = 'NO' FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'v'`, schema).Scan(&notNull))
		assert.True(t, notNull, "the NOT NULL the desired schema dropped must survive")
	})

	t.Run("refuses a pinned fingerprint mismatch and runs nothing", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:              schema,
			Desired:             parseDesired(t, desiredSQL),
			ExpectedFingerprint: "not-the-reviewed-plan",
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonPlanFingerprintMismatch, res.Reason)
		assert.Empty(t, res.Verdicts)

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'v')`, schema).Scan(&exists))
		assert.False(t, exists, "a fingerprint mismatch must execute nothing")
	})

	t.Run("executes under a matching pinned fingerprint", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
		require.NoError(t, err)

		desired := parseDesired(t, desiredSQL)
		reviewed, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: desired})
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:              schema,
			Desired:             desired,
			ExpectedFingerprint: reviewed.Fingerprint,
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
		assert.Equal(t, reviewed.Fingerprint, res.Plan.Fingerprint,
			"the executed plan is the reviewed plan")

		// A retry of the same pinned request after convergence is a
		// no-op, not a fingerprint mismatch: the empty plan resolves
		// before the pin is checked, so an idempotent re-run of an
		// approved plan stays safe to issue.
		res, err = migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:              schema,
			Desired:             desired,
			ExpectedFingerprint: reviewed.Fingerprint,
		}, runOptions())
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecuted, res.Outcome,
			"a pinned re-run of a converged table is a no-op, not a refusal")
		assert.Empty(t, res.Plan.Statements, "the converged table plans no statements")
		assert.Empty(t, res.Verdicts)
	})

	t.Run("stops at an execution-time refusal", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(
			"CREATE TABLE %[1]s.t (id int PRIMARY KEY, v varchar(10)); CREATE INDEX t_v_old ON %[1]s.t (v)", schema))
		require.NoError(t, err)

		// The plan admits at plan time (diffplan applies no size guard),
		// but Run size-guards the type change to text, which an existing
		// index reads and so is not proven catalog-only: with the
		// threshold below one heap page the first statement refuses at
		// execution time and everything after it is never attempted.
		opts := runOptions()
		opts.MaxTableSizeBytes = 1
		res, err := migrate.RunDesired(t.Context(), pool,
			migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, desiredSQL+"\nCREATE INDEX t_v_old ON t (v);")}, opts)
		require.NoError(t, err, "an execution-time refusal is a result, not an error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonTableTooLarge, res.Reason,
			"the aggregate carries the refusing statement's reason")
		require.NotEmpty(t, res.Verdicts)
		last := res.Verdicts[len(res.Verdicts)-1]
		assert.Equal(t, verdict.OutcomeRefused, last.Outcome)
		assert.Equal(t, verdict.ClassEnvironmental, res.Class,
			"the aggregate carries the refusing statement's class")
		assert.Equal(t, last.Class, res.Class)
		assert.Equal(t, last.Owner, res.Owner)
		js, err := json.Marshal(res)
		require.NoError(t, err)
		assert.Contains(t, string(js), `"class":"environmental"`,
			"a consumer routing on the aggregate's class must see it on the wire")
		assert.Less(t, len(res.Verdicts), len(res.Plan.Statements),
			"the statements after the refusal were never attempted")

		var exists bool
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM pg_indexes
			 WHERE schemaname = $1 AND indexname = 't_v_idx')`, schema).Scan(&exists))
		assert.False(t, exists, "the planned index after the refusal must not exist")
	})

	t.Run("returns the failed result together with the operational error", func(t *testing.T) {
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY, v text)", schema))
		require.NoError(t, err)
		// The NULL row makes the substituted safer sequence's VALIDATE
		// CONSTRAINT step fail after the scaffold CHECK ... NOT VALID
		// committed.
		_, err = pool.Exec(t.Context(), fmt.Sprintf("INSERT INTO %s.t VALUES (1, NULL)", schema))
		require.NoError(t, err)

		res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
			Schema:  schema,
			Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY, v text NOT NULL)"),
		}, runOptions())
		require.Error(t, err, "an execution failure is an operational error")
		assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
		require.Len(t, res.Verdicts, 1)
		assert.Equal(t, verdict.OutcomeFailed, res.Verdicts[0].Outcome,
			"the failed statement's verdict is the error's machine-readable twin")
		assert.NotEmpty(t, res.Verdicts[0].ExecutedSQL,
			"the failed verdict discloses the committed prefix inside the statement")
	})
}

// A run reports converged only when a plan derived again after its last
// commit is empty. Here an event trigger stands in for another session:
// whenever the table is altered, it adds a column the desired file does
// not declare, so every planned statement commits and the table still
// differs. The run fails with ErrNotConverged, carries the plan a rerun
// would execute as data, and reports every statement it ran as executed, so the caller
// reads the failure as unproven convergence and not as a rollback.
func TestRunDesiredFailsWhenTheTableStillDiffersAfterTheLastCommit(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)
	testutil.InstallEventTrigger(t, pool, testutil.DDLCommandEnd, schema, "add_extra", fmt.Sprintf(`
		IF TG_TAG = 'ALTER TABLE'
			AND EXISTS (SELECT FROM pg_catalog.pg_event_trigger_ddl_commands() WHERE object_identity = '%[1]s.t')
			AND NOT EXISTS (SELECT FROM pg_catalog.pg_attribute a
				JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = '%[1]s' AND c.relname = 't' AND a.attname = 'extra') THEN
			ALTER TABLE %[1]s.t ADD COLUMN extra int;
		END IF;`, schema))

	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY, v text);")}
	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.ErrorIs(t, err, migrate.ErrNotConverged)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.NotNil(t, res.Convergence)
	assert.Equal(t, migrate.ConvergenceRemaining, res.Convergence.Status)
	require.NotNil(t, res.Convergence.Remaining)
	require.Len(t, res.Convergence.Remaining.Statements, 1)
	assert.Equal(t, "ALTER TABLE "+schema+".t DROP extra", res.Convergence.Remaining.Statements[0].SQL)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, verdict.OutcomeExecuted, res.Verdicts[0].Outcome)
	assert.True(t, hasColumn(t, pool, schema, "v"), "the planned statement stays committed")
}

// When the plan derived after the last commit cannot be built, the run
// cannot prove convergence either way. Here an event trigger fails the
// re-plan's scratch build once the run's ADD COLUMN has committed, so only
// that second derivation fails. The run fails with the derivation's own
// error rather than ErrNotConverged, reports convergence as unverifiable,
// and reports the committed statement as executed and still in effect.
func TestRunDesiredFailsWhenTheConvergenceReplanCannotBeBuilt(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)
	// The scratch build creates the desired table in a pgsprite_scratch_
	// schema with the target schema on its search_path, which scopes the
	// fault to this test's own builds.
	testutil.InstallEventTrigger(t, pool, testutil.DDLCommandEnd, schema, "fail_replan", fmt.Sprintf(`
		IF TG_TAG = 'CREATE TABLE'
			AND pg_catalog.current_schema() LIKE 'pgsprite\_scratch\_%%'
			AND pg_catalog.current_setting('search_path') LIKE '%%%[1]s%%'
			AND EXISTS (SELECT FROM pg_catalog.pg_attribute a
				JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = '%[1]s' AND c.relname = 't' AND a.attname = 'v') THEN
			RAISE EXCEPTION 'injected re-plan failure';
		END IF;`, schema))

	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, "CREATE TABLE t (id int PRIMARY KEY, v text);")}
	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.Error(t, err)
	assert.NotErrorIs(t, err, migrate.ErrNotConverged)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "injected re-plan failure", pgErr.Message)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	assert.Equal(t, &migrate.Convergence{Status: migrate.ConvergenceUnverifiable}, res.Convergence)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, verdict.OutcomeExecuted, res.Verdicts[0].Outcome)
	assert.True(t, hasColumn(t, pool, schema, "v"), "the planned statement stays committed")
}

// A pulled column with an explicit collation, widened in the file with its
// COLLATE clause kept, keeps that collation once the retype runs: the plan's
// ALTER COLUMN ... TYPE carries the clause, where PostgreSQL would otherwise
// give the column the new type's default. The collation does not change, so
// the widen runs natively, as it would on a column with the default
// collation: the server rewrites neither the table nor the column's index.
// A second run plans nothing.
func TestRunDesiredRetypeKeepsAPulledCollation(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.words (id int PRIMARY KEY, tag varchar(20) COLLATE "C");
		CREATE INDEX words_tag_idx ON %[1]s.words (tag);
		INSERT INTO %[1]s.words SELECT g, 't' || g FROM generate_series(1, 50) AS g`, schema))
	require.NoError(t, err)

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "words")
	require.NoError(t, err)
	pulled, err := schemadiff.Render(live)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(pulled, "character varying(20) COLLATE"), pulled)
	widened := strings.Replace(pulled, "character varying(20) COLLATE", "character varying(40) COLLATE", 1)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, widened)}

	storage := func() (table, index uint32) {
		require.NoError(t, pool.QueryRow(t.Context(), `
			SELECT pg_catalog.pg_relation_filenode($1::regclass), pg_catalog.pg_relation_filenode($2::regclass)`,
			schema+".words", schema+".words_tag_idx").Scan(&table, &index))
		return table, index
	}
	tableBefore, indexBefore := storage()

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	require.Len(t, res.Plan.Statements, 1)
	require.Len(t, res.Plan.Statements[0].Decisions, 1)
	assert.Equal(t, planner.RouteNative, res.Plan.Statements[0].Decisions[0].Route)
	assert.Equal(t, planner.ReasonBinaryCoercible, res.Plan.Statements[0].Decisions[0].Reason)
	tableAfter, indexAfter := storage()
	assert.Equal(t, tableBefore, tableAfter, "the server did not rewrite the table")
	assert.Equal(t, indexBefore, indexAfter, "the server kept the column's index")

	var typ, collation string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT pg_catalog.format_type(a.atttypid, a.atttypmod), c.collname
		FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_collation c ON c.oid = a.attcollation
		WHERE a.attrelid = $1::regclass AND a.attname = 'tag'`, schema+".words").Scan(&typ, &collation))
	assert.Equal(t, "character varying(40)", typ)
	assert.Equal(t, "C", collation, "the retyped column keeps its collation")

	res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Empty(t, res.Plan.Statements, "the converged table plans no statements")
}

// grantPlanPrivilege grants a role CREATE on the current database, which
// every declarative plan needs for its scratch schema, and revokes it before
// the role is dropped: cleanups run in reverse, so a role made before this
// call outlives the revoke.
func grantPlanPrivilege(t *testing.T, admin *pgxpool.Pool, role string) {
	t.Helper()
	var database string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT pg_catalog.current_database()").Scan(&database))
	target := pgx.Identifier{database}.Sanitize() + " TO " + pgx.Identifier{role}.Sanitize()
	_, err := admin.Exec(t.Context(), "GRANT CREATE ON DATABASE "+target)
	require.NoError(t, err)
	t.Cleanup(func() {
		revoke := "REVOKE CREATE ON DATABASE " + pgx.Identifier{database}.Sanitize() + " FROM " + pgx.Identifier{role}.Sanitize()
		if _, err := admin.Exec(context.WithoutCancel(t.Context()), revoke); err != nil {
			t.Logf("revoke CREATE on database %s from %s: %v", database, role, err)
		}
	})
}
