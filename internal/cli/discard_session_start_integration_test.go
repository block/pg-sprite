package cli

import (
	neturl "net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The role owns orders and ran the offline retype of qty itself, logging in
// directly, and the run stopped while it verified: its shadow, its write
// fence, and its row stand. Discard is then run over a URL that logs in as
// the admin and switches to the role through the role connection
// parameter. The role lacks pg_read_all_stats, so the discard's lock
// session cannot read when it started and cannot tell itself from another
// holder: discard is refused with table-lock-unconfirmed and exit 2 before
// the lock is taken, and drops nothing.
func TestDiscardRefusesALockSessionThatCannotReadItsOwnStart(t *testing.T) {
	serverURL := testutil.StartPostgres(t)
	f, role, admin := newRoleDiscardFixture(t, serverURL, "LOGIN NOREPLICATION")
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	// The admin is not a superuser on every fixture, so it takes membership
	// in the role to switch to it; the role is still no member of the
	// admin, so a session switched to it cannot read its own start.
	var adminRole string
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT current_user").Scan(&adminRole))
	_, err := admin.Exec(t.Context(), `GRANT `+pgx.Identifier{role}.Sanitize()+` TO `+pgx.Identifier{adminRole}.Sanitize())
	require.NoError(t, err)

	report, err := runDiscard(t, testutil.SwitchedRoleURL(t, adminURL(t, f.url, serverURL), role), f.table())
	require.ErrorIs(t, err, verdict.ErrRefused, "a refusal exits with the refusal code")
	assert.Equal(t, discardOutcomeRefused, report.Outcome)
	assert.Equal(t, string(executor.CodeTableLockUnconfirmed), report.Cause)
	assert.Empty(t, report.RowPhase)
	assert.Empty(t, report.Shadow)
	assert.False(t, report.WriteFence)

	assert.True(t, f.relationPresent(t, stopped.ShadowTable), "the shadow stands")
	row, found := f.row(t)
	require.True(t, found, "the row stands")
	assert.Equal(t, checkpoint.PhaseVerifying, row.Phase)
	var fenced *pgconn.PgError
	require.ErrorAs(t, f.insertOrder(t, 1001), &fenced, "the fence stands")
	assert.Equal(t, "55006", fenced.Code)
	f.assertSourceUntouched(t, 1000)
}

// adminURL is databaseURL logging in with serverURL's credentials, the
// admin's, rather than its own.
func adminURL(t *testing.T, databaseURL, serverURL string) string {
	t.Helper()
	database, err := neturl.Parse(databaseURL)
	require.NoError(t, err)
	server, err := neturl.Parse(serverURL)
	require.NoError(t, err)
	database.User = server.User
	return database.String()
}
