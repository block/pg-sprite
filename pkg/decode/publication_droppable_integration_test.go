package decode_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/decode"
)

// CheckPublicationDroppable answers as DropSlot does for every publication
// shape: with no slot of the name, DropSlot judges only the publication,
// so the check refuses exactly the publications the drop leaves standing
// with a ForeignStateError, and admits the route's own, which the drop
// takes. A row filter, a column list, and a whole-schema membership exist
// only from PostgreSQL 15.
func TestCheckPublicationDroppableAgreesWithDropSlot(t *testing.T) {
	f := newSlotFixture(t)
	name := f.target.DecodingName()
	_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.sibling (
			id bigint PRIMARY KEY
		)`, f.schema))
	require.NoError(t, err)
	const publicationFiltersSince = 150000
	version := f.serverVersion(t)

	for _, c := range []struct {
		shape  string
		create string
		since  int
	}{
		{
			shape:  "no table",
			create: fmt.Sprintf(`CREATE PUBLICATION %s`, name),
		},
		{
			shape:  "two tables",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s.ledger, %s.sibling`, name, f.schema, f.schema),
		},
		{
			shape:  "all tables",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR ALL TABLES`, name),
		},
		{
			shape:  "inserts only",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s.ledger WITH (publish = 'insert')`, name, f.schema),
		},
		{
			shape:  "through the partition root",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s.ledger WITH (publish_via_partition_root = true)`, name, f.schema),
		},
		{
			shape:  "row filter",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s.ledger WHERE (id > 50)`, name, f.schema),
			since:  publicationFiltersSince,
		},
		{
			shape:  "column list",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s.ledger (id)`, name, f.schema),
			since:  publicationFiltersSince,
		},
		{
			shape:  "whole schema",
			create: fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLES IN SCHEMA %s`, name, f.schema),
			since:  publicationFiltersSince,
		},
	} {
		t.Run(c.shape, func(t *testing.T) {
			if version < c.since {
				t.Skip("this publication shape is not expressible on this server")
			}
			_, err := f.pool.Exec(t.Context(), c.create)
			require.NoError(t, err, c.create)
			t.Cleanup(func() {
				_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DROP PUBLICATION IF EXISTS `+name)
				assert.NoError(t, err)
			})

			var checked, dropped *decode.ForeignStateError
			require.ErrorAs(t, decode.CheckPublicationDroppable(t.Context(), f.pool, name), &checked)
			require.ErrorAs(t, decode.DropSlot(t.Context(), f.cfg, f.pool, name), &dropped)
			assert.Equal(t, decode.ForeignObjectPublication, checked.Object)
			assert.Equal(t, dropped.Object, checked.Object)
			assert.Equal(t, dropped.Name, checked.Name)
			assert.True(t, f.publicationExists(t, name), "the drop leaves the publication as found")
		})
	}

	t.Run("the route's own", func(t *testing.T) {
		_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`CREATE PUBLICATION %s FOR TABLE %s.ledger`, name, f.schema))
		require.NoError(t, err)
		require.NoError(t, decode.CheckPublicationDroppable(t.Context(), f.pool, name))
		require.NoError(t, decode.DropSlot(t.Context(), f.cfg, f.pool, name))
		assert.False(t, f.publicationExists(t, name), "the drop takes the route's own publication")
	})
}
