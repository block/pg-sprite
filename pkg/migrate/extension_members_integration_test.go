package migrate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An app keeps citext in an extensions schema beside its own make_id()
// function there. A desired file whose default calls make_id() through that
// extension schema is refused as a file to correct, for a table that exists
// and for one that does not, so automation tells it from a failed run and
// nothing changes on the target.
func TestRunDesiredRefusesAnApplicationObjectInAnExtensionSchema(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.NewDatabase(t, testutil.StartPostgres(t))})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE SCHEMA extensions;
		CREATE EXTENSION citext WITH SCHEMA extensions;
		CREATE FUNCTION extensions.make_id() RETURNS bigint LANGUAGE sql AS 'SELECT 1';
		CREATE TABLE %s.notes (id bigint PRIMARY KEY, body extensions.citext)`, schema))
	require.NoError(t, err)

	for _, table := range []string{"notes", "drafts"} {
		t.Run(table, func(t *testing.T) {
			ds, err := parseDesired(t, fmt.Sprintf("CREATE TABLE %s (id bigint PRIMARY KEY DEFAULT make_id(), body citext)", table)).WithExtensionSchemas("extensions")
			require.NoError(t, err)

			res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: ds}, runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
			assert.Equal(t, verdict.ClassByDesign, res.Class)
			assert.Contains(t, res.Detail, fmt.Sprintf("%v: function make_id() in schema extensions", schemadiff.ErrNonExtensionObject))
			assert.Empty(t, res.Verdicts)
		})
	}

	live, err := schemadiff.Introspect(t.Context(), pool, schema, "notes")
	require.NoError(t, err)
	assert.Empty(t, live.Columns[0].Default, "the live table keeps its columns")
	_, err = schemadiff.Introspect(t.Context(), pool, schema, "drafts")
	require.ErrorIs(t, err, schemadiff.ErrTableNotFound, "a refused plan creates nothing")
}
