package schemadiff

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every ErrUnsupportedChange the package returns from the table diff goes
// through unsupported, so it carries a cause a caller can classify. The one
// function allowed to wrap the sentinel itself is the row-security
// comparison, whose refusals are classified by the row-security path. The
// error type's own methods name the sentinel to match it and are skipped.
func TestEveryUnsupportedChangeCarriesACause(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var wrapping []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || isUnsupportedChangeErrorMethod(fn) {
				continue
			}
			if wrapsSentinelOutsideUnsupported(fn.Body) {
				wrapping = append(wrapping, fn.Name.Name)
			}
		}
	}
	slices.Sort(wrapping)
	assert.Equal(t, []string{"DiffWithRowSecurity"}, wrapping)
}

// wrapsSentinelOutsideUnsupported reports whether body names
// ErrUnsupportedChange anywhere other than inside a call to unsupported or
// errors.Is: passed to another call, returned bare, or assigned.
func wrapsSentinelOutsideUnsupported(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && (isCallTo(call, "", "unsupported") || isCallTo(call, "errors", "Is")) {
			return false
		}
		if id, ok := n.(*ast.Ident); ok && id.Name == "ErrUnsupportedChange" {
			found = true
		}
		return true
	})
	return found
}

// isUnsupportedChangeErrorMethod reports a method declared on
// UnsupportedChangeError, by value or pointer receiver.
func isUnsupportedChangeErrorMethod(fn *ast.FuncDecl) bool {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	id, ok := typ.(*ast.Ident)
	return ok && id.Name == "UnsupportedChangeError"
}

func isCallTo(call *ast.CallExpr, pkg, name string) bool {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return pkg == "" && fun.Name == name
	case *ast.SelectorExpr:
		x, ok := fun.X.(*ast.Ident)
		return ok && x.Name == pkg && fun.Sel.Name == name
	}
	return false
}

// Each refusal Diff returns names its cause and still matches the sentinel,
// with the message it has always had.
func TestDiffRefusalsCarryTheirCause(t *testing.T) {
	cases := []struct {
		name    string
		live    func(*Model)
		desired func(*Model)
		cause   UnsupportedCause
	}{
		{"storage parameters", func(*Model) {}, func(m *Model) { m.Options = []string{"fillfactor=70"} }, CauseStorageParameters},
		{"persistence", func(*Model) {}, func(m *Model) { m.Unlogged = true }, CausePersistence},
		{"partition key", func(*Model) {}, func(m *Model) { m.PartitionKey = "RANGE (id)" }, CausePartitionKey},
		{"partition attachment", func(*Model) {}, func(m *Model) { m.IsPartition = true }, CausePartitionAttachment},
		{"added column collation", func(*Model) {}, func(m *Model) {
			m.Columns = append(m.Columns, Column{Name: "code", Type: "text", Collation: `"C"`})
		}, CauseAddedColumnCollation},
		{"added serial column", func(*Model) {}, func(m *Model) {
			m.Columns = append(m.Columns, Column{Name: "seq", Type: "integer", NotNull: true, SequenceDefault: true,
				Default: "nextval('events_seq_seq'::regclass)"})
		}, CauseSerialDefault},
		{"collation change", func(*Model) {}, func(m *Model) { m.Columns[1].Collation = `"C"` }, CauseCollationChange},
		{"compression change", func(*Model) {}, func(m *Model) { m.Columns[1].Compression = "pglz" }, CauseColumnStorage},
		{"storage change", func(m *Model) { m.Columns[1].Storage = "MAIN" }, func(*Model) {}, CauseColumnStorage},
		{"identity change", func(*Model) {}, func(m *Model) { m.Columns[0].Identity = IdentityAlways }, CauseIdentity},
		{"generated change", func(*Model) {}, func(m *Model) { m.Columns[1].Generated = true; m.Columns[1].Default = "'x'::text" }, CauseGenerated},
		{"serial sequence type", func(m *Model) {
			m.Columns[0].SequenceOwned, m.Columns[0].SequenceName = true, "events_id_seq"
			m.Columns[0].Sequence = &SequenceOptions{Type: "integer", Start: 1, Increment: 1, Min: 1, Max: math.MaxInt32, Cache: 1}
		}, func(m *Model) { m.Columns[0].SequenceOwned = true }, CauseSerialSequenceType},
		{"serial with more than one owned sequence", func(m *Model) {
			m.Columns[0].SequenceOwned, m.Columns[0].MultipleOwnedSequences = true, true
		}, func(m *Model) { m.Columns[0].SequenceOwned = true }, CauseSerialSequenceType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live, desired := base(), base()
			tc.live(&live)
			tc.desired(&desired)
			_, err := Diff("public", live, desired)
			require.ErrorIs(t, err, ErrUnsupportedChange)
			refusal, ok := errors.AsType[*UnsupportedChangeError](err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.cause, refusal.Cause)
			assert.True(t, strings.Contains(err.Error(), ErrUnsupportedChange.Error()), err.Error())
			if tc.name == "serial with more than one owned sequence" {
				assert.Nil(t, refusal.SerialSequence, "no one sequence's type was compared")
			}
		})
	}
}

// A collation change names both collations and the declaration that keeps the
// live one, in either direction, so the reader can fix the file from the
// message alone.
func TestDiffCollationChangeNamesTheWayForward(t *testing.T) {
	collated := func(collation string) Model {
		return Model{Table: "codes", Columns: []Column{{Name: "code", Type: "text", Collation: collation}}}
	}

	_, err := Diff("public", collated(`pg_catalog."C"`), collated(""))
	require.ErrorIs(t, err, ErrUnsupportedChange)
	assert.Equal(t, `unsupported schema change: column "code" collation changes from pg_catalog."C" to the type's default, which rewrites the column and rebuilds its indexes; keep COLLATE pg_catalog."C" in the file`, err.Error())

	_, err = Diff("public", collated(""), collated(`pg_catalog."C"`))
	require.ErrorIs(t, err, ErrUnsupportedChange)
	assert.Equal(t, `unsupported schema change: column "code" collation changes from the type's default to pg_catalog."C", which rewrites the column and rebuilds its indexes; keep the column without a COLLATE clause in the file`, err.Error())
}

func TestUnsupportedCausesAreDistinct(t *testing.T) {
	causes := UnsupportedCauses()
	require.NotEmpty(t, causes)
	seen := map[UnsupportedCause]bool{}
	for _, c := range causes {
		assert.NotEmpty(t, c)
		assert.False(t, seen[c], "duplicate cause %q", c)
		seen[c] = true
	}
}

// A refusal built without a message still matches the sentinel and names
// its cause.
func TestUnsupportedChangeErrorZeroMessage(t *testing.T) {
	err := &UnsupportedChangeError{Cause: CausePersistence}
	require.ErrorIs(t, err, ErrUnsupportedChange)
	assert.Equal(t, "unsupported schema change: persistence", err.Error())
}

// A serial column whose sequence type differs from the file's is refused
// with the way forward for its direction: widening runs ALTER SEQUENCE
// first, and says when the column's retype follows; narrowing keeps the
// live sequence in the file, since ALTER SEQUENCE fails once the sequence
// has passed the narrower type's maximum.
func TestDiffSerialSequenceTypeNamesTheWayForward(t *testing.T) {
	serial := func(typ string) Model {
		m := base()
		m.Columns[0].Type, m.Columns[0].SequenceOwned, m.Columns[0].SequenceName = typ, true, "events_id_seq"
		return m
	}
	detail := func(t *testing.T, err error) *SerialSequenceType {
		t.Helper()
		refusal, ok := errors.AsType[*UnsupportedChangeError](err)
		require.True(t, ok, "%v", err)
		return refusal.SerialSequence
	}
	t.Run("serial becomes bigserial", func(t *testing.T) {
		_, err := Diff("public", serial("integer"), serial("bigint"))
		require.ErrorIs(t, err, ErrUnsupportedChange)
		assert.Equal(t, `unsupported schema change: column "id" owns a sequence of type integer, and the file declares it bigserial. Changing a column's type never retypes its sequence, and the next plan changes the column once the sequence is widened. Run ALTER SEQUENCE events_id_seq AS bigint on the target, then plan again`, err.Error())
		assert.Equal(t, &SerialSequenceType{Column: "id", Sequence: "events_id_seq", Live: "integer", Desired: "bigint", DesiredColumn: "bigint", DesiredSerial: "bigserial", Widens: true, ColumnRetyped: true}, detail(t, err))
	})
	// The live column's type can differ from its sequence's, so the refusal
	// names the sequence's type: a bigint column holding a smallint sequence,
	// declared serial, reads as a smallint sequence, never as smallserial.
	t.Run("a serial whose column is wider than its sequence", func(t *testing.T) {
		live := serial("bigint")
		live.Columns[0].Sequence = &SequenceOptions{Type: "smallint"}
		_, err := Diff("public", live, serial("integer"))
		require.ErrorIs(t, err, ErrUnsupportedChange)
		assert.Contains(t, err.Error(), `column "id" owns a sequence of type smallint, and the file declares it serial.`)
		assert.True(t, strings.HasSuffix(err.Error(), "Run ALTER SEQUENCE events_id_seq AS integer on the target, then plan again"), err.Error())
		assert.NotContains(t, err.Error(), "smallserial")
		assert.Equal(t, &SerialSequenceType{Column: "id", Sequence: "events_id_seq", Live: "smallint", Desired: "integer", DesiredColumn: "integer", DesiredSerial: "serial", Widens: true, ColumnRetyped: true}, detail(t, err))
	})
	t.Run("a sequence widened ahead of its column", func(t *testing.T) {
		live := serial("integer")
		live.Columns[0].Sequence = &SequenceOptions{Type: "bigint"}
		_, err := Diff("public", live, serial("integer"))
		require.ErrorIs(t, err, ErrUnsupportedChange)
		assert.Contains(t, err.Error(), "declare the column bigserial in the file")
	})
	t.Run("a column widened ahead of its sequence", func(t *testing.T) {
		live := serial("bigint")
		live.Columns[0].Sequence = &SequenceOptions{Type: "integer"}
		_, err := Diff("public", live, serial("bigint"))
		require.ErrorIs(t, err, ErrUnsupportedChange)
		assert.Equal(t, `unsupported schema change: column "id" owns a sequence of type integer, but the desired column's sequence is bigint, and changing the column's type never retypes its sequence; run ALTER SEQUENCE events_id_seq AS bigint on the target first`, err.Error())
		assert.Equal(t, &SerialSequenceType{Column: "id", Sequence: "events_id_seq", Live: "integer", Desired: "bigint", DesiredColumn: "bigint", DesiredSerial: "bigserial", Widens: true}, detail(t, err))
	})
	// A file can declare the sequence with a type of its own, so the detail
	// carries the column's type apart from the sequence's, and names no
	// serial shorthand, since none declares that pair; the refusal names
	// both types.
	t.Run("an integer column declared with a bigint sequence", func(t *testing.T) {
		desired := serial("integer")
		desired.Columns[0].Sequence = &SequenceOptions{Type: "bigint"}
		_, err := Diff("public", serial("smallint"), desired)
		require.ErrorIs(t, err, ErrUnsupportedChange)
		assert.Contains(t, err.Error(), `column "id" owns a sequence of type smallint, and the file declares it integer with a sequence of type bigint.`)
		assert.NotContains(t, err.Error(), "bigserial")
		assert.Equal(t, &SerialSequenceType{Column: "id", Sequence: "events_id_seq", Live: "smallint", Desired: "bigint", DesiredColumn: "integer", Widens: true, ColumnRetyped: true}, detail(t, err))
	})
	t.Run("bigserial becomes serial", func(t *testing.T) {
		_, err := Diff("public", serial("bigint"), serial("integer"))
		require.ErrorIs(t, err, ErrUnsupportedChange)
		assert.Equal(t, `unsupported schema change: column "id" owns a sequence of type bigint, but the desired column's sequence is integer; declare the column bigserial in the file to keep the live sequence`, err.Error())
		assert.Equal(t, &SerialSequenceType{Column: "id", Sequence: "events_id_seq", Live: "bigint", Desired: "integer", DesiredColumn: "integer", DesiredSerial: "serial", ColumnRetyped: true}, detail(t, err),
			"the column's type differs too, though this refusal keeps the live sequence")
	})
}
