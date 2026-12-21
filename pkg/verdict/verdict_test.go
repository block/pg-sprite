package verdict

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/refusal"
)

// A verdict with no statement prints no statement line. One with a
// statement names it.
func TestStringPrintsAStatementLineOnlyForAStatement(t *testing.T) {
	v := Verdict{Outcome: OutcomeExecuted, Table: "public.documents"}
	assert.Equal(t, "executed natively\n  table:     public.documents", v.String())
	v.Statement = "ALTER TABLE documents ENABLE ROW LEVEL SECURITY"
	assert.Equal(t, "executed natively\n  table:     public.documents\n  statement: ALTER TABLE documents ENABLE ROW LEVEL SECURITY", v.String())
}

func TestNewRefusalEnforcesRF7(t *testing.T) {
	r, err := NewRefusal(ClassNoOnlineSafetyProblem, ReasonUnsupportedStatement, OwnerDataChangeRunner)
	require.NoError(t, err)
	assert.Equal(t, ClassNoOnlineSafetyProblem, r.Class())
	assert.Equal(t, ReasonUnsupportedStatement, r.Reason())
	assert.Equal(t, OwnerDataChangeRunner, r.Owner())
	assert.False(t, r.IsZero())
	assert.True(t, Refusal{}.IsZero())
	for _, tc := range []struct {
		name   string
		class  Class
		reason Reason
		owner  Owner
	}{
		{"unknown reason", ClassCapabilityBoundary, "unknown", ""},
		{"zero reason", ClassCapabilityBoundary, ReasonNone, ""},
		{"unknown class", "unknown", ReasonUnsupportedStatement, ""},
		{"zero class", "", ReasonUnsupportedStatement, ""},
		{"unknown owner", ClassNoOnlineSafetyProblem, ReasonUnsupportedStatement, "nobody"},
		{"missing owner", ClassNoOnlineSafetyProblem, ReasonUnsupportedStatement, ""},
		{"unexpected owner", ClassByDesign, ReasonUnsupportedStatement, OwnerDirectOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewRefusal(tc.class, tc.reason, tc.owner)
			assert.Error(t, err)
		})
	}
}

func TestAcceptedBlockingVerdictContract(t *testing.T) {
	r := ByDesign(ReasonIndexStatement).WithSite(RefusalSiteIndexSingleRelation)
	v, err := (Verdict{
		Statement:  "DROP INDEX app.orders_created_at_idx",
		Table:      "app.orders",
		SaferIdiom: "DROP INDEX CONCURRENTLY",
	}).WithAcceptedBlocking(r, 3*time.Second, 10*time.Minute)
	require.NoError(t, err)

	assert.Equal(t, OutcomeExecutedWithoutOnlineSafety, v.Outcome)
	gotRefusal, err := v.Refusal()
	require.NoError(t, err)
	assert.Equal(t, r.Class(), gotRefusal.Class())
	assert.Equal(t, r.Reason(), gotRefusal.Reason())
	js, err := v.JSON()
	require.NoError(t, err)
	assert.Equal(t, `{
  "outcome": "executed-without-online-safety",
  "reason": "index-statement",
  "class": "by-design",
  "statement": "DROP INDEX app.orders_created_at_idx",
  "table": "app.orders",
  "safer_idiom": "DROP INDEX CONCURRENTLY",
  "blocking_passthrough": true,
  "lock_timeout": "3s",
  "statement_timeout": "10m"
}`, js)
	assert.Equal(t, `executed without online safety (accepted blocking refusal)
  table:     app.orders
  refusal:   by-design / index-statement
  statement: DROP INDEX app.orders_created_at_idx
  safer:     DROP INDEX CONCURRENTLY
  budgets:   lock 3s, statement 10m`, v.String())
}

func TestAcceptedBlockingVerdictRejectsIllegalStates(t *testing.T) {
	r := ByDesign(ReasonIndexStatement).WithSite(RefusalSiteIndexSingleRelation)
	for _, tc := range []struct {
		name      string
		refusal   Refusal
		lock      time.Duration
		statement time.Duration
	}{
		{"missing refusal", Refusal{}, time.Second, time.Second},
		{"ineligible refusal", CapabilityBoundary(ReasonRewriteRequired), time.Second, time.Second},
		{"zero lock budget", r, 0, time.Second},
		{"negative lock budget", r, -time.Second, time.Second},
		{"zero statement budget", r, time.Second, 0},
		{"negative statement budget", r, time.Second, -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (Verdict{}).WithAcceptedBlocking(tc.refusal, tc.lock, tc.statement)
			assert.ErrorIs(t, err, ErrInvalidAcceptedBlocking)
		})
	}
}

func TestExistingVerdictJSONIsUnchanged(t *testing.T) {
	js, err := (Verdict{Statement: "DROP INDEX app.i", SaferIdiom: "DROP INDEX CONCURRENTLY"}).
		WithRefusal(ByDesign(ReasonIndexStatement)).JSON()
	require.NoError(t, err)
	assert.Equal(t, `{
  "outcome": "refused",
  "reason": "index-statement",
  "class": "by-design",
  "statement": "DROP INDEX app.i",
  "safer_idiom": "DROP INDEX CONCURRENTLY"
}`, js)
	assert.False(t, errors.Is(ErrRefused, ErrAcceptedBlocking))
}

// The per-class constructors agree with NewRefusal: what they build, it
// accepts; and each one's class is the one its name says.
func TestClassConstructorsAgreeWithNewRefusal(t *testing.T) {
	for _, r := range []Refusal{
		CapabilityBoundary(ReasonRewriteRequired),
		NoOnlineSafetyProblem(ReasonUnsupportedStatement, OwnerProvisioning),
		ByDesign(ReasonDestructiveChange),
		Environmental(ReasonTableTooLarge),
		InvariantViolation(ReasonUnsupportedStatement),
	} {
		got, err := NewRefusal(r.Class(), r.Reason(), r.Owner())
		require.NoError(t, err, r.Class())
		assert.Equal(t, r, got)
	}
	assert.Equal(t, ClassCapabilityBoundary, CapabilityBoundary(ReasonRewriteRequired).Class())
	assert.Equal(t, ClassNoOnlineSafetyProblem, NoOnlineSafetyProblem(ReasonUnsupportedStatement, OwnerProvisioning).Class())
	assert.Equal(t, ClassByDesign, ByDesign(ReasonDestructiveChange).Class())
	assert.Equal(t, ClassEnvironmental, Environmental(ReasonTableTooLarge).Class())
	assert.Equal(t, ClassInvariantViolation, InvariantViolation(ReasonUnsupportedStatement).Class())
}

// Every class the core's refusal causes can name is in the verdict
// contract's closed set, so an adapter turning a cause's Class() into a
// refusal verdict converts the value and ParseClass accepts the result: a
// core class added without a place in Classes() fails here. The verdict
// keeps exactly one class of its own, for a statement that never reached
// the engine.
func TestCoreRefusalClassesAreVerdictClasses(t *testing.T) {
	for _, class := range refusal.Classes() {
		parsed, err := ParseClass(string(class))
		require.NoError(t, err, "core refusal class %q is not a verdict class", class)
		assert.Equal(t, Class(class), parsed)
	}
	assert.Len(t, Classes(), len(refusal.Classes())+2, "the verdict adds only no-online-safety-problem and project-rule to the core classes")
	assert.Contains(t, Classes(), ClassNoOnlineSafetyProblem)
	assert.Contains(t, Classes(), ClassProjectRule)
}

func TestWithRefusalStampsOutcomeReasonClassOwner(t *testing.T) {
	v := Verdict{Statement: "GRANT SELECT ON t TO r", Detail: "x"}.
		WithRefusal(NoOnlineSafetyProblem(ReasonUnsupportedStatement, OwnerProvisioning))
	assert.Equal(t, OutcomeRefused, v.Outcome)
	assert.Equal(t, ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, ClassNoOnlineSafetyProblem, v.Class)
	assert.Equal(t, OwnerProvisioning, v.Owner)
	assert.Equal(t, "GRANT SELECT ON t TO r", v.Statement)
	assert.Equal(t, "x", v.Detail)

	// A refusal with no owner leaves the field empty, so it is omitted from JSON.
	v = Verdict{}.WithRefusal(ByDesign(ReasonIndexStatement))
	assert.Empty(t, v.Owner)
	js, err := v.JSON()
	require.NoError(t, err)
	assert.Contains(t, js, `"class": "by-design"`)
	assert.NotContains(t, js, `"owner"`)
}

// A refusal's typed cause is part of its identity, so stamping the refusal
// onto a verdict carries the cause into the JSON; a refusal without a cause
// emits no cause key.
func TestWithRefusalCarriesTypedCause(t *testing.T) {
	withCause := Verdict{}.WithRefusal(
		CapabilityBoundary(ReasonUnsupportedPartitionedParent).WithCause(CauseParentBlockingIndexBuild))
	assert.Equal(t, CauseParentBlockingIndexBuild, withCause.Cause)
	js, err := withCause.JSON()
	require.NoError(t, err)
	assert.Contains(t, js, `"cause": "parent-blocking-index-build"`)

	js, err = Verdict{}.WithRefusal(ByDesign(ReasonIndexStatement)).JSON()
	require.NoError(t, err)
	assert.NotContains(t, js, `"cause"`)
}

// A host offers to accept the DEFAULT partition's write window by matching
// the cause's wire token, so the token is pinned as written, not through the
// constant.
func TestDefaultWriteWindowCauseWireToken(t *testing.T) {
	js, err := Verdict{}.WithRefusal(ByDesign(ReasonUnsupportedStatement).WithCause(CauseDefaultWriteWindow)).JSON()
	require.NoError(t, err)
	assert.Contains(t, js, `"cause": "default-write-window"`)
}

func TestRefusalRoundTripsThroughVerdict(t *testing.T) {
	want := ByDesign(ReasonIndexStatement).
		WithCause(CauseStatementBudget).
		WithSite(RefusalSiteIndexSingleRelation)
	got, err := Verdict{Statement: "GRANT SELECT ON t TO r"}.WithRefusal(want).Refusal()
	require.NoError(t, err)
	assert.Equal(t, want, got)

	caused := CapabilityBoundary(ReasonUnsupportedPartitionedParent).WithCause(CauseParentBlockingIndexBuild)
	got, err = Verdict{}.WithRefusal(caused).Refusal()
	require.NoError(t, err)
	assert.Equal(t, CauseParentBlockingIndexBuild, got.Cause(), "the cause survives the round trip")

	encoded, err := json.Marshal(Verdict{}.WithRefusal(want))
	require.NoError(t, err)
	var decoded Verdict
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	got, err = decoded.Refusal()
	require.NoError(t, err)
	assert.Equal(t, CauseStatementBudget, got.Cause())
	assert.Equal(t, RefusalSite(""), got.Site())

	_, err = Verdict{Outcome: OutcomeExecuted}.Refusal()
	require.Error(t, err, "an executed verdict carries no refusal")

	_, err = Verdict{Outcome: OutcomeRefused, Reason: ReasonTableTooLarge}.Refusal()
	require.Error(t, err, "a refused verdict without a class is not a classified refusal")

	_, err = Verdict{Outcome: OutcomeRefused, Reason: ReasonTableTooLarge, Class: ClassEnvironmental, Owner: OwnerProvisioning}.Refusal()
	require.Error(t, err, "an owner outside no-online-safety-problem violates RF-7")
}

// The in-process fast path validates the proof the same way the decoded
// path validates the JSON fields: a non-zero proof that never passed the
// constructors is rejected rather than returned as-is.
func TestRefusalRejectsUnvalidatedProof(t *testing.T) {
	tests := []struct {
		name  string
		proof Refusal
	}{
		{"site on the zero refusal", Refusal{}.WithSite(RefusalSiteIndexSingleRelation)},
		{"cause on the zero refusal", Refusal{}.WithCause(CauseLockBudget)},
		{"reason outside Reasons()", ByDesign("brand-new-reason")},
		{"owner on a class that carries none", Refusal{class: ClassByDesign, reason: ReasonIndexStatement, owner: OwnerDirectOperator}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, tc.proof.IsZero(), "the fixture must take the in-process path")
			_, err := Verdict{}.WithRefusal(tc.proof).Refusal()
			assert.Error(t, err)
		})
	}
}

// The exported refusal fields are what a consumer reads; the proof is what
// an eligibility decision consumes. A verdict whose fields were rewritten
// after WithRefusal describes a different refusal than it proves, and
// Refusal() refuses to hand out either.
func TestRefusalRejectsFieldsDivergingFromProof(t *testing.T) {
	proof := CapabilityBoundary(ReasonUnsupportedPartitionedParent).WithCause(CauseParentBlockingIndexBuild)
	tests := []struct {
		name   string
		mutate func(*Verdict)
	}{
		{"class", func(v *Verdict) { v.Class = ClassByDesign }},
		{"reason", func(v *Verdict) { v.Reason = ReasonIndexStatement }},
		{"owner", func(v *Verdict) { v.Owner = OwnerDirectOperator }},
		{"cause", func(v *Verdict) { v.Cause = CauseParentConcurrentIndexBuild }},
		{"cause cleared", func(v *Verdict) { v.Cause = CauseNone }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := Verdict{}.WithRefusal(proof)
			_, err := v.Refusal()
			require.NoError(t, err, "the unmodified verdict agrees with its proof")
			tc.mutate(&v)
			_, err = v.Refusal()
			assert.ErrorContains(t, err, "diverge from proof")
		})
	}
}

func TestJSONRoundTrip(t *testing.T) {
	v := Verdict{
		Outcome:    OutcomeRefused,
		Reason:     ReasonBudgetExceeded,
		Statement:  "ALTER TABLE t ALTER COLUMN id TYPE bigint",
		Table:      "t",
		Detail:     "the optimistic attempt exceeded its statement budget",
		SaferIdiom: "ADD CONSTRAINT ... NOT VALID; VALIDATE CONSTRAINT",
		Attempts:   3,
	}
	s, err := v.JSON()
	require.NoError(t, err)

	var got Verdict
	require.NoError(t, json.Unmarshal([]byte(s), &got))
	assert.Equal(t, v, got)
}

func TestJSONRoundTripFailed(t *testing.T) {
	v := Verdict{
		Outcome:       OutcomeFailed,
		Code:          "budget-statement-exceeded",
		Statement:     "ALTER TABLE t ALTER COLUMN v SET NOT NULL",
		Table:         "t",
		FailedStep:    2,
		FailedStepSQL: "ALTER TABLE t VALIDATE CONSTRAINT c",
		ExecutedSQL:   []string{"ALTER TABLE t ADD CONSTRAINT c CHECK (v IS NOT NULL) NOT VALID"},
		Detail:        "step 2 of 4 failed; the committed step's state remains",
	}
	s, err := v.JSON()
	require.NoError(t, err)

	var got Verdict
	require.NoError(t, json.Unmarshal([]byte(s), &got))
	assert.Equal(t, v, got)
}

// The failed verdict's JSON keys are the machine contract automation reads;
// renaming a Go field must not silently rename a key.
func TestFailedJSONKeysArePinned(t *testing.T) {
	s, err := Verdict{
		Outcome:       OutcomeFailed,
		Code:          "execution-failed",
		Statement:     "ALTER TABLE t ALTER COLUMN v SET NOT NULL",
		FailedStep:    2,
		FailedStepSQL: "ALTER TABLE t VALIDATE CONSTRAINT c",
		ExecutedSQL:   []string{"ALTER TABLE t ADD CONSTRAINT c CHECK (v IS NOT NULL) NOT VALID"},
	}.JSON()
	require.NoError(t, err)
	for _, key := range []string{
		`"outcome": "failed"`, `"code"`, `"failed_step"`, `"failed_step_sql"`, `"executed_sql"`,
	} {
		assert.Contains(t, s, key)
	}
}

func TestJSONOmitsEmptyOptionalFields(t *testing.T) {
	s, err := Verdict{Outcome: OutcomeExecuted, Statement: "ALTER TABLE t ADD COLUMN x int"}.JSON()
	require.NoError(t, err)
	assert.NotContains(t, s, "reason")
	assert.NotContains(t, s, "table")
	assert.NotContains(t, s, "safer_idiom")
	assert.NotContains(t, s, "attempts")
	assert.NotContains(t, s, "code")
	assert.NotContains(t, s, "failed_step")
	assert.NotContains(t, s, "abandoned")
	assert.NotContains(t, s, "verification", "a native run made no verification pass")
}

// Abandoned is the field an adapter branches on to tell an abandoned
// data-fault run from a held one, so its wire key and its text line are
// pinned here: present on the abandoned verdict, absent on the held one
// that differs from it only in the field. The CLI's text renderer is held
// equal to String by TestVerdictTextColorWrapsLabelsOnly.
func TestAbandonedVerdictRendersOnlyWhenSet(t *testing.T) {
	held := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "data-fault",
		Statement: "ALTER TABLE t ALTER COLUMN c TYPE varchar(2)",
	}
	abandoned := held
	abandoned.Abandoned = true

	assert.NotContains(t, held.String(), "abandoned:")
	assert.Contains(t, abandoned.String(), "\n  abandoned: ")

	heldJSON, err := held.JSON()
	require.NoError(t, err)
	assert.NotContains(t, heldJSON, "abandoned")
	abandonedJSON, err := abandoned.JSON()
	require.NoError(t, err)
	assert.Contains(t, abandonedJSON, `"abandoned": true`)
}

// Reason and Cause values are the machine contract automation switches on:
// flat kebab-case tokens, no spaces or colons — prose belongs in Detail.
func TestReasonAndCauseTokensAreFlat(t *testing.T) {
	toks := []string{
		string(CauseLockBudget), string(CauseStatementBudget),
		string(CauseParentBlockingIndexBuild), string(CauseParentConcurrentIndexBuild),
		string(CauseParentIndexAdoption), string(CauseParentNotValidForeignKey),
		string(CauseParentConcurrentIndexDrop),
		string(CauseCopyAndSwapNotEnabled), string(CauseCopyAndSwapRunStopped),
		string(CausePartitionedIndexRebuild), string(CauseDefaultWriteWindow),
		string(CauseSlotLagStreamBehind), string(CauseSlotLagWALRetained),
		string(CauseSlotLagWALRetainedHardLimit),
		string(CauseChangedForeignKey), string(CauseColumnFirstForeignKey), string(CauseUndeclarableForeignKey),
		string(CausePinnedRefusedPreview), string(CauseAddColumnProbeLocked), string(CauseIndexNotFound),
		string(CauseRelationNotAnIndex),
	}
	for _, r := range Reasons() {
		toks = append(toks, string(r))
	}
	for _, tok := range toks {
		assert.Regexp(t, `^[a-z0-9]+(-[a-z0-9]+)*$`, tok)
	}
}

// The wire tokens themselves are the contract, not just their shape: a
// renamed token ships a breaking change to every consumer switching on it,
// so the exact strings are pinned here.
func TestReasonsPinsWireTokens(t *testing.T) {
	var got []string
	for _, r := range Reasons() {
		got = append(got, string(r))
	}
	assert.Equal(t, []string{
		"unsupported-statement",
		"index-statement",
		"not-native-safe-table-too-large",
		"insufficient-privileges",
		"unsupported-partitioned-parent",
		"not-native-safe-budget-exceeded",
		"not-native-safe-rewrite-required",
		"backend-unavailable",
		"destructive-change",
		"plan-fingerprint-mismatch",
		"create-collision",
		"declarative-foreign-key",
		"copy-and-swap-refused",
		"run-lock-held",
		"foreign-key-refused",
	}, got)
}

func TestStringExecuted(t *testing.T) {
	s := Verdict{
		Outcome:   OutcomeExecuted,
		Statement: "ALTER TABLE t ADD COLUMN x int",
		Table:     "t",
		Detail:    "committed within budget",
	}.String()
	assert.Contains(t, s, "executed natively")
	assert.Contains(t, s, "table:     t")
	assert.Contains(t, s, "ALTER TABLE t ADD COLUMN x int")
}

// A table created under extension schemas names them beside the statements
// it ran, since those statements resolved names in them.
func TestStringNamesTheExtensionSchemasACreateRanUnder(t *testing.T) {
	s := Verdict{
		Outcome:          OutcomeExecuted,
		Table:            "app.accounts",
		TableCreated:     true,
		ExtensionSchemas: []string{"extensions", "contrib"},
		ExecutedSQL:      []string{"CREATE TABLE app.accounts (id int PRIMARY KEY, email citext NOT NULL)"},
	}.String()
	assert.Contains(t, s, "\n  extension: schemas searched after the table's schema and public: extensions, contrib\n  executed as:")
	assert.NotContains(t, Verdict{Outcome: OutcomeExecuted}.String(), "extension:")
}

func TestStringRefusedIncludesReasonAndIdiom(t *testing.T) {
	s := Verdict{
		Outcome:    OutcomeRefused,
		Reason:     ReasonIndexStatement,
		Statement:  "CREATE INDEX i ON t (c)",
		SaferIdiom: "CREATE INDEX CONCURRENTLY i ON t (c)",
	}.String()
	assert.Contains(t, s, "refused (index-statement)")
	assert.Contains(t, s, "CREATE INDEX CONCURRENTLY")
}

func TestStringFailedIncludesCodeStepAndCommittedPrefix(t *testing.T) {
	s := Verdict{
		Outcome:       OutcomeFailed,
		Code:          "execution-failed",
		Statement:     "ALTER TABLE t ALTER COLUMN v SET NOT NULL",
		Table:         "t",
		FailedStep:    2,
		FailedStepSQL: "ALTER TABLE t VALIDATE CONSTRAINT c",
		ExecutedSQL:   []string{"ALTER TABLE t ADD CONSTRAINT c CHECK (v IS NOT NULL) NOT VALID"},
	}.String()
	assert.Contains(t, s, "failed (execution-failed)")
	assert.Contains(t, s, "failed at: step 2: ALTER TABLE t VALIDATE CONSTRAINT c")
	assert.Contains(t, s, "committed before the failure")
	assert.NotContains(t, s, "executed as:", "a committed prefix is not a completed substitution")
}

// A failed verdict's cause tells apart stops that share one code, so the
// one-line form prints it; a verdict without a cause prints no cause line.
func TestStringIncludesTheCauseWhenSet(t *testing.T) {
	failed := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "slot-lag-exceeded",
		Cause:     CauseSlotLagStreamBehind,
		Statement: "ALTER TABLE t ALTER COLUMN v TYPE bigint",
	}
	assert.Contains(t, failed.String(), "\n  cause:     stream-behind\n")
	failed.Cause = CauseNone
	assert.NotContains(t, failed.String(), "cause:")
}

// A detail of several lines keeps its later lines under its first, so the
// lines read as one field of the verdict.
func TestStringIndentsADetailOfSeveralLines(t *testing.T) {
	s := Verdict{
		Outcome:   OutcomeFailed,
		Code:      "slot-lag-exceeded",
		Statement: "ALTER TABLE t ALTER COLUMN v TYPE bigint",
		Detail:    "stopped: the lead\nthe remedy",
	}.String()
	assert.Contains(t, s, "\n  detail:    stopped: the lead\n             the remedy")
}

func TestStringIncludesAttemptsWhenSet(t *testing.T) {
	v := Verdict{
		Outcome:   OutcomeRefused,
		Reason:    ReasonBudgetExceeded,
		Statement: "ALTER TABLE t ADD COLUMN x int",
		Attempts:  3,
	}
	assert.Contains(t, v.String(), "attempts:  3")

	v.Attempts = 0
	assert.NotContains(t, v.String(), "attempts")
}

// index_usage is part of the verdict contract an orchestrator reads: a zero
// scan count is present, not omitted, because 0 is the evidence the
// operator is asked to confirm, while the times the server did not record
// are absent rather than a zero time.
func TestIndexUsageJSONKeepsAZeroCountAndOmitsUnrecordedTimes(t *testing.T) {
	readAt := time.Date(2026, 10, 28, 9, 30, 0, 0, time.UTC)
	v := Verdict{
		Statement:  "DROP INDEX app.orders_created_idx",
		Table:      "app.orders",
		IndexUsage: &IndexUsage{ReadAt: readAt, Unique: true, TrackCounts: true},
	}.WithRefusal(ByDesign(ReasonDestructiveChange))

	js, err := v.JSON()
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, map[string]any{
		"idx_scan":                    float64(0),
		"read_at":                     "2026-10-28T09:30:00Z",
		"unique":                      true,
		"track_counts":                true,
		"track_counts_off_by_setting": false,
	}, got["index_usage"])

	lastScan := readAt.Add(-time.Hour)
	partitions := 2
	v.IndexUsage.IdxScans = 42
	v.IndexUsage.LastIdxScan = &lastScan
	v.IndexUsage.Partitions = &partitions
	v.IndexUsage.TrackCounts = false
	v.IndexUsage.TrackCountsOffBySetting = true
	assert.Contains(t, v.String(),
		"usage:     42 index scans on this server (replicas not counted) through its partition indexes (2), last 2026-10-28T08:30:00Z, unique, track_counts off, track_counts off for some roles")

	js, err = v.JSON()
	require.NoError(t, err)
	got = nil
	require.NoError(t, json.Unmarshal([]byte(js), &got))
	assert.Equal(t, float64(2), got["index_usage"].(map[string]any)["partitions"], "a partitioned index's leaf count")
}
