package schemadiff

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A valid live table produces no advisory: advisories exist only for the
// observations the diff declines to act on.
func TestAdvisoriesNoneForValidIndexes(t *testing.T) {
	assert.Empty(t, Advisories(base(), base()))
}

// The invalid entry desired names with the same definition is the rebuild
// case: the diff plans the create, and the advisory says the create
// completes only through the proven-removal path.
func TestAdvisoriesInvalidIndexNamedByDesiredIsRebuild(t *testing.T) {
	live := base()
	live.Indexes[0].Invalid = true
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryInvalidIndexRebuild, Index: "events_name_idx"},
	}, Advisories(live, base()))
}

// A redefined invalid entry is still the rebuild case: desired names the
// index, so the create is planned and the same completion path applies.
func TestAdvisoriesInvalidIndexRedefinedIsRebuild(t *testing.T) {
	live := base()
	live.Indexes[0].Invalid = true
	desired := base()
	desired.Indexes[0].Def = "CREATE UNIQUE INDEX events_name_idx ON events USING btree (name)"
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryInvalidIndexRebuild, Index: "events_name_idx"},
	}, Advisories(live, desired))
}

// An invalid entry desired no longer names yields no change and one
// undeclared advisory: the observation the change list would discard. A
// valid entry in the same position is dropped as usual and produces no
// advisory.
func TestAdvisoriesInvalidIndexAbsentFromDesiredIsUndeclared(t *testing.T) {
	live := base()
	live.Indexes = append(live.Indexes,
		Index{Name: "events_name_idx_ccnew", Def: "CREATE INDEX events_name_idx_ccnew ON events USING btree (name)", Invalid: true},
		Index{Name: "events_legacy_idx", Def: "CREATE INDEX events_legacy_idx ON events USING btree (id)"},
	)
	desired := base()
	desired.Indexes = nil

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`DROP INDEX "public"."events_name_idx"`,
		`DROP INDEX "public"."events_legacy_idx"`,
	}, sqls(changes), "the valid entries drop; the invalid one is left alone")
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryInvalidIndexUndeclared, Index: "events_name_idx_ccnew"},
	}, Advisories(live, desired))
}

// Advisories follow live index order and classify each entry independently.
func TestAdvisoriesReportEveryInvalidEntryInLiveOrder(t *testing.T) {
	live := base()
	live.Indexes[0].Invalid = true
	live.Indexes = append(live.Indexes,
		Index{Name: "events_name_idx_ccnew", Def: "CREATE INDEX events_name_idx_ccnew ON events USING btree (name)", Invalid: true},
	)
	assert.Equal(t, []Advisory{
		{Kind: AdvisoryInvalidIndexRebuild, Index: "events_name_idx"},
		{Kind: AdvisoryInvalidIndexUndeclared, Index: "events_name_idx_ccnew"},
	}, Advisories(live, base()))
}

// On a partitioned parent an invalid index means unattached partition
// indexes, not an unfinished build, so it is never advised — whether or
// not desired names it.
func TestAdvisoriesNoneOnPartitionedParent(t *testing.T) {
	live := base()
	live.PartitionKey = "RANGE (id)"
	live.Indexes[0].Invalid = true
	desired := base()
	desired.PartitionKey = "RANGE (id)"
	assert.Empty(t, Advisories(live, desired))

	desired.Indexes = nil
	assert.Empty(t, Advisories(live, desired))
}

// The kind set is a closed vocabulary a consumer branches on; pinned to
// the plan report's format_version.
func TestAdvisoryKindsVocabularyPinned(t *testing.T) {
	assert.Equal(t, []AdvisoryKind{
		AdvisoryInvalidIndexRebuild,
		AdvisoryInvalidIndexUndeclared,
		AdvisoryEnumLabelKept,
		AdvisoryPartitionUndeclared,
		AdvisoryPartitionBoundDiffers,
		AdvisoryRowTypeChange,
	}, AdvisoryKinds())
}

// Every kind describes itself; an unknown kind falls back to its own token
// so a renderer never prints an empty note.
func TestAdvisoryKindDescriptions(t *testing.T) {
	for _, k := range AdvisoryKinds() {
		assert.NotEqual(t, string(k), k.Description(), "kind %q has no description", k)
	}
	assert.Equal(t, "no-such-kind", AdvisoryKind("no-such-kind").Description())
}

// The column change set is a closed vocabulary a consumer branches on, like
// the kinds.
func TestColumnChangesVocabularyPinned(t *testing.T) {
	assert.Equal(t, []ColumnChange{ColumnAdded, ColumnDropped, ColumnRetyped, ColumnRenamed}, ColumnChanges())
}

// A row-type-change advisory renders the description of how its column
// changes, each its own, and every other advisory its kind's.
func TestAdvisoryDescriptionFollowsTheColumnChange(t *testing.T) {
	seen := map[string]ColumnChange{}
	for _, c := range ColumnChanges() {
		got := Advisory{Kind: AdvisoryRowTypeChange, Column: "note", Change: c}.Description()
		assert.Equal(t, c.Description(), got)
		assert.NotEqual(t, string(c), got, "change %q has no description", c)
		assert.NotContains(t, seen, got, "change %q repeats another change's description", c)
		seen[got] = c
	}
	index := Advisory{Kind: AdvisoryInvalidIndexUndeclared, Index: "orders_email_idx"}
	assert.Equal(t, AdvisoryInvalidIndexUndeclared.Description(), index.Description())
}

// The rename warning names both failures a prepared statement meets, a
// whole-row result under the new name and a statement naming the old name,
// and ends with the same advice as the rename's refusal: run as written it
// breaks running instances, so roll it out as separate steps.
func TestRenamedColumnDescriptionNamesBothFailures(t *testing.T) {
	d := ColumnRenamed.Description()
	assert.Contains(t, d, "SQLSTATE 0A000")
	assert.Contains(t, d, "SQLSTATE 42703")
	assert.Contains(t, d, "new name")
	assert.Contains(t, d, "old name")
	assert.Contains(t, d, "--force")
	assert.Contains(t, d, "separate steps")
}

// An enum-label-kept advisory always carries its label, the empty label
// PostgreSQL accepts included, so a consumer never reads a label-less
// observation about a label. An invalid-index advisory carries no label, and
// a row-type-change advisory carries its column instead.
func TestAdvisoryJSONCarriesTheEnumLabelEvenWhenEmpty(t *testing.T) {
	for _, tc := range []struct {
		advisory Advisory
		want     string
	}{
		{Advisory{Kind: AdvisoryEnumLabelKept, Label: ""}, `{"kind":"enum-label-kept","label":""}`},
		{Advisory{Kind: AdvisoryEnumLabelKept, Label: "paid"}, `{"kind":"enum-label-kept","label":"paid"}`},
		{Advisory{Kind: AdvisoryInvalidIndexRebuild, Index: "orders_email_idx"}, `{"kind":"invalid-index-rebuild","index":"orders_email_idx"}`},
		{Advisory{Kind: AdvisoryPartitionUndeclared, Partition: "events_p2026_07", Bound: "FOR VALUES FROM ('2026-07-01') TO ('2026-08-01')"},
			`{"kind":"partition-undeclared","partition":"events_p2026_07","bound":"FOR VALUES FROM ('2026-07-01') TO ('2026-08-01')"}`},
		{Advisory{Kind: AdvisoryPartitionBoundDiffers, Partition: "events_p_future",
			Bound: "FOR VALUES FROM ('2026-08-01') TO (MAXVALUE)", DesiredBound: "FOR VALUES FROM ('2026-07-01') TO (MAXVALUE)"},
			`{"kind":"partition-bound-differs","partition":"events_p_future","bound":"FOR VALUES FROM ('2026-08-01') TO (MAXVALUE)","desired_bound":"FOR VALUES FROM ('2026-07-01') TO (MAXVALUE)"}`},
		{Advisory{Kind: AdvisoryRowTypeChange, Column: "note", Change: ColumnDropped}, `{"kind":"row-type-change","column":"note","change":"drop"}`},
		{Advisory{Kind: AdvisoryRowTypeChange, Column: "memo", PreviousColumn: "note", Change: ColumnRenamed},
			`{"kind":"row-type-change","column":"memo","previous_column":"note","change":"rename"}`},
	} {
		raw, err := json.Marshal(tc.advisory)
		require.NoError(t, err)
		assert.JSONEq(t, tc.want, string(raw))
		var back Advisory
		require.NoError(t, json.Unmarshal(raw, &back))
		assert.Equal(t, tc.advisory, back, "the advisory round-trips")
	}
}
