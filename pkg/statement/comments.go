package statement

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/proto"
)

// ErrCommentLoss is returned when an operation that reprints SQL through the
// deparser would silently discard comments. The parser drops comments at
// parse time, so a formatter cannot carry them; refusing is the fail-closed
// alternative to destroying documentation in a source-of-truth file.
var ErrCommentLoss = errors.New("input contains comments, which formatting would discard")

// CheckNoComments scans sql with the PostgreSQL lexer and returns
// ErrCommentLoss when it contains any SQL (--) or C-style (/* */) comment.
// A scan failure is surfaced to the caller, never guessed around.
func CheckNoComments(sql string) error {
	scan, err := pgquery.Scan(sql)
	if err != nil {
		return fmt.Errorf("scan statement: %w", err)
	}
	if slices.ContainsFunc(scan.GetTokens(), isComment) {
		return ErrCommentLoss
	}
	return nil
}

// ParseOneRemovingComments is ParseOne for a statement submitted to run
// once, such as migrate --alter's, which is not a source of truth whose
// comments must survive: every SQL (--) and C-style (/* */) comment token
// the PostgreSQL lexer finds is blanked byte for byte, each byte but a line
// break becoming a space, so tokens stay separated and every parse location
// stays where it was. As a check against a lexer that misreports a
// comment's bounds, the blanked text must parse to exactly the parse tree
// the submitted text does, or the statement is refused; the comments were
// never part of it. The Statement then reports CommentsRemoved and carries
// the blanked text as its SQL, so every later stage — the deparser
// included, which refuses commented input with ErrCommentLoss — reads the
// statement without them. Its Shown, which a report shows instead of the
// blanked text's runs of spaces, is the submitted text with each comment
// and the whitespace around it closed up to one space. A statement with no
// comment is ParseOne's.
//
// A desired file keeps refusing comments ([DesiredSchema], [Canonical]):
// there they document the schema, and formatting would discard them.
func ParseOneRemovingComments(sql string) (Statement, error) {
	spans, err := commentSpans(sql)
	if err != nil {
		return Statement{}, err
	}
	if len(spans) == 0 {
		return ParseOne(sql)
	}
	blanked := blankComments(sql, spans)
	if err := checkSameParseTree(sql, blanked); err != nil {
		return Statement{}, err
	}
	st, err := ParseOne(blanked)
	if err != nil {
		return Statement{}, err
	}
	st.shown = showWithoutComments(sql, spans)
	st.commentsRemoved = true
	return st, nil
}

// errCommentRemovalChangedTree is returned when the text with its comments
// blanked parses to a different tree than the submitted text. Blanking keeps
// every other byte where it was, so only a lexer that misreported a
// comment's bounds can reach it; the check refuses that statement rather
// than run text the operator did not submit.
var errCommentRemovalChangedTree = errors.New("removing the statement's comments changed its parse tree")

// checkSameParseTree returns errCommentRemovalChangedTree unless blanked,
// sql with its comments blanked, parses to exactly the tree sql does.
func checkSameParseTree(sql, blanked string) error {
	submitted, err := pgquery.Parse(sql)
	if err != nil {
		return fmt.Errorf("parse statement: %w", err)
	}
	withoutComments, err := pgquery.Parse(blanked)
	if err != nil {
		return fmt.Errorf("parse statement without its comments: %w", err)
	}
	if !proto.Equal(submitted, withoutComments) {
		return errCommentRemovalChangedTree
	}
	return nil
}

// commentSpan is the byte range [start, end) of one comment token in the
// scanned text.
type commentSpan struct{ start, end int }

// commentSpans returns the byte ranges of every comment token the
// PostgreSQL lexer finds in sql, in order. The lexer's token offsets are
// byte offsets into sql.
func commentSpans(sql string) ([]commentSpan, error) {
	scan, err := pgquery.Scan(sql)
	if err != nil {
		return nil, fmt.Errorf("scan statement: %w", err)
	}
	var spans []commentSpan
	for _, tok := range scan.GetTokens() {
		if !isComment(tok) {
			continue
		}
		start, end := int(tok.GetStart()), int(tok.GetEnd())
		if start < 0 || end > len(sql) || start > end {
			return nil, fmt.Errorf("scan statement: comment token at bytes %d to %d lies outside the %d-byte input",
				start, end, len(sql))
		}
		spans = append(spans, commentSpan{start, end})
	}
	return spans, nil
}

// blankComments returns sql with every comment's bytes replaced by spaces,
// keeping line breaks, so every other byte stays where it was.
func blankComments(sql string, spans []commentSpan) string {
	out := []byte(sql)
	for _, s := range spans {
		for i := s.start; i < s.end; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	return string(out)
}

// showWithoutComments returns sql with each comment and the whitespace
// around it replaced by one space, and the ends trimmed: every token as
// submitted, which a report can show where the blanked text would show runs
// of spaces. A comment always separates the tokens on either side of it, so
// the one space keeps them apart.
func showWithoutComments(sql string, spans []commentSpan) string {
	var b strings.Builder
	from := 0
	for _, s := range spans {
		start, end := s.start, s.end
		for start > from && isSpaceByte(sql[start-1]) {
			start--
		}
		for end < len(sql) && isSpaceByte(sql[end]) {
			end++
		}
		// A comment that follows another with only whitespace between
		// them joins the space the first one left.
		if start > from || b.Len() == 0 {
			b.WriteString(sql[from:start])
			b.WriteByte(' ')
		}
		from = max(end, from)
	}
	b.WriteString(sql[from:])
	return strings.TrimSpace(b.String())
}

// isSpaceByte reports whether c is whitespace the lexer skips between
// tokens.
func isSpaceByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	default:
		return false
	}
}
