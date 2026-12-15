package statement_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// A lone CREATE TABLE ... PARTITION OF reads as the attach of a table of the
// same name to the parent, with the statement's own bound: the tables as
// spelled, schema-qualified or not, and the bound's values unchanged in the
// ATTACH statement it derives.
func TestCreatedPartitionDerivesTheAttach(t *testing.T) {
	for name, tc := range map[string]struct {
		sql    string
		attach statement.AttachPartition
		want   string
	}{
		"a range bound, qualified": {
			sql: `
				CREATE TABLE app.orders_2027
					PARTITION OF app.orders
					FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
			attach: statement.AttachPartition{
				ParentSchema: "app", Parent: "orders", Schema: "app", Name: "orders_2027",
				Bound: statement.PartitionBound{
					Strategy: statement.PartitionByRange,
					Lower:    []statement.BoundDatum{{Kind: statement.BoundValue, Value: "2027-01-01"}},
					Upper:    []statement.BoundDatum{{Kind: statement.BoundValue, Value: "2028-01-01"}},
				},
			},
			want: `ALTER TABLE app.orders ATTACH PARTITION app.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
		},
		"a list bound with NULL, the new table unqualified": {
			sql: `
				CREATE TABLE "Events EU"
					PARTITION OF app.events
					FOR VALUES IN ('eu', NULL)`,
			attach: statement.AttachPartition{
				ParentSchema: "app", Parent: "events", Name: "Events EU",
				Bound: statement.PartitionBound{
					Strategy: statement.PartitionByList,
					List:     []statement.BoundDatum{{Kind: statement.BoundValue, Value: "eu"}, {Kind: statement.BoundNull}},
				},
			},
			want: `ALTER TABLE app.events ATTACH PARTITION "Events EU" FOR VALUES IN ('eu', NULL)`,
		},
		"a hash bound": {
			sql: `
				CREATE TABLE app.accounts_p3
					PARTITION OF app.accounts
					FOR VALUES WITH (MODULUS 8, REMAINDER 3)`,
			attach: statement.AttachPartition{
				ParentSchema: "app", Parent: "accounts", Schema: "app", Name: "accounts_p3",
				Bound: statement.PartitionBound{Strategy: statement.PartitionByHash, Modulus: 8, Remainder: 3},
			},
			want: `ALTER TABLE app.accounts ATTACH PARTITION app.accounts_p3 FOR VALUES WITH (MODULUS 8, REMAINDER 3)`,
		},
		"a range bound with MINVALUE and MAXVALUE": {
			sql: `
				CREATE TABLE app.events_low
					PARTITION OF app.events
					FOR VALUES FROM (MINVALUE, MINVALUE) TO ('2027-02-01', MAXVALUE)`,
			attach: statement.AttachPartition{
				ParentSchema: "app", Parent: "events", Schema: "app", Name: "events_low",
				Bound: statement.PartitionBound{
					Strategy: statement.PartitionByRange,
					Lower:    []statement.BoundDatum{{Kind: statement.BoundMinValue}, {Kind: statement.BoundMinValue}},
					Upper:    []statement.BoundDatum{{Kind: statement.BoundValue, Value: "2027-02-01"}, {Kind: statement.BoundMaxValue}},
				},
			},
			// The deparser spells MINVALUE and MAXVALUE in lower case, which the
			// grammar reads as the same bound.
			want: `ALTER TABLE app.events ATTACH PARTITION app.events_low FOR VALUES FROM (minvalue, minvalue) TO ('2027-02-01', maxvalue)`,
		},
		// A DEFAULT bound carries no values: the attach takes the rows no
		// other partition does.
		"a DEFAULT bound": {
			sql: `
				CREATE TABLE app.orders_other
					PARTITION OF app.orders
					DEFAULT`,
			attach: statement.AttachPartition{
				ParentSchema: "app", Parent: "orders", Schema: "app", Name: "orders_other",
				Bound: statement.PartitionBound{Default: true},
			},
			want: `ALTER TABLE app.orders ATTACH PARTITION app.orders_other DEFAULT`,
		},
		"a range bound of casts": {
			sql: `
				CREATE TABLE app.orders_2027
					PARTITION OF app.orders
					FOR VALUES FROM ('2027-01-01'::date) TO ('2028-01-01'::date)`,
			attach: statement.AttachPartition{
				ParentSchema: "app", Parent: "orders", Schema: "app", Name: "orders_2027",
				Bound: statement.PartitionBound{
					Strategy: statement.PartitionByRange,
					Lower:    []statement.BoundDatum{{Kind: statement.BoundExpression}},
					Upper:    []statement.BoundDatum{{Kind: statement.BoundExpression}},
				},
			},
			// A cast is an expression, which the bound's values do not spell out;
			// the read-back compares its parse tree with the CREATE's instead.
			want: `ALTER TABLE app.orders ATTACH PARTITION app.orders_2027 FOR VALUES FROM ('2027-01-01'::date) TO ('2028-01-01'::date)`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok, err := statement.CreatedPartition(tc.sql)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, tc.attach, got.Attach)
			assert.Equal(t, tc.want, got.AttachSQL)
		})
	}
}

// Every other statement is not a CREATE TABLE ... PARTITION OF, including a
// plain CREATE TABLE and the ATTACH itself.
func TestCreatedPartitionIgnoresOtherStatements(t *testing.T) {
	for _, sql := range []string{
		`CREATE TABLE app.orders (id bigint)`,
		`CREATE TABLE app.orders_copy (LIKE app.orders)`,
		`ALTER TABLE app.orders ATTACH PARTITION app.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
	} {
		_, ok, err := statement.CreatedPartition(sql)
		require.NoError(t, err, sql)
		assert.False(t, ok, sql)
	}
}

// A clause the online create would have to carry to the standalone table
// it builds is refused with ErrCreatePartitionShape: the statement is a
// PARTITION OF, but not one this route runs.
func TestCreatedPartitionRefusesShapesItDoesNotCarry(t *testing.T) {
	for clause, sql := range map[string]string{
		"a column option":       `CREATE TABLE app.orders_2027 PARTITION OF app.orders (status DEFAULT 'old') FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
		"a table constraint":    `CREATE TABLE app.orders_2027 PARTITION OF app.orders (CONSTRAINT qty_small CHECK (qty < 10)) FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
		"IF NOT EXISTS":         `CREATE TABLE IF NOT EXISTS app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
		"UNLOGGED":              `CREATE UNLOGGED TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
		"a sub-partition key":   `CREATE TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') PARTITION BY LIST (region)`,
		"storage parameters":    `CREATE TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') WITH (fillfactor = 70)`,
		"a tablespace":          `CREATE TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') TABLESPACE fast`,
		"an access method":      `CREATE TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') USING heap`,
		"a temporary partition": `CREATE TEMP TABLE orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`,
		// The grammar takes ON COMMIT on a permanent table; only the server's
		// analysis refuses it, so the derivation must not drop it silently.
		"ON COMMIT": `CREATE TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') ON COMMIT DROP`,
		// A foreign partition parses to another node than a CREATE TABLE.
		"a foreign table": `CREATE FOREIGN TABLE app.orders_2027 PARTITION OF app.orders FOR VALUES FROM ('2027-01-01') TO ('2028-01-01') SERVER archive`,
	} {
		t.Run(clause, func(t *testing.T) {
			_, ok, err := statement.CreatedPartition(sql)
			require.ErrorIs(t, err, statement.ErrCreatePartitionShape)
			assert.False(t, ok)
		})
	}
}
