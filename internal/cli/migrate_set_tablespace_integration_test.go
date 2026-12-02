package cli

import (
	"context"
	"encoding/json"
	"fmt"
	neturl "net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// createPartitionedEvents creates schema.events partitioned by range with one
// partition, the table every test here sets the tablespace of.
func createPartitionedEvents(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	for _, sql := range []string{
		fmt.Sprintf(`
			CREATE TABLE %[1]s.events (
				id bigint,
				created_at timestamptz,
				PRIMARY KEY (id, created_at)
			) PARTITION BY RANGE (created_at)`, schema),
		fmt.Sprintf(`CREATE TABLE %[1]s.events_2024 PARTITION OF %[1]s.events FOR VALUES FROM ('2024-01-01') TO ('2025-01-01')`, schema),
	} {
		_, err := pool.Exec(t.Context(), sql)
		require.NoError(t, err, sql)
	}
}

// parentTablespace is the tablespace schema.events records as the default
// for partitions created later, 0 for the database's default.
func parentTablespace(t *testing.T, pool *pgxpool.Pool, schema string) uint32 {
	t.Helper()
	var spc uint32
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT reltablespace FROM pg_catalog.pg_class WHERE oid = $1::regclass`, schema+".events").Scan(&spc))
	return spc
}

// runSetTablespace runs sql through migrate as the run, not the dry run,
// and returns its verdict.
func runSetTablespace(t *testing.T, url, sql string) (verdict.Verdict, error) {
	t.Helper()
	cmd := newMigrateCmd(url, sql)
	cmd.JSON = true
	var out strings.Builder
	runErr := cmd.run(t.Context(), &out)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v), out.String())
	return v, runErr
}

// An ordinary table has a heap of its own, and SET TABLESPACE copies it,
// with its rows, into the new tablespace. copy-and-swap does not carry the
// move, so the run needs --force to make the blocking move as written. The
// verdict is executed with no partition_default_tablespace: that field says
// a partitioned parent recorded a default and moved nothing, and here the
// table itself moved, as its reltablespace shows.
func TestMigrateForcedSetTablespaceOnAnOrdinaryTableCarriesNoPartitionDefault(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	tablespace := testutil.NewTablespace(t, pool, schema)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.accounts (
			id bigint PRIMARY KEY
		)`, schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %s.accounts SET TABLESPACE %s", schema, tablespace))
	cmd.Force = schema + ".accounts"
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v), out.String())
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.True(t, v.Forced)
	assert.Empty(t, v.PartitionDefaultTablespace, "the table itself moved")

	var recorded string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT t.spcname FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_tablespace t ON t.oid = c.reltablespace
		WHERE c.oid = $1::regclass`, schema+".accounts").Scan(&recorded))
	assert.Equal(t, tablespace, recorded, "the table's heap is in the new tablespace")
}

// PostgreSQL looks up the tablespace a SET TABLESPACE names before it
// changes anything, and refuses a name no tablespace has (SQLSTATE 42704).
// The planner reads pg_tablespace, so the dry run plans the statement as
// refused with tablespace-not-found, and the run refuses it the same way
// before executing anything: the parent still records the database's
// default. The class is environmental, since the same statement runs once
// the tablespace exists. No tablespace is created, so the test needs no
// directory on the server.
func TestMigrateSetTablespaceOnAPartitionedParentRefusesAMissingTablespace(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	createPartitionedEvents(t, pool, schema)
	sql := fmt.Sprintf("ALTER TABLE %s.events SET TABLESPACE no_such_tablespace", schema)

	report := dryRunPlan(t, url, sql)
	assert.Equal(t, router.DispositionRefuse, report.Disposition)
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, planner.RouteRefuse, st.Route)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, st.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, st.Class)
	assert.Empty(t, st.ExecSQL, "a refused statement runs nothing")
	require.Len(t, st.Decisions, 1)
	assert.Equal(t, planner.ReasonTablespaceNotFound, st.Decisions[0].Reason)

	v, runErr := runSetTablespace(t, url, sql)
	require.ErrorIs(t, runErr, verdict.ErrRefused)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Empty(t, v.ExecutedSQL, "nothing was executed")
	assert.Equal(t, uint32(0), parentTablespace(t, pool, schema), "the parent still records the database's default")

	// The server refuses the statement itself, the second oracle.
	_, err = pool.Exec(t.Context(), sql)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42704", pgErr.Code, "undefined_object")
}

// PostgreSQL refuses a SET TABLESPACE naming a tablespace the role holds no
// CREATE on (SQLSTATE 42501), except the database's default tablespace,
// which every role may use without the grant. The planner asks the same
// question with has_tablespace_privilege and skips it for the database's
// default, so, as a role that owns the table and holds no grant on any
// tablespace:
//   - a tablespace it holds no CREATE on is refused with
//     tablespace-create-denied, reason insufficient-privileges, class
//     environmental, by the dry run and by the run, before anything runs;
//   - pg_default, the database's default, plans and runs, though the role
//     holds no CREATE on it either;
//   - once granted CREATE, the same statement plans and runs, and the
//     parent records the new tablespace.
func TestMigrateSetTablespaceOnAPartitionedParentChecksCreateOnTheTablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	superURL := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: superURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	tablespace := testutil.NewTablespace(t, pool, schema)
	createPartitionedEvents(t, pool, schema)

	// Roles are cluster-global: a unique name, and a cleanup that drops what
	// the role owns and was granted before the role, ahead of the schema's
	// and tablespace's own cleanups.
	role := fmt.Sprintf("tablespace_owner_%d", os.Getpid())
	quotedRole := pgx.Identifier{role}.Sanitize()
	exec := func(sql string) {
		t.Helper()
		_, err := pool.Exec(t.Context(), sql)
		require.NoError(t, err, sql)
	}
	exec("CREATE ROLE " + quotedRole + " LOGIN PASSWORD 'tablespace-test-only'")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, err := pool.Exec(ctx, "DROP OWNED BY "+quotedRole)
		assert.NoError(t, err)
		_, err = pool.Exec(ctx, "DROP ROLE "+quotedRole)
		assert.NoError(t, err)
	})
	exec(fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", schema, quotedRole))
	exec(fmt.Sprintf("ALTER TABLE %s.events OWNER TO %s", schema, quotedRole))
	exec(fmt.Sprintf("ALTER TABLE %s.events_2024 OWNER TO %s", schema, quotedRole))
	u, err := neturl.Parse(superURL)
	require.NoError(t, err)
	u.User = neturl.UserPassword(role, "tablespace-test-only")
	roleURL := u.String()

	// The server's own answer, the second oracle: the role holds CREATE on
	// neither tablespace, and pg_default is the database's default.
	var onTablespace, onDefault, defaultIsDatabaseDefault bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT pg_catalog.has_tablespace_privilege($1::name, $2::text, 'CREATE'),
			pg_catalog.has_tablespace_privilege($1::name, 'pg_default', 'CREATE'),
			(SELECT t.spcname = 'pg_default' FROM pg_catalog.pg_database d
				JOIN pg_catalog.pg_tablespace t ON t.oid = d.dattablespace
				WHERE d.datname = pg_catalog.current_database())`,
		role, tablespace).Scan(&onTablespace, &onDefault, &defaultIsDatabaseDefault))
	require.False(t, onTablespace)
	require.False(t, onDefault)
	require.True(t, defaultIsDatabaseDefault)

	denied := fmt.Sprintf("ALTER TABLE %s.events SET TABLESPACE %s", schema, tablespace)
	report := dryRunPlan(t, roleURL, denied)
	assert.Equal(t, router.DispositionRefuse, report.Disposition)
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, st.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, st.Class)
	require.Len(t, st.Decisions, 1)
	assert.Equal(t, planner.ReasonTablespaceCreateDenied, st.Decisions[0].Reason)

	v, runErr := runSetTablespace(t, roleURL, denied)
	require.ErrorIs(t, runErr, verdict.ErrRefused)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
	assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
	assert.Equal(t, verdict.ClassEnvironmental, v.Class)
	assert.Empty(t, v.ExecutedSQL, "nothing was executed")
	assert.Equal(t, uint32(0), parentTablespace(t, pool, schema), "the parent still records the database's default")

	// The server refuses the statement itself for the role.
	rolePool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: roleURL})
	require.NoError(t, err)
	t.Cleanup(rolePool.Close)
	_, err = rolePool.Exec(t.Context(), denied)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "insufficient_privilege")

	databaseDefault := fmt.Sprintf("ALTER TABLE %s.events SET TABLESPACE pg_default", schema)
	report = dryRunPlan(t, roleURL, databaseDefault)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	require.Len(t, report.Statements[0].Decisions, 1)
	assert.Equal(t, planner.ReasonMetadataOnly, report.Statements[0].Decisions[0].Reason)
	v, runErr = runSetTablespace(t, roleURL, databaseDefault)
	require.NoError(t, runErr)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)

	exec(fmt.Sprintf("GRANT CREATE ON TABLESPACE %s TO %s", tablespace, quotedRole))
	report = dryRunPlan(t, roleURL, denied)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	require.Len(t, report.Statements[0].Decisions, 1)
	assert.Equal(t, planner.ReasonMetadataOnly, report.Statements[0].Decisions[0].Reason)
	v, runErr = runSetTablespace(t, roleURL, denied)
	require.NoError(t, runErr)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	var recorded string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT t.spcname FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_tablespace t ON t.oid = c.reltablespace
		WHERE c.oid = $1::regclass`, schema+".events").Scan(&recorded))
	assert.Equal(t, tablespace, recorded, "the parent records the new tablespace")
}
