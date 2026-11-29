package schemachange

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Pairing is by definition, never by name: a source index finds the shadow
// index with the same key whatever either is called, and the pair order
// follows the source. A source dependent without a partner and a shadow
// dependent without one are both reported, not refused — the gated
// statement may have dropped an index's column or added an index.
func TestPairByDefinitionPairsEqualKeysAndReportsTheRest(t *testing.T) {
	source := []dependent{
		{name: "orders_pkey", key: "pk(id)"},
		{name: "orders_note_idx", key: "btree(note)"},
		{name: "orders_qty_idx", key: "btree(qty)"},
	}
	shadow := []dependent{
		{name: "_pgsprite_x_new_qty_idx", key: "btree(qty)"},
		{name: "_pgsprite_x_new_pkey", key: "pk(id)"},
		{name: "qty_positive_idx", key: "btree(qty) WHERE qty > 0"},
	}

	got := pairByDefinition(DependentIndex, source, shadow)

	assert.Equal(t, DependentPairing{
		Pairs: []DependentPair{
			{Kind: DependentIndex, SourceName: "orders_pkey", ShadowName: "_pgsprite_x_new_pkey"},
			{Kind: DependentIndex, SourceName: "orders_qty_idx", ShadowName: "_pgsprite_x_new_qty_idx"},
		},
		UnpairedSource: []string{"orders_note_idx"},
		UnpairedShadow: []string{"qty_positive_idx"},
	}, got)
}

// Two source dependents with one definition are interchangeable (D8): each
// takes a distinct shadow partner, and a third with the same definition on
// the source side is left unpaired rather than sharing a partner, since a
// shared partner would be renamed twice.
func TestPairByDefinitionNeverReusesAShadowPartner(t *testing.T) {
	source := []dependent{
		{name: "dup_a", key: "btree(qty)"},
		{name: "dup_b", key: "btree(qty)"},
		{name: "dup_c", key: "btree(qty)"},
	}
	shadow := []dependent{
		{name: "shadow_qty_idx", key: "btree(qty)"},
		{name: "shadow_qty_idx1", key: "btree(qty)"},
	}

	got := pairByDefinition(DependentStatistics, source, shadow)

	assert.Equal(t, []DependentPair{
		{Kind: DependentStatistics, SourceName: "dup_a", ShadowName: "shadow_qty_idx"},
		{Kind: DependentStatistics, SourceName: "dup_b", ShadowName: "shadow_qty_idx1"},
	}, got.Pairs)
	assert.Equal(t, []string{"dup_c"}, got.UnpairedSource)
	assert.Empty(t, got.UnpairedShadow)
}

// The derived names cutover must find free are the retained table's and one
// per source-side dependent — paired or not — plus whatever the caller adds
// (identity sequences); unpaired shadow dependents keep their names and
// need none.
func TestOldNamesCoverTheTableAndEverySourceDependent(t *testing.T) {
	pairing := DependentPairing{
		Pairs:          []DependentPair{{Kind: DependentIndex, SourceName: "orders_pkey", ShadowName: "s_pkey"}},
		UnpairedSource: []string{"orders_note_idx"},
		UnpairedShadow: []string{"qty_positive_idx"},
	}

	got := oldNames("sales", "orders", pairing.sourceNames())

	assert.Equal(t, []string{
		OldName("sales", "orders"),
		OldDependentName("sales", "orders", "orders_pkey"),
		OldDependentName("sales", "orders", "orders_note_idx"),
	}, got)
}

// A statistics object keeps its schema through pairing: a pair by
// definition carries the source object's schema, which the swap moves the
// shadow's copy into.
func TestPairByDefinitionCarriesTheSourceSchema(t *testing.T) {
	source := []dependent{{schema: "other", name: "orders_stats", key: "d ON a, b"}}
	shadow := []dependent{{schema: "app", name: "shadow_stat", key: "d ON a, b"}}

	got := pairByDefinition(DependentStatistics, source, shadow)

	assert.Equal(t, []DependentPair{{Kind: DependentStatistics, Schema: "other", SourceName: "orders_stats", ShadowName: "shadow_stat"}}, got.Pairs)
}

// After the swap, the retained object is found by its derived _old name in
// the schema it lives in: an _old object in one schema does not pair with
// a live object of the same name in another.
func TestPairByDerivedNameKeepsASchemaSeparate(t *testing.T) {
	derived := OldDependentName("app", "orders", "orders_stats")
	old := []dependent{{schema: "other", name: derived}}

	crossed := pairByDerivedName(DependentStatistics, "app", "orders", old, []dependent{{schema: "app", name: "orders_stats"}})
	assert.Empty(t, crossed.Pairs)
	assert.Equal(t, []string{"orders_stats"}, crossed.UnpairedShadow)
	assert.Equal(t, []string{derived}, crossed.UnpairedSource)

	same := pairByDerivedName(DependentStatistics, "app", "orders", old, []dependent{{schema: "other", name: "orders_stats"}})
	assert.Equal(t, []DependentPair{{Kind: DependentStatistics, Schema: "other", SourceName: "orders_stats"}}, same.Pairs)
}

// Two objects of one name in two schemas each pair with their own _old
// object.
func TestPairByDerivedNameKeepsSameNamedObjectsApart(t *testing.T) {
	derived := OldDependentName("app", "orders", "s")
	old := []dependent{{schema: "app", name: derived}, {schema: "other", name: derived}}
	live := []dependent{{schema: "app", name: "s"}, {schema: "other", name: "s"}}

	got := pairByDerivedName(DependentStatistics, "app", "orders", old, live)

	assert.Equal(t, []DependentPair{
		{Kind: DependentStatistics, Schema: "app", SourceName: "s"},
		{Kind: DependentStatistics, Schema: "other", SourceName: "s"},
	}, got.Pairs)
	assert.Empty(t, got.UnpairedSource)
	assert.Empty(t, got.UnpairedShadow)
}

// The post-rename check finds a pair live only under its name in its own
// schema: an object of that name in the table's schema does not stand in
// for one the swap was to put elsewhere.
func TestMissingStatisticsNamesTheSchema(t *testing.T) {
	pairs := []DependentPair{{Kind: DependentStatistics, Schema: "other", SourceName: "orders_stats", ShadowName: "shadow_stat"}}

	assert.Equal(t, []string{"other.orders_stats"}, missingStatistics(pairs, []dependent{{schema: "app", name: "orders_stats"}}))
	assert.Empty(t, missingStatistics(pairs, []dependent{{schema: "other", name: "orders_stats"}}))
}
