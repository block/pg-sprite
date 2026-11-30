package statement_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// A CREATE TABLE that declares constraints NOT VALID builds as the table
// without them, then one ADD CONSTRAINT ... NOT VALID each, in declared
// order, so the server leaves them unvalidated. The table keeps its schema
// qualification and every other clause.
func TestDeferNotValidConstraints(t *testing.T) {
	got, err := statement.DeferNotValidConstraints(`CREATE TABLE public.transfers (
    id bigint PRIMARY KEY,
    amount integer,
    CONSTRAINT transfers_amount_pos CHECK (amount > 0) NOT VALID,
    CHECK (amount < 1000),
    CONSTRAINT transfers_account_fkey FOREIGN KEY (id) REFERENCES accounts (id) NOT VALID
) PARTITION BY RANGE (id)`)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"CREATE TABLE public.transfers (id bigint PRIMARY KEY, amount int, CHECK (amount < 1000)) PARTITION BY RANGE (id)",
		"ALTER TABLE public.transfers ADD CONSTRAINT transfers_amount_pos CHECK (amount > 0) NOT VALID",
		"ALTER TABLE public.transfers ADD CONSTRAINT transfers_account_fkey FOREIGN KEY (id) REFERENCES accounts (id) NOT VALID",
	}, got)

	unnamed, err := statement.DeferNotValidConstraints("CREATE TABLE t (a int, CHECK (a > 0) NOT VALID)")
	require.NoError(t, err)
	assert.Equal(t, []string{"CREATE TABLE t (a int)", "ALTER TABLE t ADD CHECK (a > 0) NOT VALID"}, unnamed)
}

// A statement with nothing to defer comes back exactly as written.
func TestDeferNotValidConstraintsLeavesOtherStatements(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE t (a int, CONSTRAINT c CHECK (a > 0))",
		"CREATE INDEX t_a ON t (a)",
	} {
		got, err := statement.DeferNotValidConstraints(sql)
		require.NoError(t, err)
		assert.Equal(t, []string{sql}, got)
	}
}
