package statement

import (
	"errors"
	"fmt"
	"slices"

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
// stays where it was. The blanked text must parse to exactly the parse tree
// the submitted text does, or the statement is refused; the comments were
// never part of it. The Statement then reports CommentsRemoved and carries
// the blanked text as its SQL, so every later stage — the deparser
// included, which refuses commented input with ErrCommentLoss — reads the
// statement without them. A statement with no comment is ParseOne's.
//
// A desired file keeps refusing comments ([DesiredSchema], [Canonical]):
// there they document the schema, and formatting would discard them.
func ParseOneRemovingComments(sql string) (Statement, error) {
	blanked, removed, err := blankComments(sql)
	if err != nil {
		return Statement{}, err
	}
	if !removed {
		return ParseOne(sql)
	}
	submitted, err := pgquery.Parse(sql)
	if err != nil {
		return Statement{}, fmt.Errorf("parse statement: %w", err)
	}
	withoutComments, err := pgquery.Parse(blanked)
	if err != nil {
		return Statement{}, fmt.Errorf("parse statement without its comments: %w", err)
	}
	if !proto.Equal(submitted, withoutComments) {
		return Statement{}, errors.New("removing the statement's comments changed its parse tree")
	}
	st, err := ParseOne(blanked)
	if err != nil {
		return Statement{}, err
	}
	st.commentsRemoved = true
	return st, nil
}

// blankComments returns sql with every comment token's bytes replaced by
// spaces, keeping line breaks, and whether it found any comment. The
// lexer's token offsets are byte offsets into sql.
func blankComments(sql string) (string, bool, error) {
	scan, err := pgquery.Scan(sql)
	if err != nil {
		return "", false, fmt.Errorf("scan statement: %w", err)
	}
	var out []byte
	for _, tok := range scan.GetTokens() {
		if !isComment(tok) {
			continue
		}
		start, end := int(tok.GetStart()), int(tok.GetEnd())
		if start < 0 || end > len(sql) || start > end {
			return "", false, fmt.Errorf("scan statement: comment token at bytes %d to %d lies outside the %d-byte input",
				start, end, len(sql))
		}
		if out == nil {
			out = []byte(sql)
		}
		for i := start; i < end; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	if out == nil {
		return sql, false, nil
	}
	return string(out), true, nil
}
