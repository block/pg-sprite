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
// publishes nothing; so does an operator emptying it by hand. Every drop
// and the create path refuse it, since none can tell the two apart; only
// the drop of a table proven gone takes it as the route's.
func TestPublicationThatPublishesNoTableIsTheRoutesOnlyForAGoneTable(t *testing.T) {
	emptied := routesFlags()
	assert.NotEmpty(t, emptied.notTheRoutes(), "every drop and the create path refuse it")
	assert.Empty(t, emptied.notTheRoutesOfGoneTable(), "the drop of a table proven gone takes it")
}

// A publication that publishes no table but does not carry the route's
// settings is not the route's, so even the drop of a gone table leaves
// it.
func TestPublicationWithNoTableAndOtherSettingsIsNotTheRoutesForAGoneTable(t *testing.T) {
	allTables := routesFlags()
	allTables.allTables = true
	assert.NotEmpty(t, allTables.notTheRoutesOfGoneTable())

	wholeSchema := routesFlags()
	wholeSchema.schemas = 1
	assert.NotEmpty(t, wholeSchema.notTheRoutesOfGoneTable())

	insertsOnly := publicationShape{insert: true}
	assert.NotEmpty(t, insertsOnly.notTheRoutesOfGoneTable())

	viaRoot := routesFlags()
	viaRoot.viaRoot = true
	assert.NotEmpty(t, viaRoot.notTheRoutesOfGoneTable())
}

// With a table membership the drop of a gone table judges the publication
// as every other drop does: one plain table is the route's, two are not.
func TestPublicationWithTablesIsJudgedTheSameForAGoneTable(t *testing.T) {
	one := routesFlags()
	one.tables = []publishedTable{{schema: "public", table: "orders"}}
	assert.Empty(t, one.notTheRoutes())
	assert.Empty(t, one.notTheRoutesOfGoneTable())

	two := routesFlags()
	two.tables = []publishedTable{{schema: "public", table: "a"}, {schema: "public", table: "b"}}
	assert.NotEmpty(t, two.notTheRoutes())
	assert.NotEmpty(t, two.notTheRoutesOfGoneTable())
}
