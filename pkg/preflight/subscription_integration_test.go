package preflight_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// A subscription that applies into a partition counts against a recursive
// change to its partitioned parent and not against one under ONLY, and
// against any change to the partition itself. One that applies into a
// partitioned parent routes its rows into the partitions, so it counts
// against any change to a partition too. A table no subscription writes,
// and one that does not exist, name none. A written table names the index
// the apply worker finds rows by: the primary key under REPLICA IDENTITY
// DEFAULT, with the constraint that owns it, or the index REPLICA IDENTITY
// USING INDEX selects.
func TestReadSubscriptions(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	publisherURL := testutil.NewDatabase(t, serverURL)
	publisher, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: publisherURL})
	require.NoError(t, err)
	t.Cleanup(publisher.Close)
	_, err = publisher.Exec(t.Context(), `
		CREATE TABLE public.events_a (id bigint PRIMARY KEY, kind text);
		CREATE TABLE public.orders (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.metrics (id bigint, region text);
		CREATE PUBLICATION pub_rows FOR TABLE public.events_a, public.orders, public.metrics`)
	require.NoError(t, err)

	subscriberURL := testutil.NewDatabase(t, serverURL)
	subscriber, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: subscriberURL})
	require.NoError(t, err)
	t.Cleanup(subscriber.Close)
	_, err = subscriber.Exec(t.Context(), `
		CREATE TABLE public.events (id bigint, kind text) PARTITION BY LIST (kind);
		CREATE TABLE public.events_a PARTITION OF public.events FOR VALUES IN ('a');
		CREATE TABLE public.orders (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.sibling (id bigint PRIMARY KEY);
		CREATE TABLE public.metrics (id bigint, region text) PARTITION BY LIST (region);
		CREATE TABLE public.metrics_eu PARTITION OF public.metrics FOR VALUES IN ('eu') PARTITION BY RANGE (id);
		CREATE TABLE public.metrics_eu_1 PARTITION OF public.metrics_eu FOR VALUES FROM (0) TO (1000);
		CREATE UNIQUE INDEX metrics_eu_1_id_key ON public.metrics_eu_1 (id);
		ALTER TABLE public.metrics_eu_1 ALTER COLUMN id SET NOT NULL, REPLICA IDENTITY USING INDEX metrics_eu_1_id_key`)
	require.NoError(t, err)
	testutil.Subscribe(t, publisher, subscriber, publisherURL, "sub_rows", "pub_rows")

	sub := []string{`"sub_rows"`}
	for table, want := range map[string]preflight.Subscriptions{
		"events":       {Tree: sub},
		"events_a":     {Tree: sub, Own: sub},
		"orders":       {Tree: sub, Own: sub, IdentityIndexes: []string{"orders_pkey"}, IdentityConstraints: []string{"orders_pkey"}},
		"sibling":      {},
		"missing":      {},
		"metrics":      {Tree: sub, Own: sub},
		"metrics_eu":   {Tree: sub, Own: sub},
		"metrics_eu_1": {Tree: sub, Own: sub, IdentityIndexes: []string{"metrics_eu_1_id_key"}},
	} {
		got, err := preflight.ReadSubscriptions(t.Context(), subscriber, "public", table)
		require.NoError(t, err, table)
		assert.Equal(t, want, got, table)
	}
}
