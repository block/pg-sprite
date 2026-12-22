package planner_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/planner"
)

// The closed set is complete: every Execution constant declared in
// planner.go is enumerated by Executions(). A consumer refuses an execution
// it does not know against that list, and the plan docs test walks it, so a
// constant missing from it would pass both while consumers never learned of
// it.
func TestExecutionsEnumerateEveryDeclaredExecution(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "planner.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)

	declared := make(map[planner.Execution]struct{})
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if typ, ok := vs.Type.(*ast.Ident); !ok || typ.Name != "Execution" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				require.True(t, ok && lit.Kind == token.STRING, "Execution constants are string literals")
				value, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				declared[planner.Execution(value)] = struct{}{}
			}
		}
	}
	require.Contains(t, declared, planner.ExecutionPartitionedRetype, "planner.go declares the Execution constants")

	enumerated := make(map[planner.Execution]struct{})
	for _, e := range planner.Executions() {
		enumerated[e] = struct{}{}
	}
	assert.Equal(t, declared, enumerated, "Executions() must enumerate exactly the declared Execution constants")
}
