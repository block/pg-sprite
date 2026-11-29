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
// against any change to the partition itself. A table no subscription
// writes, and one that does not exist, name none.
func TestReadSubscriptions(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=logical")
	publisherURL := testutil.NewDatabase(t, serverURL)
	publisher, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: publisherURL})
	require.NoError(t, err)
	t.Cleanup(publisher.Close)
	_, err = publisher.Exec(t.Context(), `
		CREATE TABLE public.events_a (id bigint PRIMARY KEY, kind text);
		CREATE TABLE public.orders (id bigint PRIMARY KEY, note text);
		CREATE PUBLICATION pub_rows FOR TABLE public.events_a, public.orders`)
	require.NoError(t, err)

	subscriberURL := testutil.NewDatabase(t, serverURL)
	subscriber, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: subscriberURL})
	require.NoError(t, err)
	t.Cleanup(subscriber.Close)
	_, err = subscriber.Exec(t.Context(), `
		CREATE TABLE public.events (id bigint, kind text) PARTITION BY LIST (kind);
		CREATE TABLE public.events_a PARTITION OF public.events FOR VALUES IN ('a');
		CREATE TABLE public.orders (id bigint PRIMARY KEY, note text);
		CREATE TABLE public.sibling (id bigint PRIMARY KEY)`)
	require.NoError(t, err)
	testutil.Subscribe(t, publisher, subscriber, publisherURL, "sub_rows", "pub_rows")

	sub := []string{`"sub_rows"`}
	for table, want := range map[string]preflight.Subscriptions{
		"events":   {Tree: sub},
		"events_a": {Tree: sub, Own: sub},
		"orders":   {Tree: sub, Own: sub},
		"sibling":  {},
		"missing":  {},
	} {
		got, err := preflight.ReadSubscriptions(t.Context(), subscriber, "public", table)
		require.NoError(t, err, table)
		assert.Equal(t, want, got, table)
	}
}
