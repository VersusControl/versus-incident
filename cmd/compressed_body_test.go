package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The server's only HTTP app limits compressed bodies before anything that
// could read one: only panic recovery and the response headers come first.
func TestServerUnpacksBodiesAheadOfEveryRoute(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var apps int
	var first []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			block, ok := node.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for i, stmt := range block.List {
				assign, ok := stmt.(*ast.AssignStmt)
				if !ok || !strings.HasPrefix(types.ExprString(assign.Rhs[0]), "fiber.New(") {
					continue
				}
				apps++
				for _, next := range block.List[i+1:] {
					call, ok := next.(*ast.ExprStmt)
					if !ok || len(first) == 3 {
						break
					}
					first = append(first, types.ExprString(call.X))
				}
			}
			return true
		})
	}
	want := []string{"app.Use(recover.New())", "app.Use(middleware.SecurityHeaders())", "app.Use(middleware.UnpackBody())"}
	if apps != 1 || !slices.Equal(first, want) {
		t.Fatalf("%d apps, the first statements after fiber.New are %q, want one app and %q", apps, first, want)
	}
}
