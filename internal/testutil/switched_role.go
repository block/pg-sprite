package testutil

import (
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// SwitchedRoleURL is serverURL with the role connection parameter set, so
// every session opened from it logs in as the URL's user and then runs as
// role, as a login hook's SET ROLE or a pooler's role mapping does. The
// parameter is set through the parsed URL, and pgx's own parse confirms it
// reaches the startup packet. serverURL must be in URL form
// (postgres://...), which StartPostgres and NewDatabase always return.
func SwitchedRoleURL(t *testing.T, serverURL, role string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err, "parse server URL")
	query := u.Query()
	query.Set("role", role)
	u.RawQuery = query.Encode()
	switched := u.String()
	parsed, err := pgx.ParseConfig(switched)
	require.NoError(t, err, "parse the switched-role URL")
	require.Equal(t, role, parsed.RuntimeParams["role"], "the role parameter rides the startup packet")
	return switched
}
