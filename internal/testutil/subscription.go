package testutil

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slotReleaseDeadline bounds the wait for a dropped subscription's apply
// worker to release its slot on the publisher.
const slotReleaseDeadline = 10 * time.Second

// Subscribe creates the subscription name in the subscriber database,
// applying publication from the publisher database at publisherURL on the
// same cluster, which needs wal_level=logical (StartPostgresWithSettings).
// Same-cluster replication needs its slot created ahead of the
// subscription, so Subscribe creates it, and the subscription copies no
// data. The tables the publication publishes must already exist on both
// sides. Cleanup drops the subscription and then its slot.
func Subscribe(t *testing.T, publisher, subscriber *pgxpool.Pool, publisherURL, name, publication string) {
	t.Helper()
	_, err := publisher.Exec(t.Context(), `SELECT pg_create_logical_replication_slot($1, 'pgoutput')`, name)
	require.NoError(t, err, "create the slot of subscription %s", name)
	ident := pgx.Identifier{name}.Sanitize()
	_, err = subscriber.Exec(t.Context(), fmt.Sprintf(`
		CREATE SUBSCRIPTION %s
			CONNECTION '%s'
			PUBLICATION %s
			WITH (create_slot = false, slot_name = '%s', copy_data = false)`,
		ident, SameClusterConnInfo(t, publisherURL), pgx.Identifier{publication}.Sanitize(), strings.ReplaceAll(name, "'", "''")))
	require.NoError(t, err, "create subscription %s", name)
	t.Cleanup(func() {
		// The subscription is detached from its slot before it is dropped so
		// the drop needs no publisher connection. Disabling only signals the
		// apply worker to exit, and the publisher's walsender keeps the slot
		// active until that worker's connection closes, so the slot is
		// dropped once it is released rather than racing the worker.
		ctx := context.WithoutCancel(t.Context())
		for _, sql := range []string{
			`ALTER SUBSCRIPTION ` + ident + ` DISABLE`,
			`ALTER SUBSCRIPTION ` + ident + ` SET (slot_name = NONE)`,
			`DROP SUBSCRIPTION ` + ident,
		} {
			_, err := subscriber.Exec(ctx, sql)
			assert.NoError(t, err, sql)
		}
		assert.EventuallyWithT(t, func(collect *assert.CollectT) {
			var active bool
			err := publisher.QueryRow(ctx,
				`SELECT active FROM pg_replication_slots WHERE slot_name = $1`, name).Scan(&active)
			if !assert.NoError(collect, err, "read the slot") {
				return
			}
			assert.False(collect, active, "the apply worker's walsender still holds the slot")
		}, slotReleaseDeadline, 50*time.Millisecond)
		_, err := publisher.Exec(ctx, `SELECT pg_drop_replication_slot($1)`, name)
		assert.NoError(t, err)
	})
}

// SameClusterConnInfo is the keyword/value connection string a subscription
// on this cluster uses to reach databaseURL from the server's own side.
func SameClusterConnInfo(t *testing.T, databaseURL string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(databaseURL)
	require.NoError(t, err)
	quote := func(v string) string { return strings.ReplaceAll(v, "'", "''") }
	return fmt.Sprintf("host=localhost port=5432 dbname=%s user=%s password=%s",
		quote(cfg.Database), quote(cfg.User), quote(cfg.Password))
}
