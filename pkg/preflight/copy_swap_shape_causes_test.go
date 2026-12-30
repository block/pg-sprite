package preflight

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file is the shape refusal renderer's own test, so it is the one
// place that asserts the prose: each cause's detail counts its objects in
// the right number and names them, and its next step says what this
// release does not carry, never asks for a dependent to be dropped, and
// names a safe change only where one exists.

// onlyCause decides the facts and requires exactly one cause.
func onlyCause(t *testing.T, f copySwapShapeFacts) CopySwapShapeCause {
	t.Helper()
	causes := refuseCopySwapShape(f)
	require.Len(t, causes, 1)
	return causes[0]
}

// One trigger is counted and named in the singular, and the next step names
// it and says why it stays.
func TestTriggerCauseNamesOneTriggerInTheSingular(t *testing.T) {
	f := supportedCopySwapShape()
	f.triggers = []string{"orders_set_updated_at"}
	c := onlyCause(t, f)
	assert.Equal(t, "the table has 1 user trigger (orders_set_updated_at)", c.Detail)
	assert.Equal(t, "copy-and-swap doesn't carry triggers yet, and trigger orders_set_updated_at is on this table; "+
		"make this change another way rather than drop it for the run, which would stop what it does while the copy runs", c.NextStep)
}

// Several triggers and a rule are counted in the plural and the singular
// respectively, and the next step speaks of them together.
func TestTriggerCauseCountsTriggersAndRulesSeparately(t *testing.T) {
	f := supportedCopySwapShape()
	f.triggers = []string{"audit_row", "touch_row"}
	f.rules = []string{"no_delete"}
	c := onlyCause(t, f)
	assert.Equal(t, "the table has 2 user triggers (audit_row, touch_row) and 1 rule (no_delete)", c.Detail)
	assert.Equal(t, "copy-and-swap doesn't carry triggers or rules yet, and triggers audit_row and touch_row and rule no_delete are on this table; "+
		"make this change another way rather than drop them for the run, which would stop what they do while the copy runs", c.NextStep)

	f = supportedCopySwapShape()
	f.rules = []string{"no_delete", "no_update"}
	c = onlyCause(t, f)
	assert.Equal(t, "the table has 2 rules (no_delete, no_update)", c.Detail)
	assert.Contains(t, c.NextStep, "copy-and-swap doesn't carry rules yet, and rules no_delete and no_update are on this table")
}

// Foreign keys are counted in each direction with the right verb, named
// with the table at their other end, and a direction with none is left out.
func TestForeignKeyCauseCountsEachDirection(t *testing.T) {
	f := supportedCopySwapShape()
	f.foreignKeysIn = []string{"lines_order_fk on public.lines"}
	c := onlyCause(t, f)
	assert.Equal(t, "1 foreign key references the table: lines_order_fk on public.lines", c.Detail)
	assert.Equal(t, "copy-and-swap doesn't re-point foreign keys yet; make this change another way rather than drop it for the run, "+
		"which would leave the rows unchecked while the copy runs", c.NextStep)

	f.foreignKeysIn = []string{"lines_order_fk on public.lines", "refunds_order_fk on public.refunds"}
	f.foreignKeysOut = []string{"orders_customer_fk to public.customers"}
	c = onlyCause(t, f)
	assert.Equal(t, "2 foreign keys reference the table: lines_order_fk on public.lines, refunds_order_fk on public.refunds; "+
		"1 foreign key leaves it: orders_customer_fk to public.customers", c.Detail)
	assert.Contains(t, c.NextStep, "rather than drop them for the run")
}

// One publication is counted in the singular and named in the next step,
// which keeps the table in it; several are counted in the plural.
func TestPublicationCauseCountsAndNamesPublications(t *testing.T) {
	f := supportedCopySwapShape()
	f.publications = []string{"pub188"}
	c := onlyCause(t, f)
	assert.Equal(t, "1 publication other than the engine's own publishes the table: pub188", c.Detail)
	assert.Equal(t, "copy-and-swap doesn't re-point publications yet, and publication pub188 publishes this table; "+
		"make this change another way rather than take the table out of it, which would stop its subscribers receiving its changes", c.NextStep)

	f.publications = []string{"analytics", "cdc", "search"}
	c = onlyCause(t, f)
	assert.Equal(t, "3 publications other than the engine's own publish the table: analytics, cdc, search", c.Detail)
	assert.Contains(t, c.NextStep, "publications analytics, cdc, and search publish this table")
}

// Views and subscriptions are named with a verb that agrees with how many
// there are.
func TestViewAndSubscriptionCausesAgreeInNumber(t *testing.T) {
	f := supportedCopySwapShape()
	f.dependentViews = []string{"view public.order_totals"}
	assert.Equal(t, "view public.order_totals selects from the table", onlyCause(t, f).Detail)
	f.dependentViews = []string{"materialized view public.daily", "view public.order_totals"}
	assert.Equal(t, "materialized view public.daily and view public.order_totals select from the table", onlyCause(t, f).Detail)

	f = supportedCopySwapShape()
	f.subscriptions = []string{"sub_orders"}
	c := onlyCause(t, f)
	assert.Equal(t, "1 subscription applies changes into the table: sub_orders", c.Detail)
	assert.Contains(t, c.NextStep, "subscription sub_orders applies into this table")
	f.subscriptions = []string{"sub_a", "sub_b"}
	assert.Equal(t, "2 subscriptions apply changes into the table: sub_a, sub_b", onlyCause(t, f).Detail)
}

// A replica identity of NOTHING names the catalog change that admits the
// table; an index identity names the index and switches it only when no
// other consumer relies on it.
func TestReplicaIdentityNextStepsNameTheSafeChange(t *testing.T) {
	f := supportedCopySwapShape()
	f.schema = "public"
	f.table = "orders"
	f.replicaIdentity = "n"
	c := onlyCause(t, f)
	assert.Equal(t, CopySwapCauseReplicaIdentity, c.Cause)
	assert.Equal(t, "run ALTER TABLE public.orders REPLICA IDENTITY DEFAULT with a short lock_timeout: "+
		"it changes only the catalog, under a brief ACCESS EXCLUSIVE lock", c.NextStep)

	f.replicaIdentity = "f"
	assert.Empty(t, refuseCopySwapShape(f), "a FULL identity logs the whole old row, which the decoder keys on")

	f.replicaIdentity = "i"
	f.replicaIdentityIndex = "orders_code_idx"
	c = onlyCause(t, f)
	assert.Equal(t, CopySwapCauseReplicaIdentityIndex, c.Cause)
	assert.Equal(t, "replica identity is index orders_code_idx; DEFAULT or FULL is required", c.Detail)
	assert.Contains(t, c.NextStep, "index orders_code_idx is the replica identity; switch it to REPLICA IDENTITY DEFAULT")
	assert.Contains(t, c.NextStep, "only if no logical replication consumer of the table relies on the keys that index gives its changes")
}

// A table with no primary key is told to add one; a key of another kind is
// told this release does not key on it.
func TestPrimaryKeyNextSteps(t *testing.T) {
	f := supportedCopySwapShape()
	f.pkColumns = 0
	c := onlyCause(t, f)
	assert.Equal(t, "the table has no primary key; exactly one smallint, integer, or bigint key column is required", c.Detail)
	assert.Equal(t, "add a single-column integer primary key online", c.NextStep)

	f = supportedCopySwapShape()
	f.pkType = "uuid"
	assert.Equal(t, "copy-and-swap doesn't key on a uuid primary key yet; make this change another way", onlyCause(t, f).NextStep)
}

// The generic dependents are counted in the right number.
func TestDependentsCauseAgreesInNumber(t *testing.T) {
	f := supportedCopySwapShape()
	f.dependents = []string{"function public.count_rows()"}
	c := onlyCause(t, f)
	assert.Equal(t, "1 object depends on the table or its row type and would follow the retained old table: function public.count_rows()", c.Detail)
	assert.Equal(t, "copy-and-swap doesn't carry this dependent yet; make this change another way rather than drop it for the run", c.NextStep)
}

// treeCause decides the facts of a tree member and requires the partitioned
// cause followed by exactly one more, which it returns.
func treeCause(t *testing.T, f copySwapShapeFacts) CopySwapShapeCause {
	t.Helper()
	causes := refuseCopySwapShape(f)
	require.Len(t, causes, 2)
	require.Equal(t, CopySwapCausePartitioned, causes[0].Cause)
	return causes[1]
}

// A partition named as the target names its tree's root, and points at
// another way: the route refuses the root's tree as well.
func TestPartitionTargetCauseNamesTheRoot(t *testing.T) {
	f := supportedCopySwapShape()
	f.isPartition = true
	f.partitionRoot = "public.events"
	c := treeCause(t, f)
	assert.Equal(t, CopySwapCausePartitionTarget, c.Cause)
	assert.Equal(t, "the table is a partition of the tree rooted at public.events", c.Detail)
	assert.Equal(t, "copy-and-swap rebuilds a partition tree only from its root, public.events, and doesn't rebuild a partition tree yet; make this change another way", c.NextStep)
}

// A partition named as the target is refused as one, and then for every
// partition of its root's tree that the root would be refused for, so the
// refusal says up front that the root its next step names is refused too.
// The tree causes follow in decision order: foreign before other-schema.
func TestTreeCausesAreListedInDecisionOrder(t *testing.T) {
	f := supportedCopySwapShape()
	f.relkind = "p"
	f.foreignPartitions = []string{"public.events_old_us"}
	f.otherSchemaPartitions = []string{"archive.events_old_eu"}
	assert.Equal(t, []CopySwapRefusalCause{
		CopySwapCausePartitioned,
		CopySwapCausePartitionForeign,
		CopySwapCausePartitionSchema,
	}, causesOf(f), "the root")

	f.isPartition = true
	f.partitionRoot = "public.events"
	assert.Equal(t, []CopySwapRefusalCause{
		CopySwapCausePartitioned,
		CopySwapCausePartitionTarget,
		CopySwapCausePartitionForeign,
		CopySwapCausePartitionSchema,
	}, causesOf(f), "a partition of the same tree")
}

// Foreign partitions and partitions in another schema are counted in the
// right number and named.
func TestTreePartitionCausesAgreeInNumber(t *testing.T) {
	f := supportedCopySwapShape()
	f.relkind = "p"
	f.foreignPartitions = []string{"public.events_archive"}
	c := treeCause(t, f)
	assert.Equal(t, CopySwapCausePartitionForeign, c.Cause)
	assert.Equal(t, "1 partition is a foreign table: public.events_archive", c.Detail)
	assert.Equal(t, "copy-and-swap can't copy a foreign table's rows, which live on another server, so it won't rebuild a tree that has one; make this change another way", c.NextStep)

	f.foreignPartitions = []string{"public.events_a", "public.events_b"}
	assert.Equal(t, "2 partitions are foreign tables: public.events_a, public.events_b", treeCause(t, f).Detail)

	f = supportedCopySwapShape()
	f.relkind = "p"
	f.otherSchemaPartitions = []string{"archive.events_2025"}
	c = treeCause(t, f)
	assert.Equal(t, CopySwapCausePartitionSchema, c.Cause)
	assert.Equal(t, "1 partition is in another schema than the tree's root: archive.events_2025", c.Detail)

	f.otherSchemaPartitions = []string{"archive.events_2024", "archive.events_2025"}
	assert.Equal(t, "2 partitions are in another schema than the tree's root: archive.events_2024, archive.events_2025", treeCause(t, f).Detail)
}

// A tree root's whole-table causes name the partitions their setting is on,
// beside the table when it has the setting too, in the right number. The
// storage and security causes are decided before the tree cause, so they
// lead.
func TestTreeSettingCausesNameThePartitions(t *testing.T) {
	f := supportedCopySwapShape()
	f.relkind = "p"
	f.unloggedPartitions = []string{"public.events_a"}
	causes := refuseCopySwapShape(f)
	require.Equal(t, []CopySwapRefusalCause{CopySwapCauseUnlogged, CopySwapCausePartitioned}, causesOf(f))
	assert.Equal(t, "partition public.events_a is UNLOGGED; the copy-and-swap shadow must be permanent", causes[0].Detail)

	f = supportedCopySwapShape()
	f.relkind = "p"
	f.forceRLS = true
	f.forceRLSPartitions = []string{"public.events_a", "public.events_b"}
	causes = refuseCopySwapShape(f)
	require.Equal(t, []CopySwapRefusalCause{CopySwapCauseForceRLS, CopySwapCausePartitioned}, causesOf(f))
	assert.Equal(t, "the table and partitions public.events_a and public.events_b have FORCE ROW LEVEL SECURITY; "+
		"the owner-run copier would be subject to their policies", causes[0].Detail)

	f = supportedCopySwapShape()
	f.relkind = "p"
	f.partitionsIdentityNothing = []string{"public.events_a"}
	c := treeCause(t, f)
	assert.Equal(t, CopySwapCauseReplicaIdentity, c.Cause)
	assert.Equal(t, "replica identity is NOTHING on partition public.events_a; DEFAULT or FULL is required", c.Detail)
}

// A tree whose leaves carry both a NOTHING identity and an index identity
// is refused for both, the index first, so NOTHING, the one environmental
// cause, still leads only when it stands alone.
func TestTreeLeavesRefuseBothReplicaIdentities(t *testing.T) {
	f := supportedCopySwapShape()
	f.relkind = "p"
	f.partitionsIdentityNothing = []string{"public.events_a"}
	f.partitionsIdentityIndexes = []string{"events_b_code_idx on partition public.events_b", "events_c_code_idx on partition public.events_c"}
	causes := refuseCopySwapShape(f)
	require.Equal(t, []CopySwapRefusalCause{CopySwapCausePartitioned, CopySwapCauseReplicaIdentityIndex, CopySwapCauseReplicaIdentity}, causesOf(f))
	assert.Equal(t, "replica identities are indexes events_b_code_idx on partition public.events_b and "+
		"events_c_code_idx on partition public.events_c; DEFAULT or FULL is required", causes[1].Detail)
	assert.Contains(t, causes[1].NextStep, "events_c_code_idx on partition public.events_c are the replica identities; "+
		"switch them to REPLICA IDENTITY DEFAULT only if no logical replication consumer of the table relies on the keys those indexes give its changes")
}

// The NOTHING next step names one ALTER TABLE for each table that carries
// it, the root and each partition apart: a partitioned table's REPLICA
// IDENTITY does not reach its partitions, so a statement on the root alone
// would leave the partition refused.
func TestTreeReplicaIdentityNextStepNamesEachTable(t *testing.T) {
	f := supportedCopySwapShape()
	f.schema = "public"
	f.table = "events"
	f.relkind = "p"
	f.partitionsIdentityNothing = []string{"public.events_a"}
	assert.Equal(t, "run ALTER TABLE public.events_a REPLICA IDENTITY DEFAULT with a short lock_timeout: "+
		"it changes only the catalog, under a brief ACCESS EXCLUSIVE lock", treeCause(t, f).NextStep)

	f.replicaIdentity = "n"
	f.partitionsIdentityNothing = []string{"public.events_a", "public.events_b"}
	c := treeCause(t, f)
	assert.Equal(t, "replica identity is NOTHING on the table and partitions public.events_a and public.events_b; DEFAULT or FULL is required", c.Detail)
	assert.Equal(t, "run ALTER TABLE public.events REPLICA IDENTITY DEFAULT, ALTER TABLE public.events_a REPLICA IDENTITY DEFAULT, "+
		"and ALTER TABLE public.events_b REPLICA IDENTITY DEFAULT with a short lock_timeout: "+
		"each changes only the catalog, under a brief ACCESS EXCLUSIVE lock", c.NextStep)

	// A name PostgreSQL folds or cannot read bare is quoted, so the
	// statement names this table and not public.orders.
	f.table = "Orders"
	f.partitionsIdentityNothing = nil
	assert.Contains(t, treeCause(t, f).NextStep, `run ALTER TABLE public."Orders" REPLICA IDENTITY DEFAULT with`)
}

// A tree whose partitions carry triggers or rules of their own says where
// each is: the root's together on the table, each partition's on its
// partition, and the tree, not the table, as what has them.
func TestTriggerCauseSaysWhereATreesTriggersAre(t *testing.T) {
	f := supportedCopySwapShape()
	f.relkind = "p"
	f.triggers = []string{"audit_row", "touch_row"}
	f.partitionTriggers = []string{"fix_a on partition public.events_a"}
	f.partitionRules = []string{"no_delete on partition public.events_b1"}
	c := treeCause(t, f)
	assert.Equal(t, "the tree has 3 user triggers (audit_row and touch_row on the table, fix_a on partition public.events_a) "+
		"and 1 rule (no_delete on partition public.events_b1)", c.Detail)
	assert.Equal(t, "copy-and-swap doesn't carry triggers or rules yet, and the tree has triggers audit_row and touch_row on the table "+
		"and fix_a on partition public.events_a, and rule no_delete on partition public.events_b1; "+
		"make this change another way rather than drop them for the run, which would stop what they do while the copy runs", c.NextStep)

	f = supportedCopySwapShape()
	f.relkind = "p"
	f.rules = []string{"no_update"}
	f.partitionTriggers = []string{"fix_a on partition public.events_a"}
	c = treeCause(t, f)
	assert.Equal(t, "the tree has 1 user trigger (fix_a on partition public.events_a) and 1 rule (no_update on the table)", c.Detail,
		"the root's rule says it is on the table, though no partition has a rule")
}

// No next step asks the operator to drop, disable, or detach what the
// application relies on while the copy runs, other than to say not to.
func TestNoNextStepSuggestsDroppingADependent(t *testing.T) {
	f := supportedCopySwapShape()
	f.relpersistence = "u"
	f.forceRLS = true
	f.relkind = "p"
	f.pkType = "uuid"
	f.replicaIdentity = "i"
	f.replicaIdentityIndex = "orders_code_idx"
	f.foreignKeysIn = []string{"lines_order_fk on public.lines"}
	f.triggers = []string{"touch_row"}
	f.dependentViews = []string{"view public.totals"}
	f.publications = []string{"analytics"}
	f.subscriptions = []string{"sub_orders"}
	f.dependents = []string{"function public.count_rows()"}
	f.foreignPartitions = []string{"public.orders_archive"}
	f.otherSchemaPartitions = []string{"archive.orders_2025"}
	f.otherOwnerPartitions = []string{"public.orders_2025 owned by archiver"}
	f.detachPendingPartitions = []string{"ALTER TABLE public.orders DETACH PARTITION public.orders_2024 FINALIZE"}
	causes := refuseCopySwapShape(f)
	require.Len(t, causes, len(CopySwapRefusalCauses())-len(environmentCauseRaisedBy)-len(treeCauseRaisedBy)-2,
		"every shape cause but NOTHING, which an index identity excludes, and the partition target, which a root is not")

	partition := supportedCopySwapShape()
	partition.isPartition = true
	partition.partitionRoot = "public.orders"
	causes = append(causes, refuseCopySwapShape(partition)...)
	for _, ceiling := range []int{1, -1} {
		count, refused := refusePartitionCount(2, ceiling)
		require.True(t, refused, ceiling)
		causes = append(causes, count)
	}
	for _, c := range causes {
		// The "rather than ..." clause names the drop only to rule it out.
		advice, _, _ := strings.Cut(c.NextStep, "rather than")
		assert.NotRegexp(t, `(?i)\b(drop|disable|detach)\b`, advice, c.Cause)
		assert.NotContains(t, c.NextStep, "NO FORCE", c.Cause)
	}
}

// One cause renders as today's message with its next step after it;
// several are numbered in decision order under one message.
func TestUnsupportedCopySwapShapeErrorListsEveryCause(t *testing.T) {
	f := supportedCopySwapShape()
	f.relpersistence = "u"
	require.EqualError(t, copySwapShapeError(f),
		"copy-and-swap refuses the table shape (copy-and-swap-unlogged): the table is UNLOGGED; the copy-and-swap shadow must be permanent; "+
			"copy-and-swap doesn't carry an UNLOGGED table yet; make this change another way")

	f = supportedCopySwapShape()
	f.forceRLS = true
	f.triggers = []string{"orders_set_updated_at"}
	f.publications = []string{"pub188"}
	err := copySwapShapeError(f)
	var shapeErr *UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, CopySwapCauseForceRLS, shapeErr.Cause)
	assert.Equal(t, shapeErr.Causes[0].Detail, shapeErr.Detail)
	assert.Equal(t, []CopySwapRefusalCause{CopySwapCauseForceRLS, CopySwapCauseTriggers, CopySwapCausePublicationMember}, causesOf(f))
	assert.Regexp(t, `^copy-and-swap refuses the table shape for 3 reasons: \(1\) copy-and-swap-force-rls: .*\. \(2\) copy-and-swap-triggers: .*\. \(3\) copy-and-swap-publication-member: .*publication pub188 publishes this table`, err.Error())
}
