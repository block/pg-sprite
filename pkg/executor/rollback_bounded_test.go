package executor

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every rollback of an executor transaction goes through rollbackBounded, so
// a new transaction cannot roll back on the caller's context, or on a
// detached one with no cap: the helper's own call is the package's only
// direct Rollback call.
func TestExecutorRollsBackOnlyThroughRollbackBounded(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	calls := map[string]int{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Rollback" {
				calls[f]++
			}
			return true
		})
	}
	assert.Equal(t, map[string]int{"rollback_bounded.go": 1}, calls, "direct Rollback calls per file")
}
