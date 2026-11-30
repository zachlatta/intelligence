package dbtest

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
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

// TestSlotIsolationPreventsLeaks verifies that slot reuse never leaks triggers, functions,
// indexes, owner session GUCs (e.g. TimeZone), or SET ROLE state on cached account-role pools.
//
// Not parallel: sequential subtests intentionally pop the slot released by the prior subtest.
func TestSlotIsolationPreventsLeaks(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()

	// 1. Session GUC on owner pool + SET ROLE on cached account-role pool must reset on reuse.
	var gucSlot string
	t.Run("poison_guc_and_role", func(t *testing.T) {
		d := New(t)
		gucSlot = d.Name
		for range 4 {
			if _, err := d.Owner.Exec(ctx, `SELECT set_config('TimeZone', 'Pacific/Kiritimati', false)`); err != nil {
				t.Fatal(err)
			}
		}
		roles := db.NewAccountRoles(d.Owner, d.Readonly)
		defer roles.Close()
		role, err := roles.RoleName(1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', $1)`, role); err != nil {
			t.Fatal(err)
		}
		p, err := roles.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		c, err := p.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, "SET ROLE "+d.Role); err != nil {
			c.Release()
			t.Fatal(err)
		}
		c.Release()
	})
	t.Run("observe_guc_and_role_clean", func(t *testing.T) {
		d := New(t)
		if d.Name != gucSlot {
			t.Logf("note: got slot %s instead of %s", d.Name, gucSlot)
		}
		var tz string
		if err := d.Owner.QueryRow(ctx, `SHOW TimeZone`).Scan(&tz); err != nil {
			t.Fatal(err)
		}
		if tz == "Pacific/Kiritimati" {
			t.Errorf("owner session TimeZone leaked across slot reuse")
		}
		roles := db.NewAccountRoles(d.Owner, d.Readonly)
		defer roles.Close()
		role, err := roles.RoleName(1)
		if err != nil {
			t.Fatal(err)
		}
		p, err := roles.Pool(ctx, role)
		if err != nil {
			t.Fatal(err)
		}
		for range 4 {
			var cu string
			if err := p.QueryRow(ctx, `SELECT current_user`).Scan(&cu); err != nil {
				t.Fatal(err)
			}
			if cu != role {
				t.Fatalf("cached account pool ran as %q after SET ROLE, want %q", cu, role)
			}
		}
	})

	// 2. Trigger and function DDL must invalidate the slot so the next test gets a clean DB.
	t.Run("poison_trigger_and_function", func(t *testing.T) {
		d := New(t)
		if _, err := d.Owner.Exec(ctx, `
			CREATE FUNCTION leak_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'leaked trigger'; END $$;
			CREATE TRIGGER leak_trg BEFORE INSERT ON hosts FOR EACH ROW EXECUTE FUNCTION leak_fn()`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("observe_trigger_and_function_clean", func(t *testing.T) {
		d := New(t)
		var trg, fn bool
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'leak_trg')`).Scan(&trg); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_proc WHERE proname = 'leak_fn')`).Scan(&fn); err != nil {
			t.Fatal(err)
		}
		if trg || fn {
			t.Errorf("DDL leaked across slot reuse: trigger=%v function=%v", trg, fn)
		}
	})

	// 3. Index DDL must invalidate the slot so the next test gets a clean DB.
	t.Run("poison_index", func(t *testing.T) {
		d := New(t)
		if _, err := d.Owner.Exec(ctx, `CREATE INDEX leak_idx ON hosts (connected)`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("observe_index_clean", func(t *testing.T) {
		d := New(t)
		var idx bool
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class WHERE relname = 'leak_idx' AND relkind = 'i')`).Scan(&idx); err != nil {
			t.Fatal(err)
		}
		if idx {
			t.Errorf("index leaked across slot reuse")
		}
	})
}
