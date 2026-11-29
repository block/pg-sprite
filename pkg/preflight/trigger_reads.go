package preflight

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// uncheckedUnparsed is why a PL/pgSQL trigger function's body cannot be
// checked when its definition does not parse.
const uncheckedUnparsed = "could not be parsed"

// triggerFunction is one trigger on a table of the tree and the function
// it runs.
type triggerFunction struct {
	table    uint32
	trigger  string
	function string
	language string
	// definition is the function's CREATE FUNCTION statement, read only
	// for a PL/pgSQL function.
	definition *string
}

// addTriggerReads records, on each column of tables, the triggers whose
// function reads it as NEW.column or OLD.column, and on every column of a
// table, the triggers whose function cannot be checked. PostgreSQL records
// no dependency from a trigger's function to the columns its body reads,
// so it lets a drop or a type change of such a column run, and the
// trigger then fails on every row it fires on. Only a PL/pgSQL body is
// read, by the real PL/pgSQL parser; a body in another language, one that
// runs dynamic SQL, or one that passes the whole row to an expression is
// recorded as unchecked instead. A trigger a partition clones from a
// parent's trigger in the tree is left to the parent's, as for the
// triggers ReadColumnDependents names.
func addTriggerReads(ctx context.Context, pool *pgxpool.Pool, tables map[uint32]*dependentTable) error {
	if len(tables) == 0 {
		return nil
	}
	triggers, err := readTriggerFunctions(ctx, pool, slices.Collect(maps.Keys(tables)))
	if err != nil {
		return err
	}
	parsed := map[string]statement.RowReads{}
	for _, tg := range triggers {
		t, ok := tables[tg.table]
		if !ok {
			continue
		}
		reads, seen := parsed[tg.function]
		if !seen {
			reads = readTriggerFunction(tg)
			parsed[tg.function] = reads
		}
		for column, c := range t.columns {
			named := dependentName{schema: t.schema, relation: t.relation, member: tg.trigger, function: tg.function}
			if lines, read := reads.Columns[column]; read {
				d := named
				d.kind, d.detail = dependentTriggerRead, linesPhrase(lines)
				c.dependents = append(c.dependents, d)
			}
			if reads.Unchecked != "" {
				d := named
				d.kind, d.detail = dependentUnchecked, reads.Unchecked
				c.dependents = append(c.dependents, d)
			}
		}
	}
	return nil
}

// readTriggerFunctions reads the triggers on the tables oids, each with
// its function, rendered "schema"."function"(), the function's language,
// and, for a PL/pgSQL function, its definition. Internal triggers, such as
// a foreign key's, are left out, and so is a trigger a partition clones
// from a parent's trigger among oids.
func readTriggerFunctions(ctx context.Context, pool *pgxpool.Pool, oids []uint32) ([]triggerFunction, error) {
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	rows, err := pool.Query(ctx, `SELECT tg.tgrelid, tg.tgname::pg_catalog.text,
			pn.nspname::pg_catalog.text, p.proname::pg_catalog.text, l.lanname::pg_catalog.text,
			CASE WHEN l.lanname OPERATOR(pg_catalog.=) 'plpgsql' THEN pg_catalog.pg_get_functiondef(p.oid) END
		FROM pg_catalog.pg_trigger tg
		JOIN pg_catalog.pg_proc p ON p.oid OPERATOR(pg_catalog.=) tg.tgfoid
		JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.pronamespace
		JOIN pg_catalog.pg_language l ON l.oid OPERATOR(pg_catalog.=) p.prolang
		WHERE tg.tgrelid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[])
		  AND NOT tg.tgisinternal
		  AND NOT EXISTS (
			SELECT FROM pg_catalog.pg_trigger pt
			WHERE pt.oid OPERATOR(pg_catalog.=) tg.tgparentid
			  AND pt.tgrelid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[])
		  )
		ORDER BY tg.tgrelid, tg.tgname`, oids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var triggers []triggerFunction
	for rows.Next() {
		var tg triggerFunction
		var fnSchema, fnName string
		if err := rows.Scan(&tg.table, &tg.trigger, &fnSchema, &fnName, &tg.language, &tg.definition); err != nil {
			return nil, err
		}
		tg.function = pgx.Identifier{fnSchema, fnName}.Sanitize() + "()"
		triggers = append(triggers, tg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return triggers, nil
}

// readTriggerFunction reads what tg's function reads of the row: the
// columns a PL/pgSQL body reads, or why the body cannot be checked. A body
// that does not parse is unchecked, failing closed, and names the parser's
// error.
func readTriggerFunction(tg triggerFunction) statement.RowReads {
	if tg.language != "plpgsql" {
		return statement.RowReads{Unchecked: "is written in " + tg.language}
	}
	if tg.definition == nil {
		return statement.RowReads{Unchecked: uncheckedUnparsed}
	}
	reads, err := statement.TriggerRowReads(*tg.definition)
	if err != nil {
		// The parser's error, on one line, is what an operator needs to
		// see why the body could not be read.
		return statement.RowReads{Unchecked: uncheckedUnparsed + " (" + strings.Join(strings.Fields(err.Error()), " ") + ")"}
	}
	return reads
}

// linesPhrase phrases the body lines that read a column, or "" when none
// could be placed.
func linesPhrase(lines []int) string {
	switch len(lines) {
	case 0:
		return ""
	case 1:
		return "line " + strconv.Itoa(lines[0])
	}
	words := make([]string, len(lines))
	for i, line := range lines {
		words[i] = strconv.Itoa(line)
	}
	return "lines " + strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}
