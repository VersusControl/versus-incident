package safegotest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// source is one parsed Go file.
type source struct {
	name string
	set  *token.FileSet
	tree *ast.File
	// allows holds the lines that end a comment with an exception.
	allows map[int]bool
}

const allowMark = "safego:allow"

// parse reads the Go files under root, except tests and the files named in
// skip.
func parse(root string, skip []string) ([]source, error) {
	skipped := map[string]bool{}
	for _, name := range skip {
		skipped[name] = true
	}
	var files []source
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || skipped[filepath.ToSlash(relative)] {
			return nil
		}
		file := source{name: relative, set: token.NewFileSet(), allows: map[int]bool{}}
		file.tree, err = parser.ParseFile(file.set, path, nil, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return err
		}
		for _, group := range file.tree.Comments {
			for _, comment := range group.List {
				// The mark needs a reason after it.
				if _, why, marked := strings.Cut(comment.Text, allowMark+" "); marked && strings.TrimSpace(why) != "" {
					file.allows[file.line(group.End())] = true
				}
			}
		}
		files = append(files, file)
		return nil
	})
	if err == nil && len(files) == 0 {
		err = fmt.Errorf("no Go files under %s", root)
	}
	return files, err
}

func (file source) line(pos token.Pos) int { return file.set.Position(pos).Line }

// allowed reports an exception on the line of pos or in the comment above it.
func (file source) allowed(pos token.Pos) bool {
	line := file.line(pos)
	return file.allows[line] || file.allows[line-1]
}

// importNames maps the names file uses for the packages it imports to their
// paths. A package imported without a name goes by the last part of its path.
func importNames(file *ast.File) map[string]string {
	names := map[string]string{}
	for _, spec := range file.Imports {
		from, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(from)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = from
	}
	return names
}
