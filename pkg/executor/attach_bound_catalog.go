package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/statement"
)

// The catalog reads the bound proofs are rendered from: the parent's
// partition key and the statement's bound values resolved against it. Every
// read runs under catalogReadPath, so format_type and pg_get_partkeydef name
// the schema of every type and function outside pg_catalog, and every
// relation and operator here is pg_catalog-qualified (CO-9).

// readAttachKey reads the partition key of the partitioned table with the
// given OID: its strategy, and for each key column the key as SQL, its type,
// its operator class's comparison operators, and the collation it compares
// under when the key names one. A key column with a nondeterministic
// collation, or a composite type or a domain over one, and a key
// expression with an explicit COLLATE or operator class, or whose operator
// class takes a pseudo-type, are refused. A parent that is itself a
// partition carries its own partition constraint, which the table's proof
// must imply too (readParentConstraint).
func readAttachKey(ctx context.Context, q querier, parentOID uint32) (attachKey, error) {
	var partstrat, keydef, parentLiteral, parentBound string
	var grandparentOID uint32
	err := q.QueryRow(ctx, attachKeyParentSQL, parentOID).Scan(&partstrat, &keydef, &parentLiteral, &grandparentOID, &parentBound)
	if errors.Is(err, pgx.ErrNoRows) {
		return attachKey{}, fmt.Errorf("%w: table %d is not a partitioned table", ErrNotPartitionedTable, parentOID)
	}
	if err != nil {
		return attachKey{}, fmt.Errorf("read the partition key of table %d: %w", parentOID, err)
	}
	strategy, elems, err := statement.PartitionKey(keydef)
	if err != nil {
		return attachKey{}, err
	}
	if want := catalogStrategy(partstrat); strategy != want {
		return attachKey{}, fmt.Errorf("%w: the partition key %q of table %d parsed as %s, and the catalog records %s",
			ErrInvariantViolation, keydef, parentOID, strategy, want)
	}
	columns, err := readAttachKeyColumns(ctx, q, parentOID, strategy, elems)
	if err != nil {
		return attachKey{}, err
	}
	parentConstraint, err := readParentConstraint(ctx, q, parentOID, grandparentOID, parentBound)
	if err != nil {
		return attachKey{}, err
	}
	return attachKey{strategy: strategy, parentLiteral: parentLiteral, parentConstraint: parentConstraint, columns: columns}, nil
}

// readParentConstraint renders the partition constraint of a parent that is
// itself a partition of grandparentOID under the printed bound: the bound
// proof of that bound under the grandparent's key, or the DEFAULT proof
// rendered from the grandparent's partitions, which carries the
// grandparent's own constraint in turn, up to the root. It is rendered as
// the bound proof is, not taken from pg_get_partition_constraintdef, whose
// text drops an ancestor key's collation and domain: a CHECK copied from it
// compares under the wrong collation and does not imply the server's
// constraint. An ancestor key the attach cannot prove is refused as the
// parent's own would be. A parent that is no partition has none, and
// returns "".
func readParentConstraint(ctx context.Context, q querier, parentOID, grandparentOID uint32, printedBound string) (string, error) {
	if grandparentOID == 0 {
		return "", nil
	}
	key, err := readAttachKey(ctx, q, grandparentOID)
	if err != nil {
		return "", fmt.Errorf("the partition key of table %d, an ancestor of table %d: %w", grandparentOID, parentOID, err)
	}
	parsed, err := statement.PrintedPartitionBound(printedBound)
	if err != nil {
		return "", err
	}
	bound, err := resolveAttachBound(ctx, q, key, parsed)
	if err != nil {
		return "", fmt.Errorf("the bound of table %d under table %d: %w", parentOID, grandparentOID, err)
	}
	check, _, _, err := attachBoundProofs(ctx, q, key, grandparentOID, bound)
	if err != nil {
		return "", fmt.Errorf("the bound of table %d under table %d: %w", parentOID, grandparentOID, err)
	}
	if check == noOtherPartitionsCheck {
		return "", nil
	}
	return check, nil
}

const attachKeyParentSQL = `SELECT pt.partstrat::pg_catalog.text,
		       pg_catalog.pg_get_partkeydef(pt.partrelid),
		       pg_catalog.quote_literal(pg_catalog.format('%I.%I', n.nspname, c.relname)),
		       COALESCE(i.inhparent, 0::pg_catalog.oid),
		       COALESCE(pg_catalog.pg_get_expr(c.relpartbound, c.oid), '')
		  FROM pg_catalog.pg_partitioned_table pt
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) pt.partrelid
		  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		  LEFT JOIN pg_catalog.pg_inherits i ON i.inhrelid OPERATOR(pg_catalog.=) c.oid AND c.relispartition
		 WHERE pt.partrelid OPERATOR(pg_catalog.=) $1`

func catalogStrategy(partstrat string) statement.PartitionStrategy {
	switch partstrat {
	case "r":
		return statement.PartitionByRange
	case "l":
		return statement.PartitionByList
	case "h":
		return statement.PartitionByHash
	default:
		return statement.PartitionStrategy(partstrat)
	}
}

// attachKeyColumnsSQL lists the key columns in key order: the column's name
// (empty for an expression), the type its bound values take, by OID and as
// format_type prints it (the column's type and typmod, or the operator
// class's input type for an expression), whether that type is a domain, a
// pseudo-type, composite, or collatable, whether the key's collation is
// nondeterministic, whether the key may be relabeled to its operator
// class's input type (always for an expression, which has no attribute
// type), the operator class's family and input type, the schema and name of
// the key's collation, and the input type as format_type prints it with no
// length modifier.
const attachKeyColumnsSQL = `SELECT k.attnum::pg_catalog.int4,
		       COALESCE(a.attname::pg_catalog.text, ''),
		       t.oid,
		       pg_catalog.format_type(t.oid, a.atttypmod),
		       t.typtype OPERATOR(pg_catalog.=) 'd',
		       t.typtype OPERATOR(pg_catalog.=) 'p',
		       t.typtype OPERATOR(pg_catalog.=) 'c',
		       t.typcollation OPERATOR(pg_catalog.<>) 0,
		       COALESCE(NOT coll.collisdeterministic, false),
		       a.atttypid IS DISTINCT FROM opc.opcintype,
		       opc.opcfamily,
		       opc.opcintype,
		       COALESCE(cn.nspname::pg_catalog.text, ''),
		       COALESCE(coll.collname::pg_catalog.text, ''),
		       pg_catalog.format_type(opc.opcintype, -1)
		  FROM pg_catalog.pg_partitioned_table pt
		 CROSS JOIN LATERAL ROWS FROM (
		         pg_catalog.unnest(pt.partattrs::pg_catalog.int2[]),
		         pg_catalog.unnest(pt.partclass::pg_catalog.oid[]),
		         pg_catalog.unnest(pt.partcollation::pg_catalog.oid[])) WITH ORDINALITY AS k(attnum, opclass, collid, n)
		  JOIN pg_catalog.pg_opclass opc ON opc.oid OPERATOR(pg_catalog.=) k.opclass
		  LEFT JOIN pg_catalog.pg_collation coll ON coll.oid OPERATOR(pg_catalog.=) k.collid
		  LEFT JOIN pg_catalog.pg_namespace cn ON cn.oid OPERATOR(pg_catalog.=) coll.collnamespace
		  LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid OPERATOR(pg_catalog.=) pt.partrelid
		        AND a.attnum OPERATOR(pg_catalog.=) k.attnum
		  JOIN pg_catalog.pg_type t ON t.oid OPERATOR(pg_catalog.=) COALESCE(a.atttypid, opc.opcintype)
		 WHERE pt.partrelid OPERATOR(pg_catalog.=) $1
		 ORDER BY k.n`

type attachKeyColumnRow struct {
	attnum  int32
	name    string
	typeOID uint32
	typeSQL string
	domain  bool
	// baseTypeSQL is the domain's base type, as format_type printed it, and
	// typeSQL for a type that is not a domain.
	baseTypeSQL      string
	pseudo           bool
	composite        bool
	collatable       bool
	nondeterministic bool
	relabeled        bool
	opfamily         uint32
	opcintype        uint32
	// collationSchema and collation name the key's collation, both empty
	// for a key of a type with none.
	collationSchema string
	collation       string
	// opcintypeSQL is the operator class's input type, as format_type
	// prints it with no length modifier.
	opcintypeSQL string
}

func readAttachKeyColumns(ctx context.Context, q querier, parentOID uint32, strategy statement.PartitionStrategy, elems []statement.PartitionKeyElem) ([]attachKeyColumn, error) {
	rows, err := q.Query(ctx, attachKeyColumnsSQL, parentOID)
	if err != nil {
		return nil, fmt.Errorf("read the partition key columns of table %d: %w", parentOID, err)
	}
	collected, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (attachKeyColumnRow, error) {
		var c attachKeyColumnRow
		err := r.Scan(&c.attnum, &c.name, &c.typeOID, &c.typeSQL, &c.domain, &c.pseudo, &c.composite, &c.collatable, &c.nondeterministic, &c.relabeled, &c.opfamily, &c.opcintype, &c.collationSchema, &c.collation, &c.opcintypeSQL)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the partition key columns of table %d: %w", parentOID, err)
	}
	if len(collected) != len(elems) {
		return nil, fmt.Errorf("%w: table %d has %d partition key columns in the catalog and %d in its printed key",
			ErrInvariantViolation, parentOID, len(collected), len(elems))
	}
	columns := make([]attachKeyColumn, 0, len(collected))
	for i, row := range collected {
		row.baseTypeSQL = row.typeSQL
		if row.domain {
			base, err := readKeyDomainBase(ctx, q, row.typeOID)
			if err != nil {
				return nil, fmt.Errorf("partition key column %d of table %d: %w", i+1, parentOID, err)
			}
			row.baseTypeSQL = base.typeSQL
			row.composite = base.composite
		}
		col, err := attachKeyColumnFrom(row, elems[i])
		if err != nil {
			return nil, fmt.Errorf("partition key column %d of table %d: %w", i+1, parentOID, err)
		}
		if strategy != statement.PartitionByHash {
			if err := readKeyOperators(ctx, q, row, &col); err != nil {
				return nil, fmt.Errorf("partition key column %d of table %d: %w", i+1, parentOID, err)
			}
		}
		columns = append(columns, col)
	}
	return columns, nil
}

// attachKeyColumnFrom pairs a catalog key column with its printed element.
func attachKeyColumnFrom(row attachKeyColumnRow, elem statement.PartitionKeyElem) (attachKeyColumn, error) {
	// The printed key carries an expression's text only when it names no
	// COLLATE or operator class, so the proof has no expression to compare.
	if row.attnum == 0 && (elem.Collated || elem.OpClass) {
		return attachKeyColumn{}, fmt.Errorf("%w: the key expression has an explicit COLLATE or a non-default operator class; "+
			"a plain column key with the same clause is proven, and --force runs the blocking ATTACH instead",
			errAttachBoundUnprovable)
	}
	// The server decides the range's equal prefix under the key's
	// collation, which may call values equal that this derivation's
	// comparison does not.
	if row.nondeterministic {
		return attachKeyColumn{}, fmt.Errorf("%w: the key has a nondeterministic collation", errAttachBoundUnprovable)
	}
	// The parser reads IS NULL on a composite value as a test of every
	// field, and the server's partition constraint tests the value itself.
	// A domain over a composite type is a row value too.
	if row.composite {
		return attachKeyColumn{}, fmt.Errorf("%w: the key has a composite type, or a domain over one", errAttachBoundUnprovable)
	}
	col := attachKeyColumn{typeSQL: row.baseTypeSQL, keyTypeSQL: row.typeSQL, collatable: row.collatable, relabeled: row.relabeled}
	if row.collation != "" {
		col.orderCollate = " COLLATE " + pgx.Identifier{row.collationSchema, row.collation}.Sanitize()
	}
	switch {
	case row.attnum > 0 && elem.Column == row.name:
		col.expr = pgx.Identifier{row.name}.Sanitize()
		compared, err := keyCompared(row, elem, col.expr)
		if err != nil {
			return attachKeyColumn{}, err
		}
		col.compared = compared
	case row.attnum == 0 && elem.Expression != "":
		if row.pseudo {
			return attachKeyColumn{}, fmt.Errorf("%w: the key expression %s has an operator class over a pseudo-type, so its values' type is not known",
				errAttachBoundUnprovable, elem.Expression)
		}
		col.expr = "(" + elem.Expression + ")"
		col.compared = col.expr
	default:
		return attachKeyColumn{}, fmt.Errorf("%w: the catalog records attnum %d (%q) and the printed key %+v",
			ErrInvariantViolation, row.attnum, row.name, elem)
	}
	return col, nil
}

// keyCompared is the key column expr as the comparisons write it. The
// server prints COLLATE only when the key's collation is not the column's,
// and then relabels the column to its operator class's input type, with no
// length modifier, under the key's collation; the comparisons write that
// relabel as a cast under the COLLATE. A column the printed key names no
// collation for compares as itself.
func keyCompared(row attachKeyColumnRow, elem statement.PartitionKeyElem, expr string) (string, error) {
	if !elem.Collated {
		return expr, nil
	}
	if row.collation == "" {
		return "", fmt.Errorf("%w: the printed key names a COLLATE and the catalog records no collation for column %q",
			ErrInvariantViolation, row.name)
	}
	return "CAST(" + expr + " AS " + row.opcintypeSQL + ") COLLATE " + pgx.Identifier{row.collationSchema, row.collation}.Sanitize(), nil
}

// keyOperatorsSQL lists the btree comparison operators of an operator
// family for one input type, by strategy number (1 <, 2 <=, 3 =, 4 >=, 5 >).
// These are the operators the server's partition constraint uses.
const keyOperatorsSQL = `SELECT ao.amopstrategy::pg_catalog.int4, n.nspname::pg_catalog.text, o.oprname::pg_catalog.text
		  FROM pg_catalog.pg_amop ao
		  JOIN pg_catalog.pg_operator o ON o.oid OPERATOR(pg_catalog.=) ao.amopopr
		  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) o.oprnamespace
		 WHERE ao.amopfamily OPERATOR(pg_catalog.=) $1
		   AND ao.amoplefttype OPERATOR(pg_catalog.=) $2
		   AND ao.amoprighttype OPERATOR(pg_catalog.=) $2
		   AND ao.amoppurpose OPERATOR(pg_catalog.=) 's'`

func readKeyOperators(ctx context.Context, q querier, row attachKeyColumnRow, col *attachKeyColumn) error {
	rows, err := q.Query(ctx, keyOperatorsSQL, row.opfamily, row.opcintype)
	if err != nil {
		return fmt.Errorf("read the key's comparison operators: %w", err)
	}
	type op struct {
		strategy     int32
		schema, name string
	}
	ops, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (op, error) {
		var o op
		err := r.Scan(&o.strategy, &o.schema, &o.name)
		return o, err
	})
	if err != nil {
		return fmt.Errorf("read the key's comparison operators: %w", err)
	}
	slots := map[int32]*string{1: &col.lt, 2: &col.le, 3: &col.eq, 4: &col.ge, 5: &col.gt}
	for _, o := range ops {
		slot, ok := slots[o.strategy]
		if !ok {
			continue
		}
		rendered, err := operatorSQL(o.schema, o.name)
		if err != nil {
			return err
		}
		*slot = rendered
	}
	for strategy, slot := range slots {
		if *slot == "" {
			return fmt.Errorf("%w: the key's operator family %d has no strategy %d operator for its type", errAttachBoundUnprovable, row.opfamily, strategy)
		}
	}
	return nil
}

// operatorSQL spells an operator schema-qualified: OPERATOR(schema.op). An
// operator's name is a run of operator characters, not an identifier, so it
// cannot be quoted; one with any other character is refused.
func operatorSQL(schema, name string) (string, error) {
	const operatorChars = "+-*/<>=~!@#%^&|`?"
	if name == "" || strings.Trim(name, operatorChars) != "" {
		return "", fmt.Errorf("%w: operator name %q has a character outside the operator set", ErrInvariantViolation, name)
	}
	return "OPERATOR(" + pgx.Identifier{schema}.Sanitize() + "." + name + ")", nil
}

// resolveAttachBound resolves the statement's bound against the key: every
// constant becomes a literal the server quoted, cast to its key column's
// type, and for a range bound the equal prefix is decided by the key's own
// equality operator. A value the key's type does not accept fails here, as
// the attach would. A DEFAULT bound resolves to itself.
func resolveAttachBound(ctx context.Context, q querier, key attachKey, b statement.PartitionBound) (attachBound, error) {
	if b.Default {
		return attachBound{isDefault: true}, nil
	}
	if b.Strategy != key.strategy {
		return attachBound{}, fmt.Errorf("%w: the bound is a %s bound and the table is partitioned by %s",
			errAttachBoundUnprovable, b.Strategy, key.strategy)
	}
	out := attachBound{strategy: b.Strategy, modulus: b.Modulus, remainder: b.Remainder}
	var err error
	switch b.Strategy {
	case statement.PartitionByRange:
		if !rangeBoundFitsKey(b, len(key.columns)) {
			return attachBound{}, fmt.Errorf("%w: the range bound has %d and %d values for a %d-column key",
				errAttachBoundUnprovable, len(b.Lower), len(b.Upper), len(key.columns))
		}
		if out.lower, err = resolveValues(ctx, q, key.columns, b.Lower); err != nil {
			return attachBound{}, err
		}
		if out.upper, err = resolveValues(ctx, q, key.columns, b.Upper); err != nil {
			return attachBound{}, err
		}
		if out.equalPrefix, err = equalRangePrefix(ctx, q, key.columns, out.lower, out.upper); err != nil {
			return attachBound{}, err
		}
		if err := checkRangeOrder(ctx, q, key.columns, out.lower, out.upper, out.equalPrefix); err != nil {
			return attachBound{}, err
		}
	case statement.PartitionByList:
		columns := make([]attachKeyColumn, len(b.List))
		for i := range columns {
			columns[i] = key.columns[0]
		}
		if out.list, err = resolveValues(ctx, q, columns, b.List); err != nil {
			return attachBound{}, err
		}
	case statement.PartitionByHash:
		// A hash bound's modulus and remainder are integers the grammar
		// read; there is no value to resolve.
	default:
		return attachBound{}, fmt.Errorf("%w: unknown partition strategy %q", ErrInvariantViolation, b.Strategy)
	}
	return out, nil
}

// rangeBoundFitsKey reports whether both sides of a range bound have one
// value per key column.
func rangeBoundFitsKey(b statement.PartitionBound, columns int) bool {
	return len(b.Lower) == columns && len(b.Upper) == columns
}

const quoteLiteralsSQL = `SELECT pg_catalog.quote_literal(v)
		  FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[])) WITH ORDINALITY AS t(v, n)
		 ORDER BY n`

// resolveValues renders each constant as CAST(<quoted> AS <type>) for the
// key column at the same position, with the server quoting the text, and
// has the server cast it to the key's own type, a domain included.
func resolveValues(ctx context.Context, q querier, columns []attachKeyColumn, datums []statement.BoundDatum) ([]boundValue, error) {
	var texts []string
	for _, d := range datums {
		if d.Kind == statement.BoundValue {
			texts = append(texts, d.Value)
		}
	}
	quoted := make([]string, 0, len(texts))
	if len(texts) > 0 {
		rows, err := q.Query(ctx, quoteLiteralsSQL, texts)
		if err != nil {
			return nil, fmt.Errorf("quote the bound's values: %w", err)
		}
		if quoted, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, fmt.Errorf("quote the bound's values: %w", err)
		}
		if len(quoted) != len(texts) {
			return nil, fmt.Errorf("%w: quoted %d of the bound's %d values", ErrInvariantViolation, len(quoted), len(texts))
		}
	}
	values := make([]boundValue, len(datums))
	keyLiterals := make([]string, 0, len(texts))
	next := 0
	for i, d := range datums {
		values[i] = boundValue{kind: d.Kind}
		if d.Kind == statement.BoundValue {
			values[i].literal = "CAST(" + quoted[next] + " AS " + columns[i].typeSQL + ")"
			keyLiterals = append(keyLiterals, "CAST("+quoted[next]+" AS "+columns[i].keyTypeSQL+")")
			next++
		}
	}
	if err := castBoundValues(ctx, q, keyLiterals); err != nil {
		return nil, err
	}
	return values, nil
}

// castBoundValues has the server cast each of the bound's values to its key
// column's own type, so a value the type rejects, such as an impossible
// date, or a value a domain's CHECK rejects, is refused here for every
// strategy rather than later in a proof's ADD CONSTRAINT or the ATTACH. The
// statement carries that value, so no rerun clears it. The casts are the
// query's own output columns: a domain's constraints are checked only when
// its coercion is evaluated, and the server skips evaluating a subquery's
// column nothing reads.
func castBoundValues(ctx context.Context, q querier, literals []string) error {
	if len(literals) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, "SELECT "+strings.Join(literals, ", "))
	if err == nil {
		rows.Close()
		err = rows.Err()
	}
	pgErr, isPgErr := errors.AsType[*pgconn.PgError](err)
	if isPgErr && pgErr.Code[:2] == sqlstateClassDataException {
		return fmt.Errorf("%w: a value of the bound does not fit the key's type: %w", errAttachBoundUnprovable, err)
	}
	if isPgErr && pgErr.Code[:2] == sqlstateClassIntegrityConstraint {
		return fmt.Errorf("%w: a value of the bound breaks a constraint of the key's domain: %w", errAttachBoundUnprovable, err)
	}
	if err != nil {
		return fmt.Errorf("cast the bound's values to the key's types: %w", err)
	}
	return nil
}

// equalRangePrefix counts the leading key columns whose lower and upper
// values are both constants and equal under the column's equality operator,
// as get_qual_for_range decides it.
func equalRangePrefix(ctx context.Context, q querier, columns []attachKeyColumn, lower, upper []boundValue) (int, error) {
	for i, c := range columns {
		if lower[i].kind != statement.BoundValue || upper[i].kind != statement.BoundValue {
			return i, nil
		}
		var equal bool
		if err := q.QueryRow(ctx, "SELECT "+lower[i].literal+" "+c.eq+" "+upper[i].literal).Scan(&equal); err != nil {
			return 0, fmt.Errorf("compare the range bound's values on key column %d: %w", i+1, err)
		}
		if !equal {
			return i, nil
		}
	}
	return len(columns), nil
}

// deriveAttachBoundCheck reads the parent's partition key and renders the
// bound's proofs (attachBoundProofs) in one catalog read.
func deriveAttachBoundCheck(ctx context.Context, tx briefTx, parentOID uint32, bound statement.PartitionBound) (check, defaultExclusion string, err error) {
	err = tx.read(ctx, "derive the bound proofs of the attach", func(ctx context.Context, q querier) error {
		key, err := readAttachKey(ctx, q, parentOID)
		if err != nil {
			return err
		}
		resolved, err := resolveAttachBound(ctx, q, key, bound)
		if err != nil {
			return err
		}
		check, defaultExclusion, _, err = attachBoundProofs(ctx, q, key, parentOID, resolved)
		return err
	})
	return check, defaultExclusion, err
}

// attachBoundProofs renders the proofs of a resolved bound: for a FOR
// VALUES bound the two CHECKs it derives (attachBoundCheck); for a DEFAULT
// bound the table's CHECK rendered from the parent's other partitions, with
// no exclusion, and the partitions it was rendered from.
func attachBoundProofs(ctx context.Context, q querier, key attachKey, parentOID uint32, b attachBound) (check, defaultExclusion string, parts attachPartitions, err error) {
	if b.isDefault {
		check, parts, err = deriveDefaultBoundCheck(ctx, q, key, parentOID)
		return check, "", parts, err
	}
	check, defaultExclusion, err = attachBoundCheck(key, b)
	return check, defaultExclusion, nil, err
}
