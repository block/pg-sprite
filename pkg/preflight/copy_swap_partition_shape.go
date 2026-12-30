package preflight

import (
	"context"
	"fmt"
	"strings"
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
	// identityNothing names each partition, leaf or partitioned, whose
	// replica identity is NOTHING, and identityIndexes each leaf's replica
	// identity index as "index on partition schema.leaf".
	identityNothing []string
	identityIndexes []string
	// unlogged names each UNLOGGED leaf, whose storage the copier reads,
	// and forceRLS each partition, leaf or partitioned, with FORCE ROW
	// LEVEL SECURITY. A partitioned partition's replica identity and
	// forced row security are its own: PostgreSQL does not carry either
	// to the partitions under it, so each is read where it is set, as the
	// root's is.
	unlogged []string
	forceRLS []string
	// otherOwner names each partition, at any depth, owned by another role
	// than the root as "schema.partition owned by role": the copy reads the
	// partitions as the root's owner.
	otherOwner []string
	// leaves counts the ordinary-table partitions, at any depth: the leaves
	// the route copies one by one.
	leaves int64
	// detachPending is, for each partition at any depth whose DETACH
	// PARTITION ... CONCURRENTLY is pending, the statement that finishes it,
	// quoted: ALTER TABLE parent DETACH PARTITION partition FINALIZE. It is
	// read from pg_inherits, which keeps such a partition with
	// inhdetachpending set.
	detachPending []string
}

// gatherCopySwapPartitionFacts reads the partition facts of the tree under
// root. It is a statement of its own beside the root's shape facts, like
// the publication read, and the caller runs it only for a partitioned
// table that is not itself a partition: a partition named as the target is
// refused as one, and its subtree is read when the change names the root.
// The partitions are found by walking pg_inherits through children that are
// partitions, a catalog read that takes no lock on them, as the root's
// facts do. A partition's publications are those that name it and, on a
// server with FOR TABLES IN SCHEMA, those that publish its schema when that
// is not the root's: the root's own publications already name the root's
// schema. Every catalog name is pg_catalog-qualified, as the root's facts
// are.
func gatherCopySwapPartitionFacts(ctx context.Context, db rowQuerier, root copySwapShapeFacts) (copySwapPartitionFacts, error) {
	schemaMembers := ""
	args := []any{root.oid, EngineSchema}
	if root.serverVersion >= schemaPublicationsSince {
		schemaMembers = `UNION
		                        SELECT pn.pnpubid, p.oid FROM pg_catalog.pg_publication_namespace pn
		                          JOIN pg_catalog.pg_class p ON p.relnamespace OPERATOR(pg_catalog.=) pn.pnnspid
		                         WHERE pn.pnnspid OPERATOR(pg_catalog.<>) $3`
		args = append(args, root.namespaceOID)
	}
	q := strings.Replace(copySwapPartitionFactsSQL, schemaMembersMarker, schemaMembers, 1)
	var p copySwapPartitionFacts
	err := db.QueryRow(ctx, q, args...).Scan(
		&p.triggers, &p.rules, &p.foreignKeysOut, &p.foreignKeysIn, &p.dependentViews, &p.publications, &p.subscriptions, &p.dependents,
		&p.identityNothing, &p.identityIndexes, &p.unlogged, &p.forceRLS, &p.otherOwner, &p.leaves, &p.detachPending)
	if err != nil {
		return copySwapPartitionFacts{}, fmt.Errorf("read partition facts: %w", err)
	}
	return p, nil
}

// schemaMembersMarker is where copySwapPartitionFactsSQL takes the
// FOR TABLES IN SCHEMA memberships of a server that records them.
const schemaMembersMarker = "/* schema members */"

// copySwapPartitionFactsSQL reads the facts gatherCopySwapPartitionFacts
// returns: $1 is the root's OID, $2 the engine schema, and $3, when the
// schema memberships are read, the root's schema.
//
// INV: CO-9 — pg_catalog-qualified like the shape facts it completes.
const copySwapPartitionFactsSQL = `
		WITH RECURSIVE tree(relid) AS (
			SELECT i.inhrelid
			  FROM pg_catalog.pg_inherits i
			  JOIN pg_catalog.pg_class child ON child.oid OPERATOR(pg_catalog.=) i.inhrelid
			 WHERE i.inhparent OPERATOR(pg_catalog.=) $1::pg_catalog.oid AND child.relispartition
			UNION ALL
			SELECT i.inhrelid
			  FROM tree t
			  JOIN pg_catalog.pg_inherits i ON i.inhparent OPERATOR(pg_catalog.=) t.relid
			  JOIN pg_catalog.pg_class child ON child.oid OPERATOR(pg_catalog.=) i.inhrelid
			 WHERE child.relispartition
		),
		parts AS (
			SELECT p.oid, p.relkind, p.relpersistence, p.relforcerowsecurity, p.relreplident, p.reltype, p.relnamespace, p.relowner,
			       pg_catalog.concat(pn.nspname, '.', p.relname) AS name,
			       pg_catalog.format('%I.%I', pn.nspname, p.relname) AS quoted
			  FROM tree t
			  JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) t.relid
			  JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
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
		       (SELECT COALESCE(pg_catalog.array_agg(pp.description ORDER BY pp.description), '{}')
		          FROM (SELECT DISTINCT pg_catalog.concat(pb.pubname, ' for partition ', parts.name) AS description
		                  FROM (SELECT pr.prpubid AS pubid, pr.prrelid AS relid FROM pg_catalog.pg_publication_rel pr
		                        /* schema members */) m
		                  JOIN parts ON parts.oid OPERATOR(pg_catalog.=) m.relid
		                  JOIN pg_catalog.pg_publication pb ON pb.oid OPERATOR(pg_catalog.=) m.pubid) pp),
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
		       (SELECT COALESCE(pg_catalog.array_agg(parts.quoted ORDER BY parts.name), '{}')
		          FROM parts
		         WHERE (parts.relkind OPERATOR(pg_catalog.=) 'r' OR parts.relkind OPERATOR(pg_catalog.=) 'p')
		           AND parts.relreplident OPERATOR(pg_catalog.=) 'n'),
		       (SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(ic.relname, ' on partition ', parts.name) ORDER BY parts.name), '{}')
		          FROM parts
		          JOIN pg_catalog.pg_index ix ON ix.indrelid OPERATOR(pg_catalog.=) parts.oid AND ix.indisreplident
		          JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) ix.indexrelid
		         WHERE parts.relkind OPERATOR(pg_catalog.=) 'r' AND parts.relreplident OPERATOR(pg_catalog.=) 'i'),
		       (SELECT COALESCE(pg_catalog.array_agg(parts.name ORDER BY parts.name), '{}')
		          FROM parts WHERE parts.relkind OPERATOR(pg_catalog.=) 'r' AND parts.relpersistence OPERATOR(pg_catalog.=) 'u'),
		       (SELECT COALESCE(pg_catalog.array_agg(parts.name ORDER BY parts.name), '{}')
		          FROM parts
		         WHERE (parts.relkind OPERATOR(pg_catalog.=) 'r' OR parts.relkind OPERATOR(pg_catalog.=) 'p')
		           AND parts.relforcerowsecurity),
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
		        SELECT COALESCE(pg_catalog.array_agg(pg_catalog.format('ALTER TABLE %I.%I DETACH PARTITION %I.%I FINALIZE', pn.nspname, p.relname, cn.nspname, c.relname) ORDER BY cn.nspname, c.relname), '{}')
		          FROM below
		          JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) below.child
		          JOIN pg_catalog.pg_namespace cn ON cn.oid OPERATOR(pg_catalog.=) c.relnamespace
		          JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) below.parent
		          JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
		         WHERE below.pending)`

// addPartitionFacts folds the partition facts into the root's: each object
// on a partition joins the list of its kind after the root's own, so the
// cause that names the root's objects names the partitions' too, each with
// the partition it is on. Triggers and rules, which the root names bare,
// and the partitions' settings are kept apart, so the cause can say which
// is where.
func (f *copySwapShapeFacts) addPartitionFacts(p copySwapPartitionFacts) {
	f.partitionTriggers = p.triggers
	f.partitionRules = p.rules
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
