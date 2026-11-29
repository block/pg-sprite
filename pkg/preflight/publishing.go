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
	// GeneratedPublications names those of Publications that also send a
	// stored generated column (publish_generated_columns = stored, from
	// PostgreSQL 18), rendered and sorted the same way. No publication
	// sends a virtual generated column.
	GeneratedPublications []string
}

// generatedColumnPublicationsSince is the first server version whose
// publications can send stored generated columns (pg_publication.pubgencols).
const generatedColumnPublicationsSince = 180000

// publishesAnyChange matches a publication that publishes at least one kind
// of change. Every change pgoutput sends, a delete or a truncate included,
// is preceded by the table's description with every published column, and
// a subscriber whose table lacks one of them stops at it.
const publishesAnyChange = `(p.pubinsert OR p.pubupdate OR p.pubdelete OR p.pubtruncate)`

// ReadTablePublishing reads the publications that send a column the table
// gains: every publication that publishes any change of schema.table, or
// of a permanent table above or below it in a partition or inheritance
// tree, without a column list. A column list names the columns a
// publication sends, so a column added later is not among them. PostgreSQL
// publishes only permanent tables, so a table that is unlogged or
// temporary, or does not exist, has none.
func ReadTablePublishing(ctx context.Context, db rowQuerier, schema, table string) (Publishing, error) {
	version, err := serverVersionNum(ctx, db)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the server version to find the publications of %s: %w", qualifiedName(schema, table), err)
	}
	// Before PostgreSQL 15 a publication has neither a column list nor a
	// schema membership, and the catalogs that record them do not exist.
	listed := `true`
	inSchema := `false`
	generated := `false`
	if version >= generatedColumnPublicationsSince {
		generated = `p.pubgencols OPERATOR(pg_catalog.=) 's'`
	}
	if version >= schemaPublicationsSince {
		listed = `r.prattrs IS NULL`
		inSchema = `EXISTS (SELECT 1 FROM pg_catalog.pg_publication_namespace pn
		                    JOIN tree ON pn.pnnspid OPERATOR(pg_catalog.=) tree.nsp
		                    WHERE pn.pnpubid OPERATOR(pg_catalog.=) p.oid)`
	}
	var publications, generatedPublications []string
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
			  AND c.relpersistence OPERATOR(pg_catalog.=) 'p'
		)
		SELECT COALESCE(pg_catalog.array_agg(p.pubname::pg_catalog.text ORDER BY p.pubname), '{}'),
			COALESCE(pg_catalog.array_agg(p.pubname::pg_catalog.text ORDER BY p.pubname) FILTER (WHERE `+generated+`), '{}')
		FROM pg_catalog.pg_publication p
		WHERE `+publishesAnyChange+`
		  AND EXISTS (SELECT 1 FROM tree JOIN root ON tree.oid OPERATOR(pg_catalog.=) root.oid)
		  AND (p.puballtables
		       OR EXISTS (SELECT 1 FROM pg_catalog.pg_publication_rel r
		                  JOIN tree ON r.prrelid OPERATOR(pg_catalog.=) tree.oid
		                  WHERE r.prpubid OPERATOR(pg_catalog.=) p.oid AND `+listed+`)
		       OR `+inSchema+`)`, schema, table).Scan(&publications, &generatedPublications)
	if err != nil {
		return Publishing{}, fmt.Errorf("read the publications of %s: %w", qualifiedName(schema, table), err)
	}
	return withReadingSlots(ctx, db, publications, generatedPublications, qualifiedName(schema, table))
}

// ReadNewTablePublishing reads the publications that send the changes of a
// permanent table created in schema: those newTablePublications names that
// publish any change. A desired file cannot declare a partition, so the
// table is never one.
func ReadNewTablePublishing(ctx context.Context, db rowQuerier, schema string) (Publishing, error) {
	publications, err := newTablePublications(ctx, db, schema, publishesAnyChange)
	if err != nil {
		return Publishing{}, err
	}
	return withReadingSlots(ctx, db, publications, nil, "new tables in "+schema)
}

// withReadingSlots completes publications, read for subject, with the
// pgoutput slots that may be reading them, dropping the engine's own names
// from both and returning the zero value unless both remain. generated is
// the subset of publications that send stored generated columns.
func withReadingSlots(ctx context.Context, db rowQuerier, publications, generated []string, subject string) (Publishing, error) {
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
	publishing := Publishing{Publications: quotedNames(publications), Slots: quotedNames(slots)}
	if generated = withoutEngineDecodingNames(generated); len(generated) > 0 {
		publishing.GeneratedPublications = quotedNames(generated)
	}
	return publishing, nil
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
