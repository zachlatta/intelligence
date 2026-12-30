package testgate

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Extra tests with no import edge. Follow references to reader helpers by
// name (including method values and callbacks). Name collisions can add
// tests. Never use this approximation to remove a dependency-selected test.
func inspectSources(p *PackageInfo) {
	readers := map[string]bool{}
	callers := map[string][]string{}
	var tests []string
	for _, name := range slices.Concat(p.GoFiles, p.TestGoFiles, p.XTestGoFiles) {
		file := filepath.Join(p.Dir, name)
		b, err := os.ReadFile(file)
		if err != nil {
			p.Incomplete = true
			return
		}
		if bytes.Contains(b, []byte("DATABASE_URL")) || bytes.Contains(b, []byte("psql")) {
			p.database = true
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, b, parser.SkipObjectResolution)
		if err != nil {
			p.Incomplete = true
			return
		}
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			id := fn.Name.Name
			if fn.Recv == nil && strings.HasPrefix(id, "Test") && id != "TestMain" {
				tests = append(tests, id)
				if strings.HasPrefix(id, "TestContract") || id == "TestAPITypesGen" || id == "TestModelGroupOldTokenStaysTheGroups" {
					readers[id] = true
				}
			}
			var parent, fileAccess bool
			linkTargets := map[ast.Node]bool{}
			for node := range ast.Preorder(fn.Body) {
				switch n := node.(type) {
				case *ast.Ident:
					callers[n.Name] = append(callers[n.Name], id)
					switch n.Name {
					case "ReadFile", "ReadDir", "Open", "OpenFile", "Glob", "Walk", "WalkDir", "Stat", "Join", "Command", "CommandContext":
						fileAccess = true
					case "sourceFiles", "reviewReadFiles", "MigrationDir", "ShippedMigrations",
						"CheckContract", "shippedMigrations", "MigrateFrom", "NewBeforeMigration":
						readers[id] = true
					}
				case *ast.SelectorExpr:
					if x, ok := n.X.(*ast.Ident); ok && x.Name == "parser" {
						readers[id] = true
					}
				case *ast.CallExpr:
					// Link targets in temporary trees are data, not reads.
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Symlink" && len(n.Args) > 0 {
						linkTargets[n.Args[0]] = true
					}
					// Include direct reads of local sources and globs too.
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "ReadFile" || sel.Sel.Name == "Glob") && len(n.Args) > 0 {
						if lit, ok := n.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING && !strings.HasPrefix(lit.Value, `"/`) {
							readers[id] = true
						}
					}
				case *ast.BasicLit:
					if n.Kind != token.STRING || linkTargets[n] {
						continue
					}
					s, _ := strconv.Unquote(n.Value)
					if s == ".." {
						parent = true
					}
					if strings.HasPrefix(s, "../") || s == "ls-files" || strings.HasPrefix(s, "migrations/") {
						readers[id] = true
					}
				}
			}
			// A Git range or invalid-path fixture can also contain two dots.
			if parent && fileAccess {
				readers[id] = true
			}
		}
	}
	var queue []string
	for id := range readers {
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, caller := range callers[id] {
			if !readers[caller] {
				readers[caller] = true
				queue = append(queue, caller)
			}
		}
	}
	for _, test := range tests {
		if readers[test] {
			p.readers = append(p.readers, test)
		}
	}
	slices.Sort(p.readers)
}
