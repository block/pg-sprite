package migrate_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// parseSequence parses a desired sequence file.
func parseSequence(t *testing.T, sql string) statement.DesiredSequence {
	t.Helper()
	file, err := statement.ParseDesiredFile(sql)
	require.NoError(t, err)
	desired, ok := file.Sequence()
	require.True(t, ok, "the file declares a sequence")
	return desired
}

// A desired sequence file for a sequence the schema lacks plans one native
// CREATE SEQUENCE that spells out every parameter. The run creates it with
// exactly those parameters, the sequence hands out its declared start first,
// and a second run finds nothing to do and leaves the sequence where it was.
func TestRunDesiredSequenceCreatesAMissingSequence(t *testing.T) {
	pool := enumPool(t)
	schema := testutil.NewSchema(t, pool)
	desired := parseSequence(t, "CREATE SEQUENCE search_index_version AS BIGINT START WITH 10000000000000000;")

	report, err := diffplan.PlanSequence(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	assert.Equal(t, "search_index_version", report.Sequence)
	assert.Empty(t, report.Table)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	st := report.Statements[0]
	assert.Equal(t, fmt.Sprintf("CREATE SEQUENCE %s.search_index_version AS bigint INCREMENT 1 MINVALUE 1 MAXVALUE %d START 10000000000000000 CACHE 1 NO CYCLE",
		schema, int64(math.MaxInt64)), st.SQL)
	assert.Equal(t, schemadiff.ChangeCreateSequence, st.Kind)
	assert.Equal(t, planner.RouteNative, st.Route)
	assert.Equal(t, router.BackendNative, st.Backend)
	assert.False(t, st.Destructive)

	res, err := migrate.RunDesiredSequence(t.Context(), pool,
		migrate.SequenceRequest{Schema: schema, Desired: desired, ExpectedFingerprint: report.Fingerprint}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	require.Len(t, res.Verdicts, 1)
	assert.Contains(t, res.Verdicts[0].Detail, "created sequence "+schema+".search_index_version")

	live, err := schemadiff.IntrospectSequence(t.Context(), pool, schema, "search_index_version")
	require.NoError(t, err)
	assert.Equal(t, desired.Params(), live.Params)
	var next int64
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf("SELECT nextval('%s.search_index_version')", schema)).Scan(&next))
	assert.Equal(t, int64(10000000000000000), next)

	again, err := migrate.RunDesiredSequence(t.Context(), pool,
		migrate.SequenceRequest{Schema: schema, Desired: desired}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
	assert.Empty(t, again.Plan.Statements)
	assert.Contains(t, again.Detail, "already converged")
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf("SELECT nextval('%s.search_index_version')", schema)).Scan(&next))
	assert.Equal(t, int64(10000000000000001), next, "a converged run leaves the sequence where it was")
}

// A live sequence whose parameters differ from its file, or that is
// unlogged, is refused for the direct operator, naming what differs. A live
// sequence a column owns is refused by design, naming the column whose
// table's file declares it, even when it is unlogged with its table, and a name a table holds is a capability
// boundary. No run touches the live relation. A server older than
// unlogged sequences refuses to create one, so it has none to refuse.
func TestRunDesiredSequenceRefusesWhatItCannotConverge(t *testing.T) {
	pool := enumPool(t)
	var version int
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int").Scan(&version))
	const unloggedSequencesSince = 150000
	tests := []struct {
		name    string
		fixture string
		file    string
		detail  string
		class   verdict.Class
		owner   verdict.Owner
		// since is the server_version_num the fixture needs; 0 is any.
		since int
	}{
		{"parameters differ", `CREATE SEQUENCE %s.counter START 5 CACHE 10`,
			`CREATE SEQUENCE counter START 5;`,
			"cache 10 (file: 1)", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator, 0},
		{"the live sequence is unlogged", `CREATE UNLOGGED SEQUENCE %s.counter`,
			`CREATE SEQUENCE counter;`,
			"is unlogged and its file declares a logged sequence", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator,
			unloggedSequencesSince},
		{"a serial column owns it", `CREATE TABLE %s.t (id serial)`,
			`CREATE SEQUENCE t_id_seq AS integer;`,
			".t.id, so that table's file declares it", verdict.ClassByDesign, "", 0},
		{"a serial column of an unlogged table owns it", `CREATE UNLOGGED TABLE %s.t (id serial)`,
			`CREATE SEQUENCE t_id_seq AS integer;`,
			".t.id, so that table's file declares it", verdict.ClassByDesign, "", 0},
		{"an identity column owns it", `CREATE TABLE %s.t (id bigint GENERATED ALWAYS AS IDENTITY)`,
			`CREATE SEQUENCE t_id_seq;`,
			".t.id, so that table's file declares it", verdict.ClassByDesign, "", 0},
		{"OWNED BY attaches it", `CREATE TABLE %[1]s.t (id bigint); CREATE SEQUENCE %[1]s.counter OWNED BY %[1]s.t.id`,
			`CREATE SEQUENCE counter;`,
			".t.id, so that table's file declares it", verdict.ClassByDesign, "", 0},
		{"a table holds the name", `CREATE TABLE %s.counter (id int)`,
			`CREATE SEQUENCE counter;`,
			"is a relation that is not a sequence", verdict.ClassCapabilityBoundary, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := testutil.NewSchema(t, pool)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(tt.fixture, schema))
			if version < tt.since {
				require.Error(t, err, "a server older than %d refuses the fixture", tt.since)
				return
			}
			require.NoError(t, err)
			desired := parseSequence(t, tt.file)

			_, err = diffplan.PlanSequence(t.Context(), pool, schema, desired)
			require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange)

			res, err := migrate.RunDesiredSequence(t.Context(), pool,
				migrate.SequenceRequest{Schema: schema, Desired: desired}, runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
			assert.Equal(t, tt.class, res.Class)
			assert.Equal(t, tt.owner, res.Owner)
			assert.Contains(t, res.Detail, tt.detail)
			assert.Contains(t, res.Detail, "nothing was planned or executed")
			assert.Empty(t, res.Verdicts)
		})
	}
}

// A standalone type at the sequence's name collides with the sequence's row
// type, so the plan refuses the name as occupied rather than planning a
// create the server would reject.
func TestPlanSequenceRefusesANameATypeHolds(t *testing.T) {
	pool := enumPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TYPE %s.counter AS ENUM ('a')", schema))
	require.NoError(t, err)

	_, err = diffplan.PlanSequence(t.Context(), pool, schema, parseSequence(t, "CREATE SEQUENCE counter;"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "counter")
}
