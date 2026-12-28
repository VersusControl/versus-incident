// Package safegotest finds work that a panic would turn into a stopped
// process: goroutines, timers and stream writers that do not go through
// package safego. It is used by tests only.
package safegotest

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

// Unguarded returns the unguarded places in the Go files under root, except
// tests and the files named in skip (slash-separated, relative to root). Where
// work needs no guard, say why on its line or the one above it:
// // safego:allow <why>.
func Unguarded(root string, skip ...string) ([]string, error) {
	files, err := parse(root, skip)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, file := range files {
		for _, node := range inFile(file.tree) {
			if !file.allowed(node.pos) {
				found = append(found, fmt.Sprintf("%s:%d: %s", file.name, file.line(node.pos), node.fix))
			}
		}
	}
	return found, nil
}

type place struct {
	pos token.Pos
	fix string
}

func inFile(file *ast.File) []place {
	var found []place
	scan := guardScan{names: importNames(file), cancels: cancelNames(file)}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.GoStmt:
			if !scan.isGuard(node.Call) && !scan.startsGuarded(node.Call.Fun) {
				found = append(found, place{node.Pos(), "start this goroutine with safego.Go"})
			}
		case *ast.CallExpr:
			selector, ok := node.Fun.(*ast.SelectorExpr)
			if !ok || len(node.Args) == 0 || scan.isSafego(node) {
				return true
			}
			work := node.Args[len(node.Args)-1]
			switch selector.Sel.Name {
			case "SetBodyStreamWriter", "SendStreamWriter":
				if call, ok := work.(*ast.CallExpr); !ok || !scan.isSafego(call) {
					found = append(found, place{node.Pos(), "wrap this stream writer in safego.Stream"})
				}
			case "AfterFunc":
				if !scan.startsGuarded(work) && !scan.onlyEnds(work) {
					found = append(found, place{node.Pos(), "run this work through safego.AfterFunc or safego.Do"})
				}
			case "Go", "TryGo":
				// An errgroup.Group or a sync.WaitGroup starts a goroutine.
				if len(node.Args) == 1 && !scan.startsGuarded(work) {
					found = append(found, place{node.Pos(), "run this work through safego.Call or safego.Do"})
				}
			}
		}
		return true
	})
	return found
}

type guardScan struct {
	// names maps the name a file imports a package under to its path.
	names map[string]string
	// cancels holds the names the file gives to a context.CancelFunc.
	cancels map[string]bool
}

// startsGuarded reports a function literal whose first statement defers a
// safego recovery, or that only calls safego.
func (scan guardScan) startsGuarded(work ast.Expr) bool {
	literal, ok := work.(*ast.FuncLit)
	if !ok || len(literal.Body.List) == 0 {
		return false
	}
	var only ast.Expr
	switch first := literal.Body.List[0].(type) {
	case *ast.DeferStmt:
		return scan.isSafego(first.Call, "Recover", "Catch")
	case *ast.ExprStmt:
		only = first.X
	case *ast.ReturnStmt:
		if len(first.Results) == 1 {
			only = first.Results[0]
		}
	}
	call, ok := only.(*ast.CallExpr)
	return ok && len(literal.Body.List) == 1 && scan.isGuard(call)
}

// onlyEnds reports work that does nothing but close something or cancel a
// context.
func (scan guardScan) onlyEnds(work ast.Expr) bool {
	switch work := work.(type) {
	case *ast.Ident:
		return scan.cancels[work.Name]
	case *ast.SelectorExpr:
		return work.Sel.Name == "Close" || scan.cancels[work.Sel.Name]
	case *ast.FuncLit:
		if len(work.Body.List) != 1 {
			return false
		}
		var only ast.Expr
		switch statement := work.Body.List[0].(type) {
		case *ast.ExprStmt:
			only = statement.X
		case *ast.AssignStmt:
			only = statement.Rhs[0]
		}
		call, ok := only.(*ast.CallExpr)
		if !ok {
			return false
		}
		_, nested := call.Fun.(*ast.FuncLit)
		return !nested && scan.onlyEnds(call.Fun)
	}
	return false
}

const safegoPath = "github.com/VersusControl/versus-incident/pkg/safego"

// isGuard reports a call to safego that runs the work it is given.
func (scan guardScan) isGuard(call *ast.CallExpr) bool {
	return scan.isSafego(call, "Go", "Do", "Call", "Loop", "AfterFunc")
}

// isSafego reports a call to one of the named functions of safego, or to any
// of them without a name.
func (scan guardScan) isSafego(call *ast.CallExpr, functions ...string) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	from, ok := selector.X.(*ast.Ident)
	return ok && scan.names[from.Name] == safegoPath && (len(functions) == 0 || slices.Contains(functions, selector.Sel.Name))
}

// cancelNames returns the variables, parameters and fields of file that hold a
// context.CancelFunc: those of that type, those a context.With... call
// returns, and other names for one of these.
func cancelNames(file *ast.File) map[string]bool {
	names := importNames(file)
	fromContext := func(node ast.Expr) string {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		if from, ok := selector.X.(*ast.Ident); !ok || names[from.Name] != "context" {
			return ""
		}
		return selector.Sel.Name
	}
	cancels := map[string]bool{}
	add := func(names ...*ast.Ident) {
		for _, name := range names {
			cancels[name.Name] = true
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.Field:
			if fromContext(node.Type) == "CancelFunc" {
				add(node.Names...)
			}
		case *ast.ValueSpec:
			if node.Type != nil && fromContext(node.Type) == "CancelFunc" {
				add(node.Names...)
			}
		case *ast.AssignStmt:
			if len(node.Lhs) == 1 && len(node.Rhs) == 1 {
				// Another name for the same function.
				name, named := node.Lhs[0].(*ast.Ident)
				if from, ok := node.Rhs[0].(*ast.Ident); ok && named && cancels[from.Name] {
					add(name)
				}
				return true
			}
			if len(node.Lhs) != 2 || len(node.Rhs) != 1 {
				return true
			}
			if call, ok := node.Rhs[0].(*ast.CallExpr); ok && strings.HasPrefix(fromContext(call.Fun), "With") {
				if name, ok := node.Lhs[1].(*ast.Ident); ok {
					add(name)
				}
			}
		}
		return true
	})
	return cancels
}
