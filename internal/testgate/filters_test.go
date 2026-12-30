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
		{"browser", []string{browsers}, false},
		{"docker", []string{runner, gates}, true},
		{"both", []string{browsers, runner, gates}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := repo(t)
			f.docker = true
			if slices.Contains(tc.packages, browsers) {
				f.write("internal/bot/base.go", "changed")
			}
			if slices.Contains(tc.packages, runner) {
				f.write("internal/runner/base.go", "changed")
			}
			tests := f.host(tc.packages...)

			f.write("go.mod", "module example.com/fixture\n\ngo 1.23\n")
			f.write("probe/probe_test.go", `package probe
import "testing"
func TestV2SignoffBrowser(t *testing.T) {}
func TestBrowserNetworkChanged(t *testing.T) {}
func TestBotChatApprovalCardsBrowser(t *testing.T) {}
func TestOldPageProbesUntilTheNewPageArrives(t *testing.T) {}
func TestDockerServiceIsConfined(t *testing.T) {}
func TestSavedSetupOnDocker(t *testing.T) {}
func TestBotGateOnDocker(t *testing.T) {}
func TestOrdinary(t *testing.T) {}
func TestAFailedBrowserTestSaysWhatItsServerDid(t *testing.T) {}
func TestBotChatMCPAppBrowserRunner(t *testing.T) {}
`)
			f.write("empty/empty.go", "package empty\n")
			goenv, goflags := "off", "-p=1 -count=0 -run=^TestOrdinary$ -skip=Test -list=."
			if tc.defaults {
				goenv = filepath.Join(f.root, "goenv")
				f.write("goenv", "GOFLAGS="+goflags+"\n")
				goflags = ""
			}
			for _, c := range tests {
				pkg := c.args[len(c.args)-1]
				if pkg == web && len(c.docker) > 0 {
					pkg = gates
				}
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
					"TestBrowserNetworkChanged": browsers, "TestBotChatApprovalCardsBrowser": browsers,
					"TestDockerServiceIsConfined": runner, "TestSavedSetupOnDocker": runner, "TestBotGateOnDocker": gates,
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
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not in PATH (e.g. Docker Alpine test stage)")
	}
	data, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	f := repo(t)
	f.write("Makefile", string(data))
	f.write("go.mod", "module example.com/fixture\n\ngo 1.24\n")
	for _, script := range []string{"skip-unchanged", "test-cpus"} {
		src, err := os.ReadFile(filepath.Join("../../scripts", script))
		if err != nil {
			t.Fatal(err)
		}
		f.write("scripts/"+script, string(src))
		if err := os.Chmod(filepath.Join(f.root, "scripts", script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, pkg := range []string{"hygiene", "dbtest", "preflight", "agenttext"} {
		f.write("internal/"+pkg+"/probe_test.go", `//go:build lint

package probe
import "testing"
func TestNoMintedPrefixIsForgotten(t *testing.T) {}
func TestOrdinary(t *testing.T) { t.Fatal("outside lint filter") }
`)
	}
	cmd := exec.CommandContext(t.Context(), makeBin, "lint-tests", "LINT_FLAGS=-p=2 -v")
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOENV=off", "INTELLIGENCE_NO_SKIP=1",
		"GOFLAGS=-count=0 -run=TestOrdinary -skip=Test -list=.")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Count(string(out), "--- PASS: TestNoMintedPrefixIsForgotten") != 4 {
		t.Fatalf("expected a real lint pass in each package: %v\n%s", err, out)
	}
}
