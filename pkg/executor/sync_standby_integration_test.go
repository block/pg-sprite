package executor_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
)

// A server that waits for a synchronous standby it does not have would hold
// a step's commit, and with it the table's ACCESS EXCLUSIVE lock, until the
// standby returns, blocking every read of the table. The step is refused
// before it requests the lock, with a code that says why, and the table is
// left as it was.
func TestExecuteNativeRefusesWhileSynchronousStandbyMissing(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgresWithSettings(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "t")
	testutil.SetSynchronousStandbyNames(t, pool, "ghost")

	st := mustParse(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
	err = executor.ExecuteNative(t.Context(), pool, pt, st, budget, executor.DefaultRetryPolicy())
	require.Error(t, err)
	var missing *executor.SynchronousStandbyMissingError
	require.True(t, errors.As(err, &missing), "refused with SynchronousStandbyMissingError, got %v", err)
	assert.Equal(t, executor.SynchronousStandbyMissingError{StandbyNames: "ghost", Required: 1}, *missing)
	assert.Equal(t, executor.CodeSynchronousStandbyMissing, executor.OutcomeCode(err))

	var columns int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = $1 AND table_name = 't' AND column_name = 'age'`, schema).Scan(&columns))
	assert.Zero(t, columns, "the refused step changed nothing")
}

// A step runs as usual while the synchronous standby it waits for is
// connected and streaming.
func TestExecuteNativeRunsWithSynchronousStandbyConnected(t *testing.T) {
	pair := testutil.StartPrimaryWithStandby(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pair.PrimaryURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "t")
	testutil.SetSynchronousStandbyNames(t, pool, "*")
	testutil.AwaitSynchronousStandbys(t, pool, 1)

	st := mustParse(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
	require.NoError(t, executor.ExecuteNative(t.Context(), pool, pt, st, budget, executor.DefaultRetryPolicy()))
	assert.Equal(t, "integer", columnType(t, pool, schema, "t", "age"))
}

// A role without pg_monitor sees that a standby is connected but not
// whether it is synchronous, so the step is refused with a message that
// says to grant the role pg_monitor, rather than run on a guess.
func TestExecuteNativeRefusesWhenTheRoleCannotSeeTheStandby(t *testing.T) {
	pair := testutil.StartPrimaryWithStandby(t)
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: pair.PrimaryURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	schema := testutil.NewSchema(t, admin)
	role := testutil.NewRole(t, admin, "NOLOGIN")
	_, err = admin.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.t (id int PRIMARY KEY)", schema))
	require.NoError(t, err)
	_, err = admin.Exec(t.Context(), fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s; ALTER TABLE %s.t OWNER TO %s", schema, role, schema, role))
	require.NoError(t, err)
	testutil.SetSynchronousStandbyNames(t, admin, "*")
	testutil.AwaitSynchronousStandbys(t, admin, 1)

	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.SwitchedRoleURL(t, pair.PrimaryURL, role)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	pt := mustPreflight(t, pool, schema, "t")
	st := mustParse(t, fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN age int", schema))
	err = executor.ExecuteNative(t.Context(), pool, pt, st, budget, executor.DefaultRetryPolicy())
	var missing *executor.SynchronousStandbyMissingError
	require.True(t, errors.As(err, &missing), "refused with SynchronousStandbyMissingError, got %v", err)
	assert.Equal(t, executor.SynchronousStandbyMissingError{StandbyNames: "*", Required: 1, Hidden: 1}, *missing)
	assert.Contains(t, err.Error(), "Grant this role pg_monitor")
}
