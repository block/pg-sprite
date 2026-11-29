package diffplan_test

import (
	"context"

	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
)

// On a publisher whose FOR ALL TABLES publication a pgoutput slot may be
// reading, a desired file that adds a column, or creates a new table,
// names the publication and the slot, since a native subscriber without
// the column or the table stops replicating; neither changes the route. A
// desired file that only drops a column, which a subscriber takes as it
// is, names neither.
func TestPlanNamesThePublicationsANewColumnReaches(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	databaseURL := testutil.NewDatabase(t, serverURL)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: databaseURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `
		CREATE TABLE public.orders (id bigint PRIMARY KEY, note text);
		CREATE PUBLICATION pub_all FOR ALL TABLES`)
	require.NoError(t, err)
	// Slot names are server-wide, and packages can share one server, so
	// this test's slot has a name of its own.
	_, err = pool.Exec(t.Context(), `SELECT pg_create_logical_replication_slot('sub_plan_publishing', 'pgoutput')`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot('sub_plan_publishing')`)
		assert.NoError(t, err)
	})

	publications, slots := []string{`"pub_all"`}, []string{`"sub_plan_publishing"`}
	for _, tc := range []struct {
		name, desired string
		kind          statement.OpKind
		reached       bool
	}{
		{"an added column", `CREATE TABLE orders (id bigint PRIMARY KEY, note text, placed date);`, statement.OpAddColumn, true},
		{"a new table", `CREATE TABLE refunds (id bigint PRIMARY KEY, amount numeric);`, statement.OpCreateTable, true},
		{"a dropped column", `CREATE TABLE orders (id bigint PRIMARY KEY);`, statement.OpDropColumn, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: "public", Desired: parseDesired(t, tc.desired)})
			require.NoError(t, err)
			require.Len(t, report.Statements, 1)
			require.Len(t, report.Statements[0].Decisions, 1)
			d := report.Statements[0].Decisions[0]
			assert.Equal(t, tc.kind, d.Kind)
			assert.NotEqual(t, planner.RouteRefuse, d.Route, "the publication does not change the route")
			if !tc.reached {
				assert.Empty(t, d.ReplicatingPublications)
				assert.Empty(t, d.ReplicationSlots)
				return
			}
			assert.Equal(t, publications, d.ReplicatingPublications)
			assert.Equal(t, slots, d.ReplicationSlots)
			raw, err := json.Marshal(d)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `"replicating_publications":["\"pub_all\""],"replication_slots":["\"sub_plan_publishing\""]`)
		})
	}
}
