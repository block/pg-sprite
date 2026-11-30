//go:build integration

package diffplan_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// A table the target lacks is planned from the file itself, but a file that
// reaches an extension schema can name an application's own object there as
// easily as an extension's. Planning a new table refuses a column default
// that resolves to the application's make_id() in that schema, so the
// reviewer sees the refusal the create would hit, and a new table that uses
// only the extension's own type still plans.
func TestPlanRefusesANewTableUsingANonExtensionObjectInAnExtensionSchema(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), `
		CREATE SCHEMA extensions;
		CREATE EXTENSION citext WITH SCHEMA extensions;
		CREATE FUNCTION extensions.make_id() RETURNS bigint LANGUAGE sql AS 'SELECT 1'`)
	require.NoError(t, err)

	plan := func(sql string) error {
		ds, err := statement.ParseDesired(sql)
		require.NoError(t, err)
		widened, err := ds.WithExtensionSchemas("extensions")
		require.NoError(t, err)
		report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: widened})
		if err == nil {
			require.NotNil(t, report.TableExists)
			assert.False(t, *report.TableExists)
		}
		return err
	}

	err = plan("CREATE TABLE notes (id bigint PRIMARY KEY DEFAULT make_id(), body citext)")
	refusal, ok := errors.AsType[*schemadiff.NonExtensionObjectError](err)
	require.True(t, ok, "want a refusal, got %v", err)
	assert.ErrorIs(t, err, schemadiff.ErrNonExtensionObject)
	assert.Equal(t, "extensions", refusal.Schema)
	assert.Equal(t, "function make_id()", refusal.Object)

	require.NoError(t, plan("CREATE TABLE notes (id bigint PRIMARY KEY, body citext)"))
}
