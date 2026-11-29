package statement

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// The parse modes PL/pgSQL records for an expression's text: a whole SQL
// statement, a bare expression, and an assignment's "target := value".
const (
	parseModeStatement = 0
	parseModeExpr      = 2
	parseModeAssign1   = 3
	parseModeAssign3   = 5
)

// The reasons a trigger function's body cannot be checked for the columns
// it reads, in the order RowReads.Unchecked names them.
const (
	UncheckedDynamicSQL = "runs dynamic SQL"
	UncheckedWholeRow   = "passes the whole row to an expression"
)

// RowReads is what a trigger function's body reads of the row it fires
// on.
type RowReads struct {
	// Columns maps each column the body reads as NEW.column or
	// OLD.column to the body lines that read it, sorted. A column whose
	// line could not be placed maps to no lines.
	Columns map[string][]int
	// Unchecked names why the body may read columns Columns does not
	// list, joined with " and ", or is empty when Columns is complete.
	Unchecked string
}

// TriggerRowReads parses the PL/pgSQL trigger function definition and
// returns the columns its body reads of the row it fires on, each with the body lines
// that read it, numbered as PostgreSQL numbers them in an error's context.
//
// A column counts when the body names it as a field of NEW or OLD, or of a
// record variable the body assigns NEW or OLD to, such as _new := NEW, or
// declares with one, as _new record := NEW and r ALIAS FOR NEW do. The
// PL/pgSQL parser records every such field wherever the body names it, so
// the column set is complete; the lines come from the statements whose
// expressions name each one, read with the real SQL parser, so a comment,
// a string literal, or a local variable of the same name never counts.
//
// A body that runs dynamic SQL, or that passes a whole row to anything but
// a comparison, an IS NULL test, a RETURN, or such an assignment, may read
// a column by a name no parser can see, as to_jsonb(NEW) ->> 'column'
// does, and is reported unchecked. So is a body that assigns a whole row to
// a variable that is not a record, such as one of a %ROWTYPE the parser
// cannot resolve, since its fields are then invisible.
func TriggerRowReads(definition string) (RowReads, error) {
	out, err := pgquery.ParsePlPgSqlToJSON(definition)
	if err != nil {
		return RowReads{}, fmt.Errorf("parse the trigger function: %w", err)
	}
	var functions []struct {
		Function plpgsqlFunction `json:"PLpgSQL_function"`
	}
	if err := json.Unmarshal([]byte(out), &functions); err != nil {
		return RowReads{}, fmt.Errorf("decode the parsed trigger function: %w", err)
	}
	if len(functions) != 1 {
		return RowReads{}, fmt.Errorf("the definition parsed to %d functions, not one", len(functions))
	}
	fn := functions[0].Function
	var body any
	if err := json.Unmarshal(fn.Action, &body); err != nil {
		return RowReads{}, fmt.Errorf("decode the trigger function's body: %w", err)
	}
	w := &plpgsqlWalk{fn: fn, aliases: map[int]bool{}, aliasNames: map[string]bool{}, lines: map[string]map[int]bool{}}
	if err := w.findDeclaredRows(definition); err != nil {
		return RowReads{}, err
	}
	var statements []*plpgsqlStatement
	collectStatements(body, nil, &statements)
	slices.SortStableFunc(statements, func(a, b *plpgsqlStatement) int { return a.line - b.line })
	if err := w.findAliases(statements); err != nil {
		return RowReads{}, err
	}
	for _, st := range statements {
		if err := w.statement(st); err != nil {
			return RowReads{}, err
		}
	}
	for no := range fn.Datums {
		if column, ok := w.rowField(no); ok {
			w.read(column, 0)
		}
	}
	reads := RowReads{Columns: map[string][]int{}}
	for column, lines := range w.lines {
		var placed []int
		for line := range lines {
			if line > 0 {
				placed = append(placed, line)
			}
		}
		slices.Sort(placed)
		reads.Columns[column] = placed
	}
	var unchecked []string
	if w.dynamic {
		unchecked = append(unchecked, UncheckedDynamicSQL)
	}
	if w.wholeRow {
		unchecked = append(unchecked, UncheckedWholeRow)
	}
	reads.Unchecked = strings.Join(unchecked, " and ")
	return reads, nil
}

// plpgsqlFunction is the part of the parsed PL/pgSQL function the walk
// reads: its variables, indexed by number, and its body.
type plpgsqlFunction struct {
	Datums []map[string]plpgsqlDatum `json:"datums"`
	Action json.RawMessage           `json:"action"`
}

// plpgsqlDatum is one variable of the function: a record such as NEW or
// OLD, a field of a record, or a plain variable.
type plpgsqlDatum struct {
	RefName     string `json:"refname"`
	FieldName   string `json:"fieldname"`
	RecParentNo *int   `json:"recparentno"`
}

// record returns the name of the record variable numbered no.
func (fn plpgsqlFunction) record(no int) (string, bool) {
	if no < 0 || no >= len(fn.Datums) {
		return "", false
	}
	rec, ok := fn.Datums[no]["PLpgSQL_rec"]
	return rec.RefName, ok
}

// plpgsqlStatement is one statement of the body with the expressions it
// carries itself, not those of the statements nested in it.
type plpgsqlStatement struct {
	kind  string
	line  int
	varno *int
	// dynamic is set for a statement that runs SQL built at run time.
	dynamic     bool
	expressions []plpgsqlExpression
}

// plpgsqlExpression is the text of one expression and how PL/pgSQL parses
// it.
type plpgsqlExpression struct {
	query string
	mode  int
}

// collectStatements appends the statements in node, the parsed body or a
// part of it, to into. owner is the statement node belongs to, which
// takes the expressions found outside any nested statement.
func collectStatements(node any, owner *plpgsqlStatement, into *[]*plpgsqlStatement) {
	switch n := node.(type) {
	case []any:
		for _, item := range n {
			collectStatements(item, owner, into)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(n)) {
			value := n[key]
			fields, _ := value.(map[string]any)
			switch {
			case strings.HasPrefix(key, "PLpgSQL_stmt_"):
				st := &plpgsqlStatement{kind: key}
				if no, ok := fields["lineno"].(float64); ok {
					st.line = int(no)
				}
				if no, ok := fields["varno"].(float64); ok {
					v := int(no)
					st.varno = &v
				}
				st.dynamic = key == "PLpgSQL_stmt_dynexecute" || key == "PLpgSQL_stmt_dynfors" || fields["dynquery"] != nil
				*into = append(*into, st)
				collectStatements(value, st, into)
			case key == "PLpgSQL_expr" && owner != nil:
				query, _ := fields["query"].(string)
				mode, _ := fields["parseMode"].(float64)
				owner.expressions = append(owner.expressions, plpgsqlExpression{query: query, mode: int(mode)})
			default:
				collectStatements(value, owner, into)
			}
		}
	}
}

// plpgsqlWalk collects, over a parsed body, the lines that read each
// column of the row and whether the body can be checked.
type plpgsqlWalk struct {
	fn plpgsqlFunction
	// aliases are the record variables the body assigns or declares with
	// NEW or OLD.
	aliases map[int]bool
	// aliasNames are the names an ALIAS FOR NEW or OLD declares, folded as
	// the SQL parser folds them. An alias adds no variable: a field read
	// through it is recorded as a field of the row itself.
	aliasNames map[string]bool
	lines      map[string]map[int]bool
	dynamic    bool
	wholeRow   bool
}

func (w *plpgsqlWalk) read(column string, line int) {
	if w.lines[column] == nil {
		w.lines[column] = map[int]bool{}
	}
	if line > 0 {
		w.lines[column][line] = true
	}
}

// rowRecord reports whether the datum numbered no is NEW, OLD, or a record
// the body assigns one of them to.
func (w *plpgsqlWalk) rowRecord(no int) bool {
	name, ok := w.fn.record(no)
	return ok && (name == "new" || name == "old" || w.aliases[no])
}

// rowName reports whether name, as the SQL parser folds it, names NEW,
// OLD, or one of their aliases.
func (w *plpgsqlWalk) rowName(name string) bool {
	if name == "new" || name == "old" || w.aliasNames[name] {
		return true
	}
	for no := range w.aliases {
		if alias, _ := w.fn.record(no); alias == name {
			return true
		}
	}
	return false
}

// rowField returns the column the datum numbered no reads, when it is a
// field of a row record.
func (w *plpgsqlWalk) rowField(no int) (string, bool) {
	if no < 0 || no >= len(w.fn.Datums) {
		return "", false
	}
	field, ok := w.fn.Datums[no]["PLpgSQL_recfield"]
	if !ok || field.RecParentNo == nil || !w.rowRecord(*field.RecParentNo) {
		return "", false
	}
	return field.FieldName, true
}

// findAliases records the record variables the body assigns a whole row
// to, such as _new := NEW, following chains of them in body order.
func (w *plpgsqlWalk) findAliases(statements []*plpgsqlStatement) error {
	for _, st := range statements {
		if st.kind != "PLpgSQL_stmt_assign" || st.varno == nil || len(st.expressions) != 1 {
			continue
		}
		name, isRecord := w.fn.record(*st.varno)
		if !isRecord || name == "new" || name == "old" {
			continue
		}
		tree, ok, err := expressionTree(st.expressions[0], st.line)
		if err != nil {
			return err
		}
		if ok && w.bareRow(tree) {
			w.aliases[*st.varno] = true
		}
	}
	return nil
}

// statement records what st reads of the row.
func (w *plpgsqlWalk) statement(st *plpgsqlStatement) error {
	if st.dynamic {
		w.dynamic = true
	}
	if st.kind == "PLpgSQL_stmt_assign" && st.varno != nil {
		if column, ok := w.rowField(*st.varno); ok {
			w.read(column, st.line)
		}
	}
	for _, expr := range st.expressions {
		tree, ok, err := expressionTree(expr, st.line)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		// A RETURN of a row, and an assignment of one to a row record,
		// pass it on whole without reading a column by name. An
		// assignment to any other variable falls through and is
		// unchecked: its fields are invisible.
		if w.bareRow(tree) && (st.kind == "PLpgSQL_stmt_return" || w.assignsRowRecord(st)) {
			continue
		}
		w.node(tree, st.line, false)
	}
	return nil
}

// assignsRowRecord reports whether st assigns to NEW, OLD, or a record the
// body assigns or declares with one of them.
func (w *plpgsqlWalk) assignsRowRecord(st *plpgsqlStatement) bool {
	return st.kind == "PLpgSQL_stmt_assign" && st.varno != nil && w.rowRecord(*st.varno)
}

// findDeclaredRows records the two ways a declaration gives a name the
// whole row that the parsed function does not carry: an ALIAS FOR NEW or
// OLD, which adds no variable, and a variable whose declaration default is
// NEW or OLD, since the parsed variable leaves out its default. It reads
// the body's text with the SQL lexer, statement by statement. A default
// whose variable is not a record of the body, such as one of a %ROWTYPE the
// parser cannot resolve, leaves its fields invisible and makes the body
// unchecked.
func (w *plpgsqlWalk) findDeclaredRows(definition string) error {
	body, err := functionBody(definition)
	if err != nil {
		return err
	}
	scan, err := pgquery.Scan(body)
	if err != nil {
		return fmt.Errorf("scan the trigger function's body: %w", err)
	}
	var segment []*pganalyze.ScanToken
	depth := 0
	for _, tok := range scan.GetTokens() {
		switch tok.GetToken() {
		case pganalyze.Token_ASCII_40, pganalyze.Token_ASCII_91:
			depth++
		case pganalyze.Token_ASCII_41, pganalyze.Token_ASCII_93:
			depth--
		case pganalyze.Token_ASCII_59:
			if depth == 0 {
				w.declaredRow(body, segment)
				segment = segment[:0]
				continue
			}
		}
		segment = append(segment, tok)
	}
	return nil
}

// declaredRow records what one statement of the body's text, without its
// semicolon, declares of the row: "name ALIAS FOR NEW", or a declaration or
// assignment whose first ":=", "=", or "DEFAULT" is followed by NEW or OLD
// alone, as "_new record := NEW" is. Its variable is the record of the body
// that an identifier before the operator names; when none does, the
// variable is not a record and the body is unchecked.
func (w *plpgsqlWalk) declaredRow(body string, segment []*pganalyze.ScanToken) {
	n := len(segment)
	if n < 2 || !isRowToken(segment[n-1].GetToken()) {
		return
	}
	text := func(tok *pganalyze.ScanToken) string { return body[tok.GetStart():tok.GetEnd()] }
	if n >= 4 && segment[n-2].GetToken() == pganalyze.Token_FOR &&
		segment[n-3].GetToken() == pganalyze.Token_IDENT && strings.EqualFold(text(segment[n-3]), "alias") &&
		segment[n-4].GetToken() == pganalyze.Token_IDENT {
		w.aliasNames[foldIdentifier(text(segment[n-4]))] = true
		return
	}
	op := slices.IndexFunc(segment, func(tok *pganalyze.ScanToken) bool { return isAssignToken(tok.GetToken()) })
	if op != n-2 || slices.ContainsFunc(segment[:op], func(tok *pganalyze.ScanToken) bool { return isRowToken(tok.GetToken()) }) {
		// Not a declaration or assignment of the row alone, or one to
		// NEW or OLD itself, as NEW := OLD is.
		return
	}
	found := false
	for _, tok := range segment[:op] {
		if tok.GetToken() != pganalyze.Token_IDENT {
			continue
		}
		name := foldIdentifier(text(tok))
		for no := range w.fn.Datums {
			if rec, ok := w.fn.record(no); ok && rec == name && name != "new" && name != "old" {
				w.aliases[no] = true
				found = true
			}
		}
	}
	if !found {
		w.wholeRow = true
	}
}

// isAssignToken reports whether tok gives a variable its value in a
// declaration or an assignment.
func isAssignToken(tok pganalyze.Token) bool {
	return tok == pganalyze.Token_COLON_EQUALS || tok == pganalyze.Token_ASCII_61 || tok == pganalyze.Token_DEFAULT
}

// isRowToken reports whether tok is the keyword NEW or OLD.
func isRowToken(tok pganalyze.Token) bool {
	return tok == pganalyze.Token_NEW || tok == pganalyze.Token_OLD
}

// foldIdentifier folds an identifier's text as the SQL parser does: a
// quoted one loses its quotes, an unquoted one is lower-cased.
func foldIdentifier(text string) string {
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		return strings.ReplaceAll(text[1:len(text)-1], `""`, `"`)
	}
	return strings.ToLower(text)
}

// functionBody returns the body of the CREATE FUNCTION statement
// definition, as the SQL parser reads its AS clause.
func functionBody(definition string) (string, error) {
	out, err := pgquery.ParseToJSON(definition)
	if err != nil {
		return "", fmt.Errorf("parse the trigger function's definition: %w", err)
	}
	var tree any
	if err := json.Unmarshal([]byte(out), &tree); err != nil {
		return "", fmt.Errorf("decode the trigger function's definition: %w", err)
	}
	options, _ := path(tree, "stmts", 0, "stmt", "CreateFunctionStmt", "options").([]any)
	for _, option := range options {
		if path(option, "DefElem", "defname") != "as" {
			continue
		}
		if body, ok := path(option, "DefElem", "arg", "List", "items", 0, "String", "sval").(string); ok {
			return body, nil
		}
	}
	return "", fmt.Errorf("the definition has no function body")
}

// expressionTree parses expr with the SQL parser, as a statement or, for a
// bare expression or an assignment's value, as SELECT of it. ok is false
// for a parse mode that carries no expression to read.
func expressionTree(expr plpgsqlExpression, line int) (tree any, ok bool, err error) {
	var sql string
	switch {
	case expr.mode == parseModeStatement:
		sql = expr.query
	case expr.mode == parseModeExpr:
		sql = "SELECT " + expr.query
	case expr.mode >= parseModeAssign1 && expr.mode <= parseModeAssign3:
		value, err := assignedValue(expr.query)
		if err != nil {
			return nil, false, fmt.Errorf("read the assignment at line %d: %w", line, err)
		}
		sql = "SELECT " + value
	default:
		return nil, false, nil
	}
	out, err := pgquery.ParseToJSON(sql)
	if err != nil {
		return nil, false, fmt.Errorf("parse the expression at line %d: %w", line, err)
	}
	if err := json.Unmarshal([]byte(out), &tree); err != nil {
		return nil, false, fmt.Errorf("decode the expression at line %d: %w", line, err)
	}
	return tree, true, nil
}

// assignedValue returns the value of a PL/pgSQL assignment "target :=
// value" or "target = value": the text after the first := or = the lexer
// finds outside the target's subscripts.
func assignedValue(query string) (string, error) {
	scan, err := pgquery.Scan(query)
	if err != nil {
		return "", err
	}
	depth := 0
	for _, tok := range scan.GetTokens() {
		switch tok.GetToken() {
		case pganalyze.Token_ASCII_91, pganalyze.Token_ASCII_40:
			depth++
		case pganalyze.Token_ASCII_93, pganalyze.Token_ASCII_41:
			depth--
		case pganalyze.Token_COLON_EQUALS, pganalyze.Token_ASCII_61:
			if depth == 0 {
				return query[tok.GetEnd():], nil
			}
		}
	}
	return "", fmt.Errorf("no := or = in %q", query)
}

// bareRow reports whether tree, a parsed SELECT, selects one whole row and
// nothing else.
func (w *plpgsqlWalk) bareRow(tree any) bool {
	targets := path(tree, "stmts", 0, "stmt", "SelectStmt", "targetList")
	list, _ := targets.([]any)
	if len(list) != 1 {
		return false
	}
	fields, _ := path(list[0], "ResTarget", "val", "ColumnRef", "fields").([]any)
	if len(fields) != 1 {
		return false
	}
	name, ok := path(fields[0], "String", "sval").(string)
	return ok && w.rowName(name)
}

// node walks a parsed expression. A column reference to a field of a row
// reads that column; one to a whole row is unchecked unless rowSafe, which
// is set for the direct operands of a comparison and an IS NULL test,
// where a whole row is compared but no column is read by name.
func (w *plpgsqlWalk) node(node any, line int, rowSafe bool) {
	switch n := node.(type) {
	case []any:
		for _, item := range n {
			w.node(item, line, false)
		}
	case map[string]any:
		for key, value := range n {
			fields, _ := value.(map[string]any)
			switch key {
			case "ColumnRef":
				w.columnRef(fields, line, rowSafe)
			case "A_Expr":
				compares := comparison(fields)
				for field, operand := range fields {
					w.node(operand, line, compares && (field == "lexpr" || field == "rexpr"))
				}
			case "NullTest":
				for field, operand := range fields {
					w.node(operand, line, field == "arg")
				}
			default:
				w.node(value, line, false)
			}
		}
	}
}

func (w *plpgsqlWalk) columnRef(fields map[string]any, line int, rowSafe bool) {
	names, _ := fields["fields"].([]any)
	if len(names) == 0 {
		return
	}
	first, ok := path(names[0], "String", "sval").(string)
	if !ok || !w.rowName(first) {
		return
	}
	if len(names) == 1 {
		if !rowSafe {
			w.wholeRow = true
		}
		return
	}
	column, ok := path(names[1], "String", "sval").(string)
	if !ok {
		// NEW.* expands to every column under its name.
		w.wholeRow = true
		return
	}
	w.read(column, line)
}

// comparison reports whether the A_Expr fields compare their operands for
// equality or distinctness.
func comparison(fields map[string]any) bool {
	switch fields["kind"] {
	case "AEXPR_DISTINCT", "AEXPR_NOT_DISTINCT":
		return true
	case "AEXPR_OP":
		names, _ := fields["name"].([]any)
		if len(names) != 1 {
			return false
		}
		op, _ := path(names[0], "String", "sval").(string)
		return op == "=" || op == "<>"
	}
	return false
}

// path follows keys and indexes into decoded JSON, returning nil where the
// path does not exist.
func path(node any, steps ...any) any {
	for _, step := range steps {
		switch s := step.(type) {
		case string:
			m, ok := node.(map[string]any)
			if !ok {
				return nil
			}
			node = m[s]
		case int:
			list, ok := node.([]any)
			if !ok || s >= len(list) {
				return nil
			}
			node = list[s]
		}
	}
	return node
}
