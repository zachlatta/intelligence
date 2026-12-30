package testgate

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Track startup reads and tests referring to values computed at startup.
func initializerReferences(callers map[string][]string, v *ast.ValueSpec) {
	names := []string{"init"}
	for _, name := range v.Names {
		if name.Name != "_" {
			names = append(names, name.Name)
		}
	}
	for _, value := range v.Values {
		for node := range ast.Preorder(value) {
			switch ref := node.(type) {
			case *ast.Ident:
				callers[ref.Name] = append(callers[ref.Name], names...)
			case *ast.SelectorExpr:
				callers["."+ref.Sel.Name] = append(callers["."+ref.Sel.Name], names...)
			}
		}
	}
}

// Check ordinary and external tests in their own packages. Only resolved
// local objects matter here. Keep partial information on type errors.
// go list handles import failures separately for the migration plan.
func localTypes(set *token.FileSet, files []*ast.File) *types.Info {
	groups := map[string][]*ast.File{}
	for _, f := range files {
		groups[f.Name.Name] = append(groups[f.Name.Name], f)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	cfg := types.Config{Error: func(error) {}}
	for name, group := range groups {
		_, _ = cfg.Check(name, set, group, info)
	}
	return info
}

// Distinguish local methods with common names like Run and exec. No imports
// are loaded here. Keep the name-only fallback for unresolved references
// and interface calls. This analysis only adds to the import-based plan.
func localMethod(obj types.Object, fallback string) string {
	if fn, ok := obj.(*types.Func); ok {
		if recv := fn.Signature().Recv(); recv != nil && !types.IsInterface(recv.Type()) {
			return fn.Origin().FullName()
		}
	}
	return "." + fallback
}

func inspectSources(p *PackageInfo) {
	readers := map[string]bool{}
	callers := map[string][]string{}
	var tests []string
	set := token.NewFileSet()
	var files []*ast.File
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
		f, err := parser.ParseFile(set, file, b, parser.SkipObjectResolution)
		if err != nil {
			p.Incomplete = true
			return
		}
		files = append(files, f)
	}
	info := localTypes(set, files)
	for _, f := range files {
		name := set.Position(f.Pos()).Filename
		for _, decl := range f.Decls {
			if vars, ok := decl.(*ast.GenDecl); ok && vars.Tok == token.VAR {
				for _, spec := range vars.Specs {
					initializerReferences(callers, spec.(*ast.ValueSpec))
				}
			}
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || (!strings.HasSuffix(name, "_test.go") && fn.Name.Name != "init") {
				continue
			}
			id := fn.Name.Name
			if fn.Recv != nil {
				id = localMethod(info.Defs[fn.Name], id)
				callers[id] = append(callers[id], "."+fn.Name.Name)
			}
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
					if v, ok := info.ObjectOf(n).(*types.Var); ok && (v.IsField() || v.Pkg() != nil && v.Parent() != v.Pkg().Scope()) {
						continue
					}
					callers[n.Name] = append(callers[n.Name], id)
					switch n.Name {
					case "ReadFile", "ReadDir", "Open", "OpenFile", "Glob", "Walk", "WalkDir", "Stat", "Join", "Command", "CommandContext":
						fileAccess = true
					case "sourceFiles", "reviewReadFiles", "MigrationDir", "ShippedMigrations",
						"CheckContract", "shippedMigrations", "MigrateFrom", "NewBeforeMigration":
						readers[id] = true
					}
				case *ast.SelectorExpr:
					if field, ok := info.Uses[n.Sel].(*types.Var); ok && field.IsField() {
						continue
					}
					method := localMethod(info.Uses[n.Sel], n.Sel.Name)
					callers[method] = append(callers[method], id)
					if x, ok := n.X.(*ast.Ident); ok && x.Name == "parser" {
						readers[id] = true
					}
				case *ast.CallExpr:
					// Link targets in temporary trees are data, not reads.
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Symlink" && len(n.Args) > 0 {
						linkTargets[n.Args[0]] = true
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
	// The argument may be a package constant, a computed variable or an
	// opaque helper result. Follow the reader itself regardless of the path.
	for _, name := range []string{"ReadFile", "ReadDir", "Open", "OpenFile", "Glob", "Walk", "WalkDir", "Stat", "Lstat", "Readlink"} {
		readers[name] = true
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
	p.readsAtInit = readers["init"] || readers["TestMain"]
	for _, test := range tests {
		if readers[test] {
			p.readers = append(p.readers, test)
		}
	}
	slices.Sort(p.readers)
}
