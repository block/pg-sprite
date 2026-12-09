package statement

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A sequence's parameters are the ones PostgreSQL stores once it has filled
// in every default: an ascending sequence starts at its minimum, a
// descending one counts down from -1, and the type bounds the range.
func TestCreatedSequenceFillsInDefaults(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want SequenceParams
	}{
		{"bare", "CREATE SEQUENCE s",
			SequenceParams{DataType: "bigint", Start: 1, Min: 1, Max: math.MaxInt64, Increment: 1, Cache: 1}},
		{"integer", "CREATE SEQUENCE s AS integer",
			SequenceParams{DataType: "integer", Start: 1, Min: 1, Max: math.MaxInt32, Increment: 1, Cache: 1}},
		{"smallint qualified", "CREATE SEQUENCE s AS pg_catalog.int2",
			SequenceParams{DataType: "smallint", Start: 1, Min: 1, Max: math.MaxInt16, Increment: 1, Cache: 1}},
		{"descending", "CREATE SEQUENCE s INCREMENT BY -2",
			SequenceParams{DataType: "bigint", Start: -1, Min: math.MinInt64, Max: -1, Increment: -2, Cache: 1}},
		{"start defaults to the minimum", "CREATE SEQUENCE s MINVALUE 100",
			SequenceParams{DataType: "bigint", Start: 100, Min: 100, Max: math.MaxInt64, Increment: 1, Cache: 1}},
		{"no bounds", "CREATE SEQUENCE s NO MINVALUE NO MAXVALUE",
			SequenceParams{DataType: "bigint", Start: 1, Min: 1, Max: math.MaxInt64, Increment: 1, Cache: 1}},
		{"every option", "CREATE SEQUENCE s AS integer INCREMENT 5 MINVALUE 10 MAXVALUE 1000 START 20 CACHE 4 CYCLE",
			SequenceParams{DataType: "integer", Start: 20, Min: 10, Max: 1000, Increment: 5, Cache: 4, Cycle: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ParseOne(tc.sql)
			require.NoError(t, err)
			require.Equal(t, KindCreateSequence, st.Kind())
			assert.Equal(t, tc.want, st.CreatedSequence())
		})
	}
}
