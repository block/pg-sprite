package diffplan_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/planner"
)

// A desired file that drops or retypes a column an updated_at trigger's
// function writes, as Hasura generates one, plans the change with the
// trigger named on the decision, line and all, so a reviewer sees that
// PostgreSQL will let the change break the trigger. A column no trigger
// function reads names nothing.
func TestPlanNamesTheTriggerWhoseFunctionReadsAChangedColumn(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()

	for _, tc := range []struct {
		name, desired string
		column        string
		reads         bool
	}{
		{
			name:    "a dropped column the function writes",
			desired: `CREATE TABLE orders (id bigint PRIMARY KEY, note text);`,
			column:  "updated_at",
			reads:   true,
		},
		{
			name:    "a retyped column the function writes",
			desired: `CREATE TABLE orders (id bigint PRIMARY KEY, note text, updated_at date);`,
			column:  "updated_at",
			reads:   true,
		},
		{
			name:    "a dropped column no function reads",
			desired: `CREATE TABLE orders (id bigint PRIMARY KEY, updated_at timestamptz);`,
			column:  "note",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := testutil.NewSchema(t, pool)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, note text, updated_at timestamptz);
				CREATE FUNCTION %[1]s.set_current_timestamp_updated_at() RETURNS trigger AS $$
				DECLARE
				  _new record;
				BEGIN
				  _new := NEW;
				  _new."updated_at" = NOW();
				  RETURN _new;
				END;
				$$ LANGUAGE plpgsql;
				CREATE TRIGGER set_orders_updated_at BEFORE UPDATE ON %[1]s.orders
					FOR EACH ROW EXECUTE FUNCTION %[1]s.set_current_timestamp_updated_at();`, schema))
			require.NoError(t, err)

			report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: parseDesired(t, tc.desired)})
			require.NoError(t, err)
			require.Len(t, report.Statements, 1)
			require.Len(t, report.Statements[0].Decisions, 1)
			d := report.Statements[0].Decisions[0]
			assert.Contains(t, d.Operation, tc.column)
			assert.Empty(t, d.UncheckedTriggers)
			if !tc.reads {
				assert.Empty(t, d.TriggerReads)
				return
			}
			trigger := fmt.Sprintf(`"set_orders_updated_at" ON "%[1]s"."orders" (function "%[1]s"."set_current_timestamp_updated_at"() line 6)`, schema)
			assert.Equal(t, []string{trigger}, d.TriggerReads)
			assert.NotEqual(t, planner.RouteRefuse, d.Route, "the read does not change the route")

			raw, err := json.Marshal(d)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `"trigger_reads":[`)
		})
	}
}
