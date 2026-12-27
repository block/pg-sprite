package schemadiff_test

import (
	"context"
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
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// eventsPartitions is the desired partitions file the tests below plan:
// one partition, which the events parent lacks until a test creates it.
const eventsPartitions = `CREATE TABLE events_2026_01 PARTITION OF events
	FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');`

// newEventsParent creates, in its own database, a schema holding the
// partitioned events table with no partitions, and returns the database's
// URL, an administrator's pool on it, and the schema.
func newEventsParent(t *testing.T) (string, *pgxpool.Pool, string) {
	t.Helper()
	databaseURL := testutil.NewDatabase(t, testutil.StartPostgres(t))
	admin, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	schema := testutil.NewSchema(t, admin)
	_, err = admin.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.events (
			id      bigint NOT NULL,
			created date   NOT NULL
		) PARTITION BY RANGE (created)`, schema))
	require.NoError(t, err)
	return databaseURL, admin, schema
}

// planEventsPartitions plans eventsPartitions against schema.events
// through pool.
func planEventsPartitions(t *testing.T, pool *pgxpool.Pool, schema string) error {
	t.Helper()
	file, err := statement.ParseDesiredFile(eventsPartitions)
	require.NoError(t, err)
	desired, ok := file.Partitions()
	require.True(t, ok, "the file is a partitions file")
	_, _, err = schemadiff.PartitionChanges(t.Context(), pool, schema, desired)
	return err
}

// Planning a partitions file builds the declared bounds on a temporary copy
// of the parent, so a role whose TEMPORARY on the database was revoked
// cannot plan one, even a plan that would only read. The plan fails with
// the typed error naming the fix, and the server's own error stays
// reachable beneath it. The role has everything else planning reads: USAGE
// on the schema and SELECT on the parent, which the copy's LIKE needs. The
// test has a database of its own, so revoking TEMPORARY from PUBLIC there
// touches no other test.
func TestPartitionChangesWithoutTemporaryPrivilege(t *testing.T) {
	databaseURL, admin, schema := newEventsParent(t)
	database := pgx.Identifier{strings.TrimPrefix(mustParseURL(t, databaseURL).Path, "/")}.Sanitize()
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD 'no-temporary'")
	quotedRole := pgx.Identifier{role}.Sanitize()
	revokeOnCleanup(t, admin, fmt.Sprintf(`
		REVOKE SELECT ON %[1]s.events FROM %[2]s;
		REVOKE USAGE ON SCHEMA %[1]s FROM %[2]s`, schema, quotedRole))
	_, err := admin.Exec(t.Context(), fmt.Sprintf(`
		REVOKE TEMPORARY ON DATABASE %[1]s FROM PUBLIC;
		REVOKE TEMPORARY ON DATABASE %[1]s FROM %[2]s;
		GRANT USAGE ON SCHEMA %[3]s TO %[2]s;
		GRANT SELECT ON %[3]s.events TO %[2]s`, database, quotedRole, schema))
	require.NoError(t, err)
	// A session that cannot revoke TEMPORARY, as on a managed server whose
	// test user does not own the database, leaves the role able to create
	// temporary tables, so there is nothing to test.
	var temporary bool
	require.NoError(t, admin.QueryRow(t.Context(),
		`SELECT pg_catalog.has_database_privilege($1, pg_catalog.current_database(), 'TEMPORARY')`, role).Scan(&temporary))
	if temporary {
		t.Skip("this session cannot revoke TEMPORARY on the database")
	}

	err = planEventsPartitions(t, poolAs(t, databaseURL, role, "no-temporary"), schema)
	require.ErrorIs(t, err, schemadiff.ErrPartitionScratchUnavailable)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the server's error stays reachable")
	assert.Equal(t, "42501", pgErr.Code, "insufficient_privilege")
}

// The temporary copy is built with LIKE, which reads the parent, so a role
// that can create temporary tables but has no SELECT on the parent cannot
// plan a partitions file either, and gets the same typed error.
func TestPartitionChangesWithoutSelectOnTheParent(t *testing.T) {
	databaseURL, admin, schema := newEventsParent(t)
	role := testutil.NewRole(t, admin, "LOGIN PASSWORD 'no-select'")
	quotedRole := pgx.Identifier{role}.Sanitize()
	revokeOnCleanup(t, admin, fmt.Sprintf(`REVOKE USAGE ON SCHEMA %s FROM %s`, schema, quotedRole))
	_, err := admin.Exec(t.Context(), fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, quotedRole))
	require.NoError(t, err)

	err = planEventsPartitions(t, poolAs(t, databaseURL, role, "no-select"), schema)
	require.ErrorIs(t, err, schemadiff.ErrPartitionScratchUnavailable)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the server's error stays reachable")
	assert.Equal(t, "42501", pgErr.Code, "insufficient_privilege")
}

// The temporary copy is built before the plan knows whether any partition
// is missing, so a rerun of a file the parent already satisfies needs a
// server that accepts writes too. The administrator plans nothing for the
// file; a read-only session cannot plan it at all.
func TestPartitionChangesWithNothingToPlanStillNeedsTheTemporaryCopy(t *testing.T) {
	databaseURL, admin, schema := newEventsParent(t)
	_, err := admin.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events_2026_01 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2026-02-01')`, schema))
	require.NoError(t, err)
	file, err := statement.ParseDesiredFile(eventsPartitions)
	require.NoError(t, err)
	desired, ok := file.Partitions()
	require.True(t, ok, "the file is a partitions file")
	changes, _, err := schemadiff.PartitionChanges(t.Context(), admin, schema, desired)
	require.NoError(t, err)
	require.Empty(t, changes, "the parent already holds every declared partition")

	err = planEventsPartitions(t, readOnlyPool(t, databaseURL), schema)
	require.ErrorIs(t, err, schemadiff.ErrPartitionScratchUnavailable)
}

// readOnlyPool connects to databaseURL with every transaction read-only,
// which refuses the temporary copy's CREATE the way a hot standby does.
func readOnlyPool(t *testing.T, databaseURL string) *pgxpool.Pool {
	t.Helper()
	readOnlyURL := mustParseURL(t, databaseURL)
	query := readOnlyURL.Query()
	query.Set("default_transaction_read_only", "on")
	readOnlyURL.RawQuery = query.Encode()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: readOnlyURL.String()})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// revokeOnCleanup runs revokes, the statements that undo the grants a test
// made to its throwaway role, when the test ends, so the role's own cleanup,
// which runs after this one, can drop the role. Revoking by name works for
// the grantor without superuser, which DROP OWNED BY does not.
func revokeOnCleanup(t *testing.T, admin *pgxpool.Pool, revokes string) {
	t.Helper()
	t.Cleanup(func() {
		_, err := admin.Exec(context.WithoutCancel(t.Context()), revokes)
		assert.NoError(t, err)
	})
}

// poolAs connects to databaseURL as role with password.
func poolAs(t *testing.T, databaseURL, role, password string) *pgxpool.Pool {
	t.Helper()
	roleURL := mustParseURL(t, databaseURL)
	roleURL.User = url.UserPassword(role, password)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: roleURL.String()})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// A server that accepts no writes, as a hot standby does, cannot create the
// temporary copy either, and the plan fails with the same typed error. A
// read-only session stands in for the standby: both refuse the CREATE with
// read_only_sql_transaction.
func TestPartitionChangesOnAServerThatAcceptsNoWrites(t *testing.T) {
	databaseURL, _, schema := newEventsParent(t)

	err := planEventsPartitions(t, readOnlyPool(t, databaseURL), schema)
	require.ErrorIs(t, err, schemadiff.ErrPartitionScratchUnavailable)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the server's error stays reachable")
	assert.Equal(t, "25006", pgErr.Code, "read_only_sql_transaction")
}

// mustParseURL parses the URL-form DSN testutil hands out.
func mustParseURL(t *testing.T, dsn string) *url.URL {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	return u
}
