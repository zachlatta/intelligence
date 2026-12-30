package testgate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type driverSelector struct {
	dir            string
	markers, tests []string
}

var runnerSelector = driverSelector{
	"../runner", []string{"dockerPostgresByDigest", "newDockerRig", "dockerT"}, dockerTests,
}

func (s driverSelector) hasMarker(text string) bool {
	return slices.ContainsFunc(s.markers, func(marker string) bool { return strings.Contains(text, marker) })
}

func (s driverSelector) usesDriver(body ast.Node) bool {
	for n := range ast.Preorder(body) {
		var text string
		switch v := n.(type) {
		case *ast.Ident:
			text = v.Name
		case *ast.BasicLit:
			text = v.Value
		case *ast.CallExpr:
			if s.dir == "../runner" && isDockerCommand(v) {
				return true
			}
			continue
		default:
			continue
		}
		if s.hasMarker(text) {
			return true
		}
	}
	return false
}

func isDockerCommand(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Name != "exec" {
		return false
	}
	var index int
	switch sel.Sel.Name {
	case "Command":
		index = 0
	case "CommandContext":
		index = 1
	default:
		return false
	}
	if len(call.Args) <= index {
		return false
	}
	lit, ok := call.Args[index].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	name, err := strconv.Unquote(lit.Value)
	return err == nil && name == "docker"
}

func TestRunnerSelectorDockerCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`_ = check{Name: "docker"}`, false},
		{`exec.Command("echo", "docker")`, false},
		{`exec.CommandContext(ctx, "echo", "docker")`, false},
		{`other.Command("docker")`, false},
		{`exec.Command("docker", "version")`, true},
		{`exec.CommandContext(ctx, "docker", "version")`, true},
	} {
		expr, err := parser.ParseExpr("func(t *testing.T) { " + tc.body + " }")
		if err != nil {
			t.Fatal(err)
		}
		if got := runnerSelector.usesDriver(expr); got != tc.want {
			t.Errorf("%s: usesDriver = %t, want %t", tc.body, got, tc.want)
		}
	}
}

// Compare the exact names in the selectors with the tests using the drivers, including
// direct Playwright commands and opt-in Chrome and Python browser demos.
func TestHostSelectorsMatchDrivers(t *testing.T) {
	t.Parallel()
	for _, tc := range []driverSelector{
		{"../web", []string{
			"Playwright", "playwright", "PLAYWRIGHT", "BrowserEnv", "BrowserRequired",
			"BOT_CHAT_MCP_APP_BROWSER", "--headless", "CREDENTIALS_SCRIPT", "SIGNOFF_DEMO_SCRIPT",
		}, webTests},
		runnerSelector,
		{"../web", []string{"requireGateDocker"}, webDockerTests},
	} {
		files, err := filepath.Glob(filepath.Join(tc.dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		var drivers []string
		for _, path := range files {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Runner tests can invoke Docker directly without any helper marker.
			if tc.dir == "../web" && !tc.hasMarker(string(data)) {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, data, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
					continue
				}
				// These two tests exercise runner errors with a missing or stubbed
				// uv or an empty offline cache. Neither starts a browser.
				if tc.dir == "../web" {
					switch fn.Name.Name {
					case "TestAFailedBrowserTestSaysWhatItsServerDid", "TestBotChatMCPAppBrowserRunner":
						continue
					}
				}
				if tc.usesDriver(fn.Body) {
					drivers = append(drivers, fn.Name.Name)
				}
			}
		}
		selected := slices.Clone(tc.tests)
		slices.Sort(selected)
		slices.Sort(drivers)
		if len(drivers) == 0 || !slices.Equal(selected, drivers) {
			t.Errorf("%s: update the host selector\nselected %v\ndrivers  %v", tc.dir, selected, drivers)
		}
	}
}
