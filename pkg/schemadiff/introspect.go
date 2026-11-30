package schemadiff

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrTableNotFound is returned when the target table does not exist in the
// requested schema.
var ErrTableNotFound = errors.New("table not found")

// ErrNotTable is returned when the target exists but is not an ordinary or
// partitioned table (e.g. a view or foreign table).
var ErrNotTable = errors.New("not an ordinary or partitioned table")

// Introspect reads the live table schema.table into the canonical model. It
// runs inside a read-only transaction whose search_path is set to the target
// schema (then public), so the server's decompilers print definitions
// unqualified — directly comparable with a desired-state model introspected
// the same way.
func Introspect(ctx context.Context, db *pgxpool.Pool, schema, table string) (Model, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return Model{}, fmt.Errorf("begin introspection: %w", err)
	}
	defer func() {
		// Redundant safety closer: the transaction is read-only and always
		// rolled back below; this only covers early error returns.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	m, err := introspectInTx(ctx, tx, schema, table)
	if err != nil {
		return Model{}, encodingVerdict(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		return Model{}, fmt.Errorf("end introspection: %w", err)
	}
	return m, nil
}

// IntrospectTx introspects schema.table inside the caller's open transaction,
// so a caller that builds a relation and reads its model in one transaction
// sees its own uncommitted DDL and leaves nothing behind if the read fails.
// It sets the transaction-local search_path the same way Introspect does, so
// decompiled definitions print unqualified. A successful read leaves the
// transaction on a pg_catalog-only search_path, which the row-security read
// sets last; a caller that needs another path afterwards sets it again.
func IntrospectTx(ctx context.Context, tx pgx.Tx, schema, table string) (Model, error) {
	m, err := introspectInTx(ctx, tx, schema, table)
	if err != nil {
		return Model{}, encodingVerdict(err)
	}
	return m, nil
}

// SQLSTATEs the server reports for text it cannot send in the client's
// encoding: bytes invalid in the database's encoding, and a character the
// client's encoding has no equivalent for.
const (
	sqlstateCharacterNotInRepertoire = "22021"
	sqlstateUntranslatableCharacter  = "22P05"
)

// encodingVerdict adds ErrUnrenderableEncoding to a read the server refused
// because the table's definition holds text it cannot send as UTF-8, so a
// caller names the cause instead of showing the server's error alone.
func encodingVerdict(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case sqlstateCharacterNotInRepertoire, sqlstateUntranslatableCharacter:
		return fmt.Errorf("%w: %w", ErrUnrenderableEncoding, err)
	default:
		return err
	}
}

// introspectInTx introspects schema.table inside an open transaction. It
// sets the transaction-local search_path so decompiled definitions print
// unqualified, resolves the relation by explicit qualification (never via
// search_path), and reads columns, constraints, and indexes. That
// search_path serves the decompilers, not the catalog reads: pg_catalog is
// searched first, but only an exact argument match is safe from a function
// or operator the target schema defines that fits a call better, so every
// catalog relation, function, operator, and type the queries name is
// pg_catalog-qualified (CO-9), as in ListManagedTables, which runs under the
// caller's session search_path.
func introspectInTx(ctx context.Context, tx pgx.Tx, schema, table string) (Model, error) {
	return introspectOnPath(ctx, tx, schema, table, searchPathFor(schema), false)
}

// searchPathFor is the search_path a table in schema is introspected under:
// the schema itself, then public, where extension types live.
func searchPathFor(schema string) []string {
	if schema == "public" {
		return []string{schema}
	}
	return []string{schema, "public"}
}

// introspectOnPath introspects schema.table with the transaction-local
// search_path set to path, which must start with schema. A scratch build
// passes its own path so it deparses a reference to the target schema the
// way the live introspection does: unqualified. keyIndexDefs reads the
// definition of the index each key constraint owns (Constraint.IndexDef),
// which only the desired side needs.
func introspectOnPath(ctx context.Context, tx pgx.Tx, schema, table string, path []string, keyIndexDefs bool) (Model, error) {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(path...)); err != nil {
		return Model{}, fmt.Errorf("set introspection search_path: %w", err)
	}

	var oid uint32
	var relkind, persistence string
	var isPartition bool
	var partitionKey string
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := tx.QueryRow(ctx, `
		SELECT c.oid, c.relkind::pg_catalog.text, c.relpersistence::pg_catalog.text, c.relispartition,
		       COALESCE(pg_catalog.pg_get_partkeydef(c.oid), '')
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2`, schema, table).
		Scan(&oid, &relkind, &persistence, &isPartition, &partitionKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return Model{}, fmt.Errorf("%s.%s: %w", schema, table, ErrTableNotFound)
	}
	if err != nil {
		return Model{}, fmt.Errorf("resolve table %s.%s: %w", schema, table, err)
	}
	if relkind != "r" && relkind != "p" {
		return Model{}, fmt.Errorf("%s.%s has relkind %q: %w", schema, table, relkind, ErrNotTable)
	}

	m := Model{Table: table, PartitionKey: partitionKey, IsPartition: isPartition, Unlogged: persistence == "u"}
	if m.Options, err = introspectOptions(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect storage parameters of %s.%s: %w", schema, table, err)
	}
	if hasToastOptions(m.Options) {
		if m.ToastMayNotRebuild, err = introspectToastMayNotRebuild(ctx, tx, oid); err != nil {
			return Model{}, fmt.Errorf("introspect TOAST table of %s.%s: %w", schema, table, err)
		}
	}
	if m.ReplicaIdentity, err = ReadReplicaIdentity(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect replica identity of %s.%s: %w", schema, table, err)
	}
	if m.InheritsParents, m.InheritanceChildren, err = introspectInheritance(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect inheritance of %s.%s: %w", schema, table, err)
	}
	if m.Columns, err = introspectColumns(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect columns of %s.%s: %w", schema, table, err)
	}
	if m.Constraints, err = introspectConstraints(ctx, tx, oid, keyIndexDefs); err != nil {
		return Model{}, fmt.Errorf("introspect constraints of %s.%s: %w", schema, table, err)
	}
	if m.Indexes, err = introspectIndexes(ctx, tx, oid, m.Constraints); err != nil {
		return Model{}, fmt.Errorf("introspect indexes of %s.%s: %w", schema, table, err)
	}
	if m.IncomingForeignKeys, err = introspectReferencedBy(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect incoming foreign keys of %s.%s: %w", schema, table, err)
	}
	for _, fk := range m.IncomingForeignKeys {
		m.ReferencedBy = append(m.ReferencedBy, fk.Table+"."+fk.Constraint)
	}
	if m.TableDependents, err = introspectTableDependents(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect objects that depend on %s.%s: %w", schema, table, err)
	}
	if m.RowSecurity, err = introspectRowSecurity(ctx, tx, oid); err != nil {
		return Model{}, fmt.Errorf("introspect row security of %s.%s: %w", schema, table, err)
	}
	return m, nil
}

// introspectOptions reads the table's storage parameters and its TOAST
// table's, the latter prefixed "toast." the way CREATE TABLE ... WITH
// spells them, sorted, with each boolean value in one spelling
// (normalizeOption). A table with none returns nil.
func introspectOptions(ctx context.Context, tx pgx.Tx, oid uint32) ([]string, error) {
	var opts []string
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := tx.QueryRow(ctx, `
		SELECT pg_catalog.array_agg(opt ORDER BY opt)
		FROM (
			SELECT pg_catalog.unnest(c.reloptions) AS opt
			FROM pg_catalog.pg_class c
			WHERE c.oid OPERATOR(pg_catalog.=) $1
			UNION ALL
			SELECT 'toast.' OPERATOR(pg_catalog.||) pg_catalog.unnest(toast.reloptions)
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_class toast ON toast.oid OPERATOR(pg_catalog.=) c.reltoastrelid
			WHERE c.oid OPERATOR(pg_catalog.=) $1
		) options`, oid).Scan(&opts)
	if err != nil {
		return nil, fmt.Errorf("query storage parameters: %w", err)
	}
	for i, opt := range opts {
		opts[i] = normalizeOption(opt)
	}
	return opts, nil
}

// normalizeOption spells a boolean storage parameter value the one way, so
// autovacuum_enabled=off and autovacuum_enabled=false, which the server
// stores as written and reads alike, compare equal. Only the words the
// server reads as a boolean are rewritten: a number such as 0 or 1 is left
// alone, since a numeric parameter takes it as a number.
func normalizeOption(opt string) string {
	name, value, ok := strings.Cut(opt, "=")
	if !ok {
		return opt
	}
	switch strings.ToLower(value) {
	case "on", "true", "yes":
		return name + "=true"
	case "off", "false", "no":
		return name + "=false"
	}
	return opt
}

// hasToastOptions reports whether opts sets a parameter on the TOAST table.
func hasToastOptions(opts []string) bool {
	return slices.ContainsFunc(opts, func(opt string) bool { return strings.HasPrefix(opt, "toast.") })
}

// introspectToastMayNotRebuild reports whether the table has a dropped
// column and no remaining column that makes the server build a TOAST table
// (see Model.ToastMayNotRebuild). A column guarantees one when it is a
// variable-length type of no bounded size, stored other than PLAIN both
// live and by its type's default, which is how the server's own decision
// at CREATE TABLE reads it: such a column can never fit the tuple size it
// checks against. A bounded type such as varchar(10) guarantees nothing,
// so a table whose only remaining varlena columns are bounded is still
// reported, failing closed.
func introspectToastMayNotRebuild(ctx context.Context, tx pgx.Tx, oid uint32) (bool, error) {
	var mayNotRebuild bool
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
		           SELECT 1 FROM pg_catalog.pg_attribute
		           WHERE attrelid OPERATOR(pg_catalog.=) $1 AND attnum OPERATOR(pg_catalog.>) 0 AND attisdropped)
		   AND NOT EXISTS (
		       SELECT 1 FROM pg_catalog.pg_attribute a
		       JOIN pg_catalog.pg_type ty ON ty.oid OPERATOR(pg_catalog.=) a.atttypid
		       WHERE a.attrelid OPERATOR(pg_catalog.=) $1 AND a.attnum OPERATOR(pg_catalog.>) 0
		         AND NOT a.attisdropped
		         AND a.attlen OPERATOR(pg_catalog.=) -1 AND a.atttypmod OPERATOR(pg_catalog.<) 0
		         AND a.attstorage OPERATOR(pg_catalog.<>) 'p' AND ty.typstorage OPERATOR(pg_catalog.<>) 'p')`, oid).Scan(&mayNotRebuild)
	if err != nil {
		return false, fmt.Errorf("query whether the columns rebuild a TOAST table: %w", err)
	}
	return mayNotRebuild, nil
}

// ReadReplicaIdentity reads, inside tx, what the replica identity indexes
// of the table with the given oid and of every table below it are built
// on. Introspection reads it into Model.ReplicaIdentity, and the executor
// reads it again under the table's lock, so the answer a drop is checked
// against cannot change before the drop runs. The tree follows
// pg_inherits, so it holds partitions and classic inheritance children
// alike: a DROP COLUMN here recurses into both. An identity index is one
// pg_index marks indisreplident on a table whose relreplident is 'i', or
// the primary key of a table whose relreplident is 'd' (DEFAULT) while a
// publication publishes its updates or deletes. A publication publishes a
// permanent table when it publishes all tables, lists the table, or lists
// its schema, and the server applies a partition's ancestors' publications
// to it as well. The catalogs are read directly rather than through
// pg_publication_tables, which looks each publication up again by name and
// fails if one is dropped while the query runs. A partitioned table holds no
// rows, so only its partitions' primary keys count, each traced up to the
// parent's as any other identity index is. A DEFAULT table no publication
// publishes keeps no identity worth protecting, so its primary key stays
// free to drop. Each
// is traced up its attachment chain to the index on this table that a DROP
// INDEX or DROP CONSTRAINT here would cascade from; an identity index on a
// child that is attached under nothing on this table contributes only its
// columns, which a DROP COLUMN here still cascades to. Every column the
// index covers counts, INCLUDE columns too, since dropping any of them
// drops the index. Only a primary key or unique constraint owns its index;
// a foreign key that references one does not. The partition functions list
// nothing for an index outside a partition tree, so each identity index is
// counted on its own as well.
func ReadReplicaIdentity(ctx context.Context, tx pgx.Tx, oid uint32) (ReplicaIdentityKeys, error) {
	var keys ReplicaIdentityKeys
	schemaPublications, err := schemaPublicationsClause(ctx, tx)
	if err != nil {
		return ReplicaIdentityKeys{}, err
	}
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	err = tx.QueryRow(ctx, `
		WITH RECURSIVE tree AS (
		    SELECT $1::pg_catalog.oid AS relid
		    UNION
		    SELECT inh.inhrelid FROM pg_catalog.pg_inherits inh
		    JOIN tree ON inh.inhparent OPERATOR(pg_catalog.=) tree.relid
		), identity AS (
		    SELECT i.indexrelid, i.indrelid, i.indkey
		    FROM tree
		    JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tree.relid
		    JOIN pg_catalog.pg_index i ON i.indrelid OPERATOR(pg_catalog.=) c.oid
		    CROSS JOIN LATERAL (SELECT ARRAY(
		        SELECT c.oid
		        UNION
		        SELECT ancestor.relid FROM pg_catalog.pg_partition_ancestors(c.oid) ancestor) AS rels) self
		    WHERE (c.relreplident OPERATOR(pg_catalog.=) 'i' AND i.indisreplident)
		       OR (c.relreplident OPERATOR(pg_catalog.=) 'd' AND i.indisprimary
		           AND c.relkind OPERATOR(pg_catalog.=) 'r' AND c.relpersistence OPERATOR(pg_catalog.=) 'p'
		           AND EXISTS (
		               SELECT FROM pg_catalog.pg_publication p
		               WHERE (p.pubupdate OR p.pubdelete)
		                 AND (p.puballtables
		                      OR EXISTS (
		                          SELECT FROM pg_catalog.pg_publication_rel pr
		                          WHERE pr.prpubid OPERATOR(pg_catalog.=) p.oid
		                            AND pr.prrelid OPERATOR(pg_catalog.=) ANY (self.rels))`+schemaPublications+`)))
		), chain AS (
		    SELECT indexrelid AS relid FROM identity
		    UNION
		    SELECT ancestor.relid
		    FROM identity
		    CROSS JOIN LATERAL pg_catalog.pg_partition_ancestors(identity.indexrelid) ancestor
		), here AS (
		    SELECT chain.relid AS indexrelid
		    FROM chain
		    JOIN pg_catalog.pg_index ai
		      ON ai.indexrelid OPERATOR(pg_catalog.=) chain.relid AND ai.indrelid OPERATOR(pg_catalog.=) $1
		)
		SELECT
		    ARRAY(SELECT ic.relname::pg_catalog.text FROM here
		          JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) here.indexrelid ORDER BY 1),
		    ARRAY(SELECT con.conname::pg_catalog.text FROM here JOIN pg_catalog.pg_constraint con
		          ON con.conindid OPERATOR(pg_catalog.=) here.indexrelid AND con.conrelid OPERATOR(pg_catalog.=) $1
		          AND con.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u']::pg_catalog."char"[]) ORDER BY 1),
		    ARRAY(SELECT DISTINCT a.attname::pg_catalog.text FROM identity
		          CROSS JOIN LATERAL pg_catalog.unnest(identity.indkey::pg_catalog.int2[]) AS k(attnum)
		          JOIN pg_catalog.pg_attribute a
		            ON a.attrelid OPERATOR(pg_catalog.=) identity.indrelid AND a.attnum OPERATOR(pg_catalog.=) k.attnum
		          ORDER BY 1),
		    ARRAY(SELECT DISTINCT a.attname::pg_catalog.text FROM identity
		          CROSS JOIN LATERAL pg_catalog.unnest(identity.indkey::pg_catalog.int2[]) AS k(attnum)
		          JOIN pg_catalog.pg_attribute a
		            ON a.attrelid OPERATOR(pg_catalog.=) identity.indrelid AND a.attnum OPERATOR(pg_catalog.=) k.attnum
		          WHERE identity.indrelid OPERATOR(pg_catalog.=) $1
		          ORDER BY 1)`, oid).Scan(&keys.Indexes, &keys.Constraints, &keys.Columns, &keys.OwnColumns)
	if err != nil {
		return ReplicaIdentityKeys{}, fmt.Errorf("query replica identity indexes: %w", err)
	}
	if len(keys.Indexes) == 0 {
		keys.Indexes = nil
	}
	if len(keys.Constraints) == 0 {
		keys.Constraints = nil
	}
	if len(keys.Columns) == 0 {
		keys.Columns = nil
	}
	if len(keys.OwnColumns) == 0 {
		keys.OwnColumns = nil
	}
	return keys, nil
}

// schemaPublicationsClause returns the condition, inside ReadReplicaIdentity,
// that a publication lists the schema of the table or of a table above it,
// or "" on a server that predates schema publications (PostgreSQL 15).
func schemaPublicationsClause(ctx context.Context, tx pgx.Tx) (string, error) {
	var supported bool
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	if err := tx.QueryRow(ctx,
		`SELECT pg_catalog.to_regclass('pg_catalog.pg_publication_namespace') IS NOT NULL`).Scan(&supported); err != nil {
		return "", fmt.Errorf("query whether the server has schema publications: %w", err)
	}
	if !supported {
		return "", nil
	}
	return `
		                      OR EXISTS (
		                          SELECT FROM pg_catalog.pg_publication_namespace pn
		                          JOIN pg_catalog.pg_class sc ON sc.relnamespace OPERATOR(pg_catalog.=) pn.pnnspid
		                          WHERE pn.pnpubid OPERATOR(pg_catalog.=) p.oid
		                            AND sc.oid OPERATOR(pg_catalog.=) ANY (self.rels))`, nil
}

// introspectInheritance reads classic PostgreSQL inheritance in both
// directions. Declarative partitioning also uses pg_inherits, so only edges
// whose child is not marked relispartition belong to classic inheritance.
func introspectInheritance(ctx context.Context, tx pgx.Tx, oid uint32) ([]string, []string, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT direction, nspname OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) relname
		FROM (
			SELECT 0 AS direction, pn.nspname, p.relname
			FROM pg_catalog.pg_inherits i
			JOIN pg_catalog.pg_class child ON child.oid OPERATOR(pg_catalog.=) i.inhrelid
			JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) i.inhparent
			JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
			WHERE i.inhrelid OPERATOR(pg_catalog.=) $1 AND NOT child.relispartition
			UNION ALL
			SELECT 1 AS direction, cn.nspname, child.relname
			FROM pg_catalog.pg_inherits i
			JOIN pg_catalog.pg_class child ON child.oid OPERATOR(pg_catalog.=) i.inhrelid
			JOIN pg_catalog.pg_namespace cn ON cn.oid OPERATOR(pg_catalog.=) child.relnamespace
			WHERE i.inhparent OPERATOR(pg_catalog.=) $1 AND NOT child.relispartition
		) inheritance
		ORDER BY direction, nspname, relname`, oid)
	if err != nil {
		return nil, nil, fmt.Errorf("query inheritance: %w", err)
	}
	defer rows.Close()
	var parents, children []string
	for rows.Next() {
		var direction int
		var relation string
		if err := rows.Scan(&direction, &relation); err != nil {
			return nil, nil, fmt.Errorf("scan inheritance: %w", err)
		}
		switch direction {
		case 0:
			parents = append(parents, relation)
		case 1:
			children = append(children, relation)
		default:
			return nil, nil, fmt.Errorf("unexpected inheritance direction %d", direction)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read inheritance: %w", err)
	}
	return parents, children, nil
}

// introspectColumns reads the canonical column list: server-formatted types
// and server-decompiled default/generation expressions, in attribute order.
// Two dependency facts ride along for each sequence-backed default: that
// the default depends on a sequence at all (the pg_attrdef edge), and that
// the sequence is owned by this exact column (the OWNED BY edge, deptype
// 'a') — the discriminator between a serial column and a hand-written
// nextval on a standalone or shared sequence. An explicit column collation
// is read only when it differs from the type's default collation. The
// declaration of the sequence the column owns — its identity sequence, or
// the owned sequence its serial default calls — rides along, recorded only
// where it differs from what declaring the column fresh creates.
func introspectColumns(ctx context.Context, tx Querier, oid uint32) ([]Column, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT a.attname,
		       a.attnum,
		       pg_catalog.format_type(a.atttypid, a.atttypmod),
		       a.attnotnull,
		       COALESCE(pg_catalog.pg_get_expr(d.adbin, d.adrelid), ''),
		       COALESCE((
		           SELECT true
		           FROM pg_catalog.pg_depend dep
		           JOIN pg_catalog.pg_class s
		             ON s.oid OPERATOR(pg_catalog.=) dep.refobjid AND s.relkind OPERATOR(pg_catalog.=) 'S'
		           WHERE dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
		             AND dep.objid OPERATOR(pg_catalog.=) d.oid
		             AND dep.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		           LIMIT 1
		       ), false),
		       COALESCE((
		           SELECT true
		           FROM pg_catalog.pg_depend dep
		           JOIN pg_catalog.pg_class s
		             ON s.oid OPERATOR(pg_catalog.=) dep.refobjid AND s.relkind OPERATOR(pg_catalog.=) 'S'
		           JOIN pg_catalog.pg_depend own
		             ON own.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		            AND own.objid OPERATOR(pg_catalog.=) s.oid
		            AND own.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		            AND own.refobjid OPERATOR(pg_catalog.=) a.attrelid
		            AND own.refobjsubid OPERATOR(pg_catalog.=) a.attnum
		            AND own.deptype OPERATOR(pg_catalog.=) 'a'
		           WHERE dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
		             AND dep.objid OPERATOR(pg_catalog.=) d.oid
		             AND dep.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		           LIMIT 1
		       ), false),
		       COALESCE((
		           SELECT pg_catalog.quote_ident(cn.nspname) OPERATOR(pg_catalog.||) '.'
		                  OPERATOR(pg_catalog.||) pg_catalog.quote_ident(col.collname)
		           FROM pg_catalog.pg_collation col
		           JOIN pg_catalog.pg_namespace cn ON cn.oid OPERATOR(pg_catalog.=) col.collnamespace
		           JOIN pg_catalog.pg_type t ON t.oid OPERATOR(pg_catalog.=) a.atttypid
		           WHERE col.oid OPERATOR(pg_catalog.=) a.attcollation
		             AND a.attcollation OPERATOR(pg_catalog.<>) t.typcollation
		       ), ''),
		       a.attcompression::pg_catalog.text,
		       CASE WHEN pg_catalog.current_setting('server_version_num')::pg_catalog.int4 OPERATOR(pg_catalog.>=) 160000
		                 AND a.attstorage OPERATOR(pg_catalog.<>) (
		                     SELECT st.typstorage FROM pg_catalog.pg_type st
		                     WHERE st.oid OPERATOR(pg_catalog.=) a.atttypid)
		            THEN a.attstorage::pg_catalog.text ELSE '' END,
		       a.attidentity::pg_catalog.text,
		       a.attgenerated::pg_catalog.text,
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.pg_type bt
		           WHERE bt.oid OPERATOR(pg_catalog.=) a.atttypid
		             AND bt.typnamespace OPERATOR(pg_catalog.=) 'pg_catalog'::pg_catalog.regnamespace
		             AND bt.typtype OPERATOR(pg_catalog.<>) 'd'
		       ),
		       seq.seqname, seq.seqtype, seq.seqstart, seq.seqincrement, seq.seqmin, seq.seqmax, seq.seqcache, seq.seqcycle
		FROM pg_catalog.pg_attribute a
		LEFT JOIN pg_catalog.pg_attrdef d
		  ON d.adrelid OPERATOR(pg_catalog.=) a.attrelid AND d.adnum OPERATOR(pg_catalog.=) a.attnum
		LEFT JOIN LATERAL (
		    SELECT (SELECT pg_catalog.quote_ident(sn.nspname) FROM pg_catalog.pg_namespace sn
		                WHERE sn.oid OPERATOR(pg_catalog.=) s.relnamespace)
		           OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident(s.relname) AS seqname,
		           pg_catalog.format_type(q.seqtypid, NULL) AS seqtype,
		           q.seqstart, q.seqincrement, q.seqmin, q.seqmax, q.seqcache, q.seqcycle
		    FROM pg_catalog.pg_depend own
		    JOIN pg_catalog.pg_class s
		      ON s.oid OPERATOR(pg_catalog.=) own.objid AND s.relkind OPERATOR(pg_catalog.=) 'S'
		    JOIN pg_catalog.pg_sequence q ON q.seqrelid OPERATOR(pg_catalog.=) s.oid
		    WHERE own.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		      AND own.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		      AND own.refobjid OPERATOR(pg_catalog.=) a.attrelid
		      AND own.refobjsubid OPERATOR(pg_catalog.=) a.attnum
		      AND (own.deptype OPERATOR(pg_catalog.=) 'i'
		           OR (own.deptype OPERATOR(pg_catalog.=) 'a' AND EXISTS (
		               SELECT 1
		               FROM pg_catalog.pg_depend dep
		               WHERE dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
		                 AND dep.objid OPERATOR(pg_catalog.=) d.oid
		                 AND dep.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		                 AND dep.refobjid OPERATOR(pg_catalog.=) s.oid)))
		) seq ON true
		WHERE a.attrelid OPERATOR(pg_catalog.=) $1 AND a.attnum OPERATOR(pg_catalog.>) 0
		  AND NOT a.attisdropped
		ORDER BY a.attnum`, oid)
	if err != nil {
		return nil, fmt.Errorf("query columns: %w", err)
	}
	defer rows.Close()
	var cols []Column
	for rows.Next() {
		var c Column
		var compression, storage, identity, generated string
		var seqName, seqType *string
		var seq SequenceOptions
		var seqStart, seqIncrement, seqMin, seqMax, seqCache *int64
		var seqCycle *bool
		if err := rows.Scan(&c.Name, &c.AttNum, &c.Type, &c.NotNull, &c.Default, &c.SequenceDefault, &c.SequenceOwned, &c.Collation, &compression, &storage, &identity, &generated,
			&c.BuiltInType, &seqName, &seqType, &seqStart, &seqIncrement, &seqMin, &seqMax, &seqCache, &seqCycle); err != nil {
			return nil, fmt.Errorf("scan column: %w", err)
		}
		if c.Compression, err = compressionMethod(compression); err != nil {
			return nil, fmt.Errorf("column %q: %w", c.Name, err)
		}
		if c.Storage, err = storageMode(storage); err != nil {
			return nil, fmt.Errorf("column %q: %w", c.Name, err)
		}
		c.Identity = Identity(identity)
		c.Generated = generated == "s"
		c.Virtual = generated == "v"
		if seqType != nil {
			if !sequenceRowComplete(seqStart, seqIncrement, seqMin, seqMax, seqCache, seqCycle) {
				return nil, fmt.Errorf("column %q: owned sequence row is incomplete", c.Name)
			}
			seq = SequenceOptions{Type: *seqType, Start: *seqStart, Increment: *seqIncrement, Min: *seqMin, Max: *seqMax, Cache: *seqCache, Cycle: *seqCycle}
			c.Sequence = declaredSequence(c.Type, seq)
		}
		if seqName != nil {
			c.SequenceName = *seqName
		}
		// Rows arrive in attribute order, so a column the sequence join
		// matched more than once is the previous row again. The model
		// carries one sequence per column, so such a column keeps none of
		// them and is marked for the renderer and the serial sequence type
		// check to refuse.
		if n := len(cols); n > 0 && cols[n-1].Name == c.Name {
			cols[n-1].Sequence = nil
			cols[n-1].MultipleOwnedSequences = true
			continue
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read columns: %w", err)
	}
	// The columns query is fully read before the next one starts: a pgx
	// connection runs one query at a time.
	rows.Close()
	dependents, err := introspectColumnDependents(ctx, tx, oid)
	if err != nil {
		return nil, err
	}
	for i := range cols {
		cols[i].Dependents = dependents[cols[i].AttNum]
	}
	return cols, nil
}

// introspectTableDependents reads the objects that depend on the table as
// a whole and that DROP TABLE removes with it: every automatic dependency
// on the table itself rather than on one of its columns. Constraints,
// indexes, and policies are left out, since the model lists them already,
// and so are other relations, whose drop the hierarchy checks govern.
// Triggers, rules, and statistics objects carry the definition the server
// prints for them, so a replacement under the same name shows.
func introspectTableDependents(ctx context.Context, tx Querier, oid uint32) ([]Dependent, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT COALESCE(pg_catalog.pg_describe_object(d.classid, d.objid, d.objsubid), ''),
		       CASE d.classid
		            WHEN 'pg_catalog.pg_trigger'::pg_catalog.regclass THEN pg_catalog.pg_get_triggerdef(d.objid)
		            WHEN 'pg_catalog.pg_rewrite'::pg_catalog.regclass THEN pg_catalog.pg_get_ruledef(d.objid)
		            WHEN 'pg_catalog.pg_statistic_ext'::pg_catalog.regclass THEN COALESCE(pg_catalog.pg_get_statisticsobjdef(d.objid), '')
		            ELSE '' END
		FROM pg_catalog.pg_depend d
		WHERE d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refobjid OPERATOR(pg_catalog.=) $1 AND d.refobjsubid OPERATOR(pg_catalog.=) 0
		  AND d.deptype OPERATOR(pg_catalog.=) 'a'
		  AND d.classid OPERATOR(pg_catalog.<>) ALL (ARRAY['pg_catalog.pg_class'::pg_catalog.regclass,
		      'pg_catalog.pg_constraint'::pg_catalog.regclass, 'pg_catalog.pg_policy'::pg_catalog.regclass])
		ORDER BY 1, 2`, oid)
	if err != nil {
		return nil, fmt.Errorf("query table dependents: %w", err)
	}
	defer rows.Close()
	var out []Dependent
	for rows.Next() {
		var d Dependent
		if err := rows.Scan(&d.Name, &d.Def); err != nil {
			return nil, fmt.Errorf("scan table dependent: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read table dependents: %w", err)
	}
	return out, nil
}

// introspectColumnDependents reads, per attribute number, what depends on
// each column of the table and so goes with it when the column is dropped:
// indexes, constraints (including a foreign key of another table that
// references it), sequences the column owns, and any other object with a
// dependency on the column, such as a statistics object. Each is rendered
// by [Dependent] with the definition that tells a replacement from the
// original. A column's own default and NOT NULL are not listed: the
// column's definition carries them, and PostgreSQL 18 catalogs a NOT NULL as
// a constraint where earlier versions do not. Rows are in a stable order.
func introspectColumnDependents(ctx context.Context, tx Querier, oid uint32) (map[int16][]Dependent, error) {
	// A publication whose column list or row filter names a column does not
	// go with it: the server refuses the drop while the publication names
	// the column, and the planner refuses that drop first, so the
	// publication's edge is not listed. A rewrite rule that reads the
	// column, a view's included, does not go with it either, for the same
	// reason, so no pg_rewrite edge is listed.
	//
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT d.refobjsubid::pg_catalog.int2, 'index'::pg_catalog.text, c.relname::pg_catalog.text,
		       pg_catalog.pg_get_indexdef(c.oid), false
		FROM pg_catalog.pg_depend d
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) d.objid
		WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refobjid OPERATOR(pg_catalog.=) $1 AND d.refobjsubid OPERATOR(pg_catalog.>) 0
		  AND c.relkind OPERATOR(pg_catalog.=) ANY (ARRAY['i', 'I']::pg_catalog."char"[])
		UNION ALL
		SELECT d.refobjsubid::pg_catalog.int2, 'constraint'::pg_catalog.text,
		       CASE WHEN con.conrelid OPERATOR(pg_catalog.=) $1 THEN con.conname::pg_catalog.text
		            ELSE COALESCE(pg_catalog.pg_describe_object(d.classid, d.objid, d.objsubid), '') END,
		       pg_catalog.pg_get_constraintdef(con.oid), con.conrelid OPERATOR(pg_catalog.<>) $1
		FROM pg_catalog.pg_depend d
		JOIN pg_catalog.pg_constraint con ON con.oid OPERATOR(pg_catalog.=) d.objid
		WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_constraint'::pg_catalog.regclass
		  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refobjid OPERATOR(pg_catalog.=) $1 AND d.refobjsubid OPERATOR(pg_catalog.>) 0
		  AND con.contype OPERATOR(pg_catalog.<>) 'n'
		UNION ALL
		SELECT d.refobjsubid::pg_catalog.int2,
		       CASE WHEN d.deptype OPERATOR(pg_catalog.=) 'i' THEN 'identity sequence' ELSE 'owned sequence' END::pg_catalog.text,
		       pg_catalog.quote_ident(sn.nspname) OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident(c.relname),
		       pg_catalog.format('%s START WITH %s INCREMENT BY %s MINVALUE %s MAXVALUE %s CACHE %s %s',
		                         pg_catalog.format_type(q.seqtypid, NULL), q.seqstart, q.seqincrement,
		                         q.seqmin, q.seqmax, q.seqcache,
		                         CASE WHEN q.seqcycle THEN 'CYCLE' ELSE 'NO CYCLE' END), false
		FROM pg_catalog.pg_depend d
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) d.objid
		JOIN pg_catalog.pg_namespace sn ON sn.oid OPERATOR(pg_catalog.=) c.relnamespace
		JOIN pg_catalog.pg_sequence q ON q.seqrelid OPERATOR(pg_catalog.=) c.oid
		WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refobjid OPERATOR(pg_catalog.=) $1 AND d.refobjsubid OPERATOR(pg_catalog.>) 0
		  AND c.relkind OPERATOR(pg_catalog.=) 'S'
		UNION ALL
		SELECT d.refobjsubid::pg_catalog.int2, 'other'::pg_catalog.text,
		       COALESCE(pg_catalog.pg_describe_object(d.classid, d.objid, d.objsubid), ''), ''::pg_catalog.text, false
		FROM pg_catalog.pg_depend d
		WHERE d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		  AND d.refobjid OPERATOR(pg_catalog.=) $1 AND d.refobjsubid OPERATOR(pg_catalog.>) 0
		  AND d.classid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_constraint'::pg_catalog.regclass
		  AND d.classid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_publication_rel'::pg_catalog.regclass
		  AND d.classid OPERATOR(pg_catalog.<>) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		  AND NOT (d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass AND EXISTS (
		      SELECT 1 FROM pg_catalog.pg_class c
		      WHERE c.oid OPERATOR(pg_catalog.=) d.objid
		        AND c.relkind OPERATOR(pg_catalog.=) ANY (ARRAY['i', 'I', 'S']::pg_catalog."char"[])))
		  AND NOT (d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass AND EXISTS (
		      SELECT 1 FROM pg_catalog.pg_attrdef ad
		      WHERE ad.oid OPERATOR(pg_catalog.=) d.objid AND ad.adnum OPERATOR(pg_catalog.=) d.refobjsubid))`, oid)
	if err != nil {
		return nil, fmt.Errorf("query column dependents: %w", err)
	}
	defer rows.Close()
	out := map[int16][]Dependent{}
	for rows.Next() {
		var attnum int16
		var d Dependent
		if err := rows.Scan(&attnum, &d.Kind, &d.Name, &d.Def, &d.Referencing); err != nil {
			return nil, fmt.Errorf("scan column dependent: %w", err)
		}
		out[attnum] = append(out[attnum], d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read column dependents: %w", err)
	}
	// An object can depend on a column through more than one edge, a CHECK
	// constraint through both its key and its expression for one, and is
	// listed once.
	for attnum, deps := range out {
		slices.SortFunc(deps, func(a, b Dependent) int {
			return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name), strings.Compare(a.Def, b.Def))
		})
		out[attnum] = slices.Compact(deps)
	}
	return out, nil
}

// sequenceRowComplete reports whether every pg_sequence column of a matched
// owned sequence was read; the LEFT JOIN leaves them all NULL only when no
// sequence matched.
func sequenceRowComplete(start, increment, minValue, maxValue, cache *int64, cycle *bool) bool {
	return start != nil && increment != nil && minValue != nil && maxValue != nil && cache != nil && cycle != nil
}

// introspectConstraints reads the table's own constraints (primary key,
// unique, check, foreign key, exclusion) as server-decompiled definitions.
// NOT NULL is modeled on the column (pg_attribute.attnotnull), so the PG 18
// pg_constraint rows for NOT NULL are deliberately excluded to keep the
// model identical across supported majors. keyIndexDefs reads the
// definition of the index each primary key and unique constraint owns;
// pg_get_indexdef waits behind any lock that conflicts with ACCESS SHARE on
// the table, so it is read only for a scratch table, which no other session
// can hold.
func introspectConstraints(ctx context.Context, tx Querier, oid uint32, keyIndexDefs bool) ([]Constraint, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT con.conname, pg_catalog.pg_get_constraintdef(con.oid),
		       con.contype OPERATOR(pg_catalog.=) 'f', con.contype OPERATOR(pg_catalog.=) 'p',
		       CASE WHEN $2 AND con.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u']::pg_catalog."char"[])
		            THEN pg_catalog.pg_get_indexdef(con.conindid) ELSE '' END,
		       con.condeferrable, con.condeferred, NOT con.convalidated,
		       con.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u', 'x']::pg_catalog."char"[])
		           AND EXISTS (SELECT 1 FROM pg_catalog.pg_index ix
		                       WHERE ix.indexrelid OPERATOR(pg_catalog.=) con.conindid AND NOT ix.indisvalid),
		       con.contype OPERATOR(pg_catalog.=) 'f'
		           AND ref.relnamespace OPERATOR(pg_catalog.<>) own.relnamespace,
		       con.contype OPERATOR(pg_catalog.=) 'f'
		           AND con.confrelid OPERATOR(pg_catalog.=) con.conrelid
		           AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_constraint k
		                           WHERE k.conrelid OPERATOR(pg_catalog.=) con.conrelid
		                             AND k.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u']::pg_catalog."char"[])
		                             AND NOT k.condeferrable
		                             AND k.conkey OPERATOR(pg_catalog.@>) con.confkey
		                             AND k.conkey OPERATOR(pg_catalog.<@) con.confkey),
		       CASE WHEN con.contype OPERATOR(pg_catalog.=) 'f' THEN ref.relname::pg_catalog.text ELSE '' END,
		       CASE WHEN con.contype OPERATOR(pg_catalog.=) 'f'
		                 AND ref.relnamespace OPERATOR(pg_catalog.<>) own.relnamespace
		            THEN (SELECT n.nspname::pg_catalog.text FROM pg_catalog.pg_namespace AS n
		                  WHERE n.oid OPERATOR(pg_catalog.=) ref.relnamespace)
		            ELSE '' END,
		       ARRAY(SELECT a.attname::pg_catalog.text
		             FROM pg_catalog.unnest(con.confkey) WITH ORDINALITY AS k(attnum, n)
		             JOIN pg_catalog.pg_attribute AS a
		               ON a.attrelid OPERATOR(pg_catalog.=) con.confrelid AND a.attnum OPERATOR(pg_catalog.=) k.attnum
		             ORDER BY k.n)
		FROM pg_catalog.pg_constraint AS con
		JOIN pg_catalog.pg_class AS own ON own.oid OPERATOR(pg_catalog.=) con.conrelid
		LEFT JOIN pg_catalog.pg_class AS ref ON ref.oid OPERATOR(pg_catalog.=) con.confrelid
		WHERE con.conrelid OPERATOR(pg_catalog.=) $1
		  AND con.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u', 'c', 'f', 'x']::pg_catalog."char"[])
		  AND con.conislocal
		ORDER BY con.conname`, oid, keyIndexDefs)
	if err != nil {
		return nil, fmt.Errorf("query constraints: %w", err)
	}
	defer rows.Close()
	var cons []Constraint
	for rows.Next() {
		var c Constraint
		var refTable, refSchema string
		var refColumns []string
		if err := rows.Scan(&c.Name, &c.Def, &c.ForeignKey, &c.Primary, &c.IndexDef, &c.Deferrable, &c.InitiallyDeferred, &c.NotValid, &c.IndexInvalid, &c.ReferencesOtherSchema, &c.SelfReferencesStandaloneIndex, &refTable, &refSchema, &refColumns); err != nil {
			return nil, fmt.Errorf("scan constraint: %w", err)
		}
		if c.ForeignKey {
			c.References = &ForeignKeyReference{Schema: refSchema, Table: refTable, Columns: refColumns}
		}
		if c.IndexDef != "" {
			if c.IndexDef, err = statement.Qualify(c.IndexDef, ""); err != nil {
				return nil, fmt.Errorf("unqualify the index of constraint %s: %w", c.Name, err)
			}
		}
		cons = append(cons, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read constraints: %w", err)
	}
	return cons, nil
}

// introspectReferencedBy reads the incoming foreign keys: constraints on
// other tables whose referenced relation is this table, each with the
// schema and table that hold it. A self-referential foreign key is excluded —
// it is already carried as one of the table's own constraints. Partition
// clones are excluded too (conislocal, as in introspectConstraints): a
// foreign key on a partitioned referencing table is mirrored onto every
// partition, and those mirrors are the same relationship, not independent
// ones. These are not part of this table's definition; the model carries
// them only for the renderer to refuse on.
func introspectReferencedBy(ctx context.Context, tx pgx.Tx, oid uint32) ([]IncomingForeignKey, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT n.nspname, c.relname, con.conname
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) con.conrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE con.confrelid OPERATOR(pg_catalog.=) $1 AND con.contype OPERATOR(pg_catalog.=) 'f'
		      AND con.conrelid OPERATOR(pg_catalog.<>) $1
		      AND con.conislocal
		ORDER BY c.relname, con.conname, n.nspname`, oid)
	if err != nil {
		return nil, fmt.Errorf("query incoming foreign keys: %w", err)
	}
	defer rows.Close()
	var refs []IncomingForeignKey
	for rows.Next() {
		var ref IncomingForeignKey
		if err := rows.Scan(&ref.Schema, &ref.Table, &ref.Constraint); err != nil {
			return nil, fmt.Errorf("scan incoming foreign key: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read incoming foreign keys: %w", err)
	}
	return refs, nil
}

// introspectIndexes reads the non-constraint indexes as server-decompiled
// CREATE INDEX statements. Constraint-backed indexes (primary key, unique
// constraint, exclusion) are represented by their constraint instead. A
// foreign key's conindid names the index it references, which the key does
// not own, so only those three constraint types hide an index.
// pg_get_indexdef always schema-qualifies the ON clause, so the
// qualification is stripped to keep the model schema-relative and
// comparable between the live and scratch sides. indisvalid rides along so
// the diff can tell a delivered index from an unfinished concurrent build;
// indisready is deliberately not read — it turns true while a build is
// still running, so it would report an in-flight index as delivered.
//
// The foreign keys that reference each index are recorded on it, and on the
// constraint of cons whose index a key references.
func introspectIndexes(ctx context.Context, tx Querier, oid uint32, cons []Constraint) ([]Index, error) {
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT c.relname, pg_catalog.pg_get_indexdef(i.indexrelid), NOT i.indisvalid
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) i.indexrelid
		WHERE i.indrelid OPERATOR(pg_catalog.=) $1
		  AND NOT EXISTS (
		      SELECT 1 FROM pg_catalog.pg_constraint con
		      WHERE con.conindid OPERATOR(pg_catalog.=) i.indexrelid
		        AND con.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u', 'x']::pg_catalog."char"[]))
		ORDER BY c.relname`, oid)
	if err != nil {
		return nil, fmt.Errorf("query indexes: %w", err)
	}
	defer rows.Close()
	var idxs []Index
	for rows.Next() {
		var ix Index
		if err := rows.Scan(&ix.Name, &ix.Def, &ix.Invalid); err != nil {
			return nil, fmt.Errorf("scan index: %w", err)
		}
		if ix.Def, err = statement.Qualify(ix.Def, ""); err != nil {
			return nil, fmt.Errorf("unqualify index %s: %w", ix.Name, err)
		}
		idxs = append(idxs, ix)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read indexes: %w", err)
	}
	if err := introspectIndexReferences(ctx, tx, oid, idxs, cons); err != nil {
		return nil, err
	}
	return idxs, nil
}

// introspectIndexReferences records on each index the foreign keys that
// reference it: con.conindid names the index a key's referenced columns are
// checked against, and the key depends on that index. A key on the table
// itself counts, since it holds the index just the same. A key that
// references a primary key or unique constraint is recorded on that
// constraint of cons, whose index the model leaves out. Partition clones are
// left out (conislocal), as in introspectReferencedBy.
func introspectIndexReferences(ctx context.Context, tx Querier, oid uint32, idxs []Index, cons []Constraint) error {
	if len(idxs) == 0 && len(cons) == 0 {
		return nil
	}
	byName := make(map[string]int, len(idxs))
	for i, ix := range idxs {
		byName[ix.Name] = i
	}
	conByName := make(map[string]int, len(cons))
	for i, con := range cons {
		conByName[con.Name] = i
	}
	// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
	rows, err := tx.Query(ctx, `
		SELECT ix.relname, COALESCE(own.conname, ''), n.nspname, c.relname, con.conname
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class ix ON ix.oid OPERATOR(pg_catalog.=) con.conindid
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) con.conrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		LEFT JOIN pg_catalog.pg_constraint own ON own.conindid OPERATOR(pg_catalog.=) con.conindid
		      AND own.conrelid OPERATOR(pg_catalog.=) $1
		      AND own.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u']::pg_catalog."char"[])
		WHERE con.confrelid OPERATOR(pg_catalog.=) $1 AND con.contype OPERATOR(pg_catalog.=) 'f'
		      AND con.conislocal
		ORDER BY ix.relname, c.relname, con.conname, n.nspname`, oid)
	if err != nil {
		return fmt.Errorf("query the foreign keys that reference indexes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var index, owner string
		var ref IncomingForeignKey
		if err := rows.Scan(&index, &owner, &ref.Schema, &ref.Table, &ref.Constraint); err != nil {
			return fmt.Errorf("scan a foreign key that references an index: %w", err)
		}
		if i, ok := byName[index]; ok {
			idxs[i].ReferencedBy = append(idxs[i].ReferencedBy, ref)
		}
		if i, ok := conByName[owner]; ok && owner != "" {
			cons[i].ReferencedBy = append(cons[i].ReferencedBy, ref)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the foreign keys that reference indexes: %w", err)
	}
	return nil
}

// compressionMethod names a column's pg_attribute.attcompression code, empty
// for a column that takes default_toast_compression. A code this engine does
// not know is an error rather than a column read as undeclared.
func compressionMethod(code string) (string, error) {
	switch code {
	case "":
		return "", nil
	case "p":
		return "pglz", nil
	case "l":
		return "lz4", nil
	default:
		return "", fmt.Errorf("unknown compression method code %q", code)
	}
}

// storageMode names a column's pg_attribute.attstorage code, empty when the
// query read none because the mode is its type's default. A code this engine
// does not know is an error rather than a column read as undeclared.
func storageMode(code string) (string, error) {
	switch code {
	case "":
		return "", nil
	case "p":
		return "PLAIN", nil
	case "e":
		return "EXTERNAL", nil
	case "m":
		return "MAIN", nil
	case "x":
		return "EXTENDED", nil
	default:
		return "", fmt.Errorf("unknown storage mode code %q", code)
	}
}
