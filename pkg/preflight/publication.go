package preflight

import (
	"context"
	"fmt"
)

// PublicationsPublishingNewTableChanges names the publications that publish
// the updates or deletes of every permanent table created in schema, from
// those newTablePublications names. One that publishes only inserts or
// truncates needs no key to decode them. Name-sorted; empty when none does.
func PublicationsPublishingNewTableChanges(ctx context.Context, db rowQuerier, schema string) ([]string, error) {
	return newTablePublications(ctx, db, schema, `(p.pubupdate OR p.pubdelete)`)
}

// newTablePublications names the publications matching actions, a
// predicate over pg_publication p, that publish every permanent table
// created in schema: those FOR ALL TABLES and, on a server that has them,
// those FOR TABLES IN SCHEMA that list schema. A publication that lists
// its tables one by one does not publish a table that does not exist yet.
// The catalogs that record membership are read directly, as publicationsOf
// reads them. Name-sorted; empty when none does.
func newTablePublications(ctx context.Context, db rowQuerier, schema, actions string) ([]string, error) {
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("read the server version to find the publications of new tables in %s: %w", schema, err)
	}
	inSchema := `false`
	var args []any
	if version >= schemaPublicationsSince {
		inSchema = `EXISTS (SELECT 1 FROM pg_catalog.pg_publication_namespace pn
		                    JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) pn.pnnspid
		                    WHERE pn.pnpubid OPERATOR(pg_catalog.=) p.oid AND n.nspname OPERATOR(pg_catalog.=) $1)`
		args = append(args, schema)
	}
	var publications []string
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err = db.QueryRow(ctx, `
		SELECT COALESCE(pg_catalog.array_agg(p.pubname::pg_catalog.text ORDER BY p.pubname), '{}')
		FROM pg_catalog.pg_publication p
		WHERE `+actions+`
		  AND (p.puballtables OR `+inSchema+`)`, args...).Scan(&publications)
	if err != nil {
		return nil, fmt.Errorf("read the publications of new tables in %s: %w", schema, err)
	}
	return publications, nil
}
