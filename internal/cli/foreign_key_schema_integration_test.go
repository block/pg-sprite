package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An app's profiles table references users in an auth schema it does not
// manage. diff refuses the file until --foreign-key-schema names auth, then
// plans the new table with the reference as the file wrote it, and migrate
// --desired with the same flag creates it, binding the key to the live
// auth.users.
func TestForeignKeySchemaLetsDiffAndMigrateReachAnotherSchema(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	auth := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.users (id uuid PRIMARY KEY)", auth))
	require.NoError(t, err)
	file := fmt.Sprintf("CREATE TABLE profiles (id uuid PRIMARY KEY REFERENCES %s.users (id), username text);", auth)
	path := filepath.Join(t.TempDir(), "profiles.sql")
	require.NoError(t, os.WriteFile(path, []byte(file), 0600))

	diff := func(args ...string) (string, error) {
		root := New("test")
		parser, err := kong.New(root, kong.Vars{"version": "test"})
		require.NoError(t, err)
		_, err = parser.Parse(append([]string{"diff", "--url", url, "--schema", schema, "--desired", path, "--json"}, args...))
		require.NoError(t, err)
		var out strings.Builder
		err = root.Diff.run(t.Context(), &out)
		return out.String(), err
	}

	out, err := diff()
	require.ErrorIs(t, err, verdict.ErrRefused)
	var refusal struct {
		Reason string `json:"reason"`
		Detail string `json:"detail"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &refusal))
	assert.Equal(t, string(verdict.ReasonUnsupportedStatement), refusal.Reason)
	assert.Contains(t, refusal.Detail, fmt.Sprintf("schema %q is not one this plan may reach (list it in ForeignKeySchemas, or pass --foreign-key-schema)", auth))

	out, err = diff("--foreign-key-schema", auth)
	require.NoError(t, err)
	assert.Contains(t, out, fmt.Sprintf("REFERENCES %s.users (id)", auth))

	var result migrate.DesiredResult
	var run strings.Builder
	require.NoError(t, desiredCommand(t, url, schema, file, "--foreign-key-schema", auth).run(t.Context(), &run))
	require.NoError(t, json.Unmarshal([]byte(run.String()), &result))
	require.Equal(t, verdict.OutcomeExecuted, result.Outcome, result.Detail)
	live, err := schemadiff.Introspect(t.Context(), pool, schema, "profiles")
	require.NoError(t, err)
	var refs []string
	for _, con := range live.Constraints {
		if con.References != nil {
			refs = append(refs, con.References.Schema+"."+con.References.Table)
		}
	}
	assert.Equal(t, []string{auth + ".users"}, refs)
}
