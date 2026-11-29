package schemadiff

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A plan that retypes one column drops another before anything can rewrite
// the table, so the drop still has the attribute number it was reviewed by.
// An index on the dropped column that the file no longer declares is
// dropped earlier in the plan, so the column drop no longer lists it. A
// dependent nothing earlier drops, the sequence the column owns, is still
// listed.
func TestDiffColumnsFirstDropListsOnlyWhatStillGoesWithIt(t *testing.T) {
	live, desired := base(), base()
	live.Columns = append(live.Columns, Column{
		Name: "legacy", Type: "bigint", AttNum: 3,
		Dependents: []Dependent{
			{Kind: "index", Name: "events_legacy_idx", Def: "CREATE INDEX events_legacy_idx ON public.events USING btree (legacy, name)"},
			{Kind: "owned sequence", Name: "public.events_legacy_seq"},
		},
	})
	live.Indexes = append(live.Indexes, Index{Name: "events_legacy_idx", Def: "CREATE INDEX events_legacy_idx ON public.events USING btree (legacy, name)"})
	desired.Columns[1].Type = "text"

	changes, err := Diff("public", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{
		`DROP INDEX "public"."events_legacy_idx"`,
		`ALTER TABLE "public"."events" DROP COLUMN "legacy"`,
		`ALTER TABLE "public"."events" ALTER COLUMN "name" TYPE text`,
	}, sqls(changes))
	var drop *DroppedObject
	for _, ch := range changes {
		if ch.Drops != nil && ch.Drops.Kind == DroppedColumn {
			drop = ch.Drops
		}
	}
	require.NotNil(t, drop, "the plan drops the column")
	assert.Equal(t, []string{"owned sequence public.events_legacy_seq"}, drop.Dependents)
	assert.Equal(t, []Dependent{{Kind: "owned sequence", Name: "public.events_legacy_seq"}}, drop.DependentObjects)
}
