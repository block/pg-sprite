package migrate

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// The acknowledgement accepts the window only for the partitioned table the
// statement resolves to, written as it resolves: the partition being
// attached, an unqualified or differently cased name, padding, quoting, or
// another schema's table is a mismatch that carries both names.
func TestAcceptDefaultWriteWindowAckNamesTheParentExactly(t *testing.T) {
	st, err := statement.ParseOne(`
		ALTER TABLE app.orders
		    ATTACH PARTITION app.orders_2027
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
	require.NoError(t, err)
	require.NoError(t, checkAcceptDefaultWriteWindowAck(st, "app.orders"))
	for _, given := range []string{"app.orders_2027", "orders", "APP.ORDERS", "app.orders ", `"app"."orders"`, "other.orders"} {
		err := checkAcceptDefaultWriteWindowAck(st, given)
		require.ErrorIs(t, err, ErrAcceptDefaultWriteWindowMismatch, given)
		var mismatch *AcknowledgementMismatchError
		require.True(t, errors.As(err, &mismatch), given)
		assert.Equal(t, "app.orders", mismatch.Table, given)
		assert.Equal(t, given, mismatch.Given)
	}
}

// A forced ATTACH runs as written and opens no write window, so the window's
// acknowledgement beside --force is a usage error, not a silent no-op.
func TestOptionsRefuseForceBesideTheDefaultWindowAcknowledgement(t *testing.T) {
	opts := DefaultOptions()
	opts.Force = "app.orders"
	opts.AcceptDefaultWriteWindow = "app.orders"
	require.Error(t, opts.validate())

	opts.Force = ""
	require.NoError(t, opts.validate())
}
