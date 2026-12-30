package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/refusal"
)

// supportedCopySwapShape is the fact set a plain bigint-keyed table
// reports: every refusal below is one fact away from it.
func supportedCopySwapShape() copySwapShapeFacts {
	return copySwapShapeFacts{
		relkind:         "r",
		relpersistence:  "p",
		replicaIdentity: "d",
		pkColumns:       1,
		pkColumn:        "id",
		pkType:          "bigint",
	}
}

// The cause strings are a published contract, so each enumerated cause must
// be one of the two decisions can actually produce: a cause that is
// declared, enumerated, and documented but never raised would pass the
// other completeness checks. Each shape case flips one fact of the
// supported shape; the environment causes are raised in
// copy_swap_environment_test.go and only accounted for here.
func TestRefuseCopySwapShapeRaisesEveryEnumeratedCause(t *testing.T) {
	raisedBy := map[CopySwapRefusalCause]func(f *copySwapShapeFacts){
		CopySwapCauseUnlogged:    func(f *copySwapShapeFacts) { f.relpersistence = "u" },
		CopySwapCauseForceRLS:    func(f *copySwapShapeFacts) { f.forceRLS = true },
		CopySwapCausePartitioned: func(f *copySwapShapeFacts) { f.relkind = "p" },
		CopySwapCausePartitionTarget: func(f *copySwapShapeFacts) {
			f.isPartition = true
			f.partitionRoot = "public.events"
		},
		CopySwapCausePartitionForeign: func(f *copySwapShapeFacts) {
			f.relkind = "p"
			f.foreignPartitions = []string{"public.events_archive"}
		},
		CopySwapCausePartitionSchema: func(f *copySwapShapeFacts) {
			f.relkind = "p"
			f.otherSchemaPartitions = []string{"archive.events_2025"}
		},
		CopySwapCausePartitionOwner: func(f *copySwapShapeFacts) {
			f.relkind = "p"
			f.otherOwnerPartitions = []string{"public.events_2025 owned by archiver"}
		},
		CopySwapCausePartitionDetachPending: func(f *copySwapShapeFacts) {
			f.relkind = "p"
			f.detachPendingPartitions = []string{"ALTER TABLE public.events DETACH PARTITION public.events_2024 FINALIZE"}
		},
		CopySwapCausePKUnsupported:      func(f *copySwapShapeFacts) { f.pkType = "uuid" },
		CopySwapCauseReplicaIdentity:    func(f *copySwapShapeFacts) { f.replicaIdentity = "n" },
		CopySwapCauseForeignKeys:        func(f *copySwapShapeFacts) { f.foreignKeysIn = []string{"lines_order_fk on public.lines"} },
		CopySwapCauseTriggers:           func(f *copySwapShapeFacts) { f.rules = []string{"no_delete"} },
		CopySwapCauseDependentViews:     func(f *copySwapShapeFacts) { f.dependentViews = []string{"view public.totals"} },
		CopySwapCausePublicationMember:  func(f *copySwapShapeFacts) { f.publications = []string{"analytics"} },
		CopySwapCauseSubscriptionTarget: func(f *copySwapShapeFacts) { f.subscriptions = []string{"sub_orders"} },
		CopySwapCauseDependents: func(f *copySwapShapeFacts) {
			f.dependents = []string{"rule audit_rows on table audit"}
		},
		CopySwapCauseReplicaIdentityIndex: func(f *copySwapShapeFacts) {
			f.replicaIdentity = "i"
			f.replicaIdentityIndex = "orders_code_idx"
		},
	}
	for _, cause := range CopySwapRefusalCauses() {
		if _, environment := environmentCauseRaisedBy[cause]; environment {
			continue
		}
		if _, tree := treeCauseRaisedBy[cause]; tree {
			continue
		}
		flip, ok := raisedBy[cause]
		require.True(t, ok, "cause %s has no fact that raises it", cause)
		facts := supportedCopySwapShape()
		flip(&facts)
		// A tree's own causes need a tree, so each comes beside the
		// partitioned cause every tree member has.
		want := []CopySwapRefusalCause{cause}
		if cause != CopySwapCausePartitioned && facts.inPartitionOrInheritanceTree() {
			want = []CopySwapRefusalCause{CopySwapCausePartitioned, cause}
		}
		got := refuseCopySwapShape(facts)
		require.Equal(t, want, causesOf(facts), "cause %s", cause)
		last := got[len(got)-1]
		assert.NotEmpty(t, last.Detail)
		assert.NotEmpty(t, last.NextStep)
	}
	assert.Len(t, raisedBy, len(CopySwapRefusalCauses())-len(environmentCauseRaisedBy)-len(treeCauseRaisedBy),
		"every case here must be an enumerated cause that is neither an environment cause nor a tree cause")

	assert.Empty(t, refuseCopySwapShape(supportedCopySwapShape()))
}

// causesOf lists the causes the shape check decides for the facts, in
// order.
func causesOf(f copySwapShapeFacts) []CopySwapRefusalCause {
	var causes []CopySwapRefusalCause
	for _, c := range refuseCopySwapShape(f) {
		causes = append(causes, c.Cause)
	}
	return causes
}

// A DEFERRABLE key is refused under the key cause even when its arity and
// type are supported, and the arity and type decide before deferrability,
// since each of those needs a larger change to the table; the key is one
// cause however many of its facts are wrong.
func TestRefuseCopySwapShapeRefusesDeferrableKey(t *testing.T) {
	facts := supportedCopySwapShape()
	facts.pkDeferrable = true
	causes := refuseCopySwapShape(facts)
	require.Len(t, causes, 1)
	assert.Equal(t, CopySwapCausePKUnsupported, causes[0].Cause)
	assert.Contains(t, causes[0].Detail, "DEFERRABLE")

	facts.pkType = "uuid"
	causes = refuseCopySwapShape(facts)
	require.Len(t, causes, 1)
	assert.Contains(t, causes[0].Detail, "uuid")
}

// Every cause the table has is reported, dependents after the table's own
// facts and the named dependent kinds before the generic one, so the
// primary cause a single-cause consumer reads is unchanged: a table with a
// trigger and a dependent view reports the trigger first; one that is both
// viewed and published reports the view first; one that is published and
// subscribed reports the publication first; and one that is subscribed and
// has a rule on another table writing into it reports the subscription
// first.
func TestRefuseCopySwapShapeDecidesDependentsLast(t *testing.T) {
	facts := supportedCopySwapShape()
	facts.triggers = []string{"touch_row"}
	facts.dependentViews = []string{"view public.totals"}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCauseTriggers, CopySwapCauseDependentViews}, causesOf(facts))

	facts = supportedCopySwapShape()
	facts.dependentViews = []string{"view public.totals"}
	facts.publications = []string{"analytics"}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCauseDependentViews, CopySwapCausePublicationMember}, causesOf(facts))

	facts = supportedCopySwapShape()
	facts.publications = []string{"analytics"}
	facts.subscriptions = []string{"sub_orders"}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCausePublicationMember, CopySwapCauseSubscriptionTarget}, causesOf(facts))

	facts = supportedCopySwapShape()
	facts.subscriptions = []string{"sub_orders"}
	facts.dependents = []string{"rule audit_rows on table audit"}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCauseSubscriptionTarget, CopySwapCauseDependents}, causesOf(facts))
}

// The engine's own publication for the table is set aside by its exact
// derived name: a publication that merely wears the engine prefix, or that
// is the engine's publication for a different table, still publishes this
// table from outside the route and is reported.
func TestPublicationsOtherThanEngineKeepsEveryNameButTheExactOne(t *testing.T) {
	engine := CopySwapDecodingName("app", "public", "orders")
	otherTable := CopySwapDecodingName("app", "public", "customers")
	assert.Equal(t,
		[]string{"analytics", otherTable, "pgsprite_0badf00d"},
		publicationsOtherThanEngine([]string{"analytics", engine, otherTable, "pgsprite_0badf00d"}, engine))
	assert.Empty(t, publicationsOtherThanEngine([]string{engine}, engine))
	assert.Empty(t, publicationsOtherThanEngine(nil, engine))
}

// Every cause a table can have is reported in the one decision order. The
// order fixes the primary cause, and with it the verdict's class, the
// NoPrimaryKey mark, and the guidance: whole-table facts first, then the
// key, then the dependents, and the replica identity last, so its
// environmental class leads only when nothing else refuses the table.
func TestRefuseCopySwapShapeReportsEveryCauseInDecisionOrder(t *testing.T) {
	f := supportedCopySwapShape()
	f.relpersistence = "u"
	f.forceRLS = true
	f.relkind = "p"
	f.pkType = "uuid"
	f.replicaIdentity = "n"
	f.foreignKeysIn = []string{"lines_order_fk on public.lines"}
	f.triggers = []string{"touch_row"}
	f.dependentViews = []string{"view public.totals"}
	f.publications = []string{"analytics"}
	f.subscriptions = []string{"sub_orders"}
	f.dependents = []string{"function public.count_rows()"}
	assert.Equal(t, []CopySwapRefusalCause{
		CopySwapCauseUnlogged,
		CopySwapCauseForceRLS,
		CopySwapCausePartitioned,
		CopySwapCausePKUnsupported,
		CopySwapCauseForeignKeys,
		CopySwapCauseTriggers,
		CopySwapCauseDependentViews,
		CopySwapCausePublicationMember,
		CopySwapCauseSubscriptionTarget,
		CopySwapCauseDependents,
		CopySwapCauseReplicaIdentity,
	}, causesOf(f))

	keyless := supportedCopySwapShape()
	keyless.pkColumns = 0
	keyless.replicaIdentity = "n"
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, copySwapShapeError(keyless), &shapeErr)
	assert.Equal(t, CopySwapCausePKUnsupported, shapeErr.Cause, "the key leads a keyless table whose identity is also NOTHING")
	assert.True(t, shapeErr.NoPrimaryKey)
}

// A plain table that has inheritance children, though it inherits from
// nothing, is part of an inheritance tree.
func TestRefusePartitionedRefusesAnInheritanceParent(t *testing.T) {
	f := supportedCopySwapShape()
	f.hasSubclass = true
	c := onlyCause(t, f)
	assert.Equal(t, CopySwapCausePartitioned, c.Cause)
	assert.Equal(t, "the table is part of an inheritance tree", c.Detail)
}

// Whole-table facts decide before key and dependent facts: a table that is
// both UNLOGGED and keyless reports the durability cause first, and a
// forced-RLS table with a foreign key reports the security cause first.
func TestRefuseCopySwapShapeDecidesWholeTableFactsFirst(t *testing.T) {
	facts := supportedCopySwapShape()
	facts.relpersistence = "u"
	facts.pkColumns = 0
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCauseUnlogged, CopySwapCausePKUnsupported}, causesOf(facts))

	facts = supportedCopySwapShape()
	facts.forceRLS = true
	facts.foreignKeysOut = []string{"orders_customer_fk to public.customers"}
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCauseForceRLS, CopySwapCauseForeignKeys}, causesOf(facts))
}

// Only a table with no primary key at all is marked NoPrimaryKey: adding a
// key is its online way forward. A uuid key is refused under the same cause
// but is not marked, since a table has one primary key and no online route
// replaces it; nor is a keyless UNLOGGED table, which is refused for its
// persistence first.
func TestCopySwapShapeErrorMarksOnlyAKeylessTable(t *testing.T) {
	keyless := supportedCopySwapShape()
	keyless.pkColumns = 0
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, copySwapShapeError(keyless), &shapeErr)
	assert.Equal(t, CopySwapCausePKUnsupported, shapeErr.Cause)
	assert.True(t, shapeErr.NoPrimaryKey)

	uuidKeyed := supportedCopySwapShape()
	uuidKeyed.pkType = "uuid"
	require.ErrorAs(t, copySwapShapeError(uuidKeyed), &shapeErr)
	assert.Equal(t, CopySwapCausePKUnsupported, shapeErr.Cause)
	assert.False(t, shapeErr.NoPrimaryKey)

	composite := supportedCopySwapShape()
	composite.pkColumns = 2
	require.ErrorAs(t, copySwapShapeError(composite), &shapeErr)
	assert.Equal(t, CopySwapCausePKUnsupported, shapeErr.Cause)
	assert.False(t, shapeErr.NoPrimaryKey, "a table with a composite key already has its one primary key")

	unloggedKeyless := keyless
	unloggedKeyless.relpersistence = "u"
	require.ErrorAs(t, copySwapShapeError(unloggedKeyless), &shapeErr)
	assert.Equal(t, CopySwapCauseUnlogged, shapeErr.Cause)
	assert.False(t, shapeErr.NoPrimaryKey)

	assert.NoError(t, copySwapShapeError(supportedCopySwapShape()))
}

// Every copy-and-swap cause routes to the class docs/refusal-classes.md
// decides for it: a replica identity of NOTHING, which the operator can set
// to DEFAULT, and every cluster and volume cause are environmental, since the
// same table is admitted once state outside the engine changes; every other
// shape cause, an index replica identity included, is a capability
// boundary, since admitting it takes an engine capability; every answer is a
// member of refusal.Classes(), and the zero cause — the shape is supported —
// has no class.
func TestEveryCopySwapRefusalCauseNamesItsClass(t *testing.T) {
	want := map[CopySwapRefusalCause]refusal.Class{
		CopySwapCausePKUnsupported:              refusal.ClassCapabilityBoundary,
		CopySwapCauseReplicaIdentity:            refusal.ClassEnvironmental,
		CopySwapCauseReplicaIdentityIndex:       refusal.ClassCapabilityBoundary,
		CopySwapCauseForeignKeys:                refusal.ClassCapabilityBoundary,
		CopySwapCauseTriggers:                   refusal.ClassCapabilityBoundary,
		CopySwapCausePartitioned:                refusal.ClassCapabilityBoundary,
		CopySwapCausePartitionTarget:            refusal.ClassByDesign,
		CopySwapCausePartitionForeign:           refusal.ClassByDesign,
		CopySwapCausePartitionSchema:            refusal.ClassCapabilityBoundary,
		CopySwapCausePartitionOwner:             refusal.ClassEnvironmental,
		CopySwapCausePartitionDetachPending:     refusal.ClassEnvironmental,
		CopySwapCausePartitionCount:             refusal.ClassEnvironmental,
		CopySwapCauseUnlogged:                   refusal.ClassCapabilityBoundary,
		CopySwapCauseForceRLS:                   refusal.ClassCapabilityBoundary,
		CopySwapCauseDependentViews:             refusal.ClassCapabilityBoundary,
		CopySwapCausePublicationMember:          refusal.ClassCapabilityBoundary,
		CopySwapCauseSubscriptionTarget:         refusal.ClassCapabilityBoundary,
		CopySwapCauseDependents:                 refusal.ClassCapabilityBoundary,
		CopySwapCauseLogicalDecodingUnavailable: refusal.ClassEnvironmental,
		CopySwapCauseSlotCollision:              refusal.ClassEnvironmental,
		CopySwapCauseSlotHeadroom:               refusal.ClassEnvironmental,
		CopySwapCauseDiskHeadroom:               refusal.ClassEnvironmental,
	}
	assert.Len(t, CopySwapRefusalCauses(), len(want), "every registered cause has an expected class")
	for _, cause := range CopySwapRefusalCauses() {
		assert.Equal(t, want[cause], cause.Class(), "cause %q", cause)
		assert.Contains(t, refusal.Classes(), cause.Class(), "cause %q answers a class refusal.Classes() does not list", cause)
	}
	assert.Empty(t, CopySwapRefusalCause("").Class())
	assert.Empty(t, CopySwapRefusalCause("not-a-cause").Class())
}
