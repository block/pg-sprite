package preflight

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Publishing names the publications that send a table's changes, or a new
// table's, to logical replication, and the pgoutput slots in the current
// database that may be reading them, each rendered "name" with its
// identifier quoted and name-sorted. A slot does not record which
// publications its consumer asks for, so every pgoutput slot counts. Both
// are empty unless both would be named: a publication nothing reads stops
// nothing, and a slot that reads none of these publications sees none of
// the table's changes. The engine's own copy-and-swap publications and slots
// are never named.
type Publishing struct {
	Publications []string
	Slots        []string
}

// ReadTablePublishing reads the publications that send a column the table
// gains: every publication that publishes the inserts or updates of
// schema.table, or of a table above or below it in a partition or
// inheritance tree, without a column list. A column list names the columns
// a publication sends, so a column added later is not among them; a delete
// sends only the replica identity, which a new column is not part of. A
// table that does not exist has none.
func ReadTablePublishing(ctx context.Context, db rowQuerier, schema, table string) (Publishing, error) {
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the server version to find the publications of %s: %w", qualifiedName(schema, table), err)
	}
	// Before PostgreSQL 15 a publication has neither a column list nor a
	// schema membership, and the catalogs that record them do not exist.
	listed := `true`
	inSchema := `false`
	if version >= schemaPublicationsSince {
		listed = `r.prattrs IS NULL`
		inSchema = `EXISTS (SELECT 1 FROM pg_catalog.pg_publication_namespace pn
		                    JOIN tree ON pn.pnnspid OPERATOR(pg_catalog.=) tree.nsp
		                    WHERE pn.pnpubid OPERATOR(pg_catalog.=) p.oid)`
	}
	var publications []string
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	err = db.QueryRow(ctx, `WITH RECURSIVE root(oid) AS (
			SELECT pg_catalog.to_regclass(pg_catalog.quote_ident($1) OPERATOR(pg_catalog.||) '.'
				OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2))::pg_catalog.oid
		),
		below(oid) AS (
			SELECT oid FROM root WHERE oid IS NOT NULL
			UNION
			SELECT i.inhrelid FROM below
			JOIN pg_catalog.pg_inherits i ON i.inhparent OPERATOR(pg_catalog.=) below.oid
		),
		above(oid) AS (
			SELECT oid FROM root WHERE oid IS NOT NULL
			UNION
			SELECT i.inhparent FROM above
			JOIN pg_catalog.pg_inherits i ON i.inhrelid OPERATOR(pg_catalog.=) above.oid
		),
		tree(oid, nsp) AS (
			SELECT c.oid, c.relnamespace FROM pg_catalog.pg_class c
			WHERE c.oid OPERATOR(pg_catalog.=) ANY (SELECT oid FROM below UNION SELECT oid FROM above)
		)
		SELECT COALESCE(pg_catalog.array_agg(p.pubname::pg_catalog.text ORDER BY p.pubname), '{}')
		FROM pg_catalog.pg_publication p
		WHERE (p.pubinsert OR p.pubupdate)
		  AND EXISTS (SELECT 1 FROM tree)
		  AND (p.puballtables
		       OR EXISTS (SELECT 1 FROM pg_catalog.pg_publication_rel r
		                  JOIN tree ON r.prrelid OPERATOR(pg_catalog.=) tree.oid
		                  WHERE r.prpubid OPERATOR(pg_catalog.=) p.oid AND `+listed+`)
		       OR `+inSchema+`)`, schema, table).Scan(&publications)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the publications of %s: %w", qualifiedName(schema, table), err)
	}
	return withReadingSlots(ctx, db, publications, qualifiedName(schema, table))
}

// ReadNewTablePublishing reads the publications that send the changes of a
// permanent table created in schema: those FOR ALL TABLES and, on a server
// that has them, those FOR TABLES IN SCHEMA that list schema, publishing
// any of inserts, updates, or deletes. A publication that lists its tables
// one by one does not publish a table that does not exist yet. A partition
// is published as itself unless the publication publishes partitions
// through their root, which an existing table carries, so for a partition
// those publications are left out. The publications a partition gains
// from a parent listed by name are not read.
func ReadNewTablePublishing(ctx context.Context, db rowQuerier, schema string, partition bool) (Publishing, error) {
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the server version to find the publications of new tables in %s: %w", schema, err)
	}
	inSchema := `false`
	args := []any{partition}
	if version >= schemaPublicationsSince {
		inSchema = `EXISTS (SELECT 1 FROM pg_catalog.pg_publication_namespace pn
		                    JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) pn.pnnspid
		                    WHERE pn.pnpubid OPERATOR(pg_catalog.=) p.oid AND n.nspname OPERATOR(pg_catalog.=) $2)`
		args = append(args, schema)
	}
	var publications []string
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err = db.QueryRow(ctx, `
		SELECT COALESCE(pg_catalog.array_agg(p.pubname::pg_catalog.text ORDER BY p.pubname), '{}')
		FROM pg_catalog.pg_publication p
		WHERE (p.pubinsert OR p.pubupdate OR p.pubdelete)
		  AND NOT ($1 AND p.pubviaroot)
		  AND (p.puballtables OR `+inSchema+`)`, args...).Scan(&publications)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the publications of new tables in %s: %w", schema, err)
	}
	return withReadingSlots(ctx, db, publications, "new tables in "+schema)
}

// withReadingSlots completes publications, read for subject, with the
// pgoutput slots that may be reading them, dropping the engine's own names
// from both and returning the zero value unless both remain.
func withReadingSlots(ctx context.Context, db rowQuerier, publications []string, subject string) (Publishing, error) {
	publications = withoutEngineDecodingNames(publications)
	if len(publications) == 0 {
		return Publishing{}, nil
	}
	var slots []string
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := db.QueryRow(ctx, `
		SELECT COALESCE(pg_catalog.array_agg(s.slot_name::pg_catalog.text ORDER BY s.slot_name), '{}')
		FROM pg_catalog.pg_replication_slots s
		WHERE s.slot_type OPERATOR(pg_catalog.=) 'logical'
		  AND s.plugin OPERATOR(pg_catalog.=) 'pgoutput'
		  AND s.database OPERATOR(pg_catalog.=) pg_catalog.current_database()`).Scan(&slots)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the replication slots that may read the publications of %s: %w", subject, err)
	}
	slots = withoutEngineDecodingNames(slots)
	if len(slots) == 0 {
		return Publishing{}, nil
	}
	return Publishing{Publications: quotedNames(publications), Slots: quotedNames(slots)}, nil
}

func serverVersionNum(ctx context.Context, db rowQuerier) (int, error) {
	var version int
	err := db.QueryRow(ctx, `SELECT pg_catalog.current_setting('server_version_num')::pg_catalog.int4`).Scan(&version)
	return version, err
}

func withoutEngineDecodingNames(names []string) []string {
	var kept []string
	for _, name := range names {
		if !isEngineDecodingName(name) {
			kept = append(kept, name)
		}
	}
	return kept
}

func quotedNames(names []string) []string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = pgx.Identifier{name}.Sanitize()
	}
	return quoted
}

// isEngineDecodingName reports whether name has the shape
// CopySwapDecodingName derives for the engine's own slot and publication:
// the engine prefix followed by eight lower-case hex digits.
func isEngineDecodingName(name string) bool {
	digits, ok := strings.CutPrefix(name, copySwapDecodingPrefix)
	if !ok || len(digits) != 8 {
		return false
	}
	for _, c := range digits {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
