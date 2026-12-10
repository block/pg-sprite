package migrate

import (
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// A catalog read of the table to attach that fails is an error, never an
// admit: the check fails closed, so the attach does not start on access it
// could not verify. A closed pool fails every read the check makes, for a
// qualified name and for an unqualified one alike.
func TestAttachedTablePrivilegeRefusalFailsClosedWhenTheReadFails(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	pool.Close()
	logger := slog.New(slog.DiscardHandler)

	for _, child := range []string{"app.orders_2027", "orders_2027"} {
		t.Run(child, func(t *testing.T) {
			st, err := statement.ParseOne(fmt.Sprintf(`
				ALTER TABLE app.orders
				    ATTACH PARTITION %s
				    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, child))
			require.NoError(t, err)

			_, refused, err := attachedTablePrivilegeRefusal(t.Context(), pool, st, logger)

			require.Error(t, err, "a failed read is not an admit")
			assert.False(t, refused)
		})
	}
}
