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

// A CREATE SEQUENCE the engine does not run as a plain create stays catalog
// work, and says why: a form the create does not take, an option other than
// the ones it fills in, or a value PostgreSQL itself would refuse.
func TestCreatedSequenceRefusesWhatIsNotAPlainCreate(t *testing.T) {
	cases := []struct {
		sql    string
		reason string
	}{
		{"CREATE TEMP SEQUENCE s", "a temporary sequence lasts only as long as the session"},
		{"CREATE UNLOGGED SEQUENCE s", "UNLOGGED"},
		{"CREATE SEQUENCE IF NOT EXISTS s", "IF NOT EXISTS"},
		{"CREATE SEQUENCE db.public.s", "the sequence's name also names the database"},
		{"CREATE SEQUENCE s OWNED BY t.id", "OWNED BY"},
		{"CREATE SEQUENCE s INCREMENT 2 INCREMENT 3", "increment"},
		{"CREATE SEQUENCE s INCREMENT 0", "INCREMENT"},
		{"CREATE SEQUENCE s CACHE 0", "CACHE 0 must be at least 1"},
		{"CREATE SEQUENCE s AS smallint START 40000", "START 40000 must be between MINVALUE 1 and MAXVALUE 32767"},
		{"CREATE SEQUENCE s AS smallint MINVALUE -40000", "MINVALUE -40000 is out of range for smallint"},
		{"CREATE SEQUENCE s AS integer MAXVALUE 3000000000", "MAXVALUE 3000000000 is out of range for integer"},
		{"CREATE SEQUENCE s MINVALUE 10 MAXVALUE 10", "MINVALUE 10 must be less than MAXVALUE 10"},
		{"CREATE SEQUENCE s MINVALUE 10 START 1", "START 1 must be between MINVALUE 10"},
		{"CREATE SEQUENCE s AS text", "AS must name smallint, integer, or bigint"},
	}
	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			st, err := ParseOne(tc.sql)
			require.NoError(t, err)
			assert.Equal(t, KindCatalogWork, st.Kind())
			assert.Contains(t, st.SequenceRefusal(), tc.reason)
			assert.Zero(t, st.CreatedSequence(), "a refused create carries no parameters")
		})
	}
}
