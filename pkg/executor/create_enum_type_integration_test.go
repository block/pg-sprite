package executor_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
)

var (
	enumCreateBudget = executor.Budget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second}
	enumCreateRetry  = executor.RetryPolicy{MaxAttempts: 1, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}
)

// enumTypeState reads schema.name's labels in sort order and its owner, or
// reports that no type holds the name.
func enumTypeState(t *testing.T, pool *pgxpool.Pool, schema, name string) (labels []string, owner string, exists bool) {
	t.Helper()
	err := pool.QueryRow(t.Context(), `
		SELECT COALESCE((SELECT array_agg(e.enumlabel::text ORDER BY e.enumsortorder)
		                   FROM pg_enum e WHERE e.enumtypid = t.oid), '{}'),
		       pg_get_userbyid(t.typowner)
		  FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		 WHERE n.nspname = $1 AND t.typname = $2`, schema, name).Scan(&labels, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", false
	}
	require.NoError(t, err)
	return labels, owner, true
}

// mustCreateProofs mints the absence and creation proofs for schema.name.
func mustCreateProofs(t *testing.T, pool *pgxpool.Pool, schema, name, owner string) (preflight.AbsentType, preflight.CreationRole) {
	t.Helper()
	at, err := preflight.CheckTypeAbsent(t.Context(), pool, schema, name)
	require.NoError(t, err)
	cr, err := preflight.CheckCreatePrivilegesAs(t.Context(), pool, schema, owner)
	require.NoError(t, err)
	return at, cr
}

// An unqualified CREATE TYPE ... AS ENUM lands in the schema the proofs
// name, because the attempt pins its search_path there, and the type is
// created with the declared labels in order, owned by the session role.
func TestExecuteEnumTypeCreateCreatesTheDeclaredType(t *testing.T) {
	pool, schema := newPool(t)
	at, cr := mustCreateProofs(t, pool, schema, "mood", "")
	st := mustParse(t, "CREATE TYPE mood AS ENUM ('happy', 'sad', 'it''s fine')")

	require.NoError(t, executor.ExecuteEnumTypeCreate(t.Context(), pool, at, cr, st, enumCreateBudget, enumCreateRetry))

	labels, owner, exists := enumTypeState(t, pool, schema, "mood")
	require.True(t, exists)
	assert.Equal(t, []string{"happy", "sad", "it's fine"}, labels)
	assert.Equal(t, cr.Role(), owner)
}

// With a create owner in the proof, the CREATE TYPE runs under SET LOCAL
// ROLE, so the type is born owned by that role.
func TestExecuteEnumTypeCreateWithOwner(t *testing.T) {
	pool, schema := newPool(t)
	owner := testutil.NewRole(t, pool, "NOLOGIN")
	// The role will own a type in the schema, so the schema is dropped
	// before the role.
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()),
			fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		assert.NoError(t, err)
	})
	_, err := pool.Exec(t.Context(), fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{schema}.Sanitize(), pgx.Identifier{owner}.Sanitize()))
	require.NoError(t, err)
	at, cr := mustCreateProofs(t, pool, schema, "mood", owner)
	require.True(t, cr.SetsRole())

	st := mustParse(t, fmt.Sprintf("CREATE TYPE %s.mood AS ENUM ('happy')", schema))
	require.NoError(t, executor.ExecuteEnumTypeCreate(t.Context(), pool, at, cr, st, enumCreateBudget, enumCreateRetry))

	_, typeOwner, exists := enumTypeState(t, pool, schema, "mood")
	require.True(t, exists)
	assert.Equal(t, owner, typeOwner)
}

// A session that takes the name after the absence proof was minted makes
// the CREATE TYPE fail with duplicate_object, returned as a collision: the
// type that took the name keeps its labels.
func TestExecuteEnumTypeCreateCollidesWithANameTakenAfterTheCheck(t *testing.T) {
	pool, schema := newPool(t)
	at, cr := mustCreateProofs(t, pool, schema, "mood", "")
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TYPE %s.mood AS ENUM ('sunny')", schema))
	require.NoError(t, err)

	err = executor.ExecuteEnumTypeCreate(t.Context(), pool, at, cr,
		mustParse(t, "CREATE TYPE mood AS ENUM ('happy')"), enumCreateBudget, enumCreateRetry)
	require.ErrorIs(t, err, executor.ErrCreateCollision)

	labels, _, exists := enumTypeState(t, pool, schema, "mood")
	require.True(t, exists)
	assert.Equal(t, []string{"sunny"}, labels)
}

// The executor re-verifies the proofs at the point of use (ST-7): a zero
// absence proof, a creation proof for another schema, and a statement that
// names another type or schema are refused before anything runs.
func TestExecuteEnumTypeCreateRefusesMismatchedProofs(t *testing.T) {
	pool, schema := newPool(t)
	other := testutil.NewSchema(t, pool)
	at, cr := mustCreateProofs(t, pool, schema, "mood", "")
	_, otherCR := mustCreateProofs(t, pool, other, "mood", "")

	for _, tc := range []struct {
		name string
		at   preflight.AbsentType
		cr   preflight.CreationRole
		sql  string
	}{
		{"zero absence proof", preflight.AbsentType{}, cr, "CREATE TYPE mood AS ENUM ('a')"},
		{"creation proof for another schema", at, otherCR, "CREATE TYPE mood AS ENUM ('a')"},
		{"statement names another type", at, cr, "CREATE TYPE weather AS ENUM ('a')"},
		{"statement names another schema", at, cr, fmt.Sprintf("CREATE TYPE %s.mood AS ENUM ('a')", other)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := executor.ExecuteEnumTypeCreate(t.Context(), pool, tc.at, tc.cr, mustParse(t, tc.sql), enumCreateBudget, enumCreateRetry)
			require.ErrorIs(t, err, executor.ErrInvariantViolation)
			for _, s := range []string{schema, other} {
				for _, name := range []string{"mood", "weather"} {
					_, _, exists := enumTypeState(t, pool, s, name)
					assert.False(t, exists, "%s.%s was created", s, name)
				}
			}
		})
	}
}

// ExecuteEnumTypeCreate runs only a CREATE TYPE ... AS ENUM.
func TestExecuteEnumTypeCreateRefusesAnotherStatementKind(t *testing.T) {
	pool, schema := newPool(t)
	at, cr := mustCreateProofs(t, pool, schema, "mood", "")
	err := executor.ExecuteEnumTypeCreate(t.Context(), pool, at, cr,
		mustParse(t, "ALTER TYPE mood ADD VALUE 'a'"), enumCreateBudget, enumCreateRetry)
	require.ErrorIs(t, err, executor.ErrInvariantViolation)
}
