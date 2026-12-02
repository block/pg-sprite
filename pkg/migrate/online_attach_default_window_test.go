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

// The dry run's check resolves an unqualified attach to the schema its table
// resolved to, as the run does, and needs that schema to do so. An index
// rename, an enum value add, and an enum type create pass a name that is
// not theirs, because the run sends them to their own executors before it
// reads the acknowledgement.
func TestAdmitAcceptDefaultWriteWindow(t *testing.T) {
	parse := func(sql string) statement.Statement {
		st, err := statement.ParseOne(sql)
		require.NoError(t, err)
		return st
	}
	qualifiedAttach := parse(`
		ALTER TABLE app.orders
		    ATTACH PARTITION app.orders_2027
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
	bareAttach := parse(`
		ALTER TABLE orders
		    ATTACH PARTITION orders_2027
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)

	require.NoError(t, AdmitAcceptDefaultWriteWindow(qualifiedAttach, "", "app.orders"))
	require.ErrorIs(t, AdmitAcceptDefaultWriteWindow(qualifiedAttach, "app", "public.orders"), ErrAcceptDefaultWriteWindowMismatch)
	require.NoError(t, AdmitAcceptDefaultWriteWindow(bareAttach, "app", "app.orders"))
	require.ErrorIs(t, AdmitAcceptDefaultWriteWindow(bareAttach, "public", "app.orders"), ErrAcceptDefaultWriteWindowMismatch)
	require.ErrorIs(t, AdmitAcceptDefaultWriteWindow(bareAttach, "", "app.orders"), errAdmissionSchemaUnknown)

	for _, sql := range []string{
		`ALTER INDEX app.orders_id_idx RENAME TO orders_id_key`,
		`ALTER TYPE app.status ADD VALUE 'archived'`,
		`CREATE TYPE app.status AS ENUM ('open', 'closed')`,
	} {
		assert.NoError(t, AdmitAcceptDefaultWriteWindow(parse(sql), "app", "app.other"), sql)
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
