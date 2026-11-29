package cli

import (
	"github.com/jackc/pgx/v5"
	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// quoteIdent renders name the way PostgreSQL's quote_ident does, so a name
// a message prints can be copied into SQL and still name the same object.
// It is bare when it is lowercase ASCII letters, digits, and underscores,
// starting with a letter or underscore, and is not a keyword PostgreSQL
// reserves in any position; otherwise it is double-quoted. A name the
// scanner cannot read is quoted, which still names the object.
func quoteIdent(name string) string {
	if plainIdent(name) && !restrictedKeyword(name) {
		return name
	}
	return pgx.Identifier{name}.Sanitize()
}

// plainIdent reports whether name has only the characters quote_ident
// leaves bare: a lowercase ASCII letter or underscore, then lowercase ASCII
// letters, digits, or underscores.
func plainIdent(name string) bool {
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
