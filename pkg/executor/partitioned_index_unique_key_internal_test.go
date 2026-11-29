package executor

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Catalog identities the unit tests stand in for: the default and "C"
// collations, and text's btree equality and record's btree equality and
// image equality.
const (
	testDefaultCollation uint32 = 100
	testCCollation       uint32 = 950
	testTextEquality     uint32 = 98
	testRecordEquality   uint32 = 2988
	testRecordImageEqual uint32 = 3188
)

// textKey is a text partition key column under the default collation and
// text's default operator class.
func textKey(name string) partitionKeyColumn {
	return partitionKeyColumn{
		name: name, collation: testDefaultCollation, columnCollation: testDefaultCollation,
		equality: testTextEquality, defaultEquality: testTextEquality,
		collationName: "pg_catalog.default", opclassName: "pg_catalog.text_ops",
	}
}

// columns is a key of plain elements that name no collation and no
// operator class.
func columns(names ...string) []keyElement {
	elems := make([]keyElement, 0, len(names))
	for _, n := range names {
		elems = append(elems, keyElement{column: n})
	}
	return elems
}

// A unique index must contain, among its plain key columns, the partition key
// of every partitioned table in the tree, matched by exact name; a key that
// is an expression can never be contained. The refusal names each table, in
// tree order, and the columns it lacks, in key order.
func TestCheckUniquePartitionKeys(t *testing.T) {
	events := keyedTable{oid: 1, schema: "app", name: "events"}
	eu := keyedTable{oid: 2, schema: "app", name: "events_eu"}
	us := keyedTable{oid: 3, schema: "app", name: "events_us"}
	byRegionThenDay := []keyedTable{events, eu, us}
	keys := map[uint32][]partitionKeyColumn{1: {textKey("region")}, 2: {textKey("created_at")}, 3: {textKey("created_at")}}

	t.Run("an index that contains every level's key", func(t *testing.T) {
		require.NoError(t, checkUniquePartitionKeys("app", "events_key", columns("id", "created_at", "region"), byRegionThenDay, keys))
	})

	t.Run("an index that contains the parent's key alone", func(t *testing.T) {
		err := checkUniquePartitionKeys("app", "events_key", columns("region", "id"), byRegionThenDay, keys)
		keyErr, ok := errors.AsType[*UniqueIndexPartitionKeyError](err)
		require.True(t, ok, "got %v", err)
		assert.ErrorIs(t, err, ErrUniqueIndexPartitionKey)
		assert.Equal(t, &UniqueIndexPartitionKeyError{Schema: "app", Index: "events_key", Missing: []MissingPartitionKey{
			{Schema: "app", Table: "events_eu", Columns: []string{"created_at"}},
			{Schema: "app", Table: "events_us", Columns: []string{"created_at"}},
		}}, keyErr)
	})

	t.Run("every column of a multi-column key is checked, in key order", func(t *testing.T) {
		multi := map[uint32][]partitionKeyColumn{1: {textKey("region"), textKey("created_at"), textKey("kind")}}
		err := checkUniquePartitionKeys("app", "events_key", columns("created_at", "id"), []keyedTable{events}, multi)
		keyErr, ok := errors.AsType[*UniqueIndexPartitionKeyError](err)
		require.True(t, ok, "got %v", err)
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Columns: []string{"region", "kind"}}}, keyErr.Missing)
	})

	t.Run("a column that differs only in case is another column", func(t *testing.T) {
		cased := map[uint32][]partitionKeyColumn{1: {textKey("Region")}}
		err := checkUniquePartitionKeys("app", "events_key", columns("region"), []keyedTable{events}, cased)
		keyErr, ok := errors.AsType[*UniqueIndexPartitionKeyError](err)
		require.True(t, ok, "got %v", err)
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Columns: []string{"Region"}}}, keyErr.Missing)
	})

	t.Run("an expression in the key", func(t *testing.T) {
		expression := map[uint32][]partitionKeyColumn{1: {textKey("id"), {}}}
		err := checkUniquePartitionKeys("app", "events_key", columns("id"), []keyedTable{events}, expression)
		keyErr, ok := errors.AsType[*UniqueIndexPartitionKeyError](err)
		require.True(t, ok, "got %v", err)
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Expression: true}}, keyErr.Missing)
	})
}

// A key column the index names must also match the partition key's collation
// and the equality operator of its operator class in one of the elements
// that name it, as PostgreSQL requires. A mismatch is named with the
// partition key's collation or operator class.
func TestCheckUniquePartitionKeysMatchesCollationAndEquality(t *testing.T) {
	events := keyedTable{oid: 1, schema: "app", name: "events"}
	byKind := map[uint32][]partitionKeyColumn{1: {textKey("kind")}}
	refusal := func(t *testing.T, elems []keyElement, keys map[uint32][]partitionKeyColumn) []MissingPartitionKey {
		t.Helper()
		err := checkUniquePartitionKeys("app", "events_key", elems, []keyedTable{events}, keys)
		keyErr, ok := errors.AsType[*UniqueIndexPartitionKeyError](err)
		require.True(t, ok, "got %v", err)
		return keyErr.Missing
	}

	t.Run("an element under another collation than the key's", func(t *testing.T) {
		elems := []keyElement{{column: "kind", namesCollation: true, collation: testCCollation}}
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Mismatched: []MismatchedPartitionKeyColumn{
			{Column: "kind", Mismatch: PartitionKeyMismatchCollation, Want: "pg_catalog.default"},
		}}}, refusal(t, elems, byKind))
	})

	t.Run("an element that names no collation, on a key under another collation than the column's", func(t *testing.T) {
		c := textKey("kind")
		c.collation, c.collationName = testCCollation, "pg_catalog.C"
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Mismatched: []MismatchedPartitionKeyColumn{
			{Column: "kind", Mismatch: PartitionKeyMismatchCollation, Want: "pg_catalog.C"},
		}}}, refusal(t, columns("kind"), map[uint32][]partitionKeyColumn{1: {c}}))
		require.NoError(t, checkUniquePartitionKeys("app", "events_key",
			[]keyElement{{column: "kind", namesCollation: true, collation: testCCollation}}, []keyedTable{events}, map[uint32][]partitionKeyColumn{1: {c}}))
	})

	t.Run("an element with another equality operator than the key's", func(t *testing.T) {
		pair := partitionKeyColumn{name: "pair", equality: testRecordEquality, defaultEquality: testRecordEquality, opclassName: "pg_catalog.record_ops"}
		elems := []keyElement{{column: "pair", namesOpclass: true, equality: testRecordImageEqual}}
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Mismatched: []MismatchedPartitionKeyColumn{
			{Column: "pair", Mismatch: PartitionKeyMismatchEquality, Want: "pg_catalog.record_ops"},
		}}}, refusal(t, elems, map[uint32][]partitionKeyColumn{1: {pair}}))
	})

	t.Run("one matching element among several for the column is enough", func(t *testing.T) {
		elems := []keyElement{{column: "kind", namesCollation: true, collation: testCCollation}, {column: "kind"}}
		require.NoError(t, checkUniquePartitionKeys("app", "events_key", elems, []keyedTable{events}, byKind))
	})

	// The server matches a key column against one element: the first
	// element below has the key's collation but another equality operator,
	// the second the key's equality operator but another collation, so
	// neither matches, and together they do not either.
	t.Run("the collation and the equality operator must hold in one element", func(t *testing.T) {
		elems := []keyElement{
			{column: "kind", namesCollation: true, collation: testDefaultCollation, namesOpclass: true, equality: testRecordEquality},
			{column: "kind", namesCollation: true, collation: testCCollation},
		}
		assert.Equal(t, []MissingPartitionKey{{Schema: "app", Table: "events", Mismatched: []MismatchedPartitionKeyColumn{
			{Column: "kind", Mismatch: PartitionKeyMismatchEquality, Want: "pg_catalog.text_ops"},
		}}}, refusal(t, elems, byKind))
	})

	// What the check cannot resolve as the server does is left to the
	// server, which refuses an unknown name at the parent's own step.
	t.Run("a name or a default the check could not resolve is not judged", func(t *testing.T) {
		unresolved := []keyElement{{column: "kind", namesCollation: true, namesOpclass: true}}
		require.NoError(t, checkUniquePartitionKeys("app", "events_key", unresolved, []keyedTable{events}, byKind))
		noDefault := textKey("kind")
		noDefault.defaultEquality = 0
		require.NoError(t, checkUniquePartitionKeys("app", "events_key", columns("kind"), []keyedTable{events}, map[uint32][]partitionKeyColumn{1: {noDefault}}))
		noKeyEquality := textKey("kind")
		noKeyEquality.equality = 0
		namesAnother := []keyElement{{column: "kind", namesOpclass: true, equality: testRecordEquality}}
		require.NoError(t, checkUniquePartitionKeys("app", "events_key", namesAnother, []keyedTable{events}, map[uint32][]partitionKeyColumn{1: {noKeyEquality}}),
			"a key whose own equality operator the read could not resolve is not judged, whatever class the element names")
	})
}

// The refusal's text names each table's missing columns, each mismatched
// column with the key's collation or operator class, and gives an
// expression key its own clause. Names are display text, unquoted, like the
// build's other errors; Schema and Table carry them as identifiers.
func TestUniqueIndexPartitionKeyErrorText(t *testing.T) {
	err := &UniqueIndexPartitionKeyError{Schema: "app", Index: "events_key", Missing: []MissingPartitionKey{
		{Schema: "app", Table: "events_eu", Columns: []string{"created_at", "kind"}},
		{Schema: "app", Table: "events_us", Mismatched: []MismatchedPartitionKeyColumn{
			{Column: "kind", Mismatch: PartitionKeyMismatchCollation, Want: "pg_catalog.default"},
			{Column: "pair", Mismatch: PartitionKeyMismatchEquality, Want: "pg_catalog.record_ops"},
		}},
		{Schema: "app", Table: "Odd Table", Expression: true},
	}}
	assert.Equal(t, ErrUniqueIndexPartitionKey.Error()+": unique index app.events_key cannot be created: "+
		"it lacks partition key column(s) created_at, kind of app.events_eu; "+
		"it names partition key column kind of app.events_us only under another collation than the key's pg_catalog.default; "+
		"it names partition key column pair of app.events_us only with another equality operator than the key's operator class pg_catalog.record_ops; "+
		"app.Odd Table is partitioned by an expression, which no unique index can contain", err.Error())
}
