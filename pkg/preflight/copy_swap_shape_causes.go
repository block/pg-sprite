package preflight

import (
	"fmt"
	"strings"

	"github.com/block/pg-sprite/pkg/statement"
)

// CopySwapShapeCause is one shape fact that puts a table outside the
// copy-and-swap route's v1 scope: the cause, the catalog fact behind it
// with the objects it names, and the one next step for the operator. A next
// step never asks the operator to drop or disable a trigger, foreign key,
// publication, policy, or view for the run, since the application would
// lose what it does while the copy runs.
type CopySwapShapeCause struct {
	// Cause is the shape cause.
	Cause CopySwapRefusalCause
	// Detail is the catalog fact behind the cause.
	Detail string
	// NextStep is what the operator does about it.
	NextStep string
}

// anotherWay ends the next step of a cause this release does not carry.
const anotherWay = "make this change another way"

// refuseCopySwapShape decides every cause that puts the facts outside v1
// scope, at most one per cause, or none when the shape is supported.
// Whole-table facts are decided before key and dependent facts, so the
// first cause, the one a single-cause consumer reads, is the one that needs
// the largest change. The environmental causes, a partition another role
// owns and a NOTHING replica identity, are decided last, so one leads, and
// sets the verdict's class, only when no capability boundary refuses the
// table too.
func refuseCopySwapShape(f copySwapShapeFacts) []CopySwapShapeCause {
	// INV: RF-1, RF-2 — every decider runs, and any cause refuses the
	// table; reporting them all changes what is said, not what is admitted.
	var causes []CopySwapShapeCause
	for _, decide := range []func(copySwapShapeFacts) (CopySwapShapeCause, bool){
		refuseUnlogged,
		refuseForceRLS,
		refusePartitioned,
		refusePartitionTarget,
		refuseForeignPartitions,
		refuseOtherSchemaPartitions,
		refusePrimaryKey,
		refuseForeignKeys,
		refuseTriggers,
		refuseDependentViews,
		refusePublications,
		refuseSubscriptions,
		refuseDependents,
		refuseReplicaIdentityIndex,
		refusePartitionOwners,
		refuseDetachPendingPartitions,
		refuseReplicaIdentity,
	} {
		if cause, refused := decide(f); refused {
			causes = append(causes, cause)
		}
	}
	return causes
}

func refuseUnlogged(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	subject, n := subjects(f.relpersistence == "u", f.unloggedPartitions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause:    CopySwapCauseUnlogged,
		Detail:   fmt.Sprintf("%s %s UNLOGGED; the copy-and-swap shadow must be permanent", subject, pick(n, "is", "are")),
		NextStep: "copy-and-swap doesn't carry an UNLOGGED table yet; " + anotherWay,
	}, true
}

func refuseForceRLS(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	subject, n := subjects(f.forceRLS, f.forceRLSPartitions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCauseForceRLS,
		Detail: fmt.Sprintf("%s %s FORCE ROW LEVEL SECURITY; the owner-run copier would be subject to %s policies",
			subject, pick(n, "has", "have"), pick(n, "its", "their")),
		NextStep: "copy-and-swap doesn't copy a table with FORCE ROW LEVEL SECURITY yet; " + anotherWay +
			", and keep FORCE ROW LEVEL SECURITY on, since without it the table's owner bypasses its policies",
	}, true
}

func refusePartitioned(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	var shape string
	switch {
	case f.relkind == "p":
		shape = "a partitioned parent"
	case f.isPartition:
		shape = "a partition"
	case f.inheritsParents > 0 || f.hasSubclass:
		shape = "part of an inheritance tree"
	default:
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause:    CopySwapCausePartitioned,
		Detail:   "the table is " + shape,
		NextStep: "copy-and-swap doesn't carry a table that is " + shape + " yet; " + anotherWay,
	}, true
}

// refusePartitionTarget refuses a partition, sub-partitioned or not, named
// as the target, naming its tree's root. The route rebuilds a tree only
// from its root and refuses every tree today, so the next step points at
// another way rather than at the root.
func refusePartitionTarget(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	if !f.isPartition {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause:    CopySwapCausePartitionTarget,
		Detail:   "the table is a partition of the tree rooted at " + f.partitionRoot,
		NextStep: "copy-and-swap rebuilds a partition tree only from its root, " + f.partitionRoot + ", and doesn't rebuild a partition tree yet; " + anotherWay,
	}, true
}

// refuseForeignPartitions and refuseOtherSchemaPartitions judge the whole
// tree from its root, for the root and for a partition named as the target
// alike, so a partition's refusal already says whether the root its next
// step names would be refused as well.
func refuseForeignPartitions(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.foreignPartitions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCausePartitionForeign,
		Detail: fmt.Sprintf("%s: %s",
			counted(n, "partition is a foreign table", "partitions are foreign tables"), strings.Join(f.foreignPartitions, ", ")),
		NextStep: fmt.Sprintf("copy-and-swap can't copy a foreign table's rows, which live on another server, so it won't rebuild a tree that has %s; %s",
			pick(n, "one", "them"), anotherWay),
	}, true
}

func refuseOtherSchemaPartitions(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.otherSchemaPartitions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCausePartitionSchema,
		Detail: fmt.Sprintf("%s in another schema than the tree's root: %s",
			counted(n, "partition is", "partitions are"), strings.Join(f.otherSchemaPartitions, ", ")),
		NextStep: "copy-and-swap builds a tree's shadow in its root's schema and doesn't place partitions in other schemas yet; " + anotherWay,
	}, true
}

// refusePartitionOwners refuses a tree any partition of which another role
// than the root owns. The copy reads each partition as the root's owner,
// and the shadow partitions the swap puts in their place are all owned by
// that role, so a partition's own owner would neither let the copy read it
// nor survive the swap.
func refusePartitionOwners(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.otherOwnerPartitions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCausePartitionOwner,
		Detail: fmt.Sprintf("%s by another role than the table's owner: %s",
			counted(n, "partition is owned", "partitions are owned"), strings.Join(f.otherOwnerPartitions, ", ")),
		NextStep: "a tree copy-and-swap would copy as the table's owner and swap in a tree with that one owner, and doesn't run yet; " +
			"making the table's owner the owner of " + pick(n, "that partition", "those partitions") + " with ALTER TABLE ... OWNER TO " +
			"is a prerequisite for it, not a way to run it today, so " + anotherWay,
	}, true
}

// refuseDetachPendingPartitions refuses a tree with a partition whose
// DETACH PARTITION ... CONCURRENTLY is pending: one still waiting for older
// snapshots, or one that was cancelled or failed. PostgreSQL keeps such a
// partition under its parent with its bound, but the tree no longer reads
// or writes its rows, so the shadow tree is built without it and the swap
// leaves it under the old tree, whose drop then refuses to drop the table
// being detached. The detail prints, quoted, the statement that finishes
// each detach, which the operator runs on the database: pg-sprite refuses
// to run it. The next step names none, since a next step never asks the
// operator to detach anything. A run already under way names its own shadow
// tree, built while the partition was in the tree, so it needs --restart.
func refuseDetachPendingPartitions(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.detachPendingPartitions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCausePartitionDetachPending,
		Detail: fmt.Sprintf("%s a DETACH PARTITION ... CONCURRENTLY pending; if no detach is still running, run %s on the database directly, since pg-sprite does not run it: %s",
			counted(n, "partition has", "partitions have"), pick(n, "this statement", "these statements"), strings.Join(f.detachPendingPartitions, "; ")),
		NextStep: "the tree no longer reads " + pick(n, "that partition's", "those partitions'") + " rows, so copy-and-swap won't copy " +
			pick(n, "it", "them") + "; once the statement the detail prints has run, run the schema change again, with --restart for a run that already built its shadow tree, or " + anotherWay,
	}, true
}

func refusePrimaryKey(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	refuse := func(detail, nextStep string) (CopySwapShapeCause, bool) {
		return CopySwapShapeCause{Cause: CopySwapCausePKUnsupported, Detail: detail, NextStep: nextStep}, true
	}
	switch {
	case f.pkColumns == 0:
		return refuse("the table has no primary key; exactly one smallint, integer, or bigint key column is required",
			"add a single-column integer primary key online")
	case f.pkColumns != 1:
		return refuse(fmt.Sprintf("the primary key has %d columns; exactly one is required", f.pkColumns),
			"copy-and-swap doesn't key on a composite primary key yet; "+anotherWay)
	}
	switch PKType(f.pkType) {
	case PKSmallint, PKInteger, PKBigint:
	default:
		return refuse(fmt.Sprintf("primary-key column %s has type %s; smallint, integer, or bigint is required", f.pkColumn, f.pkType),
			fmt.Sprintf("copy-and-swap doesn't key on a %s primary key yet; %s", f.pkType, anotherWay))
	}
	if f.pkDeferrable {
		return refuse("the primary key is DEFERRABLE; a non-deferrable key is required",
			"copy-and-swap doesn't key on a DEFERRABLE primary key yet; "+anotherWay)
	}
	return CopySwapShapeCause{}, false
}

// refuseReplicaIdentity and refuseReplicaIdentityIndex read
// pg_class.relreplident of the table and of a tree root's leaves: d =
// DEFAULT (the primary key), f = FULL, n = NOTHING, i = a named index.
// NOTHING logs no old key at all, so DEFAULT only adds the key to what
// UPDATE and DELETE write; an index identity is what other decoders of the
// table receive as the old row's key, so changing it is safe only when none
// relies on it. A tree's leaves can carry both, so each is a decider of its
// own; a table alone carries one. The NOTHING next step names one statement
// per table that carries it, each name quoted as quote_ident quotes it so
// the statement can be run as printed: a partitioned table's REPLICA IDENTITY does
// not reach its partitions, so one statement on the root fixes none of them.
func refuseReplicaIdentity(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	isNothing := f.replicaIdentity == "n"
	subject, n := subjects(isNothing, f.partitionsIdentityNothing)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	detail := "replica identity is NOTHING; DEFAULT or FULL is required"
	if len(f.partitionsIdentityNothing) > 0 {
		detail = "replica identity is NOTHING on " + subject + "; DEFAULT or FULL is required"
	}
	var tables []string
	if isNothing {
		tables = append(tables, statement.QuoteIdent(f.schema)+"."+statement.QuoteIdent(f.table))
	}
	tables = append(tables, f.partitionsIdentityNothing...)
	statements := make([]string, len(tables))
	for i, table := range tables {
		statements[i] = "ALTER TABLE " + table + " REPLICA IDENTITY DEFAULT"
	}
	return CopySwapShapeCause{
		Cause:  CopySwapCauseReplicaIdentity,
		Detail: detail,
		NextStep: fmt.Sprintf("run %s with a short lock_timeout: %s only the catalog, under a brief ACCESS EXCLUSIVE lock",
			nameList(statements), pick(n, "it changes", "each changes")),
	}, true
}

func refuseReplicaIdentityIndex(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	var indexes []string
	if f.replicaIdentity == "i" {
		indexes = append(indexes, f.replicaIdentityIndex)
	}
	indexes = append(indexes, f.partitionsIdentityIndexes...)
	n := len(indexes)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCauseReplicaIdentityIndex,
		Detail: fmt.Sprintf("%s %s; DEFAULT or FULL is required",
			pick(n, "replica identity is index", "replica identities are indexes"), nameList(indexes)),
		NextStep: fmt.Sprintf("copy-and-swap doesn't decode a table whose replica identity is an index yet, and %s%s %s; "+
			"switch %s to REPLICA IDENTITY DEFAULT only if no logical replication consumer of the table relies on the keys %s its changes, "+
			"otherwise %s", pick(n, "index ", "indexes "), nameList(indexes), pick(n, "is the replica identity", "are the replica identities"),
			pick(n, "it", "them"), pick(n, "that index gives", "those indexes give"), anotherWay),
	}, true
}

// subjects names what a whole-table setting is found on, "the table" and
// the partitions it lists, and counts them: "partition public.a",
// "the table and partitions public.a and public.b".
func subjects(table bool, partitions []string) (string, int) {
	var parts []string
	if table {
		parts = append(parts, "the table")
	}
	if len(partitions) > 0 {
		parts = append(parts, pick(len(partitions), "partition ", "partitions ")+nameList(partitions))
	}
	n := len(partitions)
	if table {
		n++
	}
	return strings.Join(parts, " and "), n
}

func refuseForeignKeys(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	total := len(f.foreignKeysIn) + len(f.foreignKeysOut)
	if total == 0 {
		return CopySwapShapeCause{}, false
	}
	var parts []string
	if n := len(f.foreignKeysIn); n > 0 {
		parts = append(parts, fmt.Sprintf("%s the table: %s",
			counted(n, "foreign key references", "foreign keys reference"), strings.Join(f.foreignKeysIn, ", ")))
	}
	if n := len(f.foreignKeysOut); n > 0 {
		parts = append(parts, fmt.Sprintf("%s it: %s",
			counted(n, "foreign key leaves", "foreign keys leave"), strings.Join(f.foreignKeysOut, ", ")))
	}
	return CopySwapShapeCause{
		Cause:  CopySwapCauseForeignKeys,
		Detail: strings.Join(parts, "; "),
		NextStep: fmt.Sprintf("copy-and-swap doesn't re-point foreign keys yet; %s rather than drop %s for the run, which would leave the rows unchecked while the copy runs",
			anotherWay, pick(total, "it", "them")),
	}, true
}

// refuseTriggers names a table's own triggers and rules bare. A tree root
// whose partitions carry their own says where each is, the root's together
// "on the table" and each partition's with its partition, and speaks of the
// tree, so no partition's object is said to be on the table.
func refuseTriggers(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	nTriggers := len(f.triggers) + len(f.partitionTriggers)
	nRules := len(f.rules) + len(f.partitionRules)
	total := nTriggers + nRules
	if total == 0 {
		return CopySwapShapeCause{}, false
	}
	holder, triggers, rules := "the table", f.triggers, f.rules
	onPartitions := len(f.partitionTriggers)+len(f.partitionRules) > 0
	if onPartitions {
		holder = "the tree"
		triggers = located(f.triggers, f.partitionTriggers)
		rules = located(f.rules, f.partitionRules)
	}
	var counts, names []string
	if nTriggers > 0 {
		counts = append(counts, fmt.Sprintf("%s (%s)", counted(nTriggers, "user trigger", "user triggers"), strings.Join(triggers, ", ")))
		names = append(names, pick(nTriggers, "trigger ", "triggers ")+nameList(triggers))
	}
	if nRules > 0 {
		counts = append(counts, fmt.Sprintf("%s (%s)", counted(nRules, "rule", "rules"), strings.Join(rules, ", ")))
		names = append(names, pick(nRules, "rule ", "rules ")+nameList(rules))
	}
	kinds := "triggers or rules"
	switch {
	case nRules == 0:
		kinds = "triggers"
	case nTriggers == 0:
		kinds = "rules"
	}
	where := fmt.Sprintf("%s %s on this table", strings.Join(names, " and "), pick(total, "is", "are"))
	if onPartitions {
		where = "the tree has " + strings.Join(names, ", and ")
	}
	return CopySwapShapeCause{
		Cause:  CopySwapCauseTriggers,
		Detail: holder + " has " + strings.Join(counts, " and "),
		NextStep: fmt.Sprintf("copy-and-swap doesn't carry %s yet, and %s; %s rather than drop %s for the run, which would stop what %s while the copy runs",
			kinds, where, anotherWay, pick(total, "it", "them"), pick(total, "it does", "they do")),
	}, true
}

// located lists a tree's objects of one kind by where they are: the root's
// own together, "a and b on the table", then each partition's, which names
// its partition already.
func located(own, onPartitions []string) []string {
	if len(own) == 0 {
		return onPartitions
	}
	return append([]string{nameList(own) + " on the table"}, onPartitions...)
}

func refuseDependentViews(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.dependentViews)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause:  CopySwapCauseDependentViews,
		Detail: fmt.Sprintf("%s %s from the table", nameList(f.dependentViews), pick(n, "selects", "select")),
		NextStep: fmt.Sprintf("copy-and-swap doesn't re-point views yet; %s rather than drop %s for the run, which would break the queries that read %s while the copy runs",
			anotherWay, pick(n, "it", "them"), pick(n, "it", "them")),
	}, true
}

func refusePublications(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.publications)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCausePublicationMember,
		Detail: fmt.Sprintf("%s the table: %s",
			counted(n, "publication other than the engine's own publishes", "publications other than the engine's own publish"), strings.Join(f.publications, ", ")),
		NextStep: fmt.Sprintf("copy-and-swap doesn't re-point publications yet, and %s%s %s this table; %s rather than take the table out of %s, which would stop %s subscribers receiving its changes",
			pick(n, "publication ", "publications "), nameList(f.publications), pick(n, "publishes", "publish"), anotherWay, pick(n, "it", "them"), pick(n, "its", "their")),
	}, true
}

func refuseSubscriptions(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.subscriptions)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCauseSubscriptionTarget,
		Detail: fmt.Sprintf("%s changes into the table: %s",
			counted(n, "subscription applies", "subscriptions apply"), strings.Join(f.subscriptions, ", ")),
		NextStep: fmt.Sprintf("copy-and-swap doesn't re-point subscriptions yet, and %s%s %s into this table; %s and leave %s in place, since without %s the table stops receiving the publisher's changes",
			pick(n, "subscription ", "subscriptions "), nameList(f.subscriptions), pick(n, "applies", "apply"), anotherWay, pick(n, "it", "them"), pick(n, "it", "them")),
	}, true
}

func refuseDependents(f copySwapShapeFacts) (CopySwapShapeCause, bool) {
	n := len(f.dependents)
	if n == 0 {
		return CopySwapShapeCause{}, false
	}
	return CopySwapShapeCause{
		Cause: CopySwapCauseDependents,
		Detail: fmt.Sprintf("%s on the table or its row type and would follow the retained old table: %s",
			counted(n, "object depends", "objects depend"), strings.Join(f.dependents, "; ")),
		NextStep: fmt.Sprintf("copy-and-swap doesn't carry %s yet; %s rather than drop %s for the run",
			pick(n, "this dependent", "these dependents"), anotherWay, pick(n, "it", "them")),
	}, true
}

// counted renders n with the singular or plural phrase that follows it:
// "1 rule", "2 rules".
func counted(n int, singular, plural string) string {
	return fmt.Sprintf("%d %s", n, pick(n, singular, plural))
}

// pick returns singular for exactly one and plural otherwise.
func pick(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// nameList joins names as prose: "a", "a and b", "a, b, and c".
func nameList(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	default:
		return strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
	}
}
