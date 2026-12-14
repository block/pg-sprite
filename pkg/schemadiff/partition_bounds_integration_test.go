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

// eventsPartitions is the desired partitions file both tests below plan:
// one partition the live events parent lacks.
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
	t.Cleanup(func() {
		// The role's grants live in this database; dropping them lets the
		// role's own cleanup, which runs after this one, drop the role.
		_, err := admin.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+quotedRole)
		assert.NoError(t, err)
	})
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

	roleURL := mustParseURL(t, databaseURL)
	roleURL.User = url.UserPassword(role, "no-temporary")
	rolePool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: roleURL.String()})
	require.NoError(t, err)
	t.Cleanup(rolePool.Close)

	err = planEventsPartitions(t, rolePool, schema)
	require.ErrorIs(t, err, schemadiff.ErrPartitionScratchUnavailable)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the server's error stays reachable")
	assert.Equal(t, "42501", pgErr.Code, "insufficient_privilege")
}

// A server that accepts no writes, as a hot standby does, cannot create the
// temporary copy either, and the plan fails with the same typed error. A
// read-only session stands in for the standby: both refuse the CREATE with
// read_only_sql_transaction.
func TestPartitionChangesOnAServerThatAcceptsNoWrites(t *testing.T) {
	databaseURL, _, schema := newEventsParent(t)
	readOnlyURL := mustParseURL(t, databaseURL)
	query := readOnlyURL.Query()
	query.Set("default_transaction_read_only", "on")
	readOnlyURL.RawQuery = query.Encode()
	readOnly, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: readOnlyURL.String()})
	require.NoError(t, err)
	t.Cleanup(readOnly.Close)

	err = planEventsPartitions(t, readOnly, schema)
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
