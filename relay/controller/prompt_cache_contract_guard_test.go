package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAdmissionOptionsComeFromPromptCacheContract keeps the flat-tariff opt-in
// owned by promptCacheContract. Every admission site used to build
// quota.AdmissionOptions itself and remember to set IncludeFlatTariff, so a new
// site that forgot it would silently hold a flat-override request without the
// metered cache write. This source check fails when production controller code
// constructs AdmissionOptions or touches IncludeFlatTariff anywhere else.
// Parameter t owns assertions.
func TestAdmissionOptionsComeFromPromptCacheContract(t *testing.T) {
	const owner = "prompt_cache_contract.go"
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var violations []string
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == owner {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		checked++
		ast.Inspect(file, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.CompositeLit:
				if selector, ok := n.Type.(*ast.SelectorExpr); ok && selector.Sel.Name == "AdmissionOptions" {
					violations = append(violations, fset.Position(n.Pos()).String()+": AdmissionOptions literal")
				}
			case *ast.SelectorExpr:
				if n.Sel.Name == "IncludeFlatTariff" {
					violations = append(violations, fset.Position(n.Pos()).String()+": IncludeFlatTariff access")
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "IncludeFlatTariff" {
					violations = append(violations, fset.Position(n.Pos()).String()+": IncludeFlatTariff field")
				}
			}
			return true
		})
	}
	require.Greater(t, checked, 50, "the check must scan the controller package")
	require.Empty(t, violations, "build quota admission options through promptCacheContract.admissionOptions")
}
