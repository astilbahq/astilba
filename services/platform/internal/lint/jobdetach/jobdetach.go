// Package jobdetach reports context.WithoutCancel in internal/execution outside its detached
// helper. Work detached that way in a job would outlive the job's hard deadline, so River could
// rescue the job while it still ran, and run another beside it.
package jobdetach

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

var Analyzer = &analysis.Analyzer{
	Name: "jobdetach",
	Doc:  "reports context.WithoutCancel in internal/execution outside detached, which keeps a job's hard deadline",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if !strings.HasSuffix(pass.Pkg.Path(), "/internal/execution") {
		return nil, nil
	}
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "detached" {
				continue
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func); ok && fn.Name() == "WithoutCancel" && fn.Pkg() != nil && fn.Pkg().Path() == "context" {
					pass.Reportf(sel.Pos(), "a context detached here would outlive a job's hard deadline, so River could rescue the job while it runs; use detached, detachedFor or detachedUntil")
				}
				return true
			})
		}
	}
	return nil, nil
}
