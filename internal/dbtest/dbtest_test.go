package dbtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// testingT is the name of fn's *testing.T parameter, if fn is a test.
func testingT(fn *ast.FuncDecl) string {
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 1 {
		return ""
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return ""
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "T" {
		return ""
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "testing" {
		return ""
	}
	return params[0].Names[0].Name
}

// callsParallel reports whether fn's first statement is t.Parallel().
func callsParallel(fn *ast.FuncDecl, t string) bool {
	if fn.Body == nil || len(fn.Body.List) == 0 {
		return false
	}
	stmt, ok := fn.Body.List[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := stmt.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Parallel" {
		return false
	}
	recv, ok := sel.X.(*ast.Ident)
	return ok && recv.Name == t
}

func notParallel(fn *ast.FuncDecl) bool {
	if fn.Doc == nil {
		return false
	}
	for _, line := range strings.Split(fn.Doc.Text(), "\n") {
		if strings.HasPrefix(line, "Not parallel:") {
			return true
		}
	}
	return false
}

// TestParallelCheckReadsTestsAndOptOuts: the check above accepts a test whose first statement is
// t.Parallel() on its own *testing.T, or whose doc comment has a "Not parallel:" line, and no other.
func TestParallelCheckReadsTestsAndOptOuts(t *testing.T) {
	t.Parallel()
	src := `package p

import "testing"

func TestFirst(t *testing.T) { t.Parallel() }

func TestOtherName(tt *testing.T) { tt.Parallel() }

func TestLater(t *testing.T) { _ = 1; t.Parallel() }

func TestSerial(t *testing.T) {}

// TestOptedOut sets the environment.
//
// Not parallel: it calls t.Setenv.
func TestOptedOut(t *testing.T) {}

// TestMentionsIt says Not parallel: only mid-line.
func TestMentionsIt(t *testing.T) {}

func TestMain(m *testing.M) {}
`
	f, err := parser.ParseFile(token.NewFileSet(), "p_test.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"TestFirst": true, "TestOtherName": true, "TestLater": false, "TestSerial": false, "TestOptedOut": true, "TestMentionsIt": false, "TestMain": true}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		param := testingT(fn)
		passes := param == "" || callsParallel(fn, param) || notParallel(fn)
		if passes != want[fn.Name.Name] {
			t.Errorf("%s passes = %v, want %v", fn.Name.Name, passes, want[fn.Name.Name])
		}
	}
}

func TestPoolCapsMaxConns(t *testing.T) {
	t.Parallel()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	d := New(t)
	if got := d.Owner.Config().MaxConns; got != 4 {
		t.Errorf("Owner MaxConns = %d, want 4", got)
	}
	if got := d.Owner.Config().MinConns; got != 0 {
		t.Errorf("Owner MinConns = %d, want 0", got)
	}
	if got := d.Readonly.Config().MaxConns; got != 4 {
		t.Errorf("Readonly MaxConns = %d, want 4", got)
	}
	if got := d.Readonly.Config().MinConns; got != 0 {
		t.Errorf("Readonly MinConns = %d, want 0", got)
	}
}
