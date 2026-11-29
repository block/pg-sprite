package decode

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// routesFlags is the flags of the publication CreateSlot makes: every
// operation, nothing beyond explicit tables.
func routesFlags() publicationShape {
	return publicationShape{insert: true, update: true, delete: true, truncate: true}
}

// DROP TABLE takes the table out of the route's publication, which then
// publishes nothing. The drop takes that publication as the route's; the
// create path never does, since a slot decoding through it would see
// none of the target's changes.
func TestPublicationOfADroppedTableIsTheRoutesToDropOnly(t *testing.T) {
	emptied := routesFlags()
	assert.Empty(t, emptied.notTheRoutesToDrop(), "the drop takes it")
	assert.NotEmpty(t, emptied.notTheRoutes(), "the create path refuses it")
}

// A publication that publishes no table but does not carry the route's
// flags is still not the route's, so the drop leaves it.
func TestPublicationWithNoTableAndOtherFlagsIsNotTheRoutesToDrop(t *testing.T) {
	allTables := routesFlags()
	allTables.allTables = true
	assert.NotEmpty(t, allTables.notTheRoutesToDrop(), "FOR ALL TABLES")

	wholeSchema := routesFlags()
	wholeSchema.schemas = 1
	assert.NotEmpty(t, wholeSchema.notTheRoutesToDrop(), "FOR TABLES IN SCHEMA")

	insertsOnly := publicationShape{insert: true}
	assert.NotEmpty(t, insertsOnly.notTheRoutesToDrop(), "inserts only")
}

// With a table membership the drop judges the publication as the create
// path does: one plain table is the route's, two are not.
func TestPublicationWithTablesIsJudgedAsTheCreatePathJudgesIt(t *testing.T) {
	one := routesFlags()
	one.tables = []publishedTable{{schema: "public", table: "orders"}}
	assert.Empty(t, one.notTheRoutesToDrop())

	two := routesFlags()
	two.tables = []publishedTable{{schema: "public", table: "a"}, {schema: "public", table: "b"}}
	assert.NotEmpty(t, two.notTheRoutesToDrop())
}
