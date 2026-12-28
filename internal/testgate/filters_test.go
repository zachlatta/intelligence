package testgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Exercise Go's own flag precedence, including defaults from the user's Go env file.
func TestInheritedGoFilters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		packages []string
		defaults bool
	}{
		{"browser", []string{web, browsers}, false},
		{"docker", []string{runner}, true},
		{"both", []string{web, browsers, runner}, true},
		{"suite", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := repo(t)
			f.docker = true
			if slices.Contains(tc.packages, web) {
				f.write("internal/bot/base.go", "changed")
			}
			if slices.Contains(tc.packages, runner) {
				f.write("internal/runner/base.go", "changed")
			}
			var tests []command
			if tc.name == "suite" {
				f.docker = false
				f.v2()
				if err := f.check("suite"); err != nil {
					t.Fatal(err)
				}
				tests = f.commands[1:]
			} else {
				tests = f.host(tc.packages...)
			}

			f.write("go.mod", "module example.com/fixture\n\ngo 1.23\n")
			f.write("probe/probe_test.go", `package probe
import "testing"
func TestBrowserNetworkChanged(t *testing.T) {}
func TestBotChatApprovalCardsBrowser(t *testing.T) {}
func TestOldPageProbesUntilTheNewPageArrives(t *testing.T) {}
func TestDockerServiceIsConfined(t *testing.T) {}
func TestSavedSetupOnDocker(t *testing.T) {}
func TestOrdinary(t *testing.T) {}
func TestAFailedBrowserTestSaysWhatItsServerDid(t *testing.T) {}
func TestBotChatMCPAppBrowserRunner(t *testing.T) {}
`)
			f.write("empty/empty.go", "package empty\n")
			goenv, goflags := "off", "-p=1 -run=^TestOrdinary$ -skip=Test -list=."
			if tc.defaults {
				goenv = filepath.Join(f.root, "goenv")
				f.write("goenv", "GOFLAGS="+goflags+"\n")
				goflags = ""
			}
			for _, c := range tests {
				pkg := c.args[len(c.args)-1]
				flags := c.args[slices.Index(c.args, "test")+1 : len(c.args)-1]
				args := append([]string{"test", "-v"}, flags...)
				cmd := exec.CommandContext(t.Context(), "go", append(args, "./probe", "./empty")...)
				cmd.Dir = f.root
				cmd.Env = append(os.Environ(), "GOWORK=off", "GOENV="+goenv, "GOFLAGS="+goflags)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
				for test, group := range map[string]string{
					"TestBrowserNetworkChanged": web, "TestBotChatApprovalCardsBrowser": web,
					"TestDockerServiceIsConfined": runner, "TestSavedSetupOnDocker": runner,
					"TestOldPageProbesUntilTheNewPageArrives": browsers, "TestOrdinary": "",
					"TestAFailedBrowserTestSaysWhatItsServerDid": "", "TestBotChatMCPAppBrowserRunner": "",
				} {
					want := pkg == group || pkg == browsers || pkg == "./..."
					if strings.Contains(string(out), "--- PASS: "+test) != want {
						t.Errorf("%s: want %s run=%t\n%s", pkg, test, want, out)
					}
				}
			}
		})
	}
}

func TestLintOverridesInheritedFilters(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(data), "\nlint-tests:\n")
	recipe, _, _ := strings.Cut(rest, "\n\n")
	if !found || !strings.Contains(recipe, "-run '$(LINT_TESTS)'") || !strings.Contains(recipe, " -skip= ") || !strings.Contains(recipe, " -list= ") {
		t.Fatalf("lint must override inherited -run, -skip and -list: %s", recipe)
	}
}
