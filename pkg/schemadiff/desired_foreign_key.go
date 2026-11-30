package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrReferencedTableNotFound is returned when a desired file's foreign key
// references a table that does not exist: an unqualified reference names a
// table in the target schema, and a qualified one a table in the schema it
// names, which the error spells out. The scratch build binds each foreign
// key to an empty copy of the live referenced table, so the referenced table
// must already exist, or be one the same change creates and the caller lists
// in DesiredOptions.NewTables.
var ErrReferencedTableNotFound = errors.New("foreign key references a table that does not exist")

// ErrReferencedTableNotReadable is returned when the planning role lacks
// SELECT on a table a desired file's foreign key references. The scratch
// build copies the referenced table's shape with LIKE, which PostgreSQL
// allows only to a role that can read the source table.
var ErrReferencedTableNotReadable = errors.New("planning role lacks SELECT on a table a foreign key references")

// ErrReferencedTableNotReferenceable is returned when the planning role
// lacks REFERENCES on the columns a foreign key the plan adds references.
// Creating the key on the live table needs that privilege, on the whole
// table or on each referenced column, and the scratch build never proves it
// because its key references a stand-in the role owns, so planning checks it
// directly instead of leaving the first step of the run to fail. A key the
// plan leaves alone needs no such check.
var ErrReferencedTableNotReferenceable = errors.New("planning role lacks REFERENCES on a table a foreign key references")

// LIKE raises undefined_table when its source table does not exist, and
// insufficient_privilege when the role cannot read it.
const (
	sqlstateUndefinedTable        = "42P01"
	sqlstateInsufficientPrivilege = "42501"
)

// createReferencedStandIns creates, in the scratch schema, an empty copy of
// each live table the desired foreign keys reference, before the desired
// CREATE TABLE runs. Each foreign key then binds to a scratch relation of
// the same name, never to the live table: creating a foreign key locks the
// referenced table in SHARE ROW EXCLUSIVE mode, which would block writes to
// the live table until the scratch transaction rolls back. LIKE reads the
// live table under ACCESS SHARE only, the lock a plain SELECT takes.
// INCLUDING INDEXES carries the primary key and unique constraints a
// foreign key must match; the column types come with every LIKE. Because
// the stand-in has the referenced table's name and the scratch schema leads
// the search_path, the server prints the constraint definition unqualified,
// exactly as live introspection prints the live constraint.
//
// LIKE names each copied index after the stand-in table, not after the live
// index, so a copied name such as users_pkey could be one the desired file
// creates. Each stand-in index is renamed before the desired statements run
// to a name built from the scratch schema's random name, which a desired
// file cannot know in advance; a foreign key's printed definition names only
// the referenced table and columns, so the rename never changes it.
func createReferencedStandIns(ctx context.Context, tx pgx.Tx, scratch, schema string, tables []string) error {
	renamed := 0
	for _, table := range tables {
		sql := "CREATE TABLE " + pgx.Identifier{scratch, table}.Sanitize() +
			" (LIKE " + pgx.Identifier{schema, table}.Sanitize() + " INCLUDING INDEXES)"
		if _, err := tx.Exec(ctx, sql); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
				switch pgErr.Code {
				case sqlstateUndefinedTable:
					return fmt.Errorf("%w: %s.%s", ErrReferencedTableNotFound, schema, table)
				case sqlstateInsufficientPrivilege:
					return fmt.Errorf("%w: %s.%s: %w", ErrReferencedTableNotReadable, schema, table, err)
				}
			}
			return fmt.Errorf("create scratch stand-in for referenced table %s.%s: %w", schema, table, err)
		}
		n, err := renameStandInIndexes(ctx, tx, scratch, table, renamed)
		if err != nil {
			return err
		}
		renamed += n
	}
	return nil
}

// RequireReferencesPrivilege fails with ErrReferencedTableNotReferenceable
// unless the current role may create a foreign key to ref: it holds
// REFERENCES on the table or on every referenced column, the rule PostgreSQL
// applies when the key is added. The table is read from ref.Schema when the
// reference names another schema, and from schema otherwise.
func RequireReferencesPrivilege(ctx context.Context, q Querier, schema string, ref ForeignKeyReference) error {
	if ref.Schema != "" {
		schema = ref.Schema
	}
	table := pgx.Identifier{schema, ref.Table}.Sanitize()
	for _, column := range ref.Columns {
		var granted bool
		// INV: CO-9 — the function is pg_catalog-qualified, and the table
		// name carries its schema.
		err := q.QueryRow(ctx, "SELECT pg_catalog.has_column_privilege($1, $2, 'REFERENCES')", table, column).Scan(&granted)
		if err != nil {
			return fmt.Errorf("check REFERENCES on %s.%s(%s): %w", schema, ref.Table, column, err)
		}
		if !granted {
			return fmt.Errorf("%w: %s.%s(%s)", ErrReferencedTableNotReferenceable, schema, ref.Table, column)
		}
	}
	return nil
}

// renameStandInIndexes renames the stand-in table's indexes to names that
// begin with the scratch schema's name and are numbered from next, and
// returns how many it renamed. Renaming a constraint's index renames the
// constraint with it.
func renameStandInIndexes(ctx context.Context, tx pgx.Tx, scratch, table string, next int) (int, error) {
	// INV: CO-9 — the read runs under the scratch build's path, which lists
	// the target schema, so every relation and operator is qualified.
	rows, err := tx.Query(ctx, `
		SELECT idx.relname
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class idx ON idx.oid OPERATOR(pg_catalog.=) i.indexrelid
		JOIN pg_catalog.pg_class rel ON rel.oid OPERATOR(pg_catalog.=) i.indrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) rel.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND rel.relname OPERATOR(pg_catalog.=) $2
		ORDER BY idx.relname`, scratch, table)
	if err != nil {
		return 0, fmt.Errorf("read scratch stand-in indexes of %s: %w", table, err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("read scratch stand-in indexes of %s: %w", table, err)
	}
	for i, name := range names {
		sql := "ALTER INDEX " + pgx.Identifier{scratch, name}.Sanitize() +
			" RENAME TO " + pgx.Identifier{fmt.Sprintf("%s_index_%d", scratch, next+i)}.Sanitize()
		if _, err := tx.Exec(ctx, sql); err != nil {
			return 0, fmt.Errorf("rename scratch stand-in index %s of %s: %w", name, table, err)
		}
	}
	return len(names), nil
}

// confirmForeignKeysBindScratch fails closed unless every foreign key the
// desired table carries references a relation in one of the scratch build's
// own schemas: the scratch schema, which holds the table, and the stand-in
// schemas of foreign references. The stand-ins make that true by
// construction; this proves it, so a reference the parse boundary failed to
// list surfaces as an invariant violation rather than as a comparison
// against a live table's binding.
func confirmForeignKeysBindScratch(ctx context.Context, tx pgx.Tx, schemas []string, table string) error {
	scratch := schemas[0]
	var escaped []string
	// INV: CO-9 — the read runs under the scratch build's path, which lists
	// the target schema, so every relation and operator is qualified.
	rows, err := tx.Query(ctx, `
		SELECT con.conname
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid OPERATOR(pg_catalog.=) con.conrelid
		JOIN pg_catalog.pg_namespace reln ON reln.oid OPERATOR(pg_catalog.=) rel.relnamespace
		JOIN pg_catalog.pg_class ref ON ref.oid OPERATOR(pg_catalog.=) con.confrelid
		JOIN pg_catalog.pg_namespace refn ON refn.oid OPERATOR(pg_catalog.=) ref.relnamespace
		WHERE con.contype OPERATOR(pg_catalog.=) 'f'
		      AND reln.nspname OPERATOR(pg_catalog.=) $1 AND rel.relname OPERATOR(pg_catalog.=) $2
		      AND refn.nspname OPERATOR(pg_catalog.<>) ALL ($3::pg_catalog.text[])
		ORDER BY con.conname`, scratch, table, schemas)
	if err != nil {
		return fmt.Errorf("read scratch foreign keys of %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("scan scratch foreign key of %s: %w", table, err)
		}
		escaped = append(escaped, name)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read scratch foreign keys of %s: %w", table, err)
	}
	if len(escaped) > 0 {
		return fmt.Errorf("%w: foreign keys %q on desired table %q reference a relation outside the scratch schema",
			dbconn.ErrInvariantViolation, escaped, table)
	}
	return nil
}

// foreignStandIns maps each schema a desired foreign key reaches into to the
// stand-in schema the scratch build created for it. The zero value maps
// nothing, so a build with no foreign references runs its statements as
// written.
type foreignStandIns struct {
	// bySchema maps a referenced schema to its stand-in.
	bySchema map[string]string
}

// createForeignStandIns creates, for each schema the tables in foreign are
// in, a stand-in schema with a scratch name, and in it an empty copy of each
// of those tables, as createReferencedStandIns does for the target schema's
// own. The copy carries the live table's columns and its primary key and
// unique constraints, so a key the desired file references that the live
// table lacks, or holds without a unique constraint, fails the scratch
// build with the server's own error, at plan time.
func createForeignStandIns(ctx context.Context, tx pgx.Tx, foreign []statement.TableName) (foreignStandIns, error) {
	s := foreignStandIns{bySchema: map[string]string{}}
	tables := map[string][]string{}
	var order []string
	for _, ref := range foreign {
		if _, ok := tables[ref.Schema]; !ok {
			order = append(order, ref.Schema)
		}
		tables[ref.Schema] = append(tables[ref.Schema], ref.Name)
	}
	for _, schema := range order {
		standIn, err := scratchSchemaName()
		if err != nil {
			return foreignStandIns{}, err
		}
		if _, err := tx.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{standIn}.Sanitize()); err != nil {
			return foreignStandIns{}, fmt.Errorf("create stand-in schema for referenced schema %s: %w", schema, err)
		}
		if err := createReferencedStandIns(ctx, tx, standIn, schema, tables[schema]); err != nil {
			return foreignStandIns{}, err
		}
		s.bySchema[schema] = standIn
	}
	return s, nil
}

// schemas returns the stand-in schemas, sorted.
func (s foreignStandIns) schemas() []string {
	out := make([]string, 0, len(s.bySchema))
	for _, standIn := range s.bySchema {
		out = append(out, standIn)
	}
	slices.Sort(out)
	return out
}

// retarget returns the SQL the scratch build runs for st: a CREATE TABLE
// with each foreign reference pointed at its stand-in, and any other
// statement as written.
func (s foreignStandIns) retarget(st statement.Statement) (string, error) {
	if len(s.bySchema) == 0 || st.Kind() != statement.KindCreateTable {
		return st.SQL(), nil
	}
	sql, err := statement.RetargetForeignKeyReferences(st.SQL(), s.bySchema)
	if err != nil {
		return "", fmt.Errorf("point foreign references of %s at their stand-ins: %w", st.Table(), err)
	}
	return sql, nil
}

// restoreReferences rewrites each foreign key of m that references a
// stand-in to reference the schema the stand-in copied from, as the live
// table's definition prints it. The server prints a reference to a schema
// off the search_path qualified, and the stand-in's name is plain, so the
// parser finds the reference as <stand-in>.<table>, and only that schema is
// rewritten, spelled as the server quotes it. A definition whose reference
// the parser does not find qualified by its stand-in is an invariant
// violation.
func (s foreignStandIns) restoreReferences(ctx context.Context, q Querier, m *Model) error {
	if len(s.bySchema) == 0 {
		return nil
	}
	schemaOf := map[string]string{}
	for schema, standIn := range s.bySchema {
		schemaOf[standIn] = schema
	}
	for i := range m.Constraints {
		con := &m.Constraints[i]
		if con.References == nil {
			continue
		}
		schema, ok := schemaOf[con.References.Schema]
		if !ok {
			continue
		}
		var quoted string
		// INV: CO-9 — the function is pg_catalog-qualified.
		if err := q.QueryRow(ctx, "SELECT pg_catalog.quote_ident($1)", schema).Scan(&quoted); err != nil {
			return fmt.Errorf("quote referenced schema %s: %w", schema, err)
		}
		def, err := statement.RetargetForeignKeyDefinition(con.Def, con.References.Schema, quoted)
		if err != nil {
			return fmt.Errorf("%w: foreign key %q does not reference its stand-in where the parser expects: %w",
				dbconn.ErrInvariantViolation, con.Name, err)
		}
		con.Def = def
		con.References.Schema = schema
	}
	return nil
}
