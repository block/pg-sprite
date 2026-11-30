package preflight

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/refusal"
)

func TestCheckPartitionSupport(t *testing.T) {
	plain := PreflightedTable{relkind: "r"}
	require.NoError(t, CheckPartitionSupport(plain, 16, []string{"CREATE INDEX i ON s.t (id)"}))

	parent := PreflightedTable{relkind: "p"}
	err := CheckPartitionSupport(parent, 16, []string{"CREATE INDEX i ON s.t (id)"})
	var unsupported *UnsupportedPartitionedParentError
	require.ErrorAs(t, err, &unsupported)
	assert.Equal(t, PartitionCauseBlockingIndexBuild, unsupported.Cause)

	err = CheckPartitionSupport(parent, 16, []string{"ALTER TABLE s.t THIS IS NOT SQL"})
	require.Error(t, err)
	assert.False(t, errors.As(err, &unsupported), "parse failures are operational errors, not refusals")
}

// The index-build refusals are raised for any statement that builds an index
// on a parent, including an index-building ALTER TABLE such as an inline
// ADD COLUMN ... UNIQUE, which the partitioned builds do not take. Their
// messages therefore name the statements the builds do take, a CREATE INDEX
// and a lone ADD PRIMARY KEY or ADD UNIQUE, and never promise the same
// alternative for the request in hand.
func TestIndexBuildRefusalNamesOnlyTheStatementsTheBuildsTake(t *testing.T) {
	for _, cause := range []PartitionRefusalCause{PartitionCauseBlockingIndexBuild, PartitionCauseConcurrentIndexBuild} {
		msg := (&UnsupportedPartitionedParentError{Cause: cause}).Error()
		assert.Contains(t, msg, "a CREATE INDEX, ADD PRIMARY KEY, or ADD UNIQUE on a partitioned table", string(cause))
		assert.Contains(t, msg, "partition by partition instead", string(cause))
		assert.NotContains(t, msg, "pg-sprite builds the index", string(cause),
			"the message must not promise the build for whatever statement was refused")
	}
}

func TestRefusesPartitionedParentDistinguishesIndexBuilds(t *testing.T) {
	cause, err := RefusesPartitionedParent(16, []string{"CREATE INDEX CONCURRENTLY i ON s.t (id)"})
	require.NoError(t, err)
	assert.Equal(t, PartitionCauseConcurrentIndexBuild, cause)

	cause, err = RefusesPartitionedParent(16, []string{"CREATE INDEX i ON s.t (id)"})
	require.NoError(t, err)
	assert.Equal(t, PartitionCauseBlockingIndexBuild, cause)
}

// Exactly one CREATE INDEX, in any form, is the shape the partitioned index
// build carries; no other step list is, including a CREATE INDEX that has
// company, and a step that does not parse is an error, not a refusal.
func TestRoutesToPartitionedIndexBuild(t *testing.T) {
	for _, sql := range []string{
		"CREATE INDEX i ON s.t (id)",
		"CREATE INDEX CONCURRENTLY i ON s.t (id)",
		"CREATE UNIQUE INDEX i ON ONLY s.t (id)",
		"CREATE INDEX IF NOT EXISTS i ON s.t USING btree (id)",
	} {
		routes, err := RoutesToPartitionedIndexBuild([]string{sql})
		require.NoError(t, err, sql)
		assert.True(t, routes, sql)
	}

	for name, steps := range map[string][]string{
		"no steps":            nil,
		"an ALTER":            {"ALTER TABLE s.t ADD COLUMN c int"},
		"an index adoption":   {"ALTER TABLE s.t ADD CONSTRAINT t_pk PRIMARY KEY USING INDEX ix"},
		"a unique constraint": {"ALTER TABLE s.t ADD CONSTRAINT t_u UNIQUE (id)"},
		"an index with company": {
			"CREATE INDEX i ON s.t (id)",
			"ALTER TABLE s.t ADD COLUMN c int",
		},
		"a sequence of two indexes": {"CREATE INDEX i ON s.t (id)", "CREATE INDEX j ON s.t (c)"},
	} {
		routes, err := RoutesToPartitionedIndexBuild(steps)
		require.NoError(t, err, name)
		assert.False(t, routes, name)
	}

	_, err := RoutesToPartitionedIndexBuild([]string{"CREATE INDEX"})
	require.Error(t, err)
}

// A lone ADD PRIMARY KEY or ADD UNIQUE over columns is the statement the
// partitioned key build carries, named or not and whatever clauses it has,
// so the build's own admission decides the rest. Adopting an index with
// USING INDEX, any other constraint, and a key with company, before or after
// it, are not.
func TestRoutesToPartitionedKeyBuild(t *testing.T) {
	for _, sql := range []string{
		"ALTER TABLE s.t ADD CONSTRAINT t_pkey PRIMARY KEY (id, created_at)",
		"ALTER TABLE s.t ADD CONSTRAINT t_code_key UNIQUE (code, created_at)",
		"ALTER TABLE s.t ADD PRIMARY KEY (id)",
		"ALTER TABLE t ADD CONSTRAINT t_code_key UNIQUE (code) INCLUDE (note)",
	} {
		routes, err := RoutesToPartitionedKeyBuild(sql)
		require.NoError(t, err, sql)
		assert.True(t, routes, sql)
	}

	for name, sql := range map[string]string{
		"an index adoption":         "ALTER TABLE s.t ADD CONSTRAINT t_pkey PRIMARY KEY USING INDEX ix",
		"a check constraint":        "ALTER TABLE s.t ADD CONSTRAINT t_ck CHECK (id > 0)",
		"a key with company":        "ALTER TABLE s.t ADD COLUMN c int, ADD CONSTRAINT t_u UNIQUE (id)",
		"a key first, with company": "ALTER TABLE s.t ADD CONSTRAINT t_u UNIQUE (id), ADD COLUMN c int",
		"two keys":                  "ALTER TABLE s.t ADD CONSTRAINT t_u UNIQUE (id), ADD CONSTRAINT t_v UNIQUE (code)",
		"an inline unique column":   "ALTER TABLE s.t ADD COLUMN c int UNIQUE",
		"a CREATE INDEX":            "CREATE UNIQUE INDEX i ON s.t (id)",
	} {
		routes, err := RoutesToPartitionedKeyBuild(sql)
		require.NoError(t, err, name)
		assert.False(t, routes, name)
	}

	_, err := RoutesToPartitionedKeyBuild("ALTER TABLE")
	require.Error(t, err)
}

// A lone ADD FOREIGN KEY without NOT VALID is the statement the partitioned
// foreign key build carries before PostgreSQL 18, named or not and whatever
// clauses it has, so the build's own admission decides the rest. From 18 the
// planner's NOT VALID then VALIDATE runs on a partitioned table, so nothing
// routes there. A submitted NOT VALID foreign key, another constraint, and a
// foreign key with company do not route.
func TestRoutesToPartitionedForeignKeyBuild(t *testing.T) {
	const named = `
		ALTER TABLE app.events
		    ADD CONSTRAINT events_account_fk
		    FOREIGN KEY (account_id) REFERENCES app.accounts (id)`
	for _, sql := range []string{
		named,
		`ALTER TABLE app.events ADD FOREIGN KEY (account_id) REFERENCES app.accounts (id)`,
		`
		ALTER TABLE app.events
		    ADD CONSTRAINT events_account_fk
		    FOREIGN KEY (account_id, region) REFERENCES app.accounts (id, region)
		    ON DELETE SET NULL (account_id)`,
	} {
		for _, major := range []int{14, 15, 16, 17} {
			routes, err := RoutesToPartitionedForeignKeyBuild(major, sql)
			require.NoError(t, err, sql)
			assert.True(t, routes, "PostgreSQL %d: %s", major, sql)
		}
	}

	routes, err := RoutesToPartitionedForeignKeyBuild(18, named)
	require.NoError(t, err)
	assert.False(t, routes, "PostgreSQL 18 runs NOT VALID then VALIDATE on a partitioned table")

	for name, sql := range map[string]string{
		"a NOT VALID foreign key": `
			ALTER TABLE app.events
			    ADD CONSTRAINT events_account_fk
			    FOREIGN KEY (account_id) REFERENCES app.accounts (id)
			    NOT VALID`,
		"a check constraint": `ALTER TABLE app.events ADD CONSTRAINT events_ck CHECK (account_id > 0)`,
		"a foreign key with company": `
			ALTER TABLE app.events
			    ADD COLUMN note text,
			    ADD CONSTRAINT events_account_fk FOREIGN KEY (account_id) REFERENCES app.accounts (id)`,
		"an inline foreign key column": `ALTER TABLE app.events ADD COLUMN owner_id bigint REFERENCES app.accounts (id)`,
		"a CREATE INDEX":               `CREATE INDEX events_account_idx ON app.events (account_id)`,
	} {
		routes, err := RoutesToPartitionedForeignKeyBuild(16, sql)
		require.NoError(t, err, name)
		assert.False(t, routes, name)
	}

	_, err = RoutesToPartitionedForeignKeyBuild(16, "ALTER TABLE")
	require.Error(t, err)
}

// RF-6: the routing is only an exemption from refusal for the front doors
// that run the partitioned index build. Every step list the routing names is
// still refused by the static policy, so a path that runs the steps instead
// of the build (a forced run, a library caller driving steps directly) is
// refused before its first step, never run as a blocking parent build.
func TestEveryRoutedPartitionedIndexBuildShapeIsRefusedWhenItBypassesTheBuild(t *testing.T) {
	for _, sql := range []string{
		"CREATE INDEX i ON s.t (id)",
		"CREATE UNIQUE INDEX i ON s.t (id)",
		"CREATE INDEX CONCURRENTLY i ON s.t (id)",
		"CREATE INDEX i ON ONLY s.t (id)",
		"CREATE INDEX IF NOT EXISTS i ON s.t (id)",
		"CREATE INDEX ON s.t (id)",
	} {
		routes, err := RoutesToPartitionedIndexBuild([]string{sql})
		require.NoError(t, err, sql)
		require.True(t, routes, sql)
		for _, major := range []int{14, 18} {
			cause, err := RefusesPartitionedParent(major, []string{sql})
			require.NoError(t, err, sql)
			assert.Contains(t, []PartitionRefusalCause{PartitionCauseBlockingIndexBuild, PartitionCauseConcurrentIndexBuild}, cause,
				"%s on version %d must be refused as an index build when it bypasses the build", sql, major)
		}
	}
}

// Every index of a partitioned parent is a partitioned index, and
// PostgreSQL rejects DROP INDEX CONCURRENTLY for one (SQLSTATE 0A000) in
// every supported version, so the concurrent drop is refused while the
// plain drop, the one PostgreSQL accepts, is not this check's to refuse.
func TestRefusesPartitionedParentConcurrentIndexDrop(t *testing.T) {
	for _, major := range []int{14, 15, 16, 17, 18} {
		cause, err := RefusesPartitionedParent(major, []string{"DROP INDEX CONCURRENTLY s.events_name_idx"})
		require.NoError(t, err)
		assert.Equal(t, PartitionCauseConcurrentIndexDrop, cause)

		cause, err = RefusesPartitionedParent(major, []string{"DROP INDEX s.events_name_idx"})
		require.NoError(t, err)
		assert.Empty(t, cause)
	}
}

func TestRefusesPartitionedParentAdoptsExistingIndex(t *testing.T) {
	for _, major := range []int{14, 15, 16, 17, 18} {
		cause, err := RefusesPartitionedParent(major,
			[]string{`ALTER TABLE public.p ADD CONSTRAINT p_pk PRIMARY KEY USING INDEX ix_p_id`})
		require.NoError(t, err)
		require.Equal(t, PartitionCauseIndexAdoption, cause)
	}
}

func TestRefusesPartitionedParentNotValidForeignKeyByServerVersion(t *testing.T) {
	steps := []string{"ALTER TABLE s.t ADD CONSTRAINT t_fk FOREIGN KEY (parent_id) REFERENCES s.parent(id) NOT VALID"}
	cause, err := RefusesPartitionedParent(17, steps)
	require.NoError(t, err)
	assert.Equal(t, PartitionCauseNotValidForeignKey, cause)
	cause, err = RefusesPartitionedParent(18, steps)
	require.NoError(t, err)
	assert.Empty(t, cause)

	checkSteps := []string{"ALTER TABLE s.t ADD CONSTRAINT t_check CHECK (parent_id > 0) NOT VALID"}
	cause, err = RefusesPartitionedParent(14, checkSteps)
	require.NoError(t, err)
	assert.Empty(t, cause)
}

// Every partition cause routes to the class docs/refusal-classes.md decides
// for it: the two index-build causes are a capability boundary, index
// adoption is by design, the NOT VALID foreign key is environmental; every
// answer is a member of refusal.Classes(), and the zero cause — the steps
// are supported — has no class.
func TestEveryPartitionRefusalCauseNamesItsClass(t *testing.T) {
	want := map[PartitionRefusalCause]refusal.Class{
		PartitionCauseConcurrentIndexBuild: refusal.ClassCapabilityBoundary,
		PartitionCauseBlockingIndexBuild:   refusal.ClassCapabilityBoundary,
		PartitionCauseIndexAdoption:        refusal.ClassByDesign,
		PartitionCauseNotValidForeignKey:   refusal.ClassEnvironmental,
		PartitionCauseConcurrentIndexDrop:  refusal.ClassByDesign,
	}
	assert.Len(t, PartitionRefusalCauses(), len(want), "every registered cause has an expected class")
	for _, cause := range PartitionRefusalCauses() {
		assert.Equal(t, want[cause], cause.Class(), "cause %q", cause)
		assert.Contains(t, refusal.Classes(), cause.Class(), "cause %q answers a class refusal.Classes() does not list", cause)
	}
	assert.Empty(t, PartitionRefusalCause("").Class())
	assert.Empty(t, PartitionRefusalCause("not-a-cause").Class())
}

// An ATTACH PARTITION ... FOR VALUES of every strategy routes to the online
// attach. A DEFAULT bound does not, since the attach cannot prove it, and
// neither does any other statement.
func TestRoutesToOnlineAttach(t *testing.T) {
	for sql, want := range map[string]bool{
		`ALTER TABLE app.events ATTACH PARTITION app.e1 FOR VALUES FROM (1) TO (2)`:               true,
		`ALTER TABLE app.events ATTACH PARTITION app.e1 FOR VALUES IN (1, 2)`:                     true,
		`ALTER TABLE app.events ATTACH PARTITION app.e1 FOR VALUES WITH (MODULUS 4, REMAINDER 1)`: true,
		`ALTER TABLE app.events ATTACH PARTITION app.e1 DEFAULT`:                                  false,
		`ALTER TABLE app.events ADD COLUMN note text`:                                             false,
	} {
		got, err := RoutesToOnlineAttach(sql)
		require.NoError(t, err, sql)
		assert.Equal(t, want, got, sql)
	}
}
