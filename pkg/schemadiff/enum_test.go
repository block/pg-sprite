package schemadiff

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

func desiredEnum(t *testing.T, sql string) statement.DesiredEnumType {
	t.Helper()
	file, err := statement.ParseDesiredFile(sql)
	require.NoError(t, err)
	enumType, ok := file.EnumType()
	require.True(t, ok)
	return enumType
}

// A label the type lacks is added in its declared position: after every
// live label it is appended, and anywhere else it goes BEFORE the next
// live label, so labels added in one gap keep their declared order.
func TestDiffEnumTypeAddsEachMissingLabelInPlace(t *testing.T) {
	live := EnumType{Schema: "app", Name: "run_status", Labels: []string{"pending", "running", "failed"}}
	cases := []struct {
		name    string
		desired string
		want    []string
	}{
		{
			name:    "matching",
			desired: "CREATE TYPE run_status AS ENUM ('pending', 'running', 'failed')",
		},
		{
			name:    "appended",
			desired: "CREATE TYPE run_status AS ENUM ('pending', 'running', 'failed', 'cancelled', 'timed_out')",
			want: []string{
				`ALTER TYPE app.run_status ADD VALUE 'cancelled'`,
				`ALTER TYPE app.run_status ADD VALUE 'timed_out'`,
			},
		},
		{
			name:    "inserted in the middle",
			desired: "CREATE TYPE run_status AS ENUM ('pending', 'running', 'waiting', 'blocked', 'failed')",
			want: []string{
				`ALTER TYPE app.run_status ADD VALUE 'waiting' BEFORE 'failed'`,
				`ALTER TYPE app.run_status ADD VALUE 'blocked' BEFORE 'failed'`,
			},
		},
		{
			name:    "inserted first, in the middle, and last",
			desired: "CREATE TYPE run_status AS ENUM ('queued', 'pending', 'running', 'it''s waiting', 'failed', 'done')",
			want: []string{
				`ALTER TYPE app.run_status ADD VALUE 'queued' BEFORE 'pending'`,
				`ALTER TYPE app.run_status ADD VALUE 'it''s waiting' BEFORE 'failed'`,
				`ALTER TYPE app.run_status ADD VALUE 'done'`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changes, err := DiffEnumType(live, desiredEnum(t, tc.desired))
			require.NoError(t, err)
			var got []string
			for _, ch := range changes {
				assert.Equal(t, ChangeAddEnumValue, ch.Kind)
				got = append(got, ch.SQL)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// A type with no labels takes every desired label appended in order.
func TestDiffEnumTypeFillsAnEmptyType(t *testing.T) {
	live := EnumType{Schema: "public", Name: "status"}
	changes, err := DiffEnumType(live, desiredEnum(t, "CREATE TYPE status AS ENUM ('a', 'b')"))
	require.NoError(t, err)
	require.Len(t, changes, 2)
	assert.Equal(t, `ALTER TYPE public.status ADD VALUE 'a'`, changes[0].SQL)
	assert.Equal(t, `ALTER TYPE public.status ADD VALUE 'b'`, changes[1].SQL)
}

// A type the schema lacks is created whole: one CREATE TYPE in the target
// schema with every label in declared order, quoted, and not destructive.
func TestCreateEnumTypeCreatesTheDeclaredType(t *testing.T) {
	changes, err := CreateEnumType("app", desiredEnum(t, "CREATE TYPE \"Status\" AS ENUM ('new', 'it''s paid')"))
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, `CREATE TYPE app."Status" AS ENUM ('new', 'it''s paid')`, changes[0].SQL)
	assert.Equal(t, ChangeCreateEnumType, changes[0].Kind)
	assert.False(t, changes[0].Destructive)

	changes, err = CreateEnumType("app", desiredEnum(t, "CREATE TYPE placeholder AS ENUM ()"))
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, `CREATE TYPE app.placeholder AS ENUM ()`, changes[0].SQL)
}

// PostgreSQL cannot drop or move an enum label, so a file that lists a new
// label in place of a live one (a rename it cannot tell from a swap) or
// lists the live labels in another order is refused with its cause, and
// nothing is planned.
func TestDiffEnumTypeRefusesWhatPostgreSQLCannotDo(t *testing.T) {
	live := EnumType{Schema: "app", Name: "member_role", Labels: []string{"owner", "admin", "member"}}
	cases := []struct {
		name    string
		desired string
		cause   UnsupportedCause
		message string
	}{
		{
			name:    "replaced in place",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'administrator', 'member')",
			cause:   CauseEnumValueRemoved,
			message: "enum type app.member_role carries 'admin', which the file no longer lists, and the file lists 'administrator' in its place; " +
				`PostgreSQL cannot drop an enum label, so to rename it run ALTER TYPE "app"."member_role" RENAME VALUE 'admin' TO 'administrator' on the database and plan again, ` +
				"or list both labels in the file to keep 'admin' and add 'administrator'",
		},
		{
			name:    "replaced at the end",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'admin', 'guest')",
			cause:   CauseEnumValueRemoved,
			message: `RENAME VALUE 'member' TO 'guest'`,
		},
		{
			name:    "several replaced in one place",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'editor', 'viewer')",
			cause:   CauseEnumValueRemoved,
			message: "carries ('admin', 'member'), which the file no longer lists, and the file lists ('editor', 'viewer') in their place",
		},
		{
			name:    "reordered",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'member', 'guest', 'admin')",
			cause:   CauseEnumValueReordered,
			message: "sorts its labels as ('owner', 'admin', 'member'), and the file lists them as ('owner', 'member', 'admin')",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changes, err := DiffEnumType(live, desiredEnum(t, tc.desired))
			require.ErrorIs(t, err, ErrUnsupportedChange)
			assert.Empty(t, changes)
			refused, ok := errors.AsType[*UnsupportedChangeError](err)
			require.True(t, ok)
			assert.Equal(t, tc.cause, refused.Cause)
			assert.Contains(t, err.Error(), tc.message)
		})
	}
}

// A live label the file no longer lists, with no new label in its place,
// stays on the type: PostgreSQL cannot drop it, so the diff plans only the
// labels the file adds, and EnumAdvisories names each kept label in live
// order.
func TestDiffEnumTypeKeepsALabelTheFileDropped(t *testing.T) {
	live := EnumType{Schema: "app", Name: "member_role", Labels: []string{"owner", "admin", "member", "guest"}}
	cases := []struct {
		name    string
		desired string
		changes []string
		kept    []string
	}{
		{
			name:    "one label dropped",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'member', 'guest')",
			kept:    []string{"admin"},
		},
		{
			name:    "labels dropped at both ends",
			desired: "CREATE TYPE member_role AS ENUM ('admin', 'member')",
			kept:    []string{"owner", "guest"},
		},
		{
			name:    "a label dropped and another added elsewhere",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'member', 'guest', 'banned')",
			changes: []string{`ALTER TYPE app.member_role ADD VALUE 'banned'`},
			kept:    []string{"admin"},
		},
		{
			name:    "every label still listed",
			desired: "CREATE TYPE member_role AS ENUM ('owner', 'admin', 'member', 'guest')",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desired := desiredEnum(t, tc.desired)
			changes, err := DiffEnumType(live, desired)
			require.NoError(t, err)
			var sql []string
			for _, c := range changes {
				assert.Equal(t, ChangeAddEnumValue, c.Kind)
				sql = append(sql, c.SQL)
			}
			assert.Equal(t, tc.changes, sql)
			var kept []string
			for _, a := range EnumAdvisories(live, desired) {
				assert.Equal(t, AdvisoryEnumLabelKept, a.Kind)
				assert.Empty(t, a.Index)
				kept = append(kept, a.Label)
			}
			assert.Equal(t, tc.kept, kept)
		})
	}
}

// An enum label advisory names its label as the literal a file lists it as,
// quotes doubled, an index advisory names its index, and a renamed column
// names its new name and the old one.
func TestAdvisorySubject(t *testing.T) {
	assert.Equal(t, `label 'it''s'`, Advisory{Kind: AdvisoryEnumLabelKept, Label: "it's"}.Subject())
	assert.Equal(t, `index "orders_idx"`, Advisory{Kind: AdvisoryInvalidIndexUndeclared, Index: "orders_idx"}.Subject())
	assert.Equal(t, `column "memo" (renamed from "note")`,
		Advisory{Kind: AdvisoryRowTypeChange, Column: "memo", PreviousColumn: "note", Change: ColumnRenamed}.Subject())
}

// Diffing one type against another is a caller bug, refused rather than
// diffed.
func TestDiffEnumTypeRefusesAnotherType(t *testing.T) {
	_, err := DiffEnumType(EnumType{Schema: "app", Name: "a"}, desiredEnum(t, "CREATE TYPE b AS ENUM ('x')"))
	require.ErrorIs(t, err, ErrDifferentTypes)
}

// EnumTypeAfter lists every label the type holds once DiffEnumType's
// statements have run: the live labels where they are, each added label
// where its ADD VALUE places it, and a live label the file dropped still on
// the type, since PostgreSQL cannot drop one.
func TestEnumTypeAfterPlacesEachAddedLabel(t *testing.T) {
	live := EnumType{Schema: "app", Name: "run_status", Labels: []string{"pending", "running", "failed"}}
	cases := []struct {
		name    string
		desired string
		want    []string
	}{
		{
			name:    "matching",
			desired: "CREATE TYPE run_status AS ENUM ('pending', 'running', 'failed')",
			want:    []string{"pending", "running", "failed"},
		},
		{
			name:    "inserted first, in the middle, and last",
			desired: "CREATE TYPE run_status AS ENUM ('queued', 'pending', 'running', 'waiting', 'blocked', 'failed', 'done')",
			want:    []string{"queued", "pending", "running", "waiting", "blocked", "failed", "done"},
		},
		{
			name:    "a live label the file dropped",
			desired: "CREATE TYPE run_status AS ENUM ('pending', 'failed', 'it''s done')",
			want:    []string{"pending", "running", "failed", "it's done"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after, err := EnumTypeAfter(live, desiredEnum(t, tc.desired))
			require.NoError(t, err)
			assert.Equal(t, "run_status", after.Name())
			assert.Equal(t, tc.want, after.Labels())
		})
	}
}

// EnumTypeAfter refuses what DiffEnumType refuses: a file whose type the
// live one cannot converge onto has no state after the change.
func TestEnumTypeAfterRefusesWhatDiffEnumTypeRefuses(t *testing.T) {
	live := EnumType{Schema: "app", Name: "run_status", Labels: []string{"pending", "running"}}
	_, err := EnumTypeAfter(live, desiredEnum(t, "CREATE TYPE run_status AS ENUM ('running', 'pending')"))
	var unsupported *UnsupportedChangeError
	require.ErrorAs(t, err, &unsupported)
	assert.Equal(t, CauseEnumValueReordered, unsupported.Cause)

	_, err = EnumTypeAfter(live, desiredEnum(t, "CREATE TYPE other AS ENUM ('pending')"))
	require.ErrorIs(t, err, ErrDifferentTypes)
}
