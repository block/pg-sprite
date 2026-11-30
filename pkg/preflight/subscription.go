package preflight

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// Subscriptions names the logical replication subscriptions in the current
// database that write a table, each rendered "subscription" with its
// identifier quoted and name-sorted. A subscriber applies every change the
// publisher sends as the publisher shaped it, so a change that leaves the
// table unable to take one stops the subscription's replication.
type Subscriptions struct {
	// Tree names the subscriptions that write the table or any table
	// below it, which is what a recursive ALTER TABLE changes.
	Tree []string
	// Own names the subscriptions that write the table itself, which is
	// all an ALTER TABLE ONLY changes. A subscription that writes a
	// partitioned ancestor routes each row into the partition it belongs
	// in, so it writes the partition itself.
	Own []string
	// IdentityIndexes and IdentityConstraints name, when a subscription
	// writes the table, the index the subscriber's apply worker finds a
	// row to update or delete by, and the primary key or unique
	// constraint that owns it: the index REPLICA IDENTITY USING INDEX
	// selects, or the primary key under REPLICA IDENTITY DEFAULT. Each is
	// the bare name, sorted, and nil when there is none.
	IdentityIndexes     []string
	IdentityConstraints []string
}

// DropsIdentity reports whether op drops the index the subscriber's apply
// worker finds rows by, or the constraint that owns it. Without one, the
// worker can find a row only when the publisher sends it whole (REPLICA
// IDENTITY FULL), so the next UPDATE or DELETE it applies otherwise
// fails.
func (s Subscriptions) DropsIdentity(kind statement.OpKind, name string, indexes []string) bool {
	switch kind {
	case statement.OpDropConstraint:
		return slices.Contains(s.IdentityConstraints, name)
	case statement.OpDropIndex:
		return slices.ContainsFunc(indexes, func(index string) bool { return slices.Contains(s.IdentityIndexes, index) })
	}
	return false
}

// ReadSubscriptions reads the subscriptions that write schema.table, a
// partition or inheritance child below it, or a partitioned table it is a
// partition of, from pg_subscription_rel, which lists every table a
// subscription has added, whether or not the subscription is enabled. A
// table that does not exist has none.
func ReadSubscriptions(ctx context.Context, pool *pgxpool.Pool, schema, table string) (Subscriptions, error) {
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	rows, err := pool.Query(ctx, `WITH RECURSIVE root(oid) AS (
			SELECT pg_catalog.to_regclass(pg_catalog.quote_ident($1) OPERATOR(pg_catalog.||) '.'
				OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2))::pg_catalog.oid
		),
		tree(oid) AS (
			SELECT oid FROM root
			UNION
			SELECT i.inhrelid
			FROM tree
			JOIN pg_catalog.pg_inherits i ON i.inhparent OPERATOR(pg_catalog.=) tree.oid
		),
		written(oid, own) AS (
			SELECT oid, oid OPERATOR(pg_catalog.=) (SELECT oid FROM root) FROM tree
			UNION ALL
			SELECT a.relid, true
			FROM root
			CROSS JOIN LATERAL pg_catalog.pg_partition_ancestors(root.oid) a
			WHERE a.relid OPERATOR(pg_catalog.<>) root.oid
		)
		SELECT s.subname::pg_catalog.text, pg_catalog.bool_or(written.own)
		FROM written
		JOIN pg_catalog.pg_subscription_rel sr ON sr.srrelid OPERATOR(pg_catalog.=) written.oid
		JOIN pg_catalog.pg_subscription s ON s.oid OPERATOR(pg_catalog.=) sr.srsubid
		WHERE s.subdbid OPERATOR(pg_catalog.=) (SELECT d.oid FROM pg_catalog.pg_database d
			WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database())
		GROUP BY s.subname
		ORDER BY s.subname`, schema, table)
	if err != nil {
		return Subscriptions{}, fmt.Errorf("read the subscriptions that write %s.%s: %w", schema, table, err)
	}
	defer rows.Close()
	var subs Subscriptions
	for rows.Next() {
		var name string
		var own bool
		if err := rows.Scan(&name, &own); err != nil {
			return Subscriptions{}, fmt.Errorf("read a subscription that writes %s.%s: %w", schema, table, err)
		}
		rendered := pgx.Identifier{name}.Sanitize()
		subs.Tree = append(subs.Tree, rendered)
		if own {
			subs.Own = append(subs.Own, rendered)
		}
	}
	if err := rows.Err(); err != nil {
		return Subscriptions{}, fmt.Errorf("read the subscriptions that write %s.%s: %w", schema, table, err)
	}
	if len(subs.Tree) == 0 {
		return subs, nil
	}
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	err = pool.QueryRow(ctx, `WITH identity AS (
			SELECT i.indexrelid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_index i ON i.indrelid OPERATOR(pg_catalog.=) c.oid
			WHERE c.oid OPERATOR(pg_catalog.=) pg_catalog.to_regclass(pg_catalog.quote_ident($1)
					OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2))
			  AND ((c.relreplident OPERATOR(pg_catalog.=) 'i' AND i.indisreplident)
			       OR (c.relreplident OPERATOR(pg_catalog.=) 'd' AND i.indisprimary))
		)
		SELECT
			ARRAY(SELECT ic.relname::pg_catalog.text FROM identity
				JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) identity.indexrelid ORDER BY 1),
			ARRAY(SELECT con.conname::pg_catalog.text FROM identity
				JOIN pg_catalog.pg_constraint con ON con.conindid OPERATOR(pg_catalog.=) identity.indexrelid
				WHERE con.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u']::pg_catalog."char"[]) ORDER BY 1)`,
		schema, table).Scan(&subs.IdentityIndexes, &subs.IdentityConstraints)
	if err != nil {
		return Subscriptions{}, fmt.Errorf("read the replica identity the subscriptions writing %s.%s find rows by: %w", schema, table, err)
	}
	if len(subs.IdentityIndexes) == 0 {
		subs.IdentityIndexes = nil
	}
	if len(subs.IdentityConstraints) == 0 {
		subs.IdentityConstraints = nil
	}
	return subs, nil
}
