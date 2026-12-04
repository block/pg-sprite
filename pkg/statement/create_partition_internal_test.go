package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The read-back takes the deparsed ATTACH only when its bound is the
// CREATE's node for node. An ATTACH whose upper cast says 2099 instead of
// 2028 has the same bound kinds, an expression on each side, so only the
// parse tree tells them apart, and it is refused; the faithful ATTACH, its
// nodes at other positions in the text, is taken.
func TestReadBackAttachComparesAnExpressionBoundNodeForNode(t *testing.T) {
	node, err := parseSingle(`CREATE TABLE app.orders_2027
		PARTITION OF app.orders
		FOR VALUES FROM ('2027-01-01'::date) TO ('2028-01-01'::date)`)
	require.NoError(t, err)
	bound := node.GetCreateStmt().GetPartbound()
	expected := AttachPartition{ParentSchema: "app", Parent: "orders", Schema: "app", Name: "orders_2027"}

	err = readBackAttach(`ALTER TABLE app.orders ATTACH PARTITION app.orders_2027 FOR VALUES FROM ('2027-01-01'::date) TO ('2099-01-01'::date)`, expected, bound)
	require.ErrorIs(t, err, ErrUnexpectedPartitionBound)

	assert.NoError(t, readBackAttach(`ALTER TABLE app.orders ATTACH PARTITION app.orders_2027 FOR VALUES FROM ('2027-01-01'::date) TO ('2028-01-01'::date)`, expected, bound))
}

// An ATTACH that names another table than the CREATE is refused, though its
// bound is the CREATE's.
func TestReadBackAttachRefusesAnotherTable(t *testing.T) {
	node, err := parseSingle(`CREATE TABLE app.orders_2027
		PARTITION OF app.orders
		FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
	require.NoError(t, err)
	expected := AttachPartition{ParentSchema: "app", Parent: "orders", Schema: "app", Name: "orders_2027"}

	err = readBackAttach(`ALTER TABLE app.orders ATTACH PARTITION app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, expected, node.GetCreateStmt().GetPartbound())
	require.ErrorIs(t, err, ErrUnexpectedPartitionBound)
}
