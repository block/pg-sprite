package schemadiff_test

import (
	"encoding/json"
	"testing"

	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewCommentOnlyKeepsBeforeSnapshot(t *testing.T) {
	oldComment, newComment := "old explanation", "new explanation"
	live := schemadiff.Model{Table: "documents", RowSecurity: schemadiff.RowSecurity{Policies: []schemadiff.Policy{
		{Name: "readers", Command: schemadiff.PolicySelect, Permissive: true, Roles: []string{"public"}, Comment: &oldComment},
	}}}
	desired := live
	desired.RowSecurity.Policies = append([]schemadiff.Policy(nil), live.RowSecurity.Policies...)
	desired.RowSecurity.Policies[0].Comment = &newComment
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	require.Len(t, r.Changes, 1)
	c := r.Changes[0]
	assert.Equal(t, schemadiff.AccessMetadataOnly, c.Impact)
	assert.Equal(t, "old explanation", *c.BeforePolicy.Comment)
	assert.Equal(t, "new explanation", *c.AfterPolicy.Comment)
	oldComment = "mutated"
	live.RowSecurity.Policies[0].Roles[0] = "mutated"
	assert.Equal(t, "old explanation", *c.BeforePolicy.Comment)
	assert.Equal(t, []string{"public"}, c.BeforePolicy.Roles)
}

func TestReviewRemovingForceMayWidenAccess(t *testing.T) {
	live := schemadiff.Model{Table: "documents", RowSecurity: schemadiff.RowSecurity{Enabled: true, Forced: true}}
	desired := live
	desired.RowSecurity.Forced = false
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	require.Len(t, r.Changes, 1)
	assert.Equal(t, schemadiff.SecurityForced, r.Changes[0].Kind)
	assert.Equal(t, schemadiff.AccessMayWiden, r.Changes[0].Impact)
}

func TestReviewRestrictiveToPermissiveMayWidenAccess(t *testing.T) {
	live := schemadiff.Model{Table: "documents", RowSecurity: schemadiff.RowSecurity{Policies: []schemadiff.Policy{
		{Name: "readers", Command: schemadiff.PolicySelect, Roles: []string{"public"}},
	}}}
	desired := live
	desired.RowSecurity.Policies = append([]schemadiff.Policy(nil), live.RowSecurity.Policies...)
	desired.RowSecurity.Policies[0].Permissive = true
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	require.Len(t, r.Changes, 1)
	assert.Equal(t, schemadiff.AccessMayWiden, r.Changes[0].Impact)
}

// Opening a table to anon, Supabase-style: the SELECT policy now grants to
// anon too, and the restrictive policy that denied anon every row is gone.
// Each change lets anon read rows it could not, so both may widen access.
func TestReviewGrantingAnonMayWidenAccess(t *testing.T) {
	yes, no := "true", "false"
	live := schemadiff.Model{Table: "notes", RowSecurity: schemadiff.RowSecurity{Enabled: true, Policies: []schemadiff.Policy{
		{Name: "No anon", Command: schemadiff.PolicyAll, Roles: []string{"anon"}, Using: &no},
		{Name: "Read notes", Command: schemadiff.PolicySelect, Permissive: true, Roles: []string{"authenticated"}, Using: &yes},
	}}}
	desired := schemadiff.Model{Table: "notes", RowSecurity: schemadiff.RowSecurity{Enabled: true, Policies: []schemadiff.Policy{
		{Name: "Read notes", Command: schemadiff.PolicySelect, Permissive: true, Roles: []string{"anon", "authenticated"}, Using: &yes},
	}}}
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	require.Len(t, r.Changes, 2)
	assert.Equal(t, schemadiff.SecurityPolicyRemoved, r.Changes[0].Kind)
	assert.Equal(t, schemadiff.AccessMayWiden, r.Changes[0].Impact)
	assert.Equal(t, schemadiff.SecurityPolicyChanged, r.Changes[1].Kind)
	assert.Equal(t, "Read notes", r.Changes[1].Policy)
	assert.Equal(t, schemadiff.AccessMayWiden, r.Changes[1].Impact)
}

// A restrictive policy that stops applying to a role lets that role past it.
func TestReviewRestrictiveDroppingARoleMayWidenAccess(t *testing.T) {
	no := "false"
	live := schemadiff.Model{Table: "notes", RowSecurity: schemadiff.RowSecurity{Policies: []schemadiff.Policy{
		{Name: "No guests", Command: schemadiff.PolicyAll, Roles: []string{"anon", "guest"}, Using: &no},
	}}}
	desired := live
	desired.RowSecurity.Policies = []schemadiff.Policy{
		{Name: "No guests", Command: schemadiff.PolicyAll, Roles: []string{"guest"}, Using: &no},
	}
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	require.Len(t, r.Changes, 1)
	assert.Equal(t, schemadiff.AccessMayWiden, r.Changes[0].Impact)
}

// A permissive policy granted to PUBLIC already reaches every role, so
// naming one beside it grants nothing new and stays review-required.
func TestReviewNamingARoleBesidePublicNeedsReview(t *testing.T) {
	yes := "true"
	live := schemadiff.Model{Table: "notes", RowSecurity: schemadiff.RowSecurity{Policies: []schemadiff.Policy{
		{Name: "Read notes", Command: schemadiff.PolicySelect, Permissive: true, Roles: []string{"public"}, Using: &yes},
	}}}
	desired := live
	desired.RowSecurity.Policies = []schemadiff.Policy{
		{Name: "Read notes", Command: schemadiff.PolicySelect, Permissive: true, Roles: []string{"anon", "public"}, Using: &yes},
	}
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	require.Len(t, r.Changes, 1)
	assert.Equal(t, schemadiff.AccessReviewRequired, r.Changes[0].Impact)
}

func TestReviewUnsupportedTableComparisonIsExplicit(t *testing.T) {
	live := schemadiff.Model{Table: "documents"}
	desired := live
	desired.Unlogged = true
	r, err := schemadiff.ReviewRowSecurity("public", live, desired)
	require.NoError(t, err)
	assert.False(t, r.TableComparisonComplete)
	assert.NotEmpty(t, r.TableComparisonError)
	assert.Empty(t, r.Changes)
}

func TestReviewAddedPolicyJSONHasNullBefore(t *testing.T) {
	change := schemadiff.SecurityChange{Kind: schemadiff.SecurityPolicyAdded,
		AfterPolicy: &schemadiff.PolicySnapshot{Name: "readers"}}
	raw, err := json.Marshal(change)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Contains(t, fields, "before_policy")
	assert.JSONEq(t, "null", string(fields["before_policy"]))
	require.Contains(t, fields, "after_policy")
	var after schemadiff.PolicySnapshot
	require.NoError(t, json.Unmarshal(fields["after_policy"], &after))
	assert.Equal(t, "readers", after.Name)
}

func TestReviewRemovedPolicyJSONHasNullAfter(t *testing.T) {
	change := schemadiff.SecurityChange{Kind: schemadiff.SecurityPolicyRemoved,
		BeforePolicy: &schemadiff.PolicySnapshot{Name: "readers"}}
	raw, err := json.Marshal(change)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Contains(t, fields, "after_policy")
	assert.JSONEq(t, "null", string(fields["after_policy"]))
	require.Contains(t, fields, "before_policy")
	var before schemadiff.PolicySnapshot
	require.NoError(t, json.Unmarshal(fields["before_policy"], &before))
	assert.Equal(t, "readers", before.Name)
}
