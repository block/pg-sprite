package schemadiff

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// Sequence is a live sequence: its schema, its name, and the parameters
// pg_sequence holds for it.
type Sequence struct {
	Schema string
	Name   string
	Params statement.SequenceParams
}

// IntrospectSequence reads the sequence schema.name and its parameters. The
// name is resolved by explicit qualification, never through the
// search_path. A schema with no relation of that name is reported with
// [CauseSequenceMissing], which a plan answers with [CreateSequence]. A
// relation of that name that is not a sequence (a table, an index, a view)
// is refused with [CauseSequenceKind], since converging it means replacing a
// relation, which a plan never derives. A sequence a file cannot declare is
// refused too: an unlogged one with [CauseSequencePersistence], and one a
// column owns (a serial or identity column's, or one attached with OWNED BY)
// with [CauseSequenceOwned]. All of them are [*UnsupportedChangeError]
// values.
func IntrospectSequence(ctx context.Context, db *pgxpool.Pool, schema, name string) (Sequence, error) {
	// INV: CO-9 — every catalog relation, function, operator, and type is
	// pg_catalog-qualified, so a planted object on the session's
	// search_path cannot change which sequence or values the read describes.
	const q = `
		SELECT c.relkind OPERATOR(pg_catalog.=) 'S',
		       c.relpersistence OPERATOR(pg_catalog.=) 'u',
		       (SELECT pg_catalog.quote_ident(tn.nspname) OPERATOR(pg_catalog.||) '.'
		                 OPERATOR(pg_catalog.||) pg_catalog.quote_ident(t.relname) OPERATOR(pg_catalog.||) '.'
		                 OPERATOR(pg_catalog.||) pg_catalog.quote_ident(a.attname)
		        FROM pg_catalog.pg_depend d
		        JOIN pg_catalog.pg_class t ON t.oid OPERATOR(pg_catalog.=) d.refobjid
		        JOIN pg_catalog.pg_namespace tn ON tn.oid OPERATOR(pg_catalog.=) t.relnamespace
		        JOIN pg_catalog.pg_attribute a ON a.attrelid OPERATOR(pg_catalog.=) d.refobjid
		                                      AND a.attnum OPERATOR(pg_catalog.=) d.refobjsubid
		        WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		          AND d.objid OPERATOR(pg_catalog.=) c.oid
		          AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
		          AND d.deptype OPERATOR(pg_catalog.=) ANY (ARRAY['a', 'i']::pg_catalog."char"[])
		        ORDER BY 1
		        LIMIT 1),
		       pg_catalog.format_type(s.seqtypid, NULL),
		       s.seqstart, s.seqmin, s.seqmax, s.seqincrement, s.seqcache, s.seqcycle
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		LEFT JOIN pg_catalog.pg_sequence s ON s.seqrelid OPERATOR(pg_catalog.=) c.oid
		WHERE n.nspname OPERATOR(pg_catalog.=) $1
		  AND c.relname OPERATOR(pg_catalog.=) $2`
	qualified := pgx.Identifier{schema, name}.Sanitize()
	var isSequence, unlogged bool
	var ownedBy, dataType *string
	var start, minValue, maxValue, increment, cache *int64
	var cycle *bool
	err := db.QueryRow(ctx, q, schema, name).Scan(&isSequence, &unlogged, &ownedBy, &dataType, &start, &minValue, &maxValue, &increment, &cache, &cycle)
	if errors.Is(err, pgx.ErrNoRows) {
		return Sequence{}, unsupported(CauseSequenceMissing,
			"%w: sequence %s does not exist",
			ErrUnsupportedChange, qualified)
	}
	if err != nil {
		return Sequence{}, fmt.Errorf("introspect sequence %s: %w", qualified, err)
	}
	if !isSequence {
		return Sequence{}, unsupported(CauseSequenceKind,
			"%w: %s is a relation that is not a sequence, and a plan never replaces a relation",
			ErrUnsupportedChange, qualified)
	}
	// Ownership is checked first: an unlogged table's serial or identity
	// sequence is unlogged too, and making it logged would not let a
	// sequence file declare it.
	if ownedBy != nil {
		return Sequence{}, unsupported(CauseSequenceOwned,
			"%w: sequence %s belongs to column %s, so that table's file declares it, not a sequence file of its own",
			ErrUnsupportedChange, qualified, *ownedBy)
	}
	if unlogged {
		return Sequence{}, unsupported(CauseSequencePersistence,
			"%w: sequence %s is unlogged and its file declares a logged sequence; make it logged with ALTER SEQUENCE %s SET LOGGED",
			ErrUnsupportedChange, qualified, qualified)
	}
	if dataType == nil || start == nil || minValue == nil || maxValue == nil || increment == nil || cache == nil || cycle == nil {
		return Sequence{}, fmt.Errorf("introspect sequence %s: pg_sequence holds no row for it", qualified)
	}
	return Sequence{Schema: schema, Name: name, Params: statement.SequenceParams{
		DataType: *dataType, Start: *start, Min: *minValue, Max: *maxValue,
		Increment: *increment, Cache: *cache, Cycle: *cycle,
	}}, nil
}

// DiffSequence derives the statements that converge the live sequence onto
// the desired one. A live sequence that holds the declared parameters needs
// nothing, so the result is empty. One that holds others is refused with
// [CauseSequenceChanged], naming each parameter that differs: changing a
// live sequence's parameters is an ALTER SEQUENCE the owner runs directly,
// and a plan never moves the value a sequence hands out next.
func DiffSequence(live Sequence, desired statement.DesiredSequence) ([]Change, error) {
	if live.Name != desired.Name() {
		return nil, fmt.Errorf("%w: live sequence %q, desired %q", ErrDifferentTypes, live.Name, desired.Name())
	}
	differences := sequenceDifferences(live.Params, desired.Params())
	if len(differences) == 0 {
		return nil, nil
	}
	return nil, unsupported(CauseSequenceChanged,
		"%w: sequence %s differs from its file in %s; change a live sequence with ALTER SEQUENCE",
		ErrUnsupportedChange, pgx.Identifier{live.Schema, live.Name}.Sanitize(), strings.Join(differences, ", "))
}

// sequenceDifferences names each parameter live holds that desired does
// not, as "start 1 (file: 10)", in the order CREATE SEQUENCE lists them.
func sequenceDifferences(live, desired statement.SequenceParams) []string {
	var out []string
	add := func(name, liveValue, desiredValue string) {
		if liveValue != desiredValue {
			out = append(out, fmt.Sprintf("%s %s (file: %s)", name, liveValue, desiredValue))
		}
	}
	add("data type", live.DataType, desired.DataType)
	add("increment", strconv.FormatInt(live.Increment, 10), strconv.FormatInt(desired.Increment, 10))
	add("minimum", strconv.FormatInt(live.Min, 10), strconv.FormatInt(desired.Min, 10))
	add("maximum", strconv.FormatInt(live.Max, 10), strconv.FormatInt(desired.Max, 10))
	add("start", strconv.FormatInt(live.Start, 10), strconv.FormatInt(desired.Start, 10))
	add("cache", strconv.FormatInt(live.Cache, 10), strconv.FormatInt(desired.Cache, 10))
	add("cycle", strconv.FormatBool(live.Cycle), strconv.FormatBool(desired.Cycle))
	return out
}

// CreateSequence derives the statement that creates the desired sequence in
// schema when the schema lacks it: one CREATE SEQUENCE that spells out every
// parameter, schema-qualified, canonical, and kind [ChangeCreateSequence].
// Spelling out the defaults makes the plan say exactly what it creates. A new
// sequence is used by nothing yet, so creating it locks nothing a session
// already uses.
func CreateSequence(schema string, desired statement.DesiredSequence) ([]Change, error) {
	p := desired.Params()
	cycle := "NO CYCLE"
	if p.Cycle {
		cycle = "CYCLE"
	}
	sql := fmt.Sprintf("CREATE SEQUENCE %s AS %s INCREMENT BY %d MINVALUE %d MAXVALUE %d START WITH %d CACHE %d %s",
		pgx.Identifier{schema, desired.Name()}.Sanitize(), p.DataType, p.Increment, p.Min, p.Max, p.Start, p.Cache, cycle)
	canonical, err := statement.Canonical(sql)
	if err != nil {
		return nil, fmt.Errorf("canonicalize derived statement %q: %w", sql, err)
	}
	return []Change{{SQL: canonical, Kind: ChangeCreateSequence}}, nil
}
