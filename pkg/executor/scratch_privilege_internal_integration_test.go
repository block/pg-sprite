package executor

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The row security paths build a scratch schema, which needs USAGE on the
// target schema and then CREATE on the database. Each missing grant is
// refused with the statement that grants it, and only the database grant is
// reported as the scratch inspection's CREATE, so a role missing USAGE is not
// told to grant the wrong thing.
func TestCheckScratchPrivilegeNamesTheMissingGrant(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	// The role is made first so that cleanup, which runs in reverse, drops
	// the schema and the grant on it before it drops the role.
	role := testutil.NewRole(t, pool, "NOLOGIN")
	schema := testutil.NewSchema(t, pool)
	var database string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_database()").Scan(&database))
	target := pgx.Identifier{schema, "documents"}.Sanitize()

	check := func(t *testing.T) error {
		t.Helper()
		tx, err := pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
		_, err = tx.Exec(t.Context(), "SET LOCAL ROLE "+pgx.Identifier{role}.Sanitize())
		require.NoError(t, err)
		return checkScratchPrivilege(t.Context(), tx, schema, target)
	}

	err = check(t)
	require.ErrorIs(t, err, ErrRowSecurityRefused)
	require.ErrorIs(t, err, ErrRowSecurityPrivileges)
	assert.NotErrorIs(t, err, ErrRowSecurityDatabaseCreateRequired)
	privErr, ok := errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok)
	assert.Equal(t, "GRANT USAGE ON SCHEMA "+pgx.Identifier{schema}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize(), privErr.Grant)
	assert.Contains(t, err.Error(), "requires USAGE on its schema")

	_, err = pool.Exec(t.Context(), "GRANT USAGE ON SCHEMA "+pgx.Identifier{schema}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	err = check(t)
	require.ErrorIs(t, err, ErrRowSecurityDatabaseCreateRequired)
	privErr, ok = errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok)
	assert.Equal(t, preflight.TierPlan, privErr.Tier)
	assert.Equal(t, "GRANT CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize(), privErr.Grant)

	_, err = pool.Exec(t.Context(), "GRANT CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), "REVOKE CREATE ON DATABASE "+pgx.Identifier{database}.Sanitize()+" FROM "+pgx.Identifier{role}.Sanitize())
		assert.NoError(t, err)
	})
	require.NoError(t, check(t))
}
