package preflight

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/refusal"
)

// EngineSchema is the schema the engine owns in every target database: the
// checkpoint table lives in it, and so does every function the engine
// installs for a run. A trigger on the target whose function lives in this
// schema is the engine's own, not a user trigger, and the shape check sets
// it aside the way it sets aside the engine's own publication.
const EngineSchema = "pgsprite"

// CopySwapRefusalCause identifies which table shape put a target outside the
// copy-and-swap route's v1 scope. The zero value means the shape is supported.
type CopySwapRefusalCause string

const (
	// CopySwapCausePKUnsupported means the table has no primary key, a
	// multi-column one, one whose type is outside the integer family the
	// chunker keys on, or a DEFERRABLE one. A deferrable key is checked at
	// the end of each statement rather than per row, so one statement can
	// move a row onto a key another row still holds and the decoded stream
	// no longer has one row per key, which the applier's buffer relies on;
	// the server also declines to use it as the DEFAULT replica identity,
	// so every UPDATE on a published table would fail.
	CopySwapCausePKUnsupported CopySwapRefusalCause = "copy-and-swap-pk-unsupported"
	// CopySwapCauseReplicaIdentity means the table's replica identity is
	// NOTHING, so decoded UPDATE and DELETE events would not carry the key
	// the applier needs.
	CopySwapCauseReplicaIdentity CopySwapRefusalCause = "copy-and-swap-replica-identity"
	// CopySwapCauseReplicaIdentityIndex means the table's replica identity
	// is a named index, so decoded UPDATE and DELETE events carry that
	// index's columns rather than the primary key the applier keys on.
	// Other logical decoding consumers of the table may rely on those
	// columns, so switching the identity is not a step the refusal can
	// take for granted.
	CopySwapCauseReplicaIdentityIndex CopySwapRefusalCause = "copy-and-swap-replica-identity-index"
	// CopySwapCauseForeignKeys means a foreign key references the table or
	// leaves it; either is bound to the table's OID and would follow the
	// retained old table through a rename swap.
	CopySwapCauseForeignKeys CopySwapRefusalCause = "copy-and-swap-foreign-keys"
	// CopySwapCauseTriggers means the table carries a user trigger or a
	// rewrite rule, both OID-bound dependents a rename swap strands.
	CopySwapCauseTriggers CopySwapRefusalCause = "copy-and-swap-triggers"
	// CopySwapCausePartitioned means the table is a partitioned parent, a
	// partition, or part of an inheritance tree.
	CopySwapCausePartitioned CopySwapRefusalCause = "copy-and-swap-partitioned"
	// CopySwapCausePartitionTarget means the table is a partition, at any
	// depth. Its parent's partition key and the rows routed to it bind its
	// shape, so a partition tree is rebuilt from its root, which the
	// refusal names, and never from one of its partitions.
	CopySwapCausePartitionTarget CopySwapRefusalCause = "copy-and-swap-partition-target"
	// CopySwapCausePartitionForeign means a partition in the table's tree,
	// read from its root, is a foreign table: its rows live on another server, so the copy cannot
	// write them into a shadow and the swap cannot rename it locally.
	CopySwapCausePartitionForeign CopySwapRefusalCause = "copy-and-swap-partition-foreign"
	// CopySwapCausePartitionSchema means a partition in the table's tree,
	// read from its root, is in another schema than the root's, while the
	// shadow tree is built in the root's schema alone.
	CopySwapCausePartitionSchema CopySwapRefusalCause = "copy-and-swap-partition-schema"
	// CopySwapCausePartitionOwner means a partition under the table is
	// owned by another role than the table. The copy reads each partition
	// as the table's owner, and the shadow tree the swap puts in its place
	// is owned by that one role.
	CopySwapCausePartitionOwner CopySwapRefusalCause = "copy-and-swap-partition-owner"
	// CopySwapCausePartitionDetachPending means a partition under the
	// table, at any depth, was left by a DETACH PARTITION ... CONCURRENTLY
	// that did not finish. The tree no longer reads or writes its rows, so
	// the shadow tree is built without it and the swap leaves it under the
	// old tree, whose drop then refuses to drop the table being detached:
	// the run would copy the whole tree only to stop at its last step.
	CopySwapCausePartitionDetachPending CopySwapRefusalCause = "copy-and-swap-partition-detach-pending"
	// CopySwapCausePartitionCount means a tree's root has more leaf
	// partitions than the run's ceiling (CopySwapEnvironment.MaxPartitions)
	// admits. Every leaf takes a copy, a checksum pass, and renames that the
	// cutover runs under one lock on the whole tree, so the ceiling bounds
	// the leaves' share of that lock and its hold; the swap also locks and
	// renames each sub-partitioned partition and every partition index,
	// which the ceiling does not count.
	CopySwapCausePartitionCount CopySwapRefusalCause = "copy-and-swap-partition-count"
	// CopySwapCauseUnlogged means the table is UNLOGGED, while the shadow
	// created by LIKE would be permanent.
	CopySwapCauseUnlogged CopySwapRefusalCause = "copy-and-swap-unlogged"
	// CopySwapCauseForceRLS means the table has FORCE ROW LEVEL SECURITY:
	// the copier runs as the owner, whose reads of the source would be
	// filtered and whose writes into the shadow would be rejected by the
	// replicated policies, and the shadow must carry those policies before
	// it holds a row.
	CopySwapCauseForceRLS CopySwapRefusalCause = "copy-and-swap-force-rls"
	// CopySwapCauseDependentViews means a view or materialized view
	// selects from the table; its rewrite rule is bound to the table's OID
	// and would keep reading the retained old table after the swap.
	CopySwapCauseDependentViews CopySwapRefusalCause = "copy-and-swap-dependent-views"
	// CopySwapCausePublicationMember means a publication other than the
	// engine's own publishes the table. Explicit membership is bound to the
	// table's OID, so subscribers would keep following the old table; a
	// FOR ALL TABLES or FOR TABLES IN SCHEMA publication publishes every
	// new table in its scope, the shadow included, so its subscribers would
	// receive the copy's writes to a relation they do not have.
	CopySwapCausePublicationMember CopySwapRefusalCause = "copy-and-swap-publication-member"
	// CopySwapCauseSubscriptionTarget means a subscription on this database
	// applies changes into the table; the subscription binds it by OID, so
	// after the swap the apply worker would find no state for the new
	// relation and skip its changes without an error.
	CopySwapCauseSubscriptionTarget CopySwapRefusalCause = "copy-and-swap-subscription-target"
	// CopySwapCauseDependents means an object the causes above do not name
	// depends on the table's OID or its row type — a rule on another table
	// that writes into it, a SQL-standard function body that reads it, a
	// policy on another table whose expression consults it, a column of its
	// row type — and the swap carries none of them to the new table.
	CopySwapCauseDependents CopySwapRefusalCause = "copy-and-swap-dependents"
)

// CopySwapRefusalCauses returns the closed set of copy-and-swap refusal
// causes — the shape causes above and the environment causes in
// copy_swap_environment.go — so documentation and consumers can enumerate
// them instead of maintaining their own list.
func CopySwapRefusalCauses() []CopySwapRefusalCause {
	return []CopySwapRefusalCause{
		CopySwapCausePKUnsupported,
		CopySwapCauseReplicaIdentity,
		CopySwapCauseReplicaIdentityIndex,
		CopySwapCauseForeignKeys,
		CopySwapCauseTriggers,
		CopySwapCausePartitioned,
		CopySwapCausePartitionTarget,
		CopySwapCausePartitionForeign,
		CopySwapCausePartitionSchema,
		CopySwapCausePartitionOwner,
		CopySwapCausePartitionDetachPending,
		CopySwapCauseUnlogged,
		CopySwapCauseForceRLS,
		CopySwapCauseDependentViews,
		CopySwapCausePublicationMember,
		CopySwapCauseSubscriptionTarget,
		CopySwapCauseDependents,
		CopySwapCausePartitionCount,
		CopySwapCauseLogicalDecodingUnavailable,
		CopySwapCauseSlotCollision,
		CopySwapCauseSlotHeadroom,
		CopySwapCauseDiskHeadroom,
	}
}

// Class is the routing class of the cause, from docs/refusal-classes.md:
// what kind of boundary the consumer is looking at. A replica identity of
// NOTHING, which the operator can set to DEFAULT, and every cluster and
// volume cause — a server setting, a foreign slot, exhausted slot or sender
// headroom, a short or unmeasured volume — are environmental: the same table
// is admitted once state outside the engine changes, and no engine release
// is waited on. So is a partition another role owns: the operator gives it to
// the table's owner. So is a partition whose detach did not finish: the
// operator finishes it. So is a tree with more leaves than the run's ceiling:
// the ceiling is the caller's size policy, raised to admit the same tree.
// Every other shape cause is a capability boundary: a wider key
// family, an index replica identity other decoders may rely on, an OID-bound
// dependent re-pointed at cutover, a persistence or row-security path the
// engine has not built. A partition named as the target and a tree with a
// foreign partition are by design: a tree is rebuilt from its root, and a
// foreign partition's rows are another server's. The class is a triage
// decision; the cause's row in the document decides what the consumer does
// next. The zero cause, and an unknown one, have no class.
func (c CopySwapRefusalCause) Class() refusal.Class {
	switch c {
	case CopySwapCauseReplicaIdentity,
		CopySwapCausePartitionOwner,
		CopySwapCausePartitionDetachPending,
		CopySwapCausePartitionCount,
		CopySwapCauseLogicalDecodingUnavailable,
		CopySwapCauseSlotCollision,
		CopySwapCauseSlotHeadroom,
		CopySwapCauseDiskHeadroom:
		return refusal.ClassEnvironmental
	case CopySwapCausePartitionTarget,
		CopySwapCausePartitionForeign:
		return refusal.ClassByDesign
	case CopySwapCausePKUnsupported,
		CopySwapCauseReplicaIdentityIndex,
		CopySwapCauseForeignKeys,
		CopySwapCauseTriggers,
		CopySwapCausePartitioned,
		CopySwapCausePartitionSchema,
		CopySwapCauseUnlogged,
		CopySwapCauseForceRLS,
		CopySwapCauseDependentViews,
		CopySwapCausePublicationMember,
		CopySwapCauseSubscriptionTarget,
		CopySwapCauseDependents:
		return refusal.ClassCapabilityBoundary
	default:
		return ""
	}
}

// CopySwapRefusalCauseOf returns the cause carried by a copy-and-swap shape
// or environment refusal anywhere in err's chain, or the zero cause when
// err is neither.
func CopySwapRefusalCauseOf(err error) CopySwapRefusalCause {
	if shape, ok := errors.AsType[*UnsupportedCopySwapShapeError](err); ok {
		return shape.Cause
	}
	if env, ok := errors.AsType[*CopySwapEnvironmentError](err); ok {
		return env.Cause
	}
	return ""
}

// UnsupportedCopySwapShapeError reports that the target table's shape is
// outside the copy-and-swap route's v1 scope. Cause and Detail are the
// primary cause, the first the shape check decides; Causes lists every
// cause the table has, the primary first, so one refusal names all of
// them. Identifiers in the details appear unquoted, so a renderer
// embedding them in structured output owns escaping them.
type UnsupportedCopySwapShapeError struct {
	// Cause is the primary shape that triggered the refusal.
	Cause CopySwapRefusalCause
	// Detail is the catalog fact behind the primary cause.
	Detail string
	// Causes is every shape cause the table has, in the order the shape
	// check decides them, so Causes[0] is Cause.
	Causes []CopySwapShapeCause
	// NoPrimaryKey reports that the table was refused with
	// CopySwapCausePKUnsupported as its primary cause because it has no
	// primary key at all, the one key shape the operator can fix online by
	// adding a key. False for a uuid, text, composite, or DEFERRABLE key,
	// and for every other primary cause.
	NoPrimaryKey bool
}

// copySwapShapeError returns the refusal for facts outside v1 scope, or nil
// when the shape is supported.
func copySwapShapeError(f copySwapShapeFacts) error {
	return shapeErrorFrom(f, refuseCopySwapShape(f))
}

// shapeErrorFrom is the refusal for causes decided from f, primary first,
// or nil when there are none.
func shapeErrorFrom(f copySwapShapeFacts, causes []CopySwapShapeCause) error {
	if len(causes) == 0 {
		return nil
	}
	primary := causes[0]
	return &UnsupportedCopySwapShapeError{
		Cause:        primary.Cause,
		Detail:       primary.Detail,
		Causes:       causes,
		NoPrimaryKey: primary.Cause == CopySwapCausePKUnsupported && f.pkColumns == 0,
	}
}

// Error implements the error interface: the one cause with its next step,
// or every cause numbered in decision order.
func (e *UnsupportedCopySwapShapeError) Error() string {
	if len(e.Causes) <= 1 {
		msg := fmt.Sprintf("copy-and-swap refuses the table shape (%s): %s", e.Cause, e.Detail)
		if len(e.Causes) == 1 && e.Causes[0].NextStep != "" {
			msg += "; " + e.Causes[0].NextStep
		}
		return msg
	}
	parts := make([]string, len(e.Causes))
	for i, c := range e.Causes {
		parts[i] = fmt.Sprintf("(%d) %s: %s; %s", i+1, c.Cause, c.Detail, c.NextStep)
	}
	return fmt.Sprintf("copy-and-swap refuses the table shape for %d reasons: %s", len(e.Causes), strings.Join(parts, ". "))
}

// ErrCopySwapProofMismatch is returned when the privilege proof handed to the
// shape check was not verified at the copy-and-swap tier.
var ErrCopySwapProofMismatch = errors.New("privilege proof was not verified at the copy-and-swap tier")

// copySwapShapeFacts is one catalog snapshot of every shape fact the
// copy-and-swap route decides on, gathered in a single round trip so the
// checks cannot disagree about when they looked.
type copySwapShapeFacts struct {
	database string
	schema   string
	// table is the table's own name, as the catalog spells it.
	table string
	oid   uint32
	// namespaceOID is the table's schema, and serverVersion the
	// server_version_num, which the publication reads need.
	namespaceOID    uint32
	serverVersion   int
	relkind         string
	relpersistence  string
	forceRLS        bool
	isPartition     bool
	hasSubclass     bool
	inheritsParents int64
	// partitionRoot names, as schema.table, the root of the partition tree
	// a partition belongs to, and is empty for a table that is not a
	// partition.
	partitionRoot string
	// foreignPartitions names, as schema.table, every foreign table among
	// the partitions under the tree's root, at any depth, and
	// otherSchemaPartitions every partition under it in another schema
	// than the root's. The root is the table itself unless the table is a
	// partition, so a partition named as the target reports the causes the
	// root it is sent to would be refused for.
	foreignPartitions     []string
	otherSchemaPartitions []string
	// partitionsIdentityNothing, partitionsIdentityIndexes,
	// unloggedPartitions, and forceRLSPartitions are a tree root's
	// partitions whose own settings fail the checks the root's settings get
	// (see copySwapPartitionFacts); empty for every other table.
	partitionsIdentityNothing []string
	partitionsIdentityIndexes []string
	unloggedPartitions        []string
	forceRLSPartitions        []string
	// otherOwnerPartitions names a tree root's partitions, at any depth,
	// that another role than the root owns, each as "schema.partition owned
	// by role"; empty for every other table.
	otherOwnerPartitions []string
	// detachPendingPartitions names a tree root's partitions, at any depth,
	// whose DETACH PARTITION ... CONCURRENTLY did not finish, each as
	// "schema.partition of schema.parent"; empty for every other table.
	detachPendingPartitions []string
	// leafPartitions counts a tree root's leaves, at any depth, that hold
	// rows here: its ordinary tables, not a partitioned or a foreign
	// partition. Zero for every other table.
	leafPartitions  int64
	replicaIdentity string
	// replicaIdentityIndex names the index a replica identity of USING
	// INDEX selects, and is empty for every other identity.
	replicaIdentityIndex string
	pkColumns            int64
	pkColumn             string
	pkType               string
	pkDeferrable         bool
	// foreignKeysOut describes each foreign key on the table as "name to
	// schema.table", and foreignKeysIn each foreign key referencing it as
	// "name on schema.table".
	foreignKeysOut []string
	foreignKeysIn  []string
	// triggers and rules name the table's user triggers and rewrite rules,
	// and partitionTriggers and partitionRules a tree root's partitions'
	// own, each as "name on partition schema.table".
	triggers          []string
	rules             []string
	partitionTriggers []string
	partitionRules    []string
	// dependentViews describes each view or materialized view selecting
	// from the table as "view schema.name" or "materialized view
	// schema.name".
	dependentViews []string
	// publications names every publication that publishes the table, in
	// any form, other than the engine's own for this table.
	publications []string
	// subscriptions names every subscription applying into the table.
	subscriptions []string
	// dependents describes every object that depends on the table's OID or
	// row type without being the table's own.
	dependents []string
}

// CheckCopySwapShape verifies that schema.table (search_path resolution when
// schema is empty) has the shape the copy-and-swap route supports in v1: an
// ordinary table outside any partition or inheritance tree, exactly one
// non-deferrable smallint, integer, or bigint primary-key column, a replica
// identity of DEFAULT or FULL, no FORCE ROW LEVEL SECURITY, no foreign keys, triggers,
// or rules, no dependent views, no publication other than the engine's own
// publishing it, no subscription applying into it, and no other object
// depending on its OID or row type. The role proof must have been verified
// at TierCopyAndSwap; the owner it carries is the role the shadow builder
// creates shadow objects as. On success it returns the CopySwapShape proof
// carrying the catalog-resolved database and schema, which only
// CheckCopySwapEnvironment accepts: the facts the server cannot settle from
// the table alone — logical decoding, slot and disk headroom — are that
// check's, and the CopySwapTarget every writing step requires is minted
// there. CheckCopySwap runs the whole sequence. The catalog reads are
// pg_catalog-qualified, so the result does not depend on the pool's
// search_path; the pool should still come from dbconn.NewPool, which bounds
// every session's timeouts.
func CheckCopySwapShape(ctx context.Context, pool *pgxpool.Pool, schema, table string, role PrivilegedRole) (CopySwapShape, error) {
	if role.Tier() != TierCopyAndSwap || role.Owner() == "" {
		return CopySwapShape{}, fmt.Errorf("%w: tier %q, owner %q", ErrCopySwapProofMismatch, role.Tier(), role.Owner())
	}
	facts, err := gatherCopySwapShapeFacts(ctx, pool, schema, table)
	if err != nil {
		return CopySwapShape{}, err
	}
	if err := copySwapShapeError(facts); err != nil {
		return CopySwapShape{}, err
	}
	// INV: ST-6, RF-1, RF-2, RF-3
	return mintCopySwapShape(facts, table, role, false), nil
}

// mintCopySwapShape is the proof for a table whose facts a shape check
// has admitted, the root of a partition tree when tree is set.
func mintCopySwapShape(facts copySwapShapeFacts, table string, role PrivilegedRole, tree bool) CopySwapShape {
	return CopySwapShape{
		copySwapShape: copySwapShape{
			database:  facts.database,
			schema:    facts.schema,
			table:     table,
			pkColumn:  facts.pkColumn,
			pkType:    PKType(facts.pkType),
			ownerRole: role.Owner(),
			oid:       facts.oid,
			tree:      tree,
		},
		logicalDecoding: role.LogicalDecoding(),
	}
}

// CheckCopySwapPartitioning returns the refusal CheckCopySwapShape gives
// schema.table when the table is a partitioned parent, a partition, or part
// of an inheritance tree: an *UnsupportedCopySwapShapeError carrying
// CopySwapCausePartitioned, or CopySwapCauseUnlogged or
// CopySwapCauseForceRLS when the table or a partition of it is also
// UNLOGGED or forces row security, which the shape check decides first,
// with every other shape cause the table has listed after it. It returns
// nil for a table
// outside such a tree, supported or not, and mints no proof. It is for a
// caller that previews the route without running it — a dry run, which
// proves no privilege and reads no environment — so the preview gives every
// table in a partition or inheritance tree the refusal the route's
// preflight gives it, read from the same catalog facts and decided by the
// same rule, and leaves every other table to that preflight, which reads
// the facts again when the route runs. The pool should come from
// dbconn.NewPool.
func CheckCopySwapPartitioning(ctx context.Context, pool *pgxpool.Pool, schema, table string) error {
	facts, err := gatherCopySwapShapeFacts(ctx, pool, schema, table)
	if err != nil {
		return err
	}
	if !facts.inPartitionOrInheritanceTree() {
		return nil
	}
	return copySwapShapeError(facts)
}

// inPartitionOrInheritanceTree reports whether the table is a partitioned
// parent, a partition, or a parent or child in an inheritance tree.
func (f copySwapShapeFacts) inPartitionOrInheritanceTree() bool {
	return f.relkind == "p" || f.isPartition || f.inheritsParents > 0 || f.hasSubclass
}

// RecheckCopySwapShape verifies inside the build transaction that the proven
// relation still has the admitted shape, identity, and primary key.
func RecheckCopySwapShape(ctx context.Context, tx pgx.Tx, target CopySwapTarget) error {
	facts, err := gatherCopySwapShapeFacts(ctx, tx, target.schema, target.table)
	if err != nil {
		return err
	}
	if facts.oid != target.oid {
		return fmt.Errorf("%w: relation OID changed from %d to %d", ErrCopySwapProofMismatch, target.oid, facts.oid)
	}
	if err := copySwapShapeError(facts); err != nil {
		return err
	}
	return requireProvenKey(facts, target)
}

// requireProvenKey refuses a relation whose primary key is no longer the
// column and type the proof recorded: the copy chunks and pairs rows on
// the proof's key column, so a key renamed away, with another column
// taking its name, would key the copy on a column that need not be unique.
func requireProvenKey(f copySwapShapeFacts, target CopySwapTarget) error {
	if f.pkColumn != target.pkColumn || PKType(f.pkType) != target.pkType {
		// INV: RF-1
		return fmt.Errorf("%w: primary key changed from %s %s to %s %s", ErrCopySwapProofMismatch, target.pkColumn, target.pkType, f.pkColumn, f.pkType)
	}
	return nil
}

// gatherCopySwapShapeFacts snapshots the shape facts in one query. The
// primary-key facts come from the table's PRIMARY KEY constraint; a table
// without one reports zero key columns. Objects the refusal names are read
// by name: the replica identity index, each foreign key with the table at
// its other end, each trigger and rule, each dependent view, and each
// subscription. A foreign key is named once, in either direction: the
// clones PostgreSQL gives each partition of a partitioned referencing or
// referenced table (conparentid set) are the key's own, not keys of their
// own, and a key from the table itself or one of its partitions is named
// only as one that leaves it. A tree root's
// partitions are read in a statement of their own and folded in (see
// gatherCopySwapPartitionFacts). Internal triggers (the ones a
// foreign key installs) are excluded from the trigger names because the
// foreign-key cause already accounts for them, and so is a trigger whose
// function lives in EngineSchema: that is the engine's own, installed for a
// run and removed with the retained old table, and a run that re-proves its
// table while it is in place must not refuse the table on it. Dependent views are the
// distinct views and materialized views whose rewrite rules pg_depend
// records against the table; the table's own rules are named as rules.
// Publications are read in a second statement straight from the catalog —
// FOR ALL TABLES publications, FOR TABLE memberships, and FOR TABLES IN
// SCHEMA memberships of the table's schema — rather than through
// pg_publication_tables, whose set-returning function looks each
// publication it has listed up again by name and fails the whole read when
// another session has dropped one in between, as a concurrent run's drop of
// its own publication does; the engine's own publication for this table is
// set aside by its exact derived name. Dependents are the distinct pg_depend normal
// dependents of the table's OID or its row type, less the objects that are
// the table's own (an auto or internal edge back to it: indexes,
// constraints, owned sequences, triggers, policies, defaults) and less the
// foreign keys referencing the table, the dependent views' rules, and the
// table's inheritance children, which their own causes name, so a refusal
// that reports every cause names each object once. A partition's tree root
// is read with pg_partition_root, and the partitions under the tree's root,
// the table itself when it is not a partition, at every depth, by walking
// pg_inherits through children that are partitions, so no member of an
// inheritance tree is listed. The walk is a catalog read and takes no lock
// on the partitions it describes, where pg_partition_tree would take
// ACCESS SHARE on each and queue behind a sibling's ACCESS EXCLUSIVE. A
// foreign key from the table to itself is named once, as one that leaves
// it. Each is described the way pg_describe_object renders it. Every
// catalog name is pg_catalog-qualified so the facts resolve to the real
// catalog whatever search_path the session carries.
func gatherCopySwapShapeFacts(ctx context.Context, db rowQuerier, schema, table string) (copySwapShapeFacts, error) {
	// INV: CO-9 — every function, operator, relation, and type is
	// pg_catalog-qualified, operators included (IN and IS DISTINCT FROM
	// resolve = through the search_path, so they are spelled out).
	const q = `
		SELECT pg_catalog.current_database()::pg_catalog.text, n.nspname::pg_catalog.text, c.oid,
		       c.relkind::pg_catalog.text,
		       c.relpersistence::pg_catalog.text,
		       c.relforcerowsecurity,
		       c.relispartition,
		       c.relhassubclass,
		       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_inherits i WHERE i.inhrelid OPERATOR(pg_catalog.=) c.oid),
		       COALESCE((SELECT pg_catalog.concat(rn.nspname, '.', r.relname)
		                   FROM pg_catalog.pg_class r
		                   JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) r.relnamespace
		                  WHERE c.relispartition
		                    AND r.oid OPERATOR(pg_catalog.=) pg_catalog.pg_partition_root(c.oid::pg_catalog.regclass)), ''),
		       tp.foreign_partitions,
		       tp.other_schema_partitions,
		       c.relreplident::pg_catalog.text,
		       COALESCE((SELECT ic.relname::pg_catalog.text FROM pg_catalog.pg_index ix JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) ix.indexrelid
		                 WHERE ix.indrelid OPERATOR(pg_catalog.=) c.oid AND ix.indisreplident), ''),
		       COALESCE((SELECT pg_catalog.cardinality(k.conkey) FROM pg_catalog.pg_constraint k WHERE k.conrelid OPERATOR(pg_catalog.=) c.oid AND k.contype OPERATOR(pg_catalog.=) 'p'), 0),
		       COALESCE((SELECT a.attname::pg_catalog.text FROM pg_catalog.pg_constraint k JOIN pg_catalog.pg_attribute a ON a.attrelid OPERATOR(pg_catalog.=) c.oid AND a.attnum OPERATOR(pg_catalog.=) k.conkey[1]
		                 WHERE k.conrelid OPERATOR(pg_catalog.=) c.oid AND k.contype OPERATOR(pg_catalog.=) 'p' AND pg_catalog.cardinality(k.conkey) OPERATOR(pg_catalog.=) 1), ''),
		       COALESCE((SELECT pg_catalog.format_type(a.atttypid, a.atttypmod) FROM pg_catalog.pg_constraint k JOIN pg_catalog.pg_attribute a ON a.attrelid OPERATOR(pg_catalog.=) c.oid AND a.attnum OPERATOR(pg_catalog.=) k.conkey[1]
		                 WHERE k.conrelid OPERATOR(pg_catalog.=) c.oid AND k.contype OPERATOR(pg_catalog.=) 'p' AND pg_catalog.cardinality(k.conkey) OPERATOR(pg_catalog.=) 1), ''),
		       COALESCE((SELECT k.condeferrable FROM pg_catalog.pg_constraint k WHERE k.conrelid OPERATOR(pg_catalog.=) c.oid AND k.contype OPERATOR(pg_catalog.=) 'p'), false),
		       (SELECT COALESCE(pg_catalog.array_agg(fk.description ORDER BY fk.description), '{}')
		          FROM (SELECT pg_catalog.concat(k.conname, ' to ', rn.nspname, '.', r.relname) AS description
		                  FROM pg_catalog.pg_constraint k
		                  JOIN pg_catalog.pg_class r ON r.oid OPERATOR(pg_catalog.=) k.confrelid
		                  JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) r.relnamespace
		                 WHERE k.conrelid OPERATOR(pg_catalog.=) c.oid AND k.contype OPERATOR(pg_catalog.=) 'f'
		                   AND k.conparentid OPERATOR(pg_catalog.=) 0) fk),
		       (SELECT COALESCE(pg_catalog.array_agg(fk.description ORDER BY fk.description), '{}')
		          FROM (SELECT pg_catalog.concat(k.conname, ' on ', rn.nspname, '.', r.relname) AS description
		                  FROM pg_catalog.pg_constraint k
		                  JOIN pg_catalog.pg_class r ON r.oid OPERATOR(pg_catalog.=) k.conrelid
		                  JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) r.relnamespace
		                 WHERE k.confrelid OPERATOR(pg_catalog.=) c.oid AND k.contype OPERATOR(pg_catalog.=) 'f'
		                   AND k.conparentid OPERATOR(pg_catalog.=) 0
		                   AND k.conrelid OPERATOR(pg_catalog.<>) c.oid
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_partition_ancestors(k.conrelid::pg_catalog.regclass) a
		                                    WHERE a.relid::pg_catalog.oid OPERATOR(pg_catalog.=) c.oid)) fk),
		       (SELECT COALESCE(pg_catalog.array_agg(t.tgname::pg_catalog.text ORDER BY t.tgname), '{}')
		          FROM pg_catalog.pg_trigger t
		         WHERE t.tgrelid OPERATOR(pg_catalog.=) c.oid
		           AND NOT t.tgisinternal
		           AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_proc p
		                             JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.pronamespace
		                            WHERE p.oid OPERATOR(pg_catalog.=) t.tgfoid AND pn.nspname OPERATOR(pg_catalog.=) $3)),
		       (SELECT COALESCE(pg_catalog.array_agg(r.rulename::pg_catalog.text ORDER BY r.rulename), '{}')
		          FROM pg_catalog.pg_rewrite r WHERE r.ev_class OPERATOR(pg_catalog.=) c.oid),
		       (SELECT COALESCE(pg_catalog.array_agg(dv.description ORDER BY dv.description), '{}')
		          FROM (SELECT DISTINCT pg_catalog.concat(CASE WHEN v.relkind OPERATOR(pg_catalog.=) 'm' THEN 'materialized view ' ELSE 'view ' END,
		                                                  vn.nspname, '.', v.relname) AS description
		                  FROM pg_catalog.pg_depend d
		                  JOIN pg_catalog.pg_rewrite r ON r.oid OPERATOR(pg_catalog.=) d.objid
		                  JOIN pg_catalog.pg_class v ON v.oid OPERATOR(pg_catalog.=) r.ev_class
		                  JOIN pg_catalog.pg_namespace vn ON vn.oid OPERATOR(pg_catalog.=) v.relnamespace
		                 WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		                   AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                   AND d.refobjid OPERATOR(pg_catalog.=) c.oid
		                   AND v.oid OPERATOR(pg_catalog.<>) c.oid
		                   AND (v.relkind OPERATOR(pg_catalog.=) 'v' OR v.relkind OPERATOR(pg_catalog.=) 'm')) dv),
		       c.relnamespace,
		       pg_catalog.current_setting('server_version_num')::int,
		       (SELECT COALESCE(pg_catalog.array_agg(s.subname::pg_catalog.text ORDER BY s.subname), '{}')
		          FROM pg_catalog.pg_subscription_rel sr
		          JOIN pg_catalog.pg_subscription s ON s.oid OPERATOR(pg_catalog.=) sr.srsubid
		         WHERE sr.srrelid OPERATOR(pg_catalog.=) c.oid),
		       (SELECT COALESCE(pg_catalog.array_agg(dep.description ORDER BY dep.description), '{}')
		          FROM (SELECT DISTINCT pg_catalog.pg_describe_object(d.classid, d.objid, d.objsubid) AS description
		                  FROM pg_catalog.pg_depend d
		                 WHERE d.deptype OPERATOR(pg_catalog.=) 'n'
		                   AND ((d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid OPERATOR(pg_catalog.=) c.oid)
		                     OR (d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_type'::pg_catalog.regclass AND d.refobjid OPERATOR(pg_catalog.=) c.reltype))
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend own
		                                    WHERE own.classid OPERATOR(pg_catalog.=) d.classid AND own.objid OPERATOR(pg_catalog.=) d.objid
		                                      AND own.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND own.refobjid OPERATOR(pg_catalog.=) c.oid
		                                      AND (own.deptype OPERATOR(pg_catalog.=) 'a' OR own.deptype OPERATOR(pg_catalog.=) 'i'))
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint fk
		                                    WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_constraint'::pg_catalog.regclass
		                                      AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                                      AND fk.oid OPERATOR(pg_catalog.=) d.objid
		                                      AND fk.contype OPERATOR(pg_catalog.=) 'f'
		                                      AND fk.confrelid OPERATOR(pg_catalog.=) c.oid)
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_inherits ih
		                                    WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                                      AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                                      AND ih.inhrelid OPERATOR(pg_catalog.=) d.objid
		                                      AND ih.inhparent OPERATOR(pg_catalog.=) c.oid)
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_rewrite vr
		                                     JOIN pg_catalog.pg_class v ON v.oid OPERATOR(pg_catalog.=) vr.ev_class
		                                    WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		                                      AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                                      AND vr.oid OPERATOR(pg_catalog.=) d.objid
		                                      AND v.oid OPERATOR(pg_catalog.<>) c.oid
		                                      AND (v.relkind OPERATOR(pg_catalog.=) 'v' OR v.relkind OPERATOR(pg_catalog.=) 'm'))) dep)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		CROSS JOIN LATERAL (SELECT r.oid, r.relnamespace
		                      FROM pg_catalog.pg_class r
		                     WHERE r.oid OPERATOR(pg_catalog.=) CASE WHEN c.relispartition
		                                                             THEN pg_catalog.pg_partition_root(c.oid::pg_catalog.regclass)::pg_catalog.oid
		                                                             ELSE c.oid END) tr
		CROSS JOIN LATERAL (
			WITH RECURSIVE tree(relid) AS (
				SELECT i.inhrelid
				  FROM pg_catalog.pg_inherits i
				  JOIN pg_catalog.pg_class child ON child.oid OPERATOR(pg_catalog.=) i.inhrelid
				 WHERE i.inhparent OPERATOR(pg_catalog.=) tr.oid AND child.relispartition
				UNION ALL
				SELECT i.inhrelid
				  FROM tree t
				  JOIN pg_catalog.pg_inherits i ON i.inhparent OPERATOR(pg_catalog.=) t.relid
				  JOIN pg_catalog.pg_class child ON child.oid OPERATOR(pg_catalog.=) i.inhrelid
				 WHERE child.relispartition
			)
			SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(pn.nspname, '.', p.relname) ORDER BY pg_catalog.concat(pn.nspname, '.', p.relname))
			                  FILTER (WHERE p.relkind OPERATOR(pg_catalog.=) 'f'), '{}') AS foreign_partitions,
			       COALESCE(pg_catalog.array_agg(pg_catalog.concat(pn.nspname, '.', p.relname) ORDER BY pg_catalog.concat(pn.nspname, '.', p.relname))
			                  FILTER (WHERE p.relnamespace OPERATOR(pg_catalog.<>) tr.relnamespace), '{}') AS other_schema_partitions
			  FROM tree t
			  JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) t.relid
			  JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace) tp
		WHERE c.oid OPERATOR(pg_catalog.=) pg_catalog.to_regclass(
			CASE WHEN $1 OPERATOR(pg_catalog.=) '' THEN pg_catalog.quote_ident($2)
			     ELSE pg_catalog.quote_ident($1) OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2) END)`
	var f copySwapShapeFacts
	err := db.QueryRow(ctx, q, schema, table, EngineSchema).Scan(
		&f.database, &f.schema, &f.oid, &f.relkind, &f.relpersistence, &f.forceRLS, &f.isPartition, &f.hasSubclass, &f.inheritsParents,
		&f.partitionRoot, &f.foreignPartitions, &f.otherSchemaPartitions, &f.replicaIdentity, &f.replicaIdentityIndex,
		&f.pkColumns, &f.pkColumn, &f.pkType, &f.pkDeferrable, &f.foreignKeysOut, &f.foreignKeysIn, &f.triggers, &f.rules, &f.dependentViews,
		&f.namespaceOID, &f.serverVersion, &f.subscriptions, &f.dependents)
	if errors.Is(err, pgx.ErrNoRows) {
		return copySwapShapeFacts{}, unresolvedTargetCause(ctx, db, schema, table)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlstateInsufficientPrivilege {
		return copySwapShapeFacts{}, unresolvedTargetCause(ctx, db, schema, table)
	}
	if err != nil {
		return copySwapShapeFacts{}, fmt.Errorf("gather copy-and-swap shape facts for %s: %w", qualifiedName(schema, table), err)
	}
	// The query resolves the table by quote_ident(table), so the caller's
	// name is the catalog's spelling.
	f.table = table
	if f.relkind != "r" && f.relkind != "p" {
		return copySwapShapeFacts{}, fmt.Errorf("%w: %s has relkind %q", ErrNotTable, qualifiedName(schema, table), f.relkind)
	}
	publications, err := publicationsOf(ctx, db, f.oid, f.namespaceOID, f.serverVersion)
	if err != nil {
		return copySwapShapeFacts{}, fmt.Errorf("gather copy-and-swap shape facts for %s: %w", qualifiedName(schema, table), err)
	}
	f.publications = publicationsOtherThanEngine(publications, CopySwapDecodingName(f.database, f.schema, table))
	if f.isTreeRoot() {
		partitions, err := gatherCopySwapPartitionFacts(ctx, db, f)
		if err != nil {
			return copySwapShapeFacts{}, fmt.Errorf("gather copy-and-swap shape facts for %s: %w", qualifiedName(schema, table), err)
		}
		f.addPartitionFacts(partitions)
	}
	return f, nil
}

// schemaPublicationsSince is the server_version_num from which a
// publication can publish a whole schema (FOR TABLES IN SCHEMA), and from
// which the catalog that records those memberships exists.
const schemaPublicationsSince = 150000

// publicationsOf names every publication that publishes the table with
// the given OID, in the schema with the given OID, reading the catalogs
// that record membership directly: pg_publication for FOR ALL TABLES,
// pg_publication_rel for a FOR TABLE membership, and, on a server that
// has it, pg_publication_namespace for a FOR TABLES IN SCHEMA membership.
// The caller has already settled that the relation is a plain table, so
// the publications a partition would inherit from a published parent do
// not arise.
func publicationsOf(ctx context.Context, db rowQuerier, tableOID, namespaceOID uint32, version int) ([]string, error) {
	inSchema := `false`
	args := []any{tableOID}
	if version >= schemaPublicationsSince {
		inSchema = `EXISTS (SELECT 1 FROM pg_catalog.pg_publication_namespace pn WHERE pn.pnpubid OPERATOR(pg_catalog.=) p.oid AND pn.pnnspid OPERATOR(pg_catalog.=) $2)`
		args = append(args, namespaceOID)
	}
	var publications []string
	// INV: CO-9 — pg_catalog-qualified like the shape facts it completes.
	err := db.QueryRow(ctx, `
		SELECT COALESCE(pg_catalog.array_agg(p.pubname::pg_catalog.text ORDER BY p.pubname), '{}')
		FROM pg_catalog.pg_publication p
		WHERE p.puballtables
		   OR EXISTS (SELECT 1 FROM pg_catalog.pg_publication_rel r WHERE r.prpubid OPERATOR(pg_catalog.=) p.oid AND r.prrelid OPERATOR(pg_catalog.=) $1)
		   OR `+inSchema, args...).Scan(&publications)
	if err != nil {
		return nil, fmt.Errorf("read publications: %w", err)
	}
	return publications, nil
}

// publicationsOtherThanEngine drops the engine's own publication for the
// table from the names that publish it; that one is the route's doing, not
// a dependent.
func publicationsOtherThanEngine(publications []string, engine string) []string {
	var others []string
	for _, name := range publications {
		if name != engine {
			others = append(others, name)
		}
	}
	return others
}
