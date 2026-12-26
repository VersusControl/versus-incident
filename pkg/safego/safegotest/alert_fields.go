package safegotest

import (
	"fmt"
	"go/ast"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

// ownName is how Versus spells the fields it adds to an alert.
var ownName = regexp.MustCompile(`^[A-Z][A-Za-z]*[a-z][A-Za-z]*$`)

var (
	templateField = regexp.MustCompile(`(?:^|[\s(,{])(?:\$|\$alert)?\.([A-Za-z_]\w*)`)
	templateCode  = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	pageRead      = regexp.MustCompile(`\bpick\w*\(\s*(?:content|agentContent),([^)]*)\)`)
	pageField     = regexp.MustCompile(`\b(?:content|agentContent)\??\.([A-Za-z_]\w*)(?:[^\w(]|$)`)
	pageIndex     = regexp.MustCompile(`\b(?:content|agentContent)(?:\?\.)?\[["']([A-Za-z_]\w*)["']\]`)
	quoted        = regexp.MustCompile(`["']([A-Za-z_]\w*)["']`)
)

// UnlistedAlertFields returns the fields of an alert that the files under root
// set or read and that are on no list in pkg/utils/own_fields.go. senders names
// the fields that belong to the tools that send alerts. It looks at maps of any
// values in Go files, at templates, and at the TypeScript files of the pages. Go
// files and templates hold other names too, so there only a name counts that is
// spelled as Versus does, or is another spelling of a field only Versus may set.
// On a page every name read from the content of an incident counts. Tests are left
// out, and so are the files named in skip.
func UnlistedAlertFields(root string, senders []string, skip ...string) ([]string, error) {
	var found []string
	unlisted := func(name, file string, line int) {
		if name != "" && !utils.IsListedField(name) && !slices.Contains(senders, name) {
			found = append(found, fmt.Sprintf("%s:%d: %s is a field of an alert that no list names; add it to ownFields in pkg/utils/own_fields.go if only Versus may set it", file, line, name))
		}
	}
	report := func(name, file string, line int) {
		if ownName.MatchString(name) || utils.IsOwnField(strings.ReplaceAll(name, "_", "")) {
			unlisted(name, file, line)
		}
	}
	files, err := parse(root, skip)
	if err != nil {
		return nil, err
	}
	// The maps of these folders hold kinds of Kubernetes objects.
	files = slices.DeleteFunc(files, func(file source) bool { return strings.HasPrefix(filepath.ToSlash(file.name), "pkg/kubernetes/") })
	constants := map[string]map[string]string{} // by folder
	for _, file := range files {
		folder := filepath.Dir(file.name)
		if constants[folder] == nil {
			constants[folder] = map[string]string{}
		}
		for _, declaration := range file.tree.Decls {
			group, ok := declaration.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			for _, spec := range group.Specs {
				spec := spec.(*ast.ValueSpec)
				for i, name := range spec.Names {
					if i < len(spec.Values) {
						constants[folder][name.Name] = literal(spec.Values[i])
					}
				}
			}
		}
	}
	for _, file := range files {
		named := func(key ast.Expr) string {
			if name, ok := key.(*ast.Ident); ok {
				return constants[filepath.Dir(file.name)][name.Name]
			}
			return literal(key)
		}
		ast.Inspect(file.tree, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.IndexExpr:
				report(named(node.Index), file.name, file.line(node.Pos()))
			case *ast.CompositeLit:
				if !holdsAnything(node.Type) {
					return true
				}
				for _, entry := range node.Elts {
					if pair, ok := entry.(*ast.KeyValueExpr); ok {
						report(named(pair.Key), file.name, file.line(pair.Pos()))
					}
				}
			}
			return true
		})
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || slices.Contains([]string{"node_modules", "testdata", "dist", "examples", "helm", "src", "tests"}, name) && !strings.HasSuffix(filepath.ToSlash(path), "ui/src")) {
				return filepath.SkipDir
			}
			return nil
		}
		template := strings.HasSuffix(name, ".tmpl")
		if !template && (!strings.HasSuffix(name, ".tsx") && !strings.HasSuffix(name, ".ts") || strings.Contains(name, ".test.")) {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || slices.Contains(skip, filepath.ToSlash(relative)) {
			return err
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		each := func(pattern *regexp.Regexp, text string, offset int, visit func(match string, at int)) {
			for _, at := range pattern.FindAllStringSubmatchIndex(text, -1) {
				if len(at) > 2 {
					visit(text[at[2]:at[3]], offset+at[2])
				} else {
					visit(text[at[0]:at[1]], offset+at[0])
				}
			}
		}
		check := unlisted
		if template {
			check = report
		}
		add := func(match string, at int) { check(match, relative, 1+strings.Count(string(text[:at]), "\n")) }
		if template {
			each(templateCode, string(text), 0, func(code string, at int) { each(templateField, code, at, add) })
			return nil
		}
		each(pageField, string(text), 0, add)
		each(pageIndex, string(text), 0, add)
		each(pageRead, string(text), 0, func(names string, at int) { each(quoted, names, at, add) })
		return nil
	})
	return found, err
}

func literal(value ast.Expr) string {
	if text, ok := value.(*ast.BasicLit); ok && text.Kind == token.STRING {
		name, _ := strconv.Unquote(text.Value)
		return name
	}
	return ""
}

// holdsAnything reports whether a type is a map of any values by name.
func holdsAnything(kind ast.Expr) bool {
	m, ok := kind.(*ast.MapType)
	if !ok {
		return false
	}
	if key, ok := m.Key.(*ast.Ident); !ok || key.Name != "string" {
		return false
	}
	switch value := m.Value.(type) {
	case *ast.Ident:
		return value.Name == "any"
	case *ast.InterfaceType:
		return len(value.Methods.List) == 0
	}
	return false
}
