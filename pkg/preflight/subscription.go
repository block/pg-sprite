package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
	// all an ALTER TABLE ONLY changes.
	Own []string
}

// ReadSubscriptions reads the subscriptions that write schema.table or a
// partition or inheritance child below it, from pg_subscription_rel, which
// lists every table a subscription has added, whether or not the
// subscription is enabled. A table that does not exist has none.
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
		)
		SELECT s.subname::pg_catalog.text,
			pg_catalog.bool_or(tree.oid OPERATOR(pg_catalog.=) (SELECT oid FROM root))
		FROM tree
		JOIN pg_catalog.pg_subscription_rel sr ON sr.srrelid OPERATOR(pg_catalog.=) tree.oid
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
	return subs, nil
}
