package statement

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// PartitionStrategy is how a partitioned table divides its rows, as a
// partition bound or a partition key spells it.
type PartitionStrategy string

// The partition strategies PostgreSQL has.
const (
	PartitionByRange PartitionStrategy = "range"
	PartitionByList  PartitionStrategy = "list"
	PartitionByHash  PartitionStrategy = "hash"
)

// BoundDatumKind is what one value of a FOR VALUES clause is.
type BoundDatumKind int

// The kinds of a FOR VALUES value.
const (
	// BoundValue is a plain constant: a string, a number, or a boolean.
	BoundValue BoundDatumKind = iota + 1
	// BoundNull is NULL, which only a list bound may hold.
	BoundNull
	// BoundMinValue is a range bound's MINVALUE.
	BoundMinValue
	// BoundMaxValue is a range bound's MAXVALUE.
	BoundMaxValue
	// BoundExpression is anything else: a cast, a function call, an
	// operator, a bit string. The server evaluates it when it attaches, so
	// its value is not known from the statement alone.
	BoundExpression
)

// BoundDatum is one value of a FOR VALUES clause. Value is the constant as
// text, unquoted, and is set only for a BoundValue.
type BoundDatum struct {
	Kind  BoundDatumKind
	Value string
}

// PartitionBound is a FOR VALUES clause, or DEFAULT. Strategy names the
// clause's form; List, Lower and Upper, or Modulus and Remainder are set by
// it.
type PartitionBound struct {
	Default   bool
	Strategy  PartitionStrategy
	List      []BoundDatum
	Lower     []BoundDatum
	Upper     []BoundDatum
	Modulus   int
	Remainder int
}

// AttachPartition is a single-command ALTER TABLE ... ATTACH PARTITION: the
// partitioned table, the table it attaches, each as the grammar spelled it
// (an empty schema when unqualified), and the bound.
type AttachPartition struct {
	ParentSchema string
	Parent       string
	Schema       string
	Name         string
	Bound        PartitionBound
}

// ErrUnexpectedPartitionBound is returned when the grammar produced a
// partition bound or key of a shape this package does not know.
var ErrUnexpectedPartitionBound = errors.New("unexpected partition bound or key shape")

// ErrKeyExpressionRendering is returned when a partition key expression
// read through the deparser does not come back as the expression it was
// rendered from: such a key's text cannot be proven, so nothing is
// rendered from it.
var ErrKeyExpressionRendering = errors.New("partition key expression does not round-trip through the deparser")

// AttachedPartition returns the ATTACH PARTITION a statement is. ok is false
// for every other statement, including an ALTER TABLE with more than one
// subcommand.
func AttachedPartition(sql string) (AttachPartition, bool, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return AttachPartition{}, false, err
	}
	alter := node.GetAlterTableStmt()
	if alter == nil || len(alter.GetCmds()) != 1 {
		return AttachPartition{}, false, nil
	}
	cmd := alter.GetCmds()[0].GetAlterTableCmd()
	if cmd.GetSubtype() != pganalyze.AlterTableType_AT_AttachPartition {
		return AttachPartition{}, false, nil
	}
	part := cmd.GetDef().GetPartitionCmd()
	bound, err := partitionBound(part.GetBound())
	if err != nil {
		return AttachPartition{}, false, err
	}
	return AttachPartition{
		ParentSchema: alter.GetRelation().GetSchemaname(),
		Parent:       alter.GetRelation().GetRelname(),
		Schema:       part.GetName().GetSchemaname(),
		Name:         part.GetName().GetRelname(),
		Bound:        bound,
	}, true, nil
}

// PrintedPartitionBound parses a partition bound as pg_get_expr prints a
// partition's relpartbound, such as `FOR VALUES FROM ('2027-01-01') TO
// ('2028-01-01')` or `DEFAULT`, through the grammar, as the bound of an
// ATTACH PARTITION that is parsed and never run.
func PrintedPartitionBound(printed string) (PartitionBound, error) {
	const prefix = "ALTER TABLE pg_sprite_partition_bound ATTACH PARTITION pg_sprite_partition_bound_child "
	attach, ok, err := AttachedPartition(prefix + printed)
	if err != nil {
		return PartitionBound{}, fmt.Errorf("partition bound %q: %w", printed, err)
	}
	if !ok {
		return PartitionBound{}, fmt.Errorf("%w: partition bound %q", ErrUnexpectedPartitionBound, printed)
	}
	return attach.Bound, nil
}

func partitionBound(spec *pganalyze.PartitionBoundSpec) (PartitionBound, error) {
	if spec == nil {
		return PartitionBound{}, fmt.Errorf("%w: ATTACH PARTITION has no bound", ErrUnexpectedPartitionBound)
	}
	if spec.GetIsDefault() {
		return PartitionBound{Default: true}, nil
	}
	switch spec.GetStrategy() {
	case "r":
		return PartitionBound{
			Strategy: PartitionByRange,
			Lower:    boundDatums(spec.GetLowerdatums()),
			Upper:    boundDatums(spec.GetUpperdatums()),
		}, nil
	case "l":
		return PartitionBound{Strategy: PartitionByList, List: boundDatums(spec.GetListdatums())}, nil
	case "h":
		return PartitionBound{
			Strategy:  PartitionByHash,
			Modulus:   int(spec.GetModulus()),
			Remainder: int(spec.GetRemainder()),
		}, nil
	default:
		return PartitionBound{}, fmt.Errorf("%w: partition bound strategy %q", ErrUnexpectedPartitionBound, spec.GetStrategy())
	}
}

func boundDatums(nodes []*pganalyze.Node) []BoundDatum {
	datums := make([]BoundDatum, 0, len(nodes))
	for _, n := range nodes {
		datums = append(datums, boundDatum(n))
	}
	return datums
}

// boundDatum reads one FOR VALUES value. The grammar spells MINVALUE and
// MAXVALUE as a one-field column reference, which the server recognizes by
// its folded name, so a quoted "minvalue" is MINVALUE too.
func boundDatum(n *pganalyze.Node) BoundDatum {
	if ref := n.GetColumnRef(); ref != nil {
		fields := ref.GetFields()
		if len(fields) == 1 {
			switch fields[0].GetString_().GetSval() {
			case "minvalue":
				return BoundDatum{Kind: BoundMinValue}
			case "maxvalue":
				return BoundDatum{Kind: BoundMaxValue}
			}
		}
		return BoundDatum{Kind: BoundExpression}
	}
	c := n.GetAConst()
	if c == nil {
		return BoundDatum{Kind: BoundExpression}
	}
	if c.GetIsnull() {
		return BoundDatum{Kind: BoundNull}
	}
	switch v := c.GetVal().(type) {
	case *pganalyze.A_Const_Sval:
		return BoundDatum{Kind: BoundValue, Value: v.Sval.GetSval()}
	case *pganalyze.A_Const_Ival:
		return BoundDatum{Kind: BoundValue, Value: strconv.FormatInt(int64(v.Ival.GetIval()), 10)}
	case *pganalyze.A_Const_Fval:
		return BoundDatum{Kind: BoundValue, Value: v.Fval.GetFval()}
	case *pganalyze.A_Const_Boolval:
		return BoundDatum{Kind: BoundValue, Value: strconv.FormatBool(v.Boolval.GetBoolval())}
	default:
		return BoundDatum{Kind: BoundExpression}
	}
}

// PartitionKeyElem is one column of a partition key as pg_get_partkeydef
// prints it: a column, by name, or an expression, as the server printed it,
// or for one with a COLLATE or operator class as the deparser renders its
// parse tree. Collated and OpClass report an explicit COLLATE or
// operator class, which the server prints only when they differ from the
// key's defaults; neither is part of Expression. The executor reads
// Collated, to compare the key under its collation, and not OpClass: the
// operator class decides the operators the key compares with, which the
// executor reads from the catalog.
//
// Expression comes in two shapes: a plain expression is the printed
// span, with the parentheses the server printed around it, such as
// `((a + b))`, and one with a COLLATE or operator class is the deparser's
// rendering, with none, such as `a + b`. Parenthesize it before using it in
// SQL: `a || b COLLATE "C"` binds the collation to b alone.
type PartitionKeyElem struct {
	Column     string
	Expression string
	Collated   bool
	OpClass    bool
}

// PartitionKey parses a partition key as pg_get_partkeydef prints it, such
// as `RANGE (created_at)` or `LIST (lower(name) COLLATE "C")`, through the
// grammar. A plain expression's text is the span of the printed key the
// parser locates for it, parsed again on its own to prove it is one whole
// expression, so any expression the server prints is read as it printed
// it. An expression with a COLLATE or operator class has the clause inside
// that span, so its text is instead its parse tree's node rendered through
// the deparser and proven by rendering it again (renderExpression): the
// grammar, not the printed text, separates it from the clause.
func PartitionKey(keydef string) (PartitionStrategy, []PartitionKeyElem, error) {
	const prefix = "CREATE TABLE pg_sprite_partition_key () PARTITION BY "
	sql := prefix + keydef
	node, err := parseSingle(sql)
	if err != nil {
		return "", nil, fmt.Errorf("partition key %q: %w", keydef, err)
	}
	spec := node.GetCreateStmt().GetPartspec()
	if spec == nil {
		return "", nil, fmt.Errorf("%w: partition key %q", ErrUnexpectedPartitionBound, keydef)
	}
	var strategy PartitionStrategy
	switch spec.GetStrategy() {
	case pganalyze.PartitionStrategy_PARTITION_STRATEGY_RANGE:
		strategy = PartitionByRange
	case pganalyze.PartitionStrategy_PARTITION_STRATEGY_LIST:
		strategy = PartitionByList
	case pganalyze.PartitionStrategy_PARTITION_STRATEGY_HASH:
		strategy = PartitionByHash
	default:
		return "", nil, fmt.Errorf("%w: partition key %q has strategy %s", ErrUnexpectedPartitionBound, keydef, spec.GetStrategy())
	}
	params := spec.GetPartParams()
	// The key list ends at the closing parenthesis, the statement's last
	// character.
	end := strings.LastIndexByte(sql, ')')
	elems := make([]PartitionKeyElem, 0, len(params))
	for i, p := range params {
		pe := p.GetPartitionElem()
		if pe == nil {
			return "", nil, fmt.Errorf("%w: partition key %q", ErrUnexpectedPartitionBound, keydef)
		}
		elem := PartitionKeyElem{Column: pe.GetName(), Collated: len(pe.GetCollation()) > 0, OpClass: len(pe.GetOpclass()) > 0}
		expr := pe.GetExpr()
		switch {
		case expr == nil:
			// A column key: Column names it.
		case elem.Collated || elem.OpClass:
			text, err := renderExpression(expr, ErrKeyExpressionRendering)
			if err != nil {
				return "", nil, fmt.Errorf("partition key %q: render a key expression: %w", keydef, err)
			}
			elem.Expression = text
		default:
			stop := end
			if i+1 < len(params) {
				stop = int(params[i+1].GetPartitionElem().GetLocation())
			}
			text, err := keyExpressionText(sql, int(pe.GetLocation()), stop)
			if err != nil {
				return "", nil, fmt.Errorf("partition key %q: %w", keydef, err)
			}
			elem.Expression = text
		}
		elems = append(elems, elem)
	}
	return strategy, elems, nil
}

// DeparsedKeyExpression renders one key expression, as
// PartitionKeyElem.Expression reads it, through the deparser, the way
// PartitionKey renders an expression with a COLLATE or operator class: for
// `((a + b))`, `a + b`. A release that rendered every key expression this
// way named its proofs from this text, so a caller looking for what such a
// release left renders the key with it. An expression the deparser cannot
// render and read back is ErrKeyExpressionRendering.
func DeparsedKeyExpression(expr string) (string, error) {
	node, err := parseSingle(selectPrefix + expr)
	if err != nil {
		return "", fmt.Errorf("key expression %q: %w", expr, err)
	}
	targets := node.GetSelectStmt().GetTargetList()
	if len(targets) != 1 {
		return "", fmt.Errorf("%w: key expression %q is not one expression", ErrUnexpectedPartitionBound, expr)
	}
	text, err := renderExpression(targets[0].GetResTarget().GetVal(), ErrKeyExpressionRendering)
	if err != nil {
		return "", fmt.Errorf("key expression %q: %w", expr, err)
	}
	return text, nil
}

// keyExpressionText cuts one plain key expression from the printed key,
// between its own location and the next element's (or the closing
// parenthesis). With no COLLATE or operator class, the span holds the
// expression and the list's separating comma alone.
func keyExpressionText(sql string, start, stop int) (string, error) {
	if start < 0 || stop > len(sql) || start >= stop {
		return "", fmt.Errorf("%w: key expression at %d..%d", ErrUnexpectedPartitionBound, start, stop)
	}
	text := strings.TrimSpace(sql[start:stop])
	text = strings.TrimSpace(strings.TrimSuffix(text, ","))
	tree, err := pgquery.Parse("SELECT " + text)
	if err != nil {
		return "", fmt.Errorf("%w: key expression %q does not parse alone: %w", ErrUnexpectedPartitionBound, text, err)
	}
	stmts := tree.GetStmts()
	if len(stmts) != 1 || len(stmts[0].GetStmt().GetSelectStmt().GetTargetList()) != 1 {
		return "", fmt.Errorf("%w: key expression %q is not one expression", ErrUnexpectedPartitionBound, text)
	}
	return text, nil
}
