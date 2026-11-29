package statement_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/statement"
)

// A name prints bare exactly when PostgreSQL's quote_ident leaves it bare,
// so copying it into SQL names the same object.
func TestQuoteIdent(t *testing.T) {
	cases := map[string]string{
		"orders_user_id_idx": "orders_user_id_idx",
		"_idx2":              "_idx2",
		"Events_Email_Idx":   `"Events_Email_Idx"`,
		"2fa_idx":            `"2fa_idx"`,
		"order idx":          `"order idx"`,
		`say"hi`:             `"say""hi"`,
		"user":               `"user"`,
		"between":            `"between"`,
		"left":               `"left"`,
		"index":              "index",
		"":                   `""`,
	}
	for name, want := range cases {
		assert.Equal(t, want, statement.QuoteIdent(name), "name %q", name)
	}
}
