// This file predicts the relation names PostgreSQL invents for a CREATE
// TABLE's index-backed constraints and column-owned sequences. The create
// path's admission gate claims every relation name a desired set will
// occupy, and an implicit constraint index occupies one just as an
// explicit CREATE INDEX does —
// a set whose explicit index name collides with a constraint's index
// would otherwise pass admission and fail mid-run after the table
// committed. The prediction mirrors the server's first choice
// (makeObjectName in the PostgreSQL sources): when that first choice is
// already occupied on the server, PostgreSQL appends a numeric suffix
// instead, so a predicted name is where the server *starts*, not a
// guarantee of the final catalog name — exactly the right meaning for a
// duplicate-claim check inside one desired set.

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

// ImplicitRelationNames returns the first-choice relation names PostgreSQL
// will use for one CREATE TABLE statement, in the table's own schema:
// indexes for PRIMARY KEY, UNIQUE, and EXCLUDE constraints, and sequences
// for serial and identity columns. A named constraint's index takes the
// constraint name verbatim; an unnamed one takes the server's generated
// name (`<table>_pkey`, `<table>_<cols>_key`, `<table>_<cols>_excl`,
// truncated to the identifier byte budget the way the server truncates),
// where `<cols>` covers every index column — the INCLUDE columns too — with
// a repeated column or expression name numbered the way the server numbers
// it. A sequence takes `<table>_<column>_seq` under the same truncation
// rules, or the name an identity column's SEQUENCE NAME option states; a
// SEQUENCE NAME qualified into another schema is born outside the table's
// schema and is not one of its names. Names are returned in definition
// order and are not de-duplicated: two constraints whose first choices
// coincide both appear, so a claim map sees the conflict.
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
	for _, elt := range create.GetTableElts() {
		if con := elt.GetConstraint(); con != nil {
			if name, ok := constraintIndexName(table, con); ok {
				names = append(names, name)
			}
			continue
		}
		col := elt.GetColumnDef()
		if col == nil {
			continue
		}
		if name, ok := columnSequenceName(schema, table, col); ok {
			names = append(names, name)
		}
		for _, c := range col.GetConstraints() {
			con := c.GetConstraint()
			if con == nil {
				continue
			}
			if name, ok := inlineConstraintIndexName(table, col.GetColname(), con); ok {
				names = append(names, name)
			}
		}
	}
	return names, nil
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

// constraintIndexName returns the index name a table-level constraint will
// claim, or ok=false when the constraint builds no index.
func constraintIndexName(table string, con *pganalyze.Constraint) (string, bool) {
	if name := con.GetConname(); name != "" && constraintBuildsIndex(con) {
		return name, true
	}
	switch con.GetContype() {
	case pganalyze.ConstrType_CONSTR_PRIMARY:
		return makeObjectName(table, "", "pkey"), true
	case pganalyze.ConstrType_CONSTR_UNIQUE:
		return makeObjectName(table, indexNameAddition(constraintKeys(con)), "key"), true
	case pganalyze.ConstrType_CONSTR_EXCLUSION:
		return makeObjectName(table, indexNameAddition(exclusionKeys(con)), "excl"), true
	default:
		return "", false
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

// inlineConstraintIndexName returns the index name a column-inline
// constraint will claim, or ok=false when the constraint builds no index.
// An inline PRIMARY KEY names its index after the table alone, exactly as
// the table-constraint form does; an inline UNIQUE names it after the one
// column it covers.
func inlineConstraintIndexName(table, column string, con *pganalyze.Constraint) (string, bool) {
	if name := con.GetConname(); name != "" && constraintBuildsIndex(con) {
		return name, true
	}
	switch con.GetContype() {
	case pganalyze.ConstrType_CONSTR_PRIMARY:
		return makeObjectName(table, "", "pkey"), true
	case pganalyze.ConstrType_CONSTR_UNIQUE:
		return makeObjectName(table, column, "key"), true
	default:
		return "", false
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

// CreatedRelationNames returns the relation names one statement occupies in
// the schema of the table it targets, the same claims the create path takes
// for a desired set: a CREATE TABLE claims the table name plus its
// ImplicitRelationNames, a CREATE INDEX its explicit name, and an ALTER
// TABLE the first-choice names of the constraint indexes and column-owned
// sequences it adds. An ALTER TABLE ... ADD CONSTRAINT ... USING INDEX
// claims the constraint's name only when it renames the index to it. A name
// the server invents outright (an unnamed CREATE INDEX) and a statement that
// adds no relation claim nothing. Plans for several tables in one schema run
// as separate statements against one pg_class namespace, so a name two of
// their statements claim is a collision none of their plans can see alone.
func CreatedRelationNames(sql string) ([]string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("parse statement: %w", err)
	}
	if n := len(tree.GetStmts()); n != 1 {
		return nil, fmt.Errorf("%w: got %d", ErrNotOneStatement, n)
	}
	node := tree.GetStmts()[0].GetStmt()
	switch {
	case node.GetCreateStmt() != nil:
		implicit, err := ImplicitRelationNames(sql)
		if err != nil {
			return nil, err
		}
		return append([]string{node.GetCreateStmt().GetRelation().GetRelname()}, implicit...), nil
	case node.GetIndexStmt() != nil:
		if name := node.GetIndexStmt().GetIdxname(); name != "" {
			return []string{name}, nil
		}
		return nil, nil
	case node.GetAlterTableStmt() != nil:
		return alterTableRelationNames(node.GetAlterTableStmt()), nil
	default:
		return nil, nil
	}
}

// alterTableRelationNames returns the first-choice relation names an ALTER
// TABLE's commands add in the table's schema: the sequence of an added
// serial or identity column, the index of an added PRIMARY KEY, UNIQUE, or
// EXCLUDE constraint (inline on an added column or table-level), the name an
// ADD CONSTRAINT ... USING INDEX renames its index to, and the sequence of
// an identity added to an existing column.
func alterTableRelationNames(alter *pganalyze.AlterTableStmt) []string {
	if alter.GetObjtype() != pganalyze.ObjectType_OBJECT_TABLE {
		return nil
	}
	schema := alter.GetRelation().GetSchemaname()
	table := alter.GetRelation().GetRelname()
	var names []string
	for _, node := range alter.GetCmds() {
		cmd := node.GetAlterTableCmd()
		switch cmd.GetSubtype() {
		case pganalyze.AlterTableType_AT_AddColumn:
			col := cmd.GetDef().GetColumnDef()
			if name, ok := columnSequenceName(schema, table, col); ok {
				names = append(names, name)
			}
			for _, c := range col.GetConstraints() {
				if name, ok := inlineConstraintIndexName(table, col.GetColname(), c.GetConstraint()); ok {
					names = append(names, name)
				}
			}
		case pganalyze.AlterTableType_AT_AddConstraint:
			con := cmd.GetDef().GetConstraint()
			if index := con.GetIndexname(); index != "" {
				if name := con.GetConname(); name != "" && name != index {
					names = append(names, name)
				}
				continue
			}
			if name, ok := constraintIndexName(table, con); ok {
				names = append(names, name)
			}
		case pganalyze.AlterTableType_AT_AddIdentity:
			col := &pganalyze.ColumnDef{Colname: cmd.GetName(), Constraints: []*pganalyze.Node{cmd.GetDef()}}
			if name, ok := columnSequenceName(schema, table, col); ok {
				names = append(names, name)
			}
		}
	}
	return names
}
