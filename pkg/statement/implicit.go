// This file predicts the relation names PostgreSQL invents for a CREATE
// TABLE's index-backed constraints and column-owned sequences. The create
// path's admission gate claims every relation name a desired set will
// occupy, and an implicit constraint index occupies one just as an
// explicit CREATE INDEX does —
// a set whose explicit index name collides with a constraint's index
// would otherwise pass admission and fail mid-run after the table
// committed. The prediction mirrors the names the server chooses for the
// statement in a schema that holds none of them (makeObjectName and
// ChooseRelationName in the PostgreSQL sources): a generated index name
// the statement itself already occupies moves on to a numbered label, as
// the server's does, while a name the schema already holds before the
// statement runs is not seen, so a predicted name is where the server
// *starts* in a live schema, not a guarantee of the final catalog name.

package statement

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// ErrNotCreateTable is returned when the statement handed to
// ImplicitRelationNames is not a single CREATE TABLE.
var ErrNotCreateTable = errors.New("statement is not a CREATE TABLE")

// nameDataLen is PostgreSQL's NAMEDATALEN - 1: the byte budget an
// identifier is truncated to.
const nameDataLen = 63

// ImplicitRelationNames returns the relation names PostgreSQL will use for
// one CREATE TABLE statement run into a schema that holds none of them, in
// the table's own schema: indexes for PRIMARY KEY, UNIQUE, and EXCLUDE
// constraints, and sequences for serial and identity columns.
//
// A sequence takes `<table>_<column>_seq`, truncated to the identifier byte
// budget the way the server truncates, or the name an identity column's
// SEQUENCE NAME option states; a SEQUENCE NAME qualified into another
// schema is born outside the table's schema and is not one of its names.
// The server picks every sequence name before it creates any of them, so
// two sequences whose names coincide both appear: the server fails on the
// second.
//
// A named constraint's index takes the constraint name verbatim; an
// unnamed one takes the server's generated name (`<table>_pkey`,
// `<table>_<cols>_key`, `<table>_<cols>_excl`, under the same truncation),
// where `<cols>` covers every index column — the INCLUDE columns too — with
// a repeated column or expression name numbered the way the server numbers
// it. The server creates the indexes after the table and its sequences,
// the PRIMARY KEY first and the rest in the order the statement writes
// them, inline or table-level, and gives an unnamed one, whose generated
// name the table, a sequence, a named CHECK constraint, or an earlier index
// of the statement already holds, the label numbered from 1 (`key1`,
// `key2`), truncating the rest again so the name fits. A named index whose
// name an earlier index or a sequence already holds makes the server fail,
// so both appear and a claim map sees the conflict. Sequence names are
// returned first, then index names in the order the server creates them,
// which is not the order the statement writes them.
//
// Constraints with the same definition are one index to the server, which
// keeps the first it would create and drops the rest; the kept one takes
// the name a dropped one states when it states none itself. Such a pair
// claims the one name the server gives it.
func ImplicitRelationNames(sql string) ([]string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("parse statement: %w", err)
	}
	if n := len(tree.GetStmts()); n != 1 {
		return nil, fmt.Errorf("%w: got %d", ErrNotOneStatement, n)
	}
	create := tree.GetStmts()[0].GetStmt().GetCreateStmt()
	if create == nil {
		return nil, ErrNotCreateTable
	}
	schema := create.GetRelation().GetSchemaname()
	table := create.GetRelation().GetRelname()
	var names []string
	var indexes []indexNameChoice
	taken := map[string]bool{table: true}
	for _, elt := range create.GetTableElts() {
		if con := elt.GetConstraint(); con != nil {
			takeCheckName(taken, con)
			if choice, ok := constraintIndexChoice(con); ok {
				indexes = append(indexes, choice)
			}
			continue
		}
		col := elt.GetColumnDef()
		if col == nil {
			continue
		}
		if name, ok := columnSequenceName(schema, table, col); ok {
			names = append(names, name)
			taken[name] = true
		}
		for i, c := range col.GetConstraints() {
			con := c.GetConstraint()
			if con == nil {
				continue
			}
			takeCheckName(taken, con)
			if choice, ok := inlineConstraintIndexChoice(col.GetColname(), con, inlineDeferral(col.GetConstraints(), i)); ok {
				indexes = append(indexes, choice)
			}
		}
	}
	for _, choice := range collapseRedundant(primaryKeyFirst(indexes)) {
		name := choice.chooseName(table, taken)
		taken[name] = true
		names = append(names, name)
	}
	return names, nil
}

// indexNameChoice is how the server names one constraint's index: the name
// the statement states, or one generated from the table name, an addition
// naming the index columns (empty for a PRIMARY KEY), and a label. Its
// definition is what the server compares to collapse redundant constraints.
type indexNameChoice struct {
	stated     string
	addition   string
	label      string
	primary    bool
	definition *pganalyze.Constraint
}

// firstChoice returns the stated name, or the generated name the server
// tries first.
func (c indexNameChoice) firstChoice(table string) string {
	if c.stated != "" {
		return c.stated
	}
	return makeObjectName(table, c.addition, c.label)
}

// chooseName mirrors the server's ChooseRelationName for a constraint's
// index: the stated name as it is, which the server refuses when taken;
// otherwise the first generated name taken does not hold, appending 1, 2,
// ... to the label as the server does.
func (c indexNameChoice) chooseName(table string, taken map[string]bool) string {
	name := c.firstChoice(table)
	if c.stated != "" {
		return name
	}
	for pass := 1; taken[name]; pass++ {
		name = makeObjectName(table, c.addition, c.label+strconv.Itoa(pass))
	}
	return name
}

// primaryKeyFirst returns the indexes in the order the server creates them:
// the PRIMARY KEY first, every other index in the order the statement
// writes it.
func primaryKeyFirst(indexes []indexNameChoice) []indexNameChoice {
	ordered := make([]indexNameChoice, 0, len(indexes))
	for _, choice := range indexes {
		if choice.primary {
			ordered = append(ordered, choice)
		}
	}
	for _, choice := range indexes {
		if !choice.primary {
			ordered = append(ordered, choice)
		}
	}
	return ordered
}

// takeCheckName records a named CHECK constraint's name in taken: the
// server creates CHECK constraints with the table, before any index, and a
// generated index name that equals a constraint name moves on to the next
// numbered label.
func takeCheckName(taken map[string]bool, con *pganalyze.Constraint) {
	if con.GetContype() == pganalyze.ConstrType_CONSTR_CHECK && con.GetConname() != "" {
		taken[con.GetConname()] = true
	}
}

// DeclaredIndexConstraints are the PRIMARY KEY, UNIQUE, and EXCLUDE
// constraints a CREATE TABLE declares.
type DeclaredIndexConstraints struct {
	// Names holds one entry per constraint, table-level and column-inline,
	// in definition order: the name the statement states, or "" when the
	// server chooses one.
	Names []string
	// IndexesCopiedFrom names, in definition order, the table each LIKE
	// clause that includes indexes copies from. The server creates the
	// copies after the table, so they are kept beside the declared
	// constraints rather than merged with them, and the table built holds
	// the declared constraints plus every PRIMARY KEY, UNIQUE, and EXCLUDE
	// constraint these tables hold. A LIKE clause that excludes indexes
	// copies none and is not listed.
	IndexesCopiedFrom []QualifiedName
}

// likeIncludingIndexes is the bit a LIKE clause's options set when the
// clause includes indexes, CREATE_TABLE_LIKE_INDEXES in PostgreSQL's
// parsenodes.h. INCLUDING ALL sets it, and EXCLUDING INDEXES clears it.
const likeIncludingIndexes = 1 << 6

// IndexConstraints returns the PRIMARY KEY, UNIQUE, and EXCLUDE constraints
// a CREATE TABLE declares.
func IndexConstraints(sql string) (DeclaredIndexConstraints, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return DeclaredIndexConstraints{}, fmt.Errorf("parse statement: %w", err)
	}
	if n := len(tree.GetStmts()); n != 1 {
		return DeclaredIndexConstraints{}, fmt.Errorf("%w: got %d", ErrNotOneStatement, n)
	}
	create := tree.GetStmts()[0].GetStmt().GetCreateStmt()
	if create == nil {
		return DeclaredIndexConstraints{}, ErrNotCreateTable
	}
	var declared DeclaredIndexConstraints
	add := func(con *pganalyze.Constraint) {
		if constraintBuildsIndex(con) {
			declared.Names = append(declared.Names, con.GetConname())
		}
	}
	for _, elt := range create.GetTableElts() {
		if like := elt.GetTableLikeClause(); like != nil {
			if like.GetOptions()&likeIncludingIndexes != 0 {
				rel := like.GetRelation()
				declared.IndexesCopiedFrom = append(declared.IndexesCopiedFrom, QualifiedName{Schema: rel.GetSchemaname(), Name: rel.GetRelname()})
			}
			continue
		}
		if con := elt.GetConstraint(); con != nil {
			add(con)
			continue
		}
		for _, c := range elt.GetColumnDef().GetConstraints() {
			if con := c.GetConstraint(); con != nil {
				add(con)
			}
		}
	}
	return declared, nil
}

// columnSequenceName returns the name of the sequence the column definition
// creates in the table's schema, or ok=false when the column owns no
// sequence there. A serial column and an identity column without options
// take `<table>_<column>_seq`; an identity column's SEQUENCE NAME option
// names the sequence outright — unqualified it lands in the table's schema,
// qualified it lands where it says, which is the table's schema only when
// the statement qualifies the table with the same one.
func columnSequenceName(schema, table string, col *pganalyze.ColumnDef) (string, bool) {
	typeName, _ := typeRef(col.GetTypeName())
	if isSerialType(typeName) {
		return makeObjectName(table, col.GetColname(), "seq"), true
	}
	for _, node := range col.GetConstraints() {
		con := node.GetConstraint()
		if con.GetContype() != pganalyze.ConstrType_CONSTR_IDENTITY {
			continue
		}
		seqSchema, seqName, ok := identitySequenceName(con)
		if !ok {
			return makeObjectName(table, col.GetColname(), "seq"), true
		}
		if seqSchema != "" && seqSchema != schema {
			return "", false
		}
		return seqName, true
	}
	return "", false
}

// identitySequenceName returns the schema (empty when unqualified) and
// name an identity column's SEQUENCE NAME option states, or ok=false when
// the column states none. The option's argument is the parsed qualified
// name: the last part is the sequence name and the part before it, when
// present, the schema — the same reading the server gives the list.
func identitySequenceName(con *pganalyze.Constraint) (schema, name string, ok bool) {
	for _, node := range con.GetOptions() {
		def := node.GetDefElem()
		if def.GetDefname() != "sequence_name" {
			continue
		}
		items := def.GetArg().GetList().GetItems()
		if len(items) == 0 {
			return "", "", false
		}
		name = items[len(items)-1].GetString_().GetSval()
		if len(items) > 1 {
			schema = items[len(items)-2].GetString_().GetSval()
		}
		return schema, name, true
	}
	return "", "", false
}

// constraintIndexChoice returns how the server names a table-level
// constraint's index, or ok=false when the constraint builds no index.
func constraintIndexChoice(con *pganalyze.Constraint) (indexNameChoice, bool) {
	primary := con.GetContype() == pganalyze.ConstrType_CONSTR_PRIMARY
	definition := indexDefinition(con, con.GetKeys(), constraintDeferral{deferrable: con.GetDeferrable(), initdeferred: con.GetInitdeferred()})
	if name := con.GetConname(); name != "" && constraintBuildsIndex(con) {
		return indexNameChoice{stated: name, primary: primary, definition: definition}, true
	}
	switch con.GetContype() {
	case pganalyze.ConstrType_CONSTR_PRIMARY:
		return indexNameChoice{label: "pkey", primary: true, definition: definition}, true
	case pganalyze.ConstrType_CONSTR_UNIQUE:
		return indexNameChoice{addition: indexNameAddition(constraintKeys(con)), label: "key", definition: definition}, true
	case pganalyze.ConstrType_CONSTR_EXCLUSION:
		return indexNameChoice{addition: indexNameAddition(exclusionKeys(con)), label: "excl", definition: definition}, true
	default:
		return indexNameChoice{}, false
	}
}

// indexNameAddition mirrors the server's ChooseIndexColumnNames followed by
// ChooseIndexNameAddition: each index column contributes its name, a name
// already contributed by an earlier column is numbered from 1 (`a`, `a1`,
// `expr`, `expr1`), and the contributions are joined with underscores. The
// server also stops appending once the joined addition exceeds the
// identifier budget, but makeObjectName clips the addition to fit the same
// budget from the same end, so the result is identical.
func indexNameAddition(columns []string) string {
	used := make(map[string]struct{}, len(columns))
	parts := make([]string, 0, len(columns))
	for _, origin := range columns {
		name := origin
		for i := 1; ; i++ {
			if _, taken := used[name]; !taken {
				break
			}
			suffix := strconv.Itoa(i)
			name = clipToRuneBoundary(origin, nameDataLen-len(suffix)) + suffix
		}
		used[name] = struct{}{}
		parts = append(parts, name)
	}
	return strings.Join(parts, "_")
}

// inlineConstraintIndexChoice returns how the server names a column-inline
// constraint's index, or ok=false when the constraint builds no index. An
// inline PRIMARY KEY names its index after the table alone, exactly as the
// table-constraint form does; an inline UNIQUE names it after the one
// column it covers. deferral is what the attribute clauses written after
// the constraint give it.
func inlineConstraintIndexChoice(column string, con *pganalyze.Constraint, deferral constraintDeferral) (indexNameChoice, bool) {
	primary := con.GetContype() == pganalyze.ConstrType_CONSTR_PRIMARY
	definition := indexDefinition(con, []*pganalyze.Node{pganalyze.MakeStrNode(column)}, deferral)
	if name := con.GetConname(); name != "" && constraintBuildsIndex(con) {
		return indexNameChoice{stated: name, primary: primary, definition: definition}, true
	}
	switch con.GetContype() {
	case pganalyze.ConstrType_CONSTR_PRIMARY:
		return indexNameChoice{label: "pkey", primary: true, definition: definition}, true
	case pganalyze.ConstrType_CONSTR_UNIQUE:
		return indexNameChoice{addition: column, label: "key", definition: definition}, true
	default:
		return indexNameChoice{}, false
	}
}

// constraintKeys returns the index column names of a UNIQUE table
// constraint in index order: the key columns, then the INCLUDE columns —
// the server names the index over both.
func constraintKeys(con *pganalyze.Constraint) []string {
	keys := make([]string, 0, len(con.GetKeys())+len(con.GetIncluding()))
	for _, k := range con.GetKeys() {
		keys = append(keys, k.GetString_().GetSval())
	}
	return appendIncludedColumns(keys, con)
}

// exclusionKeys returns the name contribution of each EXCLUDE element in
// index order — the column name for a plain column, the literal "expr" for
// an expression, the same substitution the server makes when it builds the
// name — followed by the INCLUDE columns.
func exclusionKeys(con *pganalyze.Constraint) []string {
	keys := make([]string, 0, len(con.GetExclusions())+len(con.GetIncluding()))
	for _, ex := range con.GetExclusions() {
		elem := ex.GetList().GetItems()[0].GetIndexElem()
		if name := elem.GetName(); name != "" {
			keys = append(keys, name)
			continue
		}
		keys = append(keys, "expr")
	}
	return appendIncludedColumns(keys, con)
}

// appendIncludedColumns appends the constraint's INCLUDE column names to
// keys: the server builds the index over key and included columns alike,
// and names it over all of them.
func appendIncludedColumns(keys []string, con *pganalyze.Constraint) []string {
	for _, inc := range con.GetIncluding() {
		keys = append(keys, inc.GetString_().GetSval())
	}
	return keys
}

// makeObjectName mirrors PostgreSQL's makeObjectName: join name1, an
// optional name2, and the label with underscores, shrinking the longer of
// name1/name2 one byte at a time until the whole fits the identifier byte
// budget, never splitting a multibyte character.
func makeObjectName(name1, name2, label string) string {
	overhead := len(label) + 1
	if name2 != "" {
		overhead++
	}
	avail := nameDataLen - overhead
	n1, n2 := len(name1), len(name2)
	for n1+n2 > avail {
		if n1 > n2 {
			n1--
		} else {
			n2--
		}
	}
	name1 = clipToRuneBoundary(name1, n1)
	if name2 == "" {
		return name1 + "_" + label
	}
	return name1 + "_" + clipToRuneBoundary(name2, n2) + "_" + label
}

// clipToRuneBoundary truncates s to at most n bytes, backing off to the
// nearest rune boundary so a multibyte character is never split.
func clipToRuneBoundary(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
