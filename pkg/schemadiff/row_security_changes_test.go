package schemadiff_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/schemadiff"
)

// documents carries three policies: readers is kept, writers is changed,
// and auditors is removed; desired adds editors.
func documentsRowSecurity() (live, desired schemadiff.Model) {
	readers := schemadiff.Policy{Name: "readers", Command: schemadiff.PolicySelect, Permissive: true,
		Roles: []string{"public"}, Using: new("true")}
	writers := schemadiff.Policy{Name: "writers", Command: schemadiff.PolicyInsert, Permissive: true,
		Roles: []string{"app"}, WithCheck: new("(owner = CURRENT_USER)")}
	auditors := schemadiff.Policy{Name: "auditors", Command: schemadiff.PolicySelect, Permissive: true,
		Roles: []string{"audit"}, Using: new("true")}
	live = schemadiff.Model{Table: "documents", RowSecurity: schemadiff.RowSecurity{Enabled: true,
		Policies: []schemadiff.Policy{auditors, readers, writers}}}

	changedWriters := writers
	changedWriters.Roles = []string{"app", "batch"}
	editors := schemadiff.Policy{Name: "editors", Command: schemadiff.PolicyUpdate, Permissive: true,
		Roles: []string{"app"}, Using: new("true")}
	desired = schemadiff.Model{Table: "documents", RowSecurity: schemadiff.RowSecurity{Enabled: true,
		Policies: []schemadiff.Policy{editors, readers, changedWriters}}}
	return live, desired
}

// Only the removed and the changed policy are dropped, and only the changed
// and the added one are created: readers, which matches, is left alone.
func TestRenderRowSecurityChangesReplacesOnlyWhatDiffers(t *testing.T) {
	live, desired := documentsRowSecurity()

	got, err := schemadiff.RenderRowSecurityChanges("app", live, desired)

	require.NoError(t, err)
	assert.Equal(t, []string{
		`DROP POLICY "auditors" ON "app"."documents"`,
		`DROP POLICY "writers" ON "app"."documents"`,
		"CREATE POLICY \"editors\" ON \"app\".\"documents\"\n    AS PERMISSIVE FOR UPDATE TO \"app\"\n    USING (true)",
		"CREATE POLICY \"writers\" ON \"app\".\"documents\"\n    AS PERMISSIVE FOR INSERT TO \"app\", \"batch\"\n    WITH CHECK ((owner = CURRENT_USER))",
	}, got)
}

// A setting that differs is rendered alone, between the drops and the
// creates: FORCE changes here, ENABLE does not.
func TestRenderRowSecurityChangesRendersOnlyTheSettingThatDiffers(t *testing.T) {
	live, _ := documentsRowSecurity()
	desired := live
	desired.RowSecurity.Forced = true

	got, err := schemadiff.RenderRowSecurityChanges("app", live, desired)

	require.NoError(t, err)
	assert.Equal(t, []string{`ALTER TABLE "app"."documents" FORCE ROW LEVEL SECURITY`}, got)
}

// A policy whose definition matches and whose comment differs keeps its
// catalog row: the comment is set alone, and removed with IS NULL.
func TestRenderRowSecurityChangesSetsACommentWithoutReplacingThePolicy(t *testing.T) {
	live, _ := documentsRowSecurity()
	desired := live
	desired.RowSecurity.Policies = append([]schemadiff.Policy(nil), live.RowSecurity.Policies...)
	desired.RowSecurity.Policies[1].Comment = new("who may read")

	got, err := schemadiff.RenderRowSecurityChanges("app", live, desired)
	require.NoError(t, err)
	assert.Equal(t, []string{`COMMENT ON POLICY "readers" ON "app"."documents" IS E'who may read'`}, got)

	got, err = schemadiff.RenderRowSecurityChanges("app", desired, live)
	require.NoError(t, err)
	assert.Equal(t, []string{`COMMENT ON POLICY "readers" ON "app"."documents" IS NULL`}, got)
}

// Matching row security renders nothing.
func TestRenderRowSecurityChangesRendersNothingWhenEverythingMatches(t *testing.T) {
	live, _ := documentsRowSecurity()

	got, err := schemadiff.RenderRowSecurityChanges("app", live, live)

	require.NoError(t, err)
	assert.Empty(t, got)
}
