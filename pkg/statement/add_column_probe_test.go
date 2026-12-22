package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each added column becomes its own probe on the probe table, keeping what
// decides a rewrite or a NULL fill and dropping the constraints that only
// scan or build an index, and an identity's SEQUENCE NAME. A PRIMARY KEY
// keeps only the NOT NULL it implies. Commands other than ADD COLUMN,
// and generated columns, are left out, and an IF NOT EXISTS is recorded on
// its probe. Each probe's StoreSQL adds the column with its type and
// collation and sets its default, if any, in the same statement, which
// stores the default without evaluating it. A column with a default of
// its own is added with a volatile NULL first, so a domain's default is
// never evaluated, and the stored copy spells each string literal as NULL,
// so no input function runs on it.
func TestAddColumnProbes(t *testing.T) {
	probes, err := AddColumnProbes(
		"ALTER TABLE app.t ADD COLUMN a timestamptz NOT NULL DEFAULT now(), "+
			"ADD COLUMN b int CONSTRAINT b_pos CHECK (b > 0) UNIQUE REFERENCES app.u (id), "+
			"ADD COLUMN c bigint GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME app.c_seq START WITH 10), "+
			"ADD COLUMN IF NOT EXISTS f text DEFAULT 'x', "+
			"ADD COLUMN g bigint PRIMARY KEY, "+
			"ADD COLUMN h text COLLATE \"C\" DEFAULT table_to_xml('app.secrets'::regclass, true, false, '')::text, "+
			"ADD COLUMN e int GENERATED ALWAYS AS (b * 2) STORED, "+
			"ALTER COLUMN d TYPE text",
		"pg_temp", "probe")
	require.NoError(t, err)
	assert.Equal(t, map[string]AddColumnProbe{
		"a": {
			SQL:        "ALTER TABLE pg_temp.probe ADD COLUMN a timestamptz NOT NULL DEFAULT now()",
			StoreSQL:   "ALTER TABLE pg_temp.probe ADD COLUMN a timestamptz DEFAULT CASE WHEN pg_catalog.random() >= 0 THEN NULL::timestamptz END, ALTER COLUMN a SET DEFAULT now()",
			HasDefault: true,
		},
		"b": {
			SQL:      "ALTER TABLE pg_temp.probe ADD COLUMN b int",
			StoreSQL: "ALTER TABLE pg_temp.probe ADD COLUMN b int",
		},
		"c": {
			SQL:      "ALTER TABLE pg_temp.probe ADD COLUMN c bigint GENERATED ALWAYS AS IDENTITY (START 10 )",
			StoreSQL: "ALTER TABLE pg_temp.probe ADD COLUMN c bigint",
		},
		"f": {
			SQL:         "ALTER TABLE pg_temp.probe ADD COLUMN IF NOT EXISTS f text DEFAULT 'x'",
			StoreSQL:    "ALTER TABLE pg_temp.probe ADD COLUMN f text DEFAULT CASE WHEN pg_catalog.random() >= 0 THEN NULL::text END, ALTER COLUMN f SET DEFAULT NULL",
			HasDefault:  true,
			IfNotExists: true,
		},
		"g": {
			SQL:      "ALTER TABLE pg_temp.probe ADD COLUMN g bigint NOT NULL",
			StoreSQL: "ALTER TABLE pg_temp.probe ADD COLUMN g bigint",
		},
		"h": {
			SQL:        `ALTER TABLE pg_temp.probe ADD COLUMN h text DEFAULT (table_to_xml('app.secrets'::regclass, true, false, '')::text) COLLATE "C"`,
			StoreSQL:   `ALTER TABLE pg_temp.probe ADD COLUMN h text DEFAULT CASE WHEN pg_catalog.random() >= 0 THEN NULL::text END COLLATE "C", ALTER COLUMN h SET DEFAULT table_to_xml(NULL::regclass, true, false, NULL)::text`,
			HasDefault: true,
		},
	}, probes)
}

// A column of a type the same change creates is probed with the type's
// bare name, which resolves to the copy the probe creates, when the
// statement qualifies it with the altered table's schema. A type of the
// same name in another schema, or a type the change does not create, keeps
// its qualifier.
func TestAddColumnProbesNamesANewTypeBare(t *testing.T) {
	probes, err := AddColumnProbes(
		"ALTER TABLE app.t ADD COLUMN a app.order_kind DEFAULT 'retail', "+
			"ADD COLUMN b app.order_kind[], "+
			"ADD COLUMN c other.order_kind, "+
			"ADD COLUMN d app.positive_quantity",
		"pg_temp", "probe", "order_kind")
	require.NoError(t, err)
	assert.Equal(t, map[string]AddColumnProbe{
		"a": {
			SQL:        "ALTER TABLE pg_temp.probe ADD COLUMN a order_kind DEFAULT 'retail'",
			StoreSQL:   "ALTER TABLE pg_temp.probe ADD COLUMN a order_kind DEFAULT CASE WHEN pg_catalog.random() >= 0 THEN NULL::order_kind END, ALTER COLUMN a SET DEFAULT NULL",
			HasDefault: true,
		},
		"b": {
			SQL:      "ALTER TABLE pg_temp.probe ADD COLUMN b order_kind[]",
			StoreSQL: "ALTER TABLE pg_temp.probe ADD COLUMN b order_kind[]",
		},
		"c": {
			SQL:      "ALTER TABLE pg_temp.probe ADD COLUMN c other.order_kind",
			StoreSQL: "ALTER TABLE pg_temp.probe ADD COLUMN c other.order_kind",
		},
		"d": {
			SQL:      "ALTER TABLE pg_temp.probe ADD COLUMN d app.positive_quantity",
			StoreSQL: "ALTER TABLE pg_temp.probe ADD COLUMN d app.positive_quantity",
		},
	}, probes)
}

// A column added twice in one statement has no single answer, generated or
// not, so the statement is refused rather than proved by whichever probe
// was built last.
func TestAddColumnProbesRefusesARepeatedColumn(t *testing.T) {
	for _, sql := range []string{
		"ALTER TABLE t ADD COLUMN a int, ADD COLUMN a int DEFAULT 1",
		"ALTER TABLE t ADD COLUMN a int GENERATED ALWAYS AS (1) STORED, ADD COLUMN IF NOT EXISTS a int",
	} {
		_, err := AddColumnProbes(sql, "pg_temp", "probe")
		require.ErrorIs(t, err, ErrRepeatedAddColumn, sql)
		assert.Contains(t, err.Error(), `column "a"`, sql)
	}
}

func TestAddColumnProbesWithoutAnAddedColumn(t *testing.T) {
	probes, err := AddColumnProbes("ALTER TABLE t DROP COLUMN a", "pg_temp", "probe")
	require.NoError(t, err)
	assert.Empty(t, probes)
}

func TestAddColumnProbesRefusesOtherStatements(t *testing.T) {
	_, err := AddColumnProbes("CREATE INDEX i ON t (a)", "pg_temp", "probe")
	require.ErrorIs(t, err, ErrNotAlterTable)
}
