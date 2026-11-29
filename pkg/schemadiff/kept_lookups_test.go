package schemadiff

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// positionOf returns the position of the first change whose SQL contains
// fragment.
func positionOf(t *testing.T, changes []Change, fragment string) int {
	t.Helper()
	for i, ch := range changes {
		if strings.Contains(ch.SQL, fragment) {
			return i
		}
	}
	require.Failf(t, "no change", "no change contains %q in %q", fragment, sqls(changes))
	return -1
}

// withIndexes returns m with the given indexes added.
func withIndexes(m Model, indexes ...Index) Model {
	m.Indexes = append(append([]Index(nil), m.Indexes...), indexes...)
	return m
}

// onlyIndexes returns m with exactly the given indexes, in place of its
// index on name.
func onlyIndexes(m Model, indexes ...Index) Model {
	m.Indexes = indexes
	return m
}

var widerNameIndex = Index{Name: "events_name_email_idx", Def: "CREATE INDEX events_name_email_idx ON events USING btree (name, email)"}

// A plain index the file drops waits for the plan to build an index or key
// that answers every lookup it answers, so queries planned on it always
// have an index to use. The drop names that replacement.
func TestDiffBuildsTheReplacementBeforeDroppingALookupIndex(t *testing.T) {
	t.Run("a unique key on the same column", func(t *testing.T) {
		live := withIndexes(withoutEmailKey(), Index{Name: "events_email_idx", Def: "CREATE INDEX events_email_idx ON events USING btree (email)"})
		changes, err := Diff("public", live, keyed())
		require.NoError(t, err)
		drop, at := dropOf(t, changes, "events_email_idx")
		assert.True(t, drop.Destructive)
		assert.Equal(t, "events_email_key", drop.LookupsKeptBy)
		assert.Empty(t, drop.UniquenessKeptBy, "a plain index kept no uniqueness")
		assert.Less(t, positionOf(t, changes, `ADD CONSTRAINT "events_email_key"`), at,
			"the key is in place before the index is dropped")
	})

	t.Run("a wider index that leads with the same column", func(t *testing.T) {
		changes, err := Diff("public", keyed(), onlyIndexes(keyed(), widerNameIndex))
		require.NoError(t, err)
		drop, at := dropOf(t, changes, "events_name_idx")
		assert.Equal(t, "events_name_email_idx", drop.LookupsKeptBy)
		assert.Less(t, positionOf(t, changes, "CREATE INDEX events_name_email_idx"), at,
			"the wider index is built before the narrower one is dropped")
	})

	t.Run("a wider index the table already has", func(t *testing.T) {
		changes, err := Diff("public", withIndexes(keyed(), widerNameIndex), onlyIndexes(keyed(), widerNameIndex))
		require.NoError(t, err)
		require.Len(t, changes, 1)
		assert.Equal(t, "events_name_email_idx", changes[0].LookupsKeptBy)
	})
}

// A plain index is not credited to an index that answers only some of its
// lookups, and its drop does not wait for one.
func TestDiffNamesNothingForAnIndexThatServesFewerLookups(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  string
	}{
		{"the column is not the leading one", "CREATE INDEX events_other_idx ON events USING btree (email, name)"},
		{"a different ordering", "CREATE INDEX events_other_idx ON events USING btree (name DESC)"},
		{"a partial index", "CREATE INDEX events_other_idx ON events USING btree (name) WHERE email IS NOT NULL"},
		{"a hash index", "CREATE INDEX events_other_idx ON events USING hash (name)"},
		{"a different collation", `CREATE INDEX events_other_idx ON events USING btree (name COLLATE "C")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changes, err := Diff("public", keyed(), onlyIndexes(keyed(), Index{Name: "events_other_idx", Def: tc.def}))
			require.NoError(t, err)
			drop, at := dropOf(t, changes, "events_name_idx")
			assert.Empty(t, drop.LookupsKeptBy)
			assert.Less(t, at, positionOf(t, changes, "events_other_idx"),
				"the drop waits for nothing it is not credited to")
		})
	}

	t.Run("the dropped index carries INCLUDE columns", func(t *testing.T) {
		live := onlyIndexes(keyed(), Index{Name: "events_name_idx", Def: "CREATE INDEX events_name_idx ON events USING btree (name) INCLUDE (email)"})
		changes, err := Diff("public", live, onlyIndexes(keyed(), widerNameIndex))
		require.NoError(t, err)
		drop, _ := dropOf(t, changes, "events_name_idx")
		assert.Empty(t, drop.LookupsKeptBy)
	})
}
