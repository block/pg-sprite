package preflight

import (
	"context"
	"fmt"
)

// copySwapPartitionFacts is what the shape check reads from the partitions
// under a partition tree's root, at every depth: the objects defined on a
// partition itself, each named with the partition it is on, and the
// partitions whose own storage or decoding settings put the tree outside v1
// scope. An object PostgreSQL clones onto every partition from the root
// (a row trigger, a foreign key, its referencing side's clones) is the
// root's, named once by the root's own facts, and is left out here.
type copySwapPartitionFacts struct {
	triggers       []string
	rules          []string
	foreignKeysOut []string
	foreignKeysIn  []string
	dependentViews []string
	publications   []string
	subscriptions  []string
	dependents     []string
	// identityNothing names each leaf whose replica identity is NOTHING,
	// and identityIndexes each leaf's replica identity index as "index on
	// partition schema.leaf".
	identityNothing []string
	identityIndexes []string
	// unlogged and forceRLS name each UNLOGGED leaf and each leaf with
	// FORCE ROW LEVEL SECURITY: the copier reads the leaves themselves.
	unlogged []string
	forceRLS []string
	// otherOwner names each partition, at any depth, owned by another role
	// than the root as "schema.partition owned by role": the copy reads the
	// partitions as the root's owner.
	otherOwner []string
	// leaves counts the ordinary-table partitions, at any depth: the leaves
	// the route copies one by one.
	leaves int64
	// detachPending names each partition, at any depth, whose DETACH
	// PARTITION ... CONCURRENTLY did not finish, as "schema.partition of
	// schema.parent". It is read from pg_inherits, which keeps such a
	// partition with inhdetachpending set.
	detachPending []string
}

// gatherCopySwapPartitionFacts reads the partition facts of the tree rooted
// at rootOID. It is a statement of its own beside the root's shape facts,
// like the publication read, and the caller runs it only for a partitioned
// table that is not itself a partition: a partition named as the target is
// refused as one, and its subtree is read when the change names the root.
// Every catalog name is pg_catalog-qualified, as the root's facts are.
func gatherCopySwapPartitionFacts(ctx context.Context, db rowQuerier, rootOID uint32) (copySwapPartitionFacts, error) {
	// INV: CO-9 — pg_catalog-qualified like the shape facts it completes.
	const q = `
		WITH parts AS (
			SELECT p.oid, p.relkind, p.relpersistence, p.relforcerowsecurity, p.relreplident, p.reltype, p.relowner,
			       pg_catalog.concat(pn.nspname, '.', p.relname) AS name
			  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
			  JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) t.relid
			  JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
			 WHERE t.level OPERATOR(pg_catalog.>) 0
		)
		SELECT
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(tg.tgname, ' on partition ', parts.name) ORDER BY parts.name, tg.tgname), '{}')
		          FROM pg_catalog.pg_trigger tg JOIN parts ON parts.oid OPERATOR(pg_catalog.=) tg.tgrelid
		         WHERE NOT tg.tgisinternal
		           AND tg.tgparentid OPERATOR(pg_catalog.=) 0
		           AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_proc fn
		                             JOIN pg_catalog.pg_namespace fnn ON fnn.oid OPERATOR(pg_catalog.=) fn.pronamespace
		                            WHERE fn.oid OPERATOR(pg_catalog.=) tg.tgfoid AND fnn.nspname OPERATOR(pg_catalog.=) $2)),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(r.rulename, ' on partition ', parts.name) ORDER BY parts.name, r.rulename), '{}')
		          FROM pg_catalog.pg_rewrite r JOIN parts ON parts.oid OPERATOR(pg_catalog.=) r.ev_class),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(k.conname, ' on partition ', parts.name, ' to ', rn.nspname, '.', r.relname) ORDER BY parts.name, k.conname), '{}')
		          FROM pg_catalog.pg_constraint k
		          JOIN parts ON parts.oid OPERATOR(pg_catalog.=) k.conrelid
		          JOIN pg_catalog.pg_class r ON r.oid OPERATOR(pg_catalog.=) k.confrelid
		          JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) r.relnamespace
		         WHERE k.contype OPERATOR(pg_catalog.=) 'f' AND k.conparentid OPERATOR(pg_catalog.=) 0),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(k.conname, ' on ', rn.nspname, '.', r.relname, ' into partition ', parts.name) ORDER BY parts.name, k.conname), '{}')
		          FROM pg_catalog.pg_constraint k
		          JOIN parts ON parts.oid OPERATOR(pg_catalog.=) k.confrelid
		          JOIN pg_catalog.pg_class r ON r.oid OPERATOR(pg_catalog.=) k.conrelid
		          JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) r.relnamespace
		         WHERE k.contype OPERATOR(pg_catalog.=) 'f' AND k.conparentid OPERATOR(pg_catalog.=) 0
		           AND k.conrelid OPERATOR(pg_catalog.<>) $1::pg_catalog.oid
		           AND NOT EXISTS (SELECT 1 FROM parts own WHERE own.oid OPERATOR(pg_catalog.=) k.conrelid)),
		       (SELECT COALESCE(pg_catalog.array_agg(dv.description ORDER BY dv.description), '{}')
		          FROM (SELECT DISTINCT pg_catalog.concat(CASE WHEN v.relkind OPERATOR(pg_catalog.=) 'm' THEN 'materialized view ' ELSE 'view ' END,
		                                                  vn.nspname, '.', v.relname, ' over partition ', parts.name) AS description
		                  FROM pg_catalog.pg_depend d
		                  JOIN parts ON parts.oid OPERATOR(pg_catalog.=) d.refobjid
		                  JOIN pg_catalog.pg_rewrite r ON r.oid OPERATOR(pg_catalog.=) d.objid
		                  JOIN pg_catalog.pg_class v ON v.oid OPERATOR(pg_catalog.=) r.ev_class
		                  JOIN pg_catalog.pg_namespace vn ON vn.oid OPERATOR(pg_catalog.=) v.relnamespace
		                 WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		                   AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                   AND (v.relkind OPERATOR(pg_catalog.=) 'v' OR v.relkind OPERATOR(pg_catalog.=) 'm')) dv),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(pb.pubname, ' for partition ', parts.name) ORDER BY parts.name, pb.pubname), '{}')
		          FROM pg_catalog.pg_publication_rel pr
		          JOIN parts ON parts.oid OPERATOR(pg_catalog.=) pr.prrelid
		          JOIN pg_catalog.pg_publication pb ON pb.oid OPERATOR(pg_catalog.=) pr.prpubid),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(s.subname, ' into partition ', parts.name) ORDER BY parts.name, s.subname), '{}')
		          FROM pg_catalog.pg_subscription_rel sr
		          JOIN parts ON parts.oid OPERATOR(pg_catalog.=) sr.srrelid
		          JOIN pg_catalog.pg_subscription s ON s.oid OPERATOR(pg_catalog.=) sr.srsubid),
		       (SELECT COALESCE(pg_catalog.array_agg(dep.description ORDER BY dep.description), '{}')
		          FROM (SELECT DISTINCT pg_catalog.concat(pg_catalog.pg_describe_object(d.classid, d.objid, d.objsubid), ' via partition ', parts.name) AS description
		                  FROM pg_catalog.pg_depend d
		                  JOIN parts ON (d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND d.refobjid OPERATOR(pg_catalog.=) parts.oid)
		                             OR (d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_type'::pg_catalog.regclass AND d.refobjid OPERATOR(pg_catalog.=) parts.reltype)
		                 WHERE d.deptype OPERATOR(pg_catalog.=) 'n'
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend own
		                                    WHERE own.classid OPERATOR(pg_catalog.=) d.classid AND own.objid OPERATOR(pg_catalog.=) d.objid
		                                      AND own.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND own.refobjid OPERATOR(pg_catalog.=) parts.oid
		                                      AND (own.deptype OPERATOR(pg_catalog.=) 'a' OR own.deptype OPERATOR(pg_catalog.=) 'i'))
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint fk
		                                    WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_constraint'::pg_catalog.regclass
		                                      AND fk.oid OPERATOR(pg_catalog.=) d.objid
		                                      AND fk.contype OPERATOR(pg_catalog.=) 'f'
		                                      AND fk.confrelid OPERATOR(pg_catalog.=) parts.oid)
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_inherits ih
		                                    WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                                      AND ih.inhrelid OPERATOR(pg_catalog.=) d.objid
		                                      AND ih.inhparent OPERATOR(pg_catalog.=) parts.oid)
		                   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_rewrite vr
		                                     JOIN pg_catalog.pg_class v ON v.oid OPERATOR(pg_catalog.=) vr.ev_class
		                                    WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		                                      AND vr.oid OPERATOR(pg_catalog.=) d.objid
		                                      AND (v.relkind OPERATOR(pg_catalog.=) 'v' OR v.relkind OPERATOR(pg_catalog.=) 'm'))) dep),
		       (SELECT COALESCE(pg_catalog.array_agg(parts.name ORDER BY parts.name), '{}')
		          FROM parts WHERE parts.relkind OPERATOR(pg_catalog.=) 'r' AND parts.relreplident OPERATOR(pg_catalog.=) 'n'),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(ic.relname, ' on partition ', parts.name) ORDER BY parts.name), '{}')
		          FROM parts
		          JOIN pg_catalog.pg_index ix ON ix.indrelid OPERATOR(pg_catalog.=) parts.oid AND ix.indisreplident
		          JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) ix.indexrelid
		         WHERE parts.relkind OPERATOR(pg_catalog.=) 'r' AND parts.relreplident OPERATOR(pg_catalog.=) 'i'),
		       (SELECT COALESCE(pg_catalog.array_agg(parts.name ORDER BY parts.name), '{}')
		          FROM parts WHERE parts.relkind OPERATOR(pg_catalog.=) 'r' AND parts.relpersistence OPERATOR(pg_catalog.=) 'u'),
		       (SELECT COALESCE(pg_catalog.array_agg(parts.name ORDER BY parts.name), '{}')
		          FROM parts WHERE parts.relkind OPERATOR(pg_catalog.=) 'r' AND parts.relforcerowsecurity),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(parts.name, ' owned by ', pg_catalog.pg_get_userbyid(parts.relowner)) ORDER BY parts.name), '{}')
		          FROM parts
		         WHERE parts.relowner OPERATOR(pg_catalog.<>) (SELECT root.relowner FROM pg_catalog.pg_class root WHERE root.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid)),
		       (SELECT pg_catalog.count(*) FROM parts WHERE parts.relkind OPERATOR(pg_catalog.=) 'r'),
		       (WITH RECURSIVE below(child, parent, pending) AS (
		            SELECT i.inhrelid, i.inhparent, i.inhdetachpending
		              FROM pg_catalog.pg_inherits i WHERE i.inhparent OPERATOR(pg_catalog.=) $1::pg_catalog.oid
		            UNION ALL
		            SELECT i.inhrelid, i.inhparent, i.inhdetachpending
		              FROM pg_catalog.pg_inherits i JOIN below ON i.inhparent OPERATOR(pg_catalog.=) below.child
		        )
		        SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(cn.nspname, '.', c.relname, ' of ', pn.nspname, '.', p.relname) ORDER BY cn.nspname, c.relname), '{}')
		          FROM below
		          JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) below.child
		          JOIN pg_catalog.pg_namespace cn ON cn.oid OPERATOR(pg_catalog.=) c.relnamespace
		          JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) below.parent
		          JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
		         WHERE below.pending)`
	var p copySwapPartitionFacts
	err := db.QueryRow(ctx, q, rootOID, EngineSchema).Scan(
		&p.triggers, &p.rules, &p.foreignKeysOut, &p.foreignKeysIn, &p.dependentViews, &p.publications, &p.subscriptions, &p.dependents,
		&p.identityNothing, &p.identityIndexes, &p.unlogged, &p.forceRLS, &p.otherOwner, &p.leaves, &p.detachPending)
	if err != nil {
		return copySwapPartitionFacts{}, fmt.Errorf("read partition facts: %w", err)
	}
	return p, nil
}

// addPartitionFacts folds the partition facts into the root's: each object
// on a partition joins the list of its kind after the root's own, so the
// cause that names the root's objects names the partitions' too, each with
// the partition it is on.
func (f *copySwapShapeFacts) addPartitionFacts(p copySwapPartitionFacts) {
	f.triggers = append(f.triggers, p.triggers...)
	f.rules = append(f.rules, p.rules...)
	f.foreignKeysOut = append(f.foreignKeysOut, p.foreignKeysOut...)
	f.foreignKeysIn = append(f.foreignKeysIn, p.foreignKeysIn...)
	f.dependentViews = append(f.dependentViews, p.dependentViews...)
	f.publications = append(f.publications, p.publications...)
	f.subscriptions = append(f.subscriptions, p.subscriptions...)
	f.dependents = append(f.dependents, p.dependents...)
	f.partitionsIdentityNothing = p.identityNothing
	f.partitionsIdentityIndexes = p.identityIndexes
	f.unloggedPartitions = p.unlogged
	f.forceRLSPartitions = p.forceRLS
	f.otherOwnerPartitions = p.otherOwner
	f.detachPendingPartitions = p.detachPending
	f.leafPartitions = p.leaves
}

// isTreeRoot reports whether the table is a partitioned table that is not
// itself a partition.
func (f copySwapShapeFacts) isTreeRoot() bool {
	return f.relkind == "p" && !f.isPartition
}
