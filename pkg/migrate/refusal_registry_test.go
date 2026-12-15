package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// classifiedKey is one refusal key the registry must classify, paired with
// what it produced. Keys are derived from production closed sets, never
// from a list this test maintains on its own.
type classifiedKey struct {
	key     string
	refusal verdict.Refusal
	ok      bool
}

// deriveRefusalKeys walks every closed set the registry is keyed on —
// executor.CreateShapeCauses(), preflight.PartitionRefusalCauses(),
// preflight.CopySwapRefusalCauses(), schemachange.RefusalCauses(), the two
// admission sentinel sets, schemadiff.UnsupportedCauses(), statement.Kinds()
// (with and without CONCURRENTLY,
// and as a statement a desired file may not hold), the desired file's second
// table, and the site walk — and classifies each key through the production
// registry. Admitted statement kinds are returned with ok false and are the
// only keys allowed to be.
func deriveRefusalKeys() (keys []classifiedKey, admitted []string) {
	for _, c := range executor.CreateShapeCauses() {
		r, ok := plan.CreateShapeRefusal(c)
		keys = append(keys, classifiedKey{"create-shape:" + string(c), r, ok})
	}
	for _, c := range preflight.PartitionRefusalCauses() {
		r, ok := partitionRefusal(c)
		keys = append(keys, classifiedKey{"partition:" + string(c), r, ok})
	}
	for _, c := range preflight.CopySwapRefusalCauses() {
		r, ok := copySwapPreflightRefusal(c)
		keys = append(keys, classifiedKey{"copy-swap-preflight:" + string(c), r, ok})
	}
	for _, c := range schemachange.RefusalCauses() {
		r, ok := shadowRefusal(c)
		keys = append(keys, classifiedKey{"shadow:" + string(c), r, ok})
	}
	for _, err := range admissionSentinels() {
		r, ok := admissionRefusal(fmt.Errorf("wrapped: %w", err))
		keys = append(keys, classifiedKey{"admission:" + err.Error(), r, ok})
	}
	for _, err := range partitionedKeySentinels() {
		r, ok := partitionedKeyRefusal(fmt.Errorf("wrapped: %w", err))
		keys = append(keys, classifiedKey{"partitioned-key:" + err.Error(), r, ok})
	}
	for _, err := range partitionedForeignKeySentinels() {
		r, ok := partitionedForeignKeyRefusal(fmt.Errorf("wrapped: %w", err))
		keys = append(keys, classifiedKey{"partitioned-foreign-key:" + err.Error(), r, ok})
	}
	for _, err := range executor.DesiredShapeSentinels() {
		r, ok := desiredShapeRefusal(fmt.Errorf("wrapped: %w", err))
		keys = append(keys, classifiedKey{"desired-shape:" + err.Error(), r, ok})
	}
	for _, c := range schemadiff.UnsupportedCauses() {
		r, ok := desiredPlanRefusal(fmt.Errorf("wrapped: %w", &schemadiff.UnsupportedChangeError{Cause: c}))
		keys = append(keys, classifiedKey{"unsupported-change:" + string(c), r, ok})
	}
	for _, k := range statement.Kinds() {
		r, ok := desiredFileRefusal(fmt.Errorf("statement 2: %w", &statement.DisallowedStatementError{SQL: "-", Kind: k}))
		key := "desired-file:disallowed " + k.String()
		if !ok {
			admitted = append(admitted, key)
			continue
		}
		keys = append(keys, classifiedKey{key, r, ok})
	}
	for _, partition := range []bool{false, true} {
		r, ok := desiredFileRefusal(fmt.Errorf("statement 2: %w", &statement.SecondTableError{SQL: "-", Partition: partition}))
		keys = append(keys, classifiedKey{fmt.Sprintf("desired-file:second-table/partition=%t", partition), r, ok})
	}
	for sentinel, err := range map[error]error{
		statement.ErrEnumTypeAlone: &statement.EnumTypeFileError{SQL: "-"},
		statement.ErrEnumLabel:     statement.ErrEnumLabel,
	} {
		r, ok := desiredFileRefusal(fmt.Errorf("statement 2: %w", err))
		keys = append(keys, classifiedKey{"desired-file:" + sentinel.Error(), r, ok})
	}
	for _, err := range createAdmissionSentinels() {
		r, ok := createAdmissionRefusal(fmt.Errorf("wrapped: %w", err))
		keys = append(keys, classifiedKey{"create-admission:" + err.Error(), r, ok})
	}
	for _, k := range statement.Kinds() {
		for _, concurrent := range []bool{false, true} {
			targets := []statement.IndexTarget{statement.IndexTargetNone}
			if !concurrent && (k == statement.KindDropIndex || k == statement.KindReindex) {
				targets = statement.IndexTargets()
			}
			for _, target := range targets {
				r, ok := gateRefusal(k, concurrent, target)
				key := fmt.Sprintf("gate:%s/concurrent=%t", k, concurrent)
				if len(targets) > 1 {
					key = fmt.Sprintf("%s/target=%s", key, target)
				}
				if !ok {
					admitted = append(admitted, key)
					continue
				}
				keys = append(keys, classifiedKey{key, r, ok})
			}
		}
	}
	for _, s := range siteRefusals() {
		keys = append(keys, classifiedKey{"site:" + s.site, s.refusal, true})
	}
	for _, reason := range planner.Reasons() {
		keys = append(keys, classifiedKey{"route:" + string(reason), plan.RouteRefusal(reason), true})
	}
	keys = append(keys, classifiedKey{"row-security-review", plan.RowSecurityReviewRefusal(), true})
	return keys, admitted
}

// TestRefusalRegistryIsComplete is the RF-7 completeness harness
// (docs/refusal-classes.md): every key the production closed sets name is
// classified with a class in verdict.Classes(), a reason in
// verdict.Reasons(), and an owner exactly when the class is
// no-online-safety-problem; every reason is classified by at least one key;
// and the derivation is pinned against vacuous success.
func TestRefusalRegistryIsComplete(t *testing.T) {
	keys, admitted := deriveRefusalKeys()

	// The deriver must have found the sets: a change to how refusals are
	// constructed cannot make it pass on an empty walk.
	require.NotEmpty(t, executor.CreateShapeCauses())
	require.NotEmpty(t, preflight.PartitionRefusalCauses())
	require.NotEmpty(t, preflight.CopySwapRefusalCauses())
	require.NotEmpty(t, schemachange.RefusalCauses())
	require.NotEmpty(t, admissionSentinels())
	require.NotEmpty(t, createAdmissionSentinels())
	require.NotEmpty(t, executor.DesiredShapeSentinels())
	require.NotEmpty(t, executor.DesiredFileSentinels())
	require.NotEmpty(t, schemadiff.UnsupportedCauses())
	require.NotEmpty(t, siteRefusals())
	require.Greater(t, len(keys), 20, "the walk covers causes, sentinels, kinds, and sites")
	require.ElementsMatch(t, []string{
		"gate:ALTER TABLE/concurrent=false", "gate:ALTER TABLE/concurrent=true",
		"gate:CREATE INDEX/concurrent=false", "gate:CREATE INDEX/concurrent=true",
		"gate:ALTER INDEX RENAME/concurrent=false", "gate:ALTER INDEX RENAME/concurrent=true",
		"gate:ALTER TYPE ADD VALUE/concurrent=false", "gate:ALTER TYPE ADD VALUE/concurrent=true",
		"gate:CREATE TYPE AS ENUM/concurrent=false", "gate:CREATE TYPE AS ENUM/concurrent=true",
		"gate:CREATE EXTENSION/concurrent=false", "gate:CREATE EXTENSION/concurrent=true",
		"gate:CREATE SEQUENCE/concurrent=false", "gate:CREATE SEQUENCE/concurrent=true",
		"desired-file:disallowed CREATE TABLE", "desired-file:disallowed CREATE INDEX",
	}, admitted, "only the admitted kinds may leave the gate and the desired file unclassified")
	for _, sentinel := range []string{
		"create-shape:" + string(executor.CreateShapeIfNotExists),
		"partition:" + string(preflight.PartitionCauseIndexAdoption),
		"copy-swap-preflight:" + string(preflight.CopySwapCauseDiskHeadroom),
		"shadow:" + string(schemachange.CauseStatementConversion),
		"admission:" + executor.ErrIfNotExistsUnsupported.Error(),
		"admission:" + executor.ErrPartitionedForeignKeyUnsupportedShape.Error(),
		"partitioned-foreign-key:" + executor.ErrPartitionedForeignKeyParentConflict.Error(),
		"create-admission:" + executor.ErrDuplicateCreateName.Error(),
		"desired-file:disallowed " + statement.KindCatalogWork.String(),
		"desired-file:second-table/partition=true",
		"unsupported-change:" + string(schemadiff.CauseStorageParameters),
		"unsupported-change:" + string(schemadiff.CauseEnumValueRemoved),
		"desired-file:" + statement.ErrEnumTypeAlone.Error(),
		"desired-file:" + statement.ErrEnumLabel.Error(),
		"gate:" + statement.KindOther.String() + "/concurrent=false",
		"site:plan-incoherent",
		"site:copy-and-swap-not-enabled",
		"site:backend-unavailable/add-column-probe-locked",
	} {
		assert.True(t, hasKey(keys, sentinel), "sentinel key %q missing from the walk", sentinel)
	}

	classified := map[verdict.Reason]bool{}
	for _, k := range keys {
		t.Run(k.key, func(t *testing.T) {
			require.True(t, k.ok, "unclassified refusal key")
			require.False(t, k.refusal.IsZero(), "zero refusal")
			// Re-validate through the general constructor: class, reason,
			// and owner rule.
			_, err := verdict.NewRefusal(k.refusal.Class(), k.refusal.Reason(), k.refusal.Owner())
			require.NoError(t, err)
			_, decided := verdict.AcceptedBlockingDecision(k.refusal)
			require.True(t, decided, "eligibility registry has no explicit decision for class=%q reason=%q cause=%q site=%q",
				k.refusal.Class(), k.refusal.Reason(), k.refusal.Cause(), k.refusal.Site())
			classified[k.refusal.Reason()] = true
		})
	}
	for _, reason := range verdict.Reasons() {
		assert.True(t, classified[reason], "reason %q has no classified key", reason)
	}
}

// The class is a property of the cause, not the reason: the same reason
// classifies differently under different discriminators, and the sentinel
// spelling of a cause agrees with the cause spelling. A registry keyed on
// reason or site alone would fail these.
func TestRefusalRegistryCorrespondence(t *testing.T) {
	class := func(r verdict.Refusal, ok bool) verdict.Class {
		require.True(t, ok)
		return r.Class()
	}
	// unsupported-statement spans four classes.
	assert.Equal(t, verdict.ClassByDesign, class(plan.CreateShapeRefusal(executor.CreateShapeIfNotExists)))
	assert.Equal(t, verdict.ClassCapabilityBoundary, class(plan.CreateShapeRefusal(executor.CreateShapePartitionOf)))
	assert.Equal(t, verdict.ClassInvariantViolation, class(plan.CreateShapeRefusal(executor.CreateShapeMultipleOperations)))
	assert.Equal(t, verdict.ClassNoOnlineSafetyProblem, class(gateRefusal(statement.KindDataChange, false, statement.IndexTargetNone)))
	// unsupported-partitioned-parent spans three.
	assert.Equal(t, verdict.ClassCapabilityBoundary, class(plan.PartitionRefusal(preflight.PartitionCauseConcurrentIndexBuild)))
	assert.Equal(t, verdict.ClassByDesign, class(plan.PartitionRefusal(preflight.PartitionCauseIndexAdoption)))
	assert.Equal(t, verdict.ClassEnvironmental, class(plan.PartitionRefusal(preflight.PartitionCauseNotValidForeignKey)))
	// index-statement: the plain form is refused by design, the concurrent
	// form is the operator's to run.
	assert.Equal(t, verdict.ClassByDesign, class(gateRefusal(statement.KindDropIndex, false, statement.IndexTargetSingleRelation)))
	assert.Equal(t, verdict.ClassNoOnlineSafetyProblem, class(gateRefusal(statement.KindReindex, true, statement.IndexTargetSingleRelation)))
	// Owners: each no-online-safety-problem kind names who runs it.
	for kind, owner := range map[statement.Kind]verdict.Owner{
		statement.KindDataChange:   verdict.OwnerDataChangeRunner,
		statement.KindProvisioning: verdict.OwnerProvisioning,
		statement.KindCatalogWork:  verdict.OwnerDirectOperator,
		statement.KindCreateTable:  verdict.OwnerDeclarativeFrontDoor,
		statement.KindDropIndex:    verdict.OwnerDirectOperator,
	} {
		r, ok := gateRefusal(kind, kind == statement.KindDropIndex, statement.IndexTargetSingleRelation)
		require.True(t, ok, kind)
		assert.Equal(t, owner, r.Owner(), kind)
	}
	r, ok := gateRefusal(statement.KindOther, false, statement.IndexTargetNone)
	require.True(t, ok)
	assert.Equal(t, verdict.ClassCapabilityBoundary, r.Class(), "unnamed grammar is a boundary, not someone else's work")
	assert.Empty(t, r.Owner())

	// Sentinel spellings agree with their cause spellings.
	pairs := createShapeSentinelCauses()
	require.Len(t, pairs, 3)
	for sentinel, cause := range pairs {
		fromSentinel, ok := createAdmissionRefusal(sentinel)
		require.True(t, ok, sentinel)
		fromCause, ok := plan.CreateShapeRefusal(cause)
		require.True(t, ok, cause)
		assert.Equal(t, fromCause, fromSentinel, "%v vs %s", sentinel, cause)
	}
	fromSentinel, ok := admissionRefusal(executor.ErrIfNotExistsUnsupported)
	require.True(t, ok)
	fromCause, _ := plan.CreateShapeRefusal(executor.CreateShapeIfNotExists)
	assert.Equal(t, fromCause, fromSentinel)
}

// The eligible set is pinned from both sides over the same production walk
// the completeness harness uses: exactly the single-relation DROP INDEX and
// REINDEX gate keys and the blocking parent index build are eligible, and
// every other key the closed sets name — the other partition causes, the
// concurrent and multi-relation index forms, every create-shape cause,
// admission sentinel, site refusal, and the route refusal — is ineligible.
// A registry that flipped a sibling cause or dropped a class check would
// change this set.
func TestAcceptedBlockingEligibleRowsArePinned(t *testing.T) {
	keys, _ := deriveRefusalKeys()
	require.NotEmpty(t, keys)

	var eligible []string
	for _, k := range keys {
		if verdict.AcceptedBlockingEligible(k.refusal) {
			eligible = append(eligible, k.key)
		}
	}
	assert.ElementsMatch(t, []string{
		"gate:DROP INDEX/concurrent=false/target=single-relation",
		"gate:REINDEX/concurrent=false/target=single-relation",
		"partition:" + string(preflight.PartitionCauseBlockingIndexBuild),
		"partition:" + string(preflight.PartitionCauseConcurrentIndexDrop),
	}, eligible)

	for _, cause := range preflight.PartitionRefusalCauses() {
		r, ok := partitionRefusal(cause)
		require.True(t, ok, cause)
		wantEligible := cause == preflight.PartitionCauseBlockingIndexBuild || cause == preflight.PartitionCauseConcurrentIndexDrop
		assert.Equal(t, wantEligible, verdict.AcceptedBlockingEligible(r), cause)
	}
	assert.False(t, verdict.AcceptedBlockingEligible(rewriteRequiredRefusal()))
	assert.False(t, verdict.AcceptedBlockingEligible(backendUnavailableRefusal()))
}

// The registry's default arms are fail-closed, not merely undecided: a
// reason, site, or cause outside the vocabulary it enumerates is ineligible
// and reported as undecided, so the completeness harness rejects it. The
// per-class constructors do not validate their reason, which is how a
// vocabulary addition reaches the registry before it is classified.
func TestAcceptedBlockingUnknownKeysFailClosed(t *testing.T) {
	tests := []struct {
		name    string
		refusal verdict.Refusal
	}{
		{"unknown reason", verdict.ByDesign("brand-new-reason")},
		{"unknown site under index-statement", verdict.ByDesign(verdict.ReasonIndexStatement).WithSite("brand-new-site")},
		{"unknown cause under partitioned parent", verdict.CapabilityBoundary(verdict.ReasonUnsupportedPartitionedParent).WithCause("brand-new-cause")},
		{"no cause under partitioned parent", verdict.CapabilityBoundary(verdict.ReasonUnsupportedPartitionedParent)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eligible, decided := verdict.AcceptedBlockingDecision(tc.refusal)
			assert.False(t, eligible)
			assert.False(t, decided)
			assert.False(t, verdict.AcceptedBlockingEligible(tc.refusal))
		})
	}
}

// Each eligible row is keyed on its class as well as its reason and
// discriminator: the same reason and site, or reason and cause, under a
// different class is a decided ineligible key, not an eligible one.
func TestAcceptedBlockingRowsRequireTheirClass(t *testing.T) {
	tests := []struct {
		name    string
		refusal verdict.Refusal
	}{
		{"index site outside by-design",
			verdict.NoOnlineSafetyProblem(verdict.ReasonIndexStatement, verdict.OwnerDirectOperator).
				WithSite(verdict.RefusalSiteIndexSingleRelation)},
		{"parent cause outside capability-boundary",
			verdict.ByDesign(verdict.ReasonUnsupportedPartitionedParent).
				WithCause(verdict.CauseParentBlockingIndexBuild)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eligible, decided := verdict.AcceptedBlockingDecision(tc.refusal)
			assert.False(t, eligible)
			assert.True(t, decided)
		})
	}
}

func TestIndexStatementAcceptedBlockingEligibility(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{"drop one index", "DROP INDEX app.i", true},
		{"reindex index", "REINDEX INDEX app.i", true},
		{"reindex table", "REINDEX TABLE app.t", true},
		{"drop multiple indexes", "DROP INDEX app.i, app.j", false},
		{"reindex schema", "REINDEX SCHEMA app", false},
		{"reindex database", "REINDEX DATABASE app", false},
		{"reindex system", "REINDEX SYSTEM app", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, err := statement.ParseOne(tc.sql)
			require.NoError(t, err)
			r, ok := gateRefusal(st.Kind(), st.Concurrent(), st.IndexTarget())
			require.True(t, ok)
			assert.Equal(t, tc.want, verdict.AcceptedBlockingEligible(r))
		})
	}
}

func TestGateVerdictAcceptedBlockingEligibility(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		want bool
	}{
		{"single relation", "DROP INDEX app.i", true},
		{"multiple relations", "DROP INDEX app.i, app.j", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := statement.ParseOne(tc.sql)
			require.NoError(t, err)
			v, refused := Gate(st)
			require.True(t, refused)
			r, err := v.Refusal()
			require.NoError(t, err)
			assert.Equal(t, tc.want, verdict.AcceptedBlockingEligible(r))

			if tc.want {
				encoded, err := json.Marshal(v)
				require.NoError(t, err)
				var decoded verdict.Verdict
				require.NoError(t, json.Unmarshal(encoded, &decoded))
				decodedRefusal, err := decoded.Refusal()
				require.NoError(t, err)
				assert.False(t, verdict.AcceptedBlockingEligible(decodedRefusal))
			}
		})
	}
}

func TestAcceptedBlockingEligibilityIgnoresRenderedText(t *testing.T) {
	r, ok := gateRefusal(statement.KindDropIndex, false, statement.IndexTargetSingleRelation)
	require.True(t, ok)
	first, err := verdict.Verdict{Detail: "first explanation", SaferIdiom: "first rendering"}.WithRefusal(r).Refusal()
	require.NoError(t, err)
	second, err := verdict.Verdict{Detail: "completely different", SaferIdiom: "different rendering"}.WithRefusal(r).Refusal()
	require.NoError(t, err)

	assert.Equal(t, first, second)
	assert.Equal(t, verdict.AcceptedBlockingEligible(first), verdict.AcceptedBlockingEligible(second))
	assert.True(t, verdict.AcceptedBlockingEligible(first))
}

// Membership and classification are one walk: an error outside the sentinel
// set, or a sentinel wrapped in a step error (execution started), is not an
// admission refusal.
func TestAdmissionRefusalMembership(t *testing.T) {
	_, ok := admissionRefusal(errors.New("connection reset"))
	assert.False(t, ok)
	_, ok = admissionRefusal(nil)
	assert.False(t, ok)
	stepErr := &executor.SequenceStepError{Step: 2, Total: 3, Err: executor.ErrUnsupportedSequenceStep}
	_, ok = admissionRefusal(stepErr)
	assert.False(t, ok, "a step error means execution started")
	_, ok = createAdmissionRefusal(executor.ErrCreateCollision)
	assert.False(t, ok, "a collision is not a shape admission refusal")
	_, ok = createAdmissionRefusal(executor.ErrUnnamedIndex)
	assert.False(t, ok, "an imperative sentinel is not a create-path sentinel")
}

func hasKey(keys []classifiedKey, key string) bool {
	for _, k := range keys {
		if k.key == key {
			return true
		}
	}
	return false
}

func TestRowSecurityRefusalRegistry(t *testing.T) {
	cases := []struct {
		name   string
		cause  error
		reason verdict.Reason
		class  verdict.Class
	}{
		{"privileges", errors.Join(executor.ErrRowSecurityRefused, executor.ErrRowSecurityPrivileges), verdict.ReasonInsufficientPrivileges, verdict.ClassEnvironmental},
		{"unsupported", executor.ErrRowSecurityRefused, verdict.ReasonUnsupportedStatement, verdict.ClassCapabilityBoundary},
		{"missing-table", executor.ErrTableNotFound, verdict.ReasonUnsupportedStatement, verdict.ClassEnvironmental},
		{"missing-schema", preflight.ErrSchemaNotFound, verdict.ReasonUnsupportedStatement, verdict.ClassEnvironmental},
		{"create-privileges", &preflight.PrivilegeError{Tier: preflight.TierCreateTable, Check: "has_schema_privilege(app, CREATE)"}, verdict.ReasonInsufficientPrivileges, verdict.ClassEnvironmental},
		{"create-owner-not-found", preflight.ErrCreateOwnerNotFound, verdict.ReasonInsufficientPrivileges, verdict.ClassEnvironmental},
		{"create-collision", executor.ErrCreateCollision, verdict.ReasonCreateCollision, verdict.ClassEnvironmental},
		{"create-admission", executor.ErrIfNotExistsUnsupported, verdict.ReasonUnsupportedStatement, verdict.ClassByDesign},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refusal, ok := RowSecurityRefusal(fmt.Errorf("wrapped: %w", tc.cause))
			require.True(t, ok)
			v := verdict.Verdict{}.WithRefusal(refusal)
			assert.Equal(t, tc.reason, v.Reason)
			assert.Equal(t, tc.class, v.Class)
		})
	}
	_, ok := RowSecurityRefusal(errors.New("operational failure"))
	assert.False(t, ok)
}

// A desired file that declares one index constraint twice, or holds a
// statement the server rejects as written, is a mistake in the file, so it
// is refused by design; a CREATE TABLE that names a live
// parent, or a TABLESPACE the partitioned index build would not honor, is
// a capability boundary. Both front doors that build a desired
// file, RunDesired and the row-security executor, classify them the same
// way, however deeply the error is wrapped.
func TestDesiredShapeRefusalClasses(t *testing.T) {
	merged := fmt.Errorf("inspect desired row security for public.t: %w",
		fmt.Errorf("%w: table %q, constraint %q", schemadiff.ErrDesiredConstraintMerged, "t", "c2"))
	rejected := fmt.Errorf("plan desired schema: %w", &schemadiff.DesiredStatementError{
		Statement: "CREATE INDEX t_legacy_idx ON t (legacy)",
		Err:       &pgconn.PgError{Code: "42703", Message: `column "legacy" does not exist`},
	})
	// The planner reads a desired TABLESPACE only after the server has
	// loaded the file into the scratch schema, and the server rejects the
	// built-in tablespaces on a partitioned table, so only a tablespace the
	// operator created reaches this refusal. Tests cannot create one on a
	// server they do not run, so the classification is pinned here.
	tablespace := fmt.Errorf("plan desired schema: %w",
		fmt.Errorf("planned statement 2 builds index events_note_idx on a partitioned table, and its desired statement declares TABLESPACE %q: %w",
			"fast", executor.ErrPartitionedIndexTablespace))
	tests := []struct {
		name string
		err  error
		want verdict.Refusal
	}{
		{"a constraint declared twice", merged, verdict.ByDesign(verdict.ReasonUnsupportedStatement)},
		{"a statement the server rejects", rejected, verdict.ByDesign(verdict.ReasonUnsupportedStatement)},
		{"a partition of a live parent", fmt.Errorf("wrapped: %w", schemadiff.ErrDesiredPartitionOf), verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)},
		{"an inheritance child of a live parent", fmt.Errorf("wrapped: %w", schemadiff.ErrDesiredInherits), verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)},
		{"a TABLESPACE on a partitioned table's index", tablespace, verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := desiredShapeRefusal(tt.err)
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
			got, ok = RowSecurityRefusal(tt.err)
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// A statement the server rejected on the scratch schema is the one the
// verdict names, not the file's CREATE TABLE the caller passes as the
// fallback, so a caller keying on the statement points the author at the
// line to fix.
func TestDesiredFileRefusalNamesTheRejectedStatement(t *testing.T) {
	const rejected = "CREATE INDEX t_legacy_idx ON t (legacy)"
	err := fmt.Errorf("plan desired schema: %w", &schemadiff.DesiredStatementError{
		Statement: rejected,
		Err:       &pgconn.PgError{Code: "42703", Message: `column "legacy" does not exist`},
	})

	v, ok := DesiredFileRefusal(err, "CREATE TABLE t (id int PRIMARY KEY)")
	require.True(t, ok)
	assert.Equal(t, rejected, v.Statement)
	assert.Contains(t, v.Detail, `column "legacy" does not exist (SQLSTATE 42703)`)
}
