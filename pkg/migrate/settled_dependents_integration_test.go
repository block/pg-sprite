package migrate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A column the file renames, with a unique constraint over it that the file
// moves to the new column, plans as an added column, the constraint replaced
// in place, and the old column dropped last. By the time the drop runs the
// constraint reads the new column, and an index the file no longer declares
// is dropped already, so the drop lists neither. A dependent nothing earlier
// drops, the sequence a dropped serial column owns, is still listed. The run
// executes with those lists, the constraint keeps its new definition, and a
// re-plan is empty.
func TestRunDesiredDropColumnListsOnlyWhatStillGoesWithIt(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.t (
		    id bigint PRIMARY KEY,
		    "Name" text,
		    "Email" text,
		    legacy bigserial,
		    CONSTRAINT "AK_t_Name_Email" UNIQUE ("Name", "Email")
		);
		CREATE INDEX "IX_t_Name" ON %[1]s.t ("Name");
		INSERT INTO %[1]s.t VALUES (1, 'a', 'a@example.com'), (2, 'b', 'b@example.com')`, schema))
	require.NoError(t, err)
	desired := `CREATE TABLE t (
    id bigint PRIMARY KEY,
    "Email" text,
    "FullName" text,
    CONSTRAINT "AK_t_Name_Email" UNIQUE ("FullName", "Email")
);`

	reviewed := plannedDrop(t, pool, schema, desired)
	dropOf := func(column string) plan.Statement {
		t.Helper()
		for _, st := range reviewed.Statements {
			if st.Drops != nil && st.Drops.Name == column {
				return st
			}
		}
		require.Failf(t, "no drop", "the plan does not drop column %s", column)
		return plan.Statement{}
	}
	assert.Empty(t, dropOf("Name").Drops.Dependents,
		"the constraint is replaced and the index dropped before the column drop runs")
	legacy := dropOf("legacy").Drops.Dependents
	require.Len(t, legacy, 1)
	assert.Contains(t, legacy[0], "owned sequence "+schema+".t_legacy_seq")

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema: schema, Desired: parseDesired(t, desired),
		ExpectedFingerprint: reviewed.Fingerprint, AllowDestructive: schema + ".t",
	}, runOptions())
	require.NoError(t, err)
	require.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s", res.Detail)

	var def string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT pg_catalog.pg_get_constraintdef(c.oid) FROM pg_catalog.pg_constraint c
		WHERE c.conrelid = ($1 || '.t')::pg_catalog.regclass AND c.conname = 'AK_t_Name_Email'`, schema).Scan(&def))
	assert.Equal(t, `UNIQUE ("FullName", "Email")`, def)

	again := plannedDrop(t, pool, schema, desired)
	assert.Empty(t, again.Statements, "the renamed column converges")
}
