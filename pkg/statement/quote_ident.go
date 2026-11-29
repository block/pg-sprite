package statement

import (
	"strings"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// QuoteIdent renders name the way PostgreSQL's quote_ident does, so a name
// a message prints can be copied into SQL and still name the same object.
// It is bare when PlainIdent holds and it is not a keyword PostgreSQL
// reserves in any position; otherwise it is double-quoted, with embedded
// double quotes doubled. A name the scanner cannot read is quoted, which
// still names the object.
func QuoteIdent(name string) string {
	if PlainIdent(name) && !restrictedKeyword(name) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// PlainIdent reports whether name has only the characters quote_ident
// leaves bare, keywords aside: a lowercase ASCII letter or underscore, then
// lowercase ASCII letters, digits, or underscores. A context that reads a
// name without the grammar's keywords, such as a regclass literal, needs
// only this.
func PlainIdent(name string) bool {
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return name != ""
}

// restrictedKeyword reports whether name is a keyword quote_ident quotes:
// any keyword but an unreserved one. A name that does not scan as a single
// token counts as restricted, so the caller quotes it.
func restrictedKeyword(name string) bool {
	scanned, err := pgquery.Scan(name)
	if err != nil || len(scanned.GetTokens()) != 1 {
		return true
	}
	switch scanned.GetTokens()[0].GetKeywordKind() {
	case pganalyze.KeywordKind_NO_KEYWORD, pganalyze.KeywordKind_UNRESERVED_KEYWORD:
		return false
	default:
		return true
	}
}
