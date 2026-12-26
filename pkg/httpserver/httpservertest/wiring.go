// Package httpservertest helps a binary test that it uses pkg/httpserver, and
// uses it in full.
package httpservertest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
)

// ServerOptions reads the Go files of the main package in dir. It fails the
// test unless they make and serve exactly one HTTP server, both with
// pkg/httpserver, and returns the source of every option passed to it by name.
func ServerOptions(t testing.TB, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	options := map[string]string{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.CallExpr:
				calls[types.ExprString(node.Fun)]++
			case *ast.CompositeLit:
				if node.Type == nil || types.ExprString(node.Type) != "httpserver.Options" {
					return true
				}
				for _, element := range node.Elts {
					if field, ok := element.(*ast.KeyValueExpr); ok {
						options[types.ExprString(field.Key)] = types.ExprString(field.Value)
					}
				}
			}
			return true
		})
	}
	for _, shared := range []string{"httpserver.New", "httpserver.Listen"} {
		if calls[shared] != 1 {
			t.Errorf("%s is called %d times, want once", shared, calls[shared])
		}
	}
	for _, own := range []string{"fiber.New", "app.Listen", "app.Listener", "http.ListenAndServe"} {
		if calls[own] != 0 {
			t.Errorf("%s is called %d times, want none: that server would have no timeouts and request limits", own, calls[own])
		}
	}
	return options
}
