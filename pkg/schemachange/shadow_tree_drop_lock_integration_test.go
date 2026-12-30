package schemachange

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// droppableTree is the part of a tree's proof the drop's check reads.
type droppableTree struct {
	schema, root, owner string
}

func (d droppableTree) Schema() string       { return d.schema }
func (d droppableTree) Table() string        { return d.root }
func (d droppableTree) OwnerRole() string    { return d.owner }
func (d droppableTree) PKColumn() string     { return "id" }
func (d droppableTree) DecodingName() string { return "" }
func (d droppableTree) Tree() bool           { return true }

// The drop's check locks the shadow root before it reads the tree, so no
// session can attach a table to it between the check and the DROP: once
// the check passes, even a reader of the shadow root waits behind the
// check's transaction and gives up at its lock timeout.
func TestRequireDroppableShadowTreeHoldsTheShadowRootUntilTheDrop(t *testing.T) {
	f := newShadowTreeFixture(t)
	f.exec(t, ordersTree)
	build, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	tree, err := buildShadowTree(t.Context(), build, anySizeTree(f.schema, "orders"), f.owner)
	require.NoError(t, err)
	require.NoError(t, build.Commit(t.Context()))
	drop := f.begin(t)

	require.NoError(t, requireDroppableShadowTree(t.Context(), drop, droppableTree{schema: f.schema, root: "orders", owner: f.owner}, tree.shadowRootOID))

	reader, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := reader.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("roll back reader: %v", err)
		}
	})
	_, err = reader.Exec(t.Context(), `SET LOCAL lock_timeout = '100ms'`)
	require.NoError(t, err)
	var rows int64
	err = reader.QueryRow(t.Context(), `SELECT count(*) FROM `+pgx.Identifier{f.schema, tree.shadowRoot}.Sanitize()).Scan(&rows)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "a server error: %v", err)
	assert.Equal(t, codeLockNotAvailable, pgErr.Code)
}
