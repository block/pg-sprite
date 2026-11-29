package diffplan_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/planner"
)

// On a logical replication subscriber, a desired file that drops a column
// the publisher still sends names the subscription whose replication the
// drop stops, and one that adds a unique index names it as one a later
// row can stall; neither changes the route, since the subscriber cannot
// see whether the publisher has already changed. A nullable column, which
// the subscriber can take before the publisher sends it, names nothing.
func TestPlanNamesTheSubscriptionsAChangeStops(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	publisherURL := testutil.NewDatabase(t, serverURL)
	publisher, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: publisherURL})
	require.NoError(t, err)
	t.Cleanup(publisher.Close)
	const table = `CREATE TABLE public.orders (id bigint PRIMARY KEY, note text, kind text)`
	_, err = publisher.Exec(t.Context(), table+`; CREATE PUBLICATION pub_orders FOR TABLE public.orders`)
	require.NoError(t, err)

	subscriberURL := testutil.NewDatabase(t, serverURL)
	subscriber, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: subscriberURL})
	require.NoError(t, err)
	t.Cleanup(subscriber.Close)
	_, err = subscriber.Exec(t.Context(), table)
	require.NoError(t, err)
	testutil.Subscribe(t, publisher, subscriber, publisherURL, "sub_orders", "pub_orders")

	sub := []string{`"sub_orders"`}
	for _, tc := range []struct {
		name, desired       string
		stops, mayStall     []string
		operation, jsonName string
	}{
		{
			name:      "a dropped column",
			desired:   `CREATE TABLE orders (id bigint PRIMARY KEY, kind text);`,
			stops:     sub,
			operation: "DROP COLUMN note",
			jsonName:  `"stops_subscriptions":["\"sub_orders\""]`,
		},
		{
			name: "a unique index",
			desired: `CREATE TABLE orders (id bigint PRIMARY KEY, note text, kind text);
				CREATE UNIQUE INDEX orders_kind_key ON orders (kind);`,
			mayStall:  sub,
			operation: "CREATE INDEX",
			jsonName:  `"may_stall_subscriptions":["\"sub_orders\""]`,
		},
		{
			name:      "a nullable column",
			desired:   `CREATE TABLE orders (id bigint PRIMARY KEY, note text, kind text, extra text);`,
			operation: "ADD COLUMN extra",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := diffplan.Plan(t.Context(), subscriber, diffplan.Request{Schema: "public", Desired: parseDesired(t, tc.desired)})
			require.NoError(t, err)
			require.Len(t, report.Statements, 1)
			require.Len(t, report.Statements[0].Decisions, 1)
			d := report.Statements[0].Decisions[0]
			assert.Contains(t, d.Operation, tc.operation)
			assert.Equal(t, tc.stops, d.StopsSubscriptions)
			assert.Equal(t, tc.mayStall, d.MayStallSubscriptions)
			assert.NotEqual(t, planner.RouteRefuse, d.Route, "the subscription does not change the route")
			if tc.jsonName != "" {
				raw, err := json.Marshal(d)
				require.NoError(t, err)
				assert.Contains(t, string(raw), tc.jsonName)
			}
		})
	}
}
