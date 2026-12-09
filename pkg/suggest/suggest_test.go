package suggest_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/lint"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
)

func TestAdviseCleanScriptHasNoSuggestions(t *testing.T) {
	report, err := suggest.Advise(`
		CREATE TABLE t (id bigint PRIMARY KEY);
		ALTER TABLE t ADD COLUMN age int DEFAULT 0;
		CREATE INDEX CONCURRENTLY t_age_idx ON t (age);
	`)
	require.NoError(t, err)
	assert.Equal(t, suggest.FormatVersion, report.FormatVersion)
	assert.Empty(t, report.Suggestions)
}

func TestAdviseEmptyScriptIsClean(t *testing.T) {
	report, err := suggest.Advise("")
	require.NoError(t, err)
	assert.Empty(t, report.Suggestions)
}

func TestAdviseParseFailureIsError(t *testing.T) {
	_, err := suggest.Advise("ALTER TABEL t ADD COLUMN c int")
	require.Error(t, err)
}

func TestAdviseCreateIndexGetsConcurrentRewrite(t *testing.T) {
	report, err := suggest.Advise("CREATE INDEX t_c_idx ON t (c)")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	assert.Equal(t, 1, s.Statement)
	assert.Equal(t, planner.ReasonSaferIdiom, s.Reason)
	require.Len(t, s.Recommended, 1)
	assert.NotEqual(t, s.Original, s.Recommended[0], "the recommendation is the concurrent rewrite")
	assert.Equal(t, planner.ExecutionAutocommit, s.Execution)
	assert.Equal(t,
		[]suggest.Caveat{suggest.CaveatNonTransactional, suggest.CaveatInvalidIndexOnFailure},
		s.Caveats)
	assert.Empty(t, s.Guidance, "a constructed rewrite carries no guidance")
}

func TestAdviseAddCheckGetsNotValidValidateSequence(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE t ADD CONSTRAINT t_age_pos CHECK (age > 0)")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	require.Len(t, s.Recommended, 2, "NOT VALID then VALIDATE")
	assert.Equal(t, planner.ExecutionAutocommit, s.Execution)
	assert.Equal(t,
		[]suggest.Caveat{suggest.CaveatSeparateTransactions, suggest.CaveatValidationScan,
			suggest.CaveatScaffoldConstraintOnFailure},
		s.Caveats)
}

func TestAdviseAddPrimaryKeyGetsUsingIndexSequence(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE t ADD PRIMARY KEY (id)")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	require.Len(t, s.Recommended, 2, "concurrent unique index build then USING INDEX attach")
	assert.Equal(t, planner.ExecutionAutocommit, s.Execution)
	assert.Equal(t,
		[]suggest.Caveat{suggest.CaveatNonTransactional, suggest.CaveatSeparateTransactions,
			suggest.CaveatInvalidIndexOnFailure},
		s.Caveats)
}

func TestAdviseSetNotNullGetsConstraintSequence(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE t ALTER COLUMN c SET NOT NULL")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	require.Len(t, s.Recommended, 4, "add NOT VALID, validate, set not null, drop scaffold")
	assert.Equal(t, planner.ExecutionAutocommit, s.Execution)
	assert.Equal(t,
		[]suggest.Caveat{suggest.CaveatSeparateTransactions, suggest.CaveatValidationScan,
			suggest.CaveatScaffoldConstraintOnFailure},
		s.Caveats)
}

// Statements outside the advisory surface — refusals, table rewrites,
// destructive drops, and forms already safe as written — produce no
// suggestions; they are lint findings, not advice.
func TestAdviseSkipsNonRewritableStatements(t *testing.T) {
	report, err := suggest.Advise(`
		ALTER TABLE t ADD CONSTRAINT no_overlap EXCLUDE USING gist (room WITH =);
		ALTER TABLE t ALTER COLUMN id TYPE bigint;
		ALTER TABLE t DROP COLUMN legacy;
		ALTER TABLE t ADD CONSTRAINT t_fk FOREIGN KEY (o) REFERENCES orders (id) NOT VALID;
	`)
	require.NoError(t, err)
	assert.Empty(t, report.Suggestions)
}

// A multi-operation statement gets no partial rewrite — a rewrite of one
// subcommand of a compound ALTER would be misleading — but it is not
// silent: each risky operation carries split-statement guidance.
func TestAdviseMultiOperationStatementsGetSplitGuidance(t *testing.T) {
	report, err := suggest.Advise(
		"ALTER TABLE t ALTER COLUMN c SET NOT NULL, ADD COLUMN d int")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1, "only the risky operation gets advice")
	s := report.Suggestions[0]
	assert.Equal(t, planner.ReasonSaferIdiom, s.Reason)
	assert.Empty(t, s.Recommended)
	assert.Empty(t, s.Execution)
	assert.Empty(t, s.Caveats)
	assert.Equal(t, suggest.GuidanceSplitStatement, s.Guidance)
}

// ATTACH PARTITION has a safer native pattern the planner cannot construct
// (the proving CHECK depends on the partition bound); the suggestion names
// the manual path instead of staying silent.
func TestAdviseAttachPartitionGetsPrevalidatedCheckGuidance(t *testing.T) {
	report, err := suggest.Advise(
		"ALTER TABLE orders ATTACH PARTITION orders_2026 FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	assert.Empty(t, s.Recommended)
	assert.Equal(t, suggest.GuidancePrevalidatedCheck, s.Guidance)
}

// An inline constraint on ADD COLUMN builds under the ADD COLUMN's ACCESS
// EXCLUSIVE lock; the advice is to split the column addition from an
// online constraint build.
func TestAdviseInlineConstraintGetsAddColumnThenConstraintGuidance(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE t ADD COLUMN email text UNIQUE")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	assert.Empty(t, s.Recommended)
	assert.Equal(t, suggest.GuidanceAddColumnThenConstraint, s.Guidance)
}

// A rename is a brief catalog change with no safer SQL form — the danger is
// to the application, not the database — so the suggestion carries no
// rewrite and names the rollout the application can follow instead.
func TestAdviseRenameGetsApplicationRolloutGuidance(t *testing.T) {
	for name, tc := range map[string]struct {
		sql  string
		want suggest.Guidance
	}{
		"rename column": {"ALTER TABLE users RENAME COLUMN name TO full_name", suggest.GuidanceExpandContractColumn},
		"rename table":  {"ALTER TABLE users RENAME TO accounts", suggest.GuidanceCoordinatedTableRename},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := suggest.Advise(tc.sql)
			require.NoError(t, err)
			require.Len(t, report.Suggestions, 1)
			s := report.Suggestions[0]
			assert.Equal(t, planner.ReasonAppBreakingRename, s.Reason)
			assert.Empty(t, s.Recommended, "no SQL rewrite makes a rename safe for the application")
			assert.Equal(t, tc.want, s.Guidance)
		})
	}
}

// An index rename is invisible to applications, so it draws no suggestion.
func TestAdviseIndexRenameIsSilent(t *testing.T) {
	report, err := suggest.Advise("ALTER INDEX users_email_idx RENAME TO users_email_key")
	require.NoError(t, err)
	assert.Empty(t, report.Suggestions)
}

// An unnamed CHECK or FOREIGN KEY gets the NOT VALID → VALIDATE rewrite
// constructed under the name the server would choose first, which the
// VALIDATE step needs: the advice is runnable SQL, not a manual path.
func TestAdviseUnnamedCheckAndForeignKeyGetTheRewriteUnderTheServerName(t *testing.T) {
	for _, tc := range []struct {
		sql         string
		recommended []string
	}{
		{
			sql: "ALTER TABLE t ADD CHECK (age > 0)",
			recommended: []string{
				"ALTER TABLE t ADD CONSTRAINT t_age_check CHECK (age > 0) NOT VALID",
				`ALTER TABLE "t" VALIDATE CONSTRAINT "t_age_check"`,
			},
		},
		{
			sql: "ALTER TABLE t ADD FOREIGN KEY (o) REFERENCES orders (id)",
			recommended: []string{
				"ALTER TABLE t ADD CONSTRAINT t_o_fkey FOREIGN KEY (o) REFERENCES orders (id) NOT VALID",
				`ALTER TABLE "t" VALIDATE CONSTRAINT "t_o_fkey"`,
			},
		},
	} {
		report, err := suggest.Advise(tc.sql)
		require.NoError(t, err, "statement: %s", tc.sql)
		require.Len(t, report.Suggestions, 1, "statement: %s", tc.sql)
		s := report.Suggestions[0]
		assert.Equal(t, tc.recommended, s.Recommended, "statement: %s", tc.sql)
		assert.Empty(t, s.Guidance, "statement: %s", tc.sql)
	}
}

// Two unnamed CHECKs on one column in one script: running the script, the
// server names the second past the first, so the advice does too and its
// two sequences never collide.
func TestAdviseUnnamedChecksInOneScriptGetDistinctNames(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE t ADD CHECK (qty > 0); ALTER TABLE t ADD CHECK (qty < 100);")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 2)
	assert.Equal(t, []string{
		"ALTER TABLE t ADD CONSTRAINT t_qty_check CHECK (qty > 0) NOT VALID",
		`ALTER TABLE "t" VALIDATE CONSTRAINT "t_qty_check"`,
	}, report.Suggestions[0].Recommended)
	assert.Equal(t, []string{
		"ALTER TABLE t ADD CONSTRAINT t_qty_check1 CHECK (qty < 100) NOT VALID",
		`ALTER TABLE "t" VALIDATE CONSTRAINT "t_qty_check1"`,
	}, report.Suggestions[1].Recommended)
}

// Following add-column-then-constraint literally must not land on a second
// refusal: the plain column add is clean, and the separate, named ADD
// CONSTRAINT the guidance describes gets a constructed rewrite — not
// guidance again. This chains the two hops for the inline forms whose
// counterpart takes the NOT VALID → VALIDATE rewrite and that get no
// rewrite of their own.
func TestAdviseAddColumnGuidanceChainEndsInConstructedRewrite(t *testing.T) {
	for _, tc := range []struct {
		inline string
		named  string
	}{
		{
			inline: "ALTER TABLE t ADD COLUMN x int CHECK (x > 0) NO INHERIT",
			named:  "ALTER TABLE t ADD CONSTRAINT t_x_chk CHECK (x > 0)",
		},
		{
			inline: "ALTER TABLE t ADD COLUMN o bigint REFERENCES orders (id)",
			named:  "ALTER TABLE t ADD CONSTRAINT t_o_fk FOREIGN KEY (o) REFERENCES orders (id)",
		},
	} {
		report, err := suggest.Advise(tc.inline)
		require.NoError(t, err, "statement: %s", tc.inline)
		require.Len(t, report.Suggestions, 1, "statement: %s", tc.inline)
		assert.Equal(t, suggest.GuidanceAddColumnThenConstraint, report.Suggestions[0].Guidance,
			"statement: %s", tc.inline)

		plain, err := suggest.Advise("ALTER TABLE t ADD COLUMN x int")
		require.NoError(t, err)
		assert.Empty(t, plain.Suggestions, "the plain column add needs no advice")

		followed, err := suggest.Advise(tc.named)
		require.NoError(t, err, "statement: %s", tc.named)
		require.Len(t, followed.Suggestions, 1, "statement: %s", tc.named)
		s := followed.Suggestions[0]
		assert.NotEmpty(t, s.Recommended,
			"the named constraint the guidance describes gets a constructed rewrite: %s", tc.named)
		assert.Empty(t, s.Guidance,
			"following the guidance must not produce another manual path: %s", tc.named)
	}
}

// An inline CHECK on ADD COLUMN gets the split as its rewrite: the column
// alone, then the check NOT VALID under the name the server would give it,
// then its validation, with the caveats of the NOT VALID pattern.
func TestAdviseInlineCheckRecommendsTheSplit(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE t ADD COLUMN x int DEFAULT 1 CHECK (x > 0)")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	assert.Equal(t, []string{
		"ALTER TABLE t ADD COLUMN x int DEFAULT 1",
		"ALTER TABLE t ADD CONSTRAINT t_x_check CHECK (x > 0) NOT VALID",
		"ALTER TABLE t VALIDATE CONSTRAINT t_x_check",
	}, s.Recommended)
	assert.Equal(t, planner.ExecutionAutocommit, s.Execution)
	assert.Equal(t, []suggest.Caveat{
		suggest.CaveatSeparateTransactions,
		suggest.CaveatValidationScan,
		suggest.CaveatScaffoldConstraintOnFailure,
	}, s.Caveats)
	assert.Empty(t, s.Guidance)
}

// ManualGuidance is total over every constraint kind the classifier can
// mark safer-idiom: a parser shape that yields a safer-idiom decision with
// no constructed rewrite maps to typed guidance, never an error that costs
// a consumer its whole report.
func TestManualGuidanceCoversEverySaferIdiomConstraintKind(t *testing.T) {
	want := map[statement.ConstraintKind]suggest.Guidance{
		statement.ConstraintPrimaryKey: suggest.GuidanceUniqueIndexThenConstraint,
		statement.ConstraintUnique:     suggest.GuidanceUniqueIndexThenConstraint,
		statement.ConstraintCheck:      suggest.GuidanceNameConstraintThenValidate,
		statement.ConstraintForeignKey: suggest.GuidanceNameConstraintThenValidate,
		statement.ConstraintNotNull:    suggest.GuidanceNotNullScaffold,
	}
	for kind, g := range want {
		got, err := suggest.ManualGuidance(statement.Op{Kind: statement.OpAddConstraint, Constraint: kind}, false)
		require.NoError(t, err, "constraint kind %d", kind)
		assert.Equal(t, g, got, "constraint kind %d", kind)
	}
}

// lint and suggest agree about the same script: every blocking-idiom
// finding has a suggestion for the same statement — a constructed rewrite
// or typed guidance, never silence. This is the workflow contract: lint
// says what is risky, suggest says what to do about it.
func TestAdviseCoversEveryBlockingIdiomLintFinding(t *testing.T) {
	script := `ALTER TABLE orders ALTER COLUMN paid_at SET NOT NULL, ALTER COLUMN shipped_at SET NOT NULL;
ALTER TABLE orders ATTACH PARTITION orders_2026 FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
CREATE INDEX orders_ref_idx ON orders (reference);`

	lintReport, err := lint.Check(script)
	require.NoError(t, err)
	var flagged []int
	for _, f := range lintReport.Findings {
		if f.Code == lint.CodeBlockingIdiom {
			flagged = append(flagged, f.Statement)
		}
	}
	require.Len(t, flagged, 4, "the script exercises the compound, attach, and index paths")

	report, err := suggest.Advise(script)
	require.NoError(t, err)
	var advised []int
	for _, s := range report.Suggestions {
		advised = append(advised, s.Statement)
		hasRewrite := len(s.Recommended) > 0
		hasGuidance := s.Guidance != ""
		assert.True(t, hasRewrite != hasGuidance,
			"statement %d: exactly one of recommended and guidance is present", s.Statement)
	}
	assert.Equal(t, flagged, advised,
		"one suggestion per blocking-idiom finding, in the same statement order")
}

// The concurrent detach suggest recommends for a blocking one carries the
// no-default-partition caveat: PostgreSQL refuses it when the parent has a
// DEFAULT partition, which offline advice cannot see.
func TestAdviseDetachCarriesTheDefaultPartitionCaveat(t *testing.T) {
	report, err := suggest.Advise("ALTER TABLE app.events DETACH PARTITION app.events_2024")
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	s := report.Suggestions[0]
	assert.Equal(t, []string{"ALTER TABLE app.events DETACH PARTITION app.events_2024 CONCURRENTLY"}, s.Recommended)
	assert.Equal(t, []suggest.Caveat{
		suggest.CaveatNonTransactional,
		suggest.CaveatDetachFinalizeOnFailure,
		suggest.CaveatNoDefaultPartition,
	}, s.Caveats)
}

// Every suggestion is complete: a constructed rewrite carries caveats and
// its execution contract, a non-constructible one carries guidance. The
// statements cover every safer-idiom path the planner produces, so an
// unmapped caveat or guidance entry fails here, in CI, not in a consumer's
// report.
func TestAdviseEverySaferIdiomPathIsMapped(t *testing.T) {
	for _, sql := range []string{
		"CREATE INDEX t_c_idx ON t (c)",
		"DROP INDEX t_c_idx",
		"REINDEX INDEX t_c_idx",
		"ALTER TABLE t DETACH PARTITION p",
		"ALTER TABLE t ALTER COLUMN c SET NOT NULL",
		"ALTER TABLE t ADD PRIMARY KEY (id)",
		"ALTER TABLE t ADD CONSTRAINT t_c_key UNIQUE (c)",
		"ALTER TABLE t ADD CONSTRAINT t_age_pos CHECK (age > 0)",
		"ALTER TABLE t ADD CONSTRAINT t_fk FOREIGN KEY (o) REFERENCES orders (id)",
		"ALTER TABLE t ADD CHECK (age > 0)",
		"ALTER TABLE t ADD FOREIGN KEY (o) REFERENCES orders (id)",
		"ALTER TABLE t ATTACH PARTITION p FOR VALUES FROM (1) TO (10)",
		"ALTER TABLE t ADD COLUMN email text UNIQUE",
		"ALTER TABLE t ADD COLUMN age int CHECK (age > 0)",
		"ALTER TABLE t ADD COLUMN age int CHECK (age > 0) NO INHERIT",
		"ALTER TABLE t ALTER COLUMN c SET NOT NULL, ADD COLUMN d int",
		"ALTER TABLE t RENAME COLUMN a TO b",
		"ALTER TABLE t RENAME TO t2",
	} {
		report, err := suggest.Advise(sql)
		require.NoError(t, err, "statement: %s", sql)
		require.NotEmpty(t, report.Suggestions, "statement: %s", sql)
		for _, s := range report.Suggestions {
			if len(s.Recommended) > 0 {
				assert.NotEmpty(t, s.Caveats, "constructed rewrite without caveats: %s", sql)
				assert.Equal(t, planner.ExecutionAutocommit, s.Execution,
					"constructed rewrite without its execution contract: %s", sql)
				assert.Empty(t, s.Guidance, "rewrite and guidance are exclusive: %s", sql)
			} else {
				assert.NotEmpty(t, s.Guidance, "non-constructible advice without guidance: %s", sql)
				assert.Empty(t, s.Caveats, "caveats describe a recommendation: %s", sql)
				assert.Empty(t, s.Execution, "execution describes a recommendation: %s", sql)
			}
		}
	}
}

// Suggestion indexes track the statement position in the script, not the
// suggestion count.
func TestAdviseMultiStatementIndexes(t *testing.T) {
	report, err := suggest.Advise(`
		CREATE TABLE t (id bigint PRIMARY KEY);
		CREATE INDEX t_c_idx ON t (c);
		DROP INDEX t_c_idx;
	`)
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 2)
	assert.Equal(t, 2, report.Suggestions[0].Statement)
	assert.Equal(t, 3, report.Suggestions[1].Statement)
}

// The JSON shape is the automation-facing contract: exact keys, exact
// omissions, suggestions as [] when clean.
func TestReportJSONShape(t *testing.T) {
	report, err := suggest.Advise("CREATE INDEX t_c_idx ON t (c)")
	require.NoError(t, err)
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	recommended, err := json.Marshal(report.Suggestions[0].Recommended)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"format_version": 7,
		"suggestions": [
			{
				"statement": 1,
				"line": 1,
				"column": 1,
				"original": "CREATE INDEX t_c_idx ON t (c)",
				"operation": "CREATE INDEX t_c_idx",
				"reason": "safer-idiom",
				"recommended": `+string(recommended)+`,
				"execution": "autocommit-each-step",
				"caveats": ["non-transactional", "invalid-index-on-failure"]
			}
		]
	}`, string(raw))
}

// A guidance suggestion omits the rewrite-only keys entirely — recommended,
// execution, and caveats are absent, not null or empty.
func TestReportJSONGuidanceShape(t *testing.T) {
	report, err := suggest.Advise(
		"ALTER TABLE orders ATTACH PARTITION orders_2026 FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')")
	require.NoError(t, err)
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.Len(t, report.Suggestions, 1)
	original, err := json.Marshal(report.Suggestions[0].Original)
	require.NoError(t, err)
	operation, err := json.Marshal(report.Suggestions[0].Operation)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"format_version": 7,
		"suggestions": [
			{
				"statement": 1,
				"line": 1,
				"column": 1,
				"original": `+string(original)+`,
				"operation": `+string(operation)+`,
				"reason": "safer-idiom",
				"guidance": "pre-add-validated-check"
			}
		]
	}`, string(raw))
}

func TestReportJSONCleanSuggestionsAreEmptyArray(t *testing.T) {
	report, err := suggest.Advise("CREATE TABLE t (id int)")
	require.NoError(t, err)
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"format_version": 7,
		"suggestions": []
	}`, string(raw))
}

// Every guidance code has its own steps, so no surface falls back to
// printing a bare code where an operator needs the manual path.
func TestManualPathStatesStepsForEveryGuidance(t *testing.T) {
	for _, g := range suggest.Guidances() {
		assert.NotEqual(t, string(g), suggest.ManualPath(g), "guidance %q has no steps", g)
	}
	assert.Equal(t, "not-a-guidance", suggest.ManualPath("not-a-guidance"))
}

// The attach steps name all three proofs that let ATTACH PARTITION skip
// its work: the bound on the child, the exclusion on the DEFAULT
// partition, and the parent's indexes, a unique one backing its
// constraint, since this is the text the CLI's help: line and a refusal
// verdict carry.
func TestManualPathForAttachPartitionNamesEveryProof(t *testing.T) {
	steps := suggest.ManualPath(suggest.GuidancePrevalidatedCheck)
	assert.Contains(t, steps, "validated CHECK matching the partition bound on the child")
	assert.Contains(t, steps, "one excluding it on the DEFAULT partition")
	assert.Contains(t, steps, "build the parent's indexes on the child concurrently")
	assert.Contains(t, steps, "USING INDEX")
}

// The guidance vocabulary is a closed set a consumer validates against, and
// the tests that range over Guidances() cover only what it lists, so the
// list is pinned: a code dropped from it, or added without a format_version
// bump, fails here.
func TestGuidancesIsTheClosedSet(t *testing.T) {
	assert.Equal(t, []suggest.Guidance{
		suggest.GuidanceSplitStatement,
		suggest.GuidanceAddColumnThenConstraint,
		suggest.GuidancePrevalidatedCheck,
		suggest.GuidanceNotNullScaffold,
		suggest.GuidanceNameConstraintThenValidate,
		suggest.GuidanceUniqueIndexThenConstraint,
		suggest.GuidanceExpandContractColumn,
		suggest.GuidanceCoordinatedTableRename,
		suggest.GuidanceCoordinatedConstraintRename,
		suggest.GuidanceAlterColumnTypeInPlace,
		suggest.GuidanceAddIntegerPrimaryKey,
	}, suggest.Guidances())
}
