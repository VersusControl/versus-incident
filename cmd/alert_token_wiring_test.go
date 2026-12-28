package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// The server gets the configured alert tokens. Without them it takes alerts
// from anyone, whatever alert.tokens says.
func TestServerGetsTheAlertTokens(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	ast.Inspect(file, func(node ast.Node) bool {
		options, ok := node.(*ast.CompositeLit)
		if !ok || options.Type == nil || types.ExprString(options.Type) != "httpserver.Options" {
			return true
		}
		for _, element := range options.Elts {
			if field, ok := element.(*ast.KeyValueExpr); ok && types.ExprString(field.Key) == "AlertTokens" {
				found = types.ExprString(field.Value)
			}
		}
		return true
	})
	if found != "cfg.Alert.Tokens" {
		t.Errorf("the server options have AlertTokens %q, want cfg.Alert.Tokens", found)
	}
}
