package executor

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The online attach's steps stop on sentinels of their own, unexported, so
// an adapter learns their cause only from the code. Each is wrapped here the
// way its step wraps it.
func TestOutcomeCodeMapsTheOnlineAttachSteps(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want Code
	}{
		{name: "bound unprovable", err: fmt.Errorf("%w: the key has a composite type", errAttachBoundUnprovable), want: CodeAttachPartitionBoundUnprovable},
		{name: "proof name taken", err: fmt.Errorf("give app.t_2027 the parent's CHECK c: %w", errAttachProofNameTaken), want: CodeAttachPartitionProofNameTaken},
		{name: "rows outside the bound", err: fmt.Errorf("validate the proof on app.t_2027: %w", errAttachProofViolation), want: CodeDataFault},
		{name: "column missing", err: fmt.Errorf("make column \"c\" of app.t_2027 NOT NULL: %w", errAttachColumnMissing), want: CodeAttachPartitionColumnMissing},
		{name: "not-null NOT VALID", err: fmt.Errorf("make column \"c\" of app.t_2027 NOT NULL: %w", errAttachNotNullNotValid), want: CodeAttachPartitionNotNullNotValid},
		{name: "composite column", err: fmt.Errorf("make column \"c\" of app.t_2027 NOT NULL: %w", errAttachColumnRowType), want: CodeAttachPartitionColumnRowType},
		{name: "index unsupported", err: fmt.Errorf("give app.t_2027 the index of t_excl: %w", errAttachIndexUnsupported), want: CodeAttachPartitionIndexUnsupported},
		{name: "proof on a relation that is not a table", err: fmt.Errorf("prove app.t_2027: %w", errAttachProofTableKind), want: CodeAttachPartitionIndexUnsupported},
		{name: "attached under another bound", err: fmt.Errorf("attach app.t_2027: %w", errAttachedUnderAnotherBound), want: CodeAttachPartitionUnderAnotherBound},
		{name: "parent changed", err: fmt.Errorf("%w: rerun", errAttachParentChanged), want: CodeAttachPartitionParentChanged},
		{name: "proof not ready", err: fmt.Errorf("attach app.t_2027: %w", errAttachProofNotReady), want: CodeAttachPartitionNotReady},
		{name: "DEFAULT partition changed", err: fmt.Errorf("attach app.t_2027: %w", errAttachDefaultPartitionChanged), want: CodeAttachPartitionNotReady},
		{name: "proofs not of the bound", err: fmt.Errorf("attach app.t_2027: %w", errAttachProofsNotOfTheBound), want: CodeAttachPartitionNotReady},
		{name: "index not ready", err: fmt.Errorf("attach app.t_2027: %w", errAttachIndexNotReady), want: CodeAttachPartitionNotReady},
		{name: "foreign key not ready", err: fmt.Errorf("attach app.t_2027: %w", errAttachForeignKeyNotReady), want: CodeAttachPartitionNotReady},
		{name: "index incomplete", err: fmt.Errorf("%w: the parent's indexes changed", errAttachIndexIncomplete), want: CodeAttachPartitionNotReady},
		{name: "retype index shape", err: fmt.Errorf("%w: app.t_k backs a constraint", ErrRetypeIndexShape), want: CodePartitionedRetypeIndexShape},
		{name: "retype tree changed", err: fmt.Errorf("%w: partition app.t_2028 is no longer under app.t_k", ErrRetypeTreeChanged), want: CodePartitionedRetypeTreeChanged},
		// The foreign key step runs the partitioned foreign key build's leaf
		// step, whose refusals keep their own codes under the step's wrap.
		{name: "leaf foreign key name taken", err: fmt.Errorf("give app.t_2027 the foreign key t_fk: %w", ErrPartitionedForeignKeyNameTaken), want: CodePartitionedForeignKeyNameTaken},
		// A lost lock voids the step whatever it stopped on.
		{name: "invariant outranks the step", err: fmt.Errorf("%w: %w", ErrInvariantViolation, errAttachProofNotReady), want: CodeInvariantViolation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, OutcomeCode(tt.err))
		})
	}
}

// Every sentinel an attach step declares has a code: sentinelCode or
// attachNotReady names it. A sentinel added to a step without one would
// reach the host as execution-failed, which says to investigate rather than
// what to do.
func TestEveryAttachSentinelHasACode(t *testing.T) {
	fset := token.NewFileSet()
	mapped := map[string]bool{}
	for _, src := range []struct{ file, fn string }{
		{"code.go", "sentinelCode"},
		{"attach_partition.go", "attachNotReady"},
	} {
		file, err := parser.ParseFile(fset, src.file, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		found := false
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != src.fn {
				continue
			}
			found = true
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					mapped[id.Name] = true
				}
				return true
			})
		}
		require.True(t, found, "%s no longer declares %s; update this test", src.file, src.fn)
	}

	files, err := filepath.Glob("attach*.go")
	require.NoError(t, err)
	var sentinels []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				for _, id := range spec.(*ast.ValueSpec).Names {
					if strings.HasPrefix(id.Name, "errAttach") {
						sentinels = append(sentinels, id.Name)
					}
				}
			}
		}
	}
	require.NotEmpty(t, sentinels, "the attach steps declare their sentinels in attach*.go")
	for _, name := range sentinels {
		assert.True(t, mapped[name], "%s has no outcome code: map it in sentinelCode or list it in attachNotReady", name)
	}
}
