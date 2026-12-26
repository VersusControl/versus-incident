package safegotest

import (
	"fmt"
	"go/ast"
	"go/types"
	"path/filepath"
	"strings"
)

// HeldLocks returns the locks in the Go files under root that a panic would
// leave held: a Lock or RLock with no deferred unlock, and before its unlock a
// call that may panic. The next caller of such a lock waits for ever.
//
// A call may panic unless it is on a short list of harmless ones, or it is to
// functions of the same package that make harmless calls only. Names decide,
// not types, so a method counts as harmless only if every method of that name
// in the package is. Indexing and writes to a nil map are not looked at.
//
// Release the lock with a defer, in a function of its own if the lock must not
// be held longer. Where that is not possible, say why on the line of the lock
// or the one above it: // safego:allow <why>.
//
// Tests are left out, and so are the files named in skip (slash-separated,
// relative to root).
func HeldLocks(root string, skip ...string) ([]string, error) {
	files, err := parse(root, skip)
	if err != nil {
		return nil, err
	}
	packages := map[string][]source{}
	for _, file := range files {
		dir := filepath.Dir(file.name)
		packages[dir] = append(packages[dir], file)
	}
	harmless := map[string]map[string]bool{}
	for dir, files := range packages {
		harmless[dir] = harmlessFunctions(files)
	}
	var found []string
	for _, file := range files {
		scan := lockScan{names: importNames(file.tree), local: harmless[filepath.Dir(file.name)]}
		ast.Inspect(file.tree, func(node ast.Node) bool {
			var body *ast.BlockStmt
			switch node := node.(type) {
			case *ast.FuncDecl:
				body = node.Body
			case *ast.FuncLit:
				body = node.Body
			}
			if body == nil {
				return true
			}
			for _, held := range scan.function(body) {
				if !file.allowed(held.lock.Pos()) {
					found = append(found, fmt.Sprintf("%s:%d: %s stays locked if %s on line %d panics; unlock it with a defer",
						file.name, file.line(held.lock.Pos()), held.name, types.ExprString(held.call.Fun), file.line(held.call.Pos())))
				}
			}
			return true
		})
	}
	return found, nil
}

type heldLock struct {
	name       string
	lock, call *ast.CallExpr
}

type lockScan struct {
	// names maps the name a file imports a package under to its path.
	names map[string]string
	// local holds the functions and methods of the package that can't panic.
	local map[string]bool
}

// function checks the locks taken in body itself, not in the function literals
// inside it.
func (scan lockScan) function(body *ast.BlockStmt) []heldLock {
	var found []heldLock
	deferred := deferredUnlocks(body)
	var walk func(node ast.Node, after [][]ast.Stmt)
	// walk checks the statements in node. after holds what runs once node
	// ends, innermost first: a lock taken in an if is held after it.
	walk = func(node ast.Node, after [][]ast.Stmt) {
		ast.Inspect(node, func(node ast.Node) bool {
			var list []ast.Stmt
			switch node := node.(type) {
			case *ast.FuncLit:
				return false
			case *ast.BlockStmt:
				list = node.List
			case *ast.CaseClause:
				list = node.Body
			case *ast.CommClause:
				list = node.Body
			default:
				return true
			}
			for i, statement := range list {
				rest := append([][]ast.Stmt{list[i+1:]}, after...)
				lock, name, unlock := lockCall(statement)
				if lock == nil {
					walk(statement, rest)
					continue
				}
				if deferred[name+"."+unlock] {
					continue
				}
				for _, list := range rest {
					call, ended := scan.section(list, name, unlock)
					if call != nil {
						found = append(found, heldLock{name, lock, call})
					}
					if call != nil || ended {
						break
					}
				}
			}
			return false
		})
	}
	walk(body, nil)
	return found
}

// lockCall returns the call of a statement that takes a lock, the lock, and
// the method that releases it.
func lockCall(statement ast.Stmt) (lock *ast.CallExpr, name, unlock string) {
	only, ok := statement.(*ast.ExprStmt)
	if !ok {
		return nil, "", ""
	}
	call, ok := only.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return nil, "", ""
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, "", ""
	}
	switch selector.Sel.Name {
	case "Lock":
		return call, types.ExprString(selector.X), "Unlock"
	case "RLock":
		return call, types.ExprString(selector.X), "RUnlock"
	}
	return nil, "", ""
}

// deferredUnlocks returns the unlock calls that body defers, directly or in a
// deferred function literal.
func deferredUnlocks(body *ast.BlockStmt) map[string]bool {
	unlocks := map[string]bool{}
	ast.Inspect(body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			ast.Inspect(node.Call, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					unlocks[types.ExprString(call.Fun)] = true
				}
				return true
			})
			return false
		}
		return true
	})
	return unlocks
}

// section returns the first call that may panic in the statements that run
// under the lock, and whether the section ends in them: they release the lock
// or leave the block.
func (scan lockScan) section(list []ast.Stmt, name, unlock string) (risky *ast.CallExpr, ended bool) {
	nested := func(list []ast.Stmt) *ast.CallExpr {
		risky, _ := scan.section(list, name, unlock)
		return risky
	}
	for _, statement := range list {
		switch statement := statement.(type) {
		case *ast.ExprStmt:
			if call, ok := statement.X.(*ast.CallExpr); ok && types.ExprString(call.Fun) == name+"."+unlock {
				return nil, true
			}
		case *ast.BlockStmt:
			if risky, ended := scan.section(statement.List, name, unlock); risky != nil || ended {
				return risky, ended
			}
			continue
		}
		if risky := scan.risky(statement, nested); risky != nil {
			return risky, false
		}
		switch statement := statement.(type) {
		case *ast.ReturnStmt, *ast.BranchStmt:
			return nil, true
		case *ast.IfStmt:
			if releases(statement.Body.List, name+"."+unlock) {
				return nil, true
			}
		}
	}
	return nil, false
}

// releases reports a block that unlocks and goes on after its end.
func releases(list []ast.Stmt, unlock string) bool {
	released := false
	for _, statement := range list {
		switch statement := statement.(type) {
		case *ast.ReturnStmt, *ast.BranchStmt:
			return false
		case *ast.ExprStmt:
			if call, ok := statement.X.(*ast.CallExpr); ok && types.ExprString(call.Fun) == unlock {
				released = true
			}
		}
	}
	return released
}

// risky returns the first call in node that may panic. nested checks the
// statements of a block; nil checks them like any others.
func (scan lockScan) risky(node ast.Node, nested func([]ast.Stmt) *ast.CallExpr) *ast.CallExpr {
	var risky *ast.CallExpr
	ast.Inspect(node, func(child ast.Node) bool {
		if risky != nil {
			return false
		}
		switch child := child.(type) {
		case *ast.GoStmt, *ast.DeferStmt:
			// Runs elsewhere, or when the function ends.
			return false
		case *ast.AssignStmt:
			// A function literal that is only stored does not run here.
			for _, value := range append(append([]ast.Expr(nil), child.Lhs...), child.Rhs...) {
				if _, stored := value.(*ast.FuncLit); !stored && risky == nil {
					risky = scan.risky(value, nested)
				}
			}
			return false
		case *ast.BlockStmt:
			if nested != nil {
				risky = nested(child.List)
				return false
			}
		case *ast.CallExpr:
			if !scan.isHarmless(child) {
				risky = child
				return false
			}
			if scan.runsElsewhere(child) {
				for _, argument := range child.Args {
					if _, work := argument.(*ast.FuncLit); !work && risky == nil {
						risky = scan.risky(argument, nested)
					}
				}
				return false
			}
		}
		return true
	})
	return risky
}

// harmlessFunctions returns the names of the functions and methods of a
// package that make harmless calls only.
func harmlessFunctions(files []source) map[string]bool {
	harmless := map[string]bool{}
	for _, file := range files {
		for _, declaration := range file.tree.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok {
				harmless[function.Name.Name] = true
			}
		}
	}
	// Each round drops the functions that call one dropped before.
	for changed := true; changed; {
		changed = false
		for _, file := range files {
			scan := lockScan{names: importNames(file.tree), local: harmless}
			for _, declaration := range file.tree.Decls {
				function, ok := declaration.(*ast.FuncDecl)
				if !ok || !harmless[function.Name.Name] {
					continue
				}
				if function.Body == nil || scan.risky(function.Body, nil) != nil {
					delete(harmless, function.Name.Name)
					changed = true
				}
			}
		}
	}
	return harmless
}

// harmlessBuiltins are the built-in functions and types that don't panic on
// the values a locked section gives them.
var harmlessBuiltins = words(`append cap clear close copy delete len make max min new
	any bool byte error float32 float64 int int8 int16 int32 int64 rune string uint uint8 uint16 uint32 uint64`)

// harmlessPackages are the packages whose functions compute a value from their
// arguments, write a log line, or guard the work they are given.
var harmlessPackages = words(`cmp context errors fmt maps math path slices sort strconv strings sync/atomic time unicode/utf8
	github.com/google/uuid github.com/VersusControl/versus-incident/pkg/logging ` + safegoPath)

// harmlessMethods are the methods of locks, timers, times, atomics, contexts
// and lists, and now, the usual name of a clock.
var harmlessMethods = words(`Lock RLock Unlock RUnlock TryLock Signal Broadcast
	Add After AddDate Before Compare Equal Format IsZero Seconds Milliseconds Sub Truncate UTC Unix UnixMilli UnixNano
	CompareAndSwap Load Store Swap Done Err Error Len Reset Stop String
	Back Front MoveToBack MoveToFront PushBack PushFront now`)

func words(list string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(list) {
		set[word] = true
	}
	return set
}

func (scan lockScan) isHarmless(call *ast.CallExpr) bool {
	switch function := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		return harmlessBuiltins[function.Name] || scan.local[function.Name] || isCancel(function.Name)
	case *ast.SelectorExpr:
		if from, ok := function.X.(*ast.Ident); ok {
			if path, imported := scan.names[from.Name]; imported {
				return harmlessPackages[path]
			}
		}
		name := function.Sel.Name
		return harmlessMethods[name] || scan.local[name] || isCancel(name)
	case *ast.ArrayType, *ast.MapType, *ast.StarExpr, *ast.InterfaceType:
		return true // a conversion
	}
	return false
}

// runsElsewhere reports a call that guards the function it is given, or runs
// it on another goroutine.
func (scan lockScan) runsElsewhere(call *ast.CallExpr) bool {
	function, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	from, ok := function.X.(*ast.Ident)
	return function.Sel.Name == "AfterFunc" || ok && scan.names[from.Name] == safegoPath
}

// isCancel reports the usual name of a context.CancelFunc.
func isCancel(name string) bool { return strings.HasPrefix(name, "cancel") }
