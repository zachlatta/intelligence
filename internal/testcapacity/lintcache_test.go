package testcapacity

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Each V2 gate and land checks a new folder. Go's build cache keys a package by its folder unless its
// paths are trimmed, so without that every lint compiles and analyses the whole repository again.
// This takes the flags that the real Makefile gives each lint command, and builds one package with
// them in two folders: the second must come from the cache.
func TestLintReusesTheBuildCacheInANewFolder(t *testing.T) {
	t.Parallel()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not available")
	}
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o600); err != nil {
		t.Fatal(err)
	}
	writeScripts(t, dir, map[string]string{
		"scripts/test-cpus":   "#!/bin/sh\n",
		"scripts/gofmt-check": "#!/bin/sh\n",
		"bin/go": `#!/bin/sh
case "$*" in
"env GOFLAGS") echo "$GOFLAGS" ;;
"list -m") echo example.com/m ;;
*"-n nilaway") echo "nilaway-tool|$GOFLAGS" >> "$EVENTS"; echo /nilaway ;;
*golangci-lint*) echo "golangci-lint|$GOFLAGS" >> "$EVENTS" ;;
"vet -vettool=/nilaway "*) echo "nilaway|$GOFLAGS" >> "$EVENTS"; exit "$VET_EXIT" ;;
"vet ./...") echo "vet|$GOFLAGS" >> "$EVENTS"; exit "$VET_EXIT" ;;
*) echo "unexpected: go $*" >&2; exit 1 ;;
esac
`,
	})
	events := filepath.Join(dir, "events")
	run := func(vetExit string, targets ...string) (string, error) {
		cmd := exec.Command(makeBin, append([]string{"-s", "INTELLIGENCE_NO_BUN=1"}, targets...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "MAKEFLAGS=", "MFLAGS=", "EVENTS="+events, "GOFLAGS=-tags=mine", "VET_EXIT="+vetExit,
			"PATH="+filepath.Join(dir, "bin")+string(filepath.ListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, target := range []string{"fmt-vet", "lint-go"} {
		if out, err := run("1", target); err == nil || !strings.Contains(out, "another checkout's folder") {
			t.Errorf("make %s with a finding: %v, want a failure that explains its path\n%s", target, err, out)
		}
	}
	if out, err := run("0", "fmt-vet", "lint-go"); err != nil {
		t.Fatalf("make fmt-vet lint-go: %v\n%s", err, out)
	}
	log, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]string{}
	for line := range strings.Lines(string(log)) {
		name, f, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "|")
		flags[name] = f
	}

	export := func(cache, goflags string) string {
		t.Helper()
		src := t.TempDir()
		for name, body := range map[string]string{
			"go.mod": "module github.com/zachlatta/intelligence\n\ngo 1.27\n",
			"p.go":   "package p\n\nfunc P(s string) string { return s }\n",
		} {
			if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("go", "list", "-export", "-f", "{{.Export}}", ".")
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOCACHE="+cache, "GOFLAGS="+goflags, "GOWORK=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list with GOFLAGS=%s: %v\n%s", goflags, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for _, name := range []string{"golangci-lint", "nilaway-tool", "nilaway", "vet"} {
		f, ran := flags[name]
		if !ran {
			t.Errorf("make fmt-vet lint-go did not run %s:\n%s", name, log)
			continue
		}
		if !strings.Contains(f, "-tags=mine") {
			t.Errorf("%s lost the caller's own GOFLAGS: %q", name, f)
		}
		// The value TestTestBuildsLeaveOutWhatTheyDoNotNeed wants for the tests: other flags compile it all twice.
		if !strings.HasSuffix(f, " '-gcflags=github.com/zachlatta/intelligence/...=-dwarf=false -l'") {
			t.Errorf("%s does not use what the tests compiled: GOFLAGS=%q", name, f)
		}
		cache := t.TempDir()
		if a, b := export(cache, f), export(cache, f); a != b {
			t.Errorf("%s runs with GOFLAGS=%q: a package built in one folder is built again in another", name, f)
		}
	}
}
