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

// Makefile lint-go uses prebuilt golangci-lint and nilaway binaries from PATH when their embedded
// Go toolchain, module version and dependencies match tools/go.mod, keeping LINT_GOFLAGS intact,
// and falls back to `go tool -modfile=tools/go.mod` on any mismatch.
func TestLintGoUsesVersionMatchedPrebuiltBinaries(t *testing.T) {
	t.Parallel()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make not available")
	}
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	lintToolScript, err := os.ReadFile("../../scripts/lint-tool")
	if err != nil {
		t.Fatal(err)
	}

	const sampleToolsMod = `module example.com/app/tools

go 1.27.3

tool (
	github.com/golangci/golangci-lint/v2/cmd/golangci-lint
	go.uber.org/nilaway/cmd/nilaway
)

require (
	github.com/golangci/golangci-lint/v2 v2.15.0 // indirect
	go.uber.org/nilaway v0.0.0-20261130002130-cadf3902e013 // indirect
	golang.org/x/tools v0.52.0 // indirect
	honnef.co/go/tools v0.8.2 // indirect
)
`

	cases := []struct {
		name           string
		toolsMod       string
		glGoVer        string
		glModVer       string
		glDepVer       string
		naGoVer        string
		naModVer       string
		failVersionM   bool
		wantPrebuiltGL bool
		wantPrebuiltNA bool
	}{
		{
			name:           "matching_prebuilt_binaries",
			toolsMod:       sampleToolsMod,
			glGoVer:        "go1.27.4",
			glModVer:       "v2.15.0",
			glDepVer:       "v0.8.2",
			naGoVer:        "go1.27.4",
			naModVer:       "v0.0.0-20261130002130-cadf3902e013",
			wantPrebuiltGL: true,
			wantPrebuiltNA: true,
		},
		{
			name:           "mismatched_module_version_falls_back",
			toolsMod:       sampleToolsMod,
			glGoVer:        "go1.27.4",
			glModVer:       "v2.14.0",
			glDepVer:       "v0.8.2",
			naGoVer:        "go1.27.4",
			naModVer:       "v0.0.0-20260101000000-000000000000",
			wantPrebuiltGL: false,
			wantPrebuiltNA: false,
		},
		{
			name:           "mismatched_go_toolchain_falls_back",
			toolsMod:       sampleToolsMod,
			glGoVer:        "go1.26.2",
			glModVer:       "v2.15.0",
			glDepVer:       "v0.8.2",
			naGoVer:        "go1.26.2",
			naModVer:       "v0.0.0-20261130002130-cadf3902e013",
			wantPrebuiltGL: false,
			wantPrebuiltNA: false,
		},
		{
			name:           "mismatched_transitive_dep_falls_back",
			toolsMod:       sampleToolsMod,
			glGoVer:        "go1.27.4",
			glModVer:       "v2.15.0",
			glDepVer:       "v0.7.0",
			naGoVer:        "go1.27.4",
			naModVer:       "v0.0.0-20261130002130-cadf3902e013",
			wantPrebuiltGL: false,
			wantPrebuiltNA: true,
		},
		{
			name:           "non_go_binary_falls_back",
			toolsMod:       sampleToolsMod,
			failVersionM:   true,
			wantPrebuiltGL: false,
			wantPrebuiltNA: false,
		},
		{
			name:           "replace_directive_falls_back",
			toolsMod:       sampleToolsMod + "\nreplace honnef.co/go/tools => ./local\n",
			glGoVer:        "go1.27.4",
			glModVer:       "v2.15.0",
			glDepVer:       "v0.8.2",
			naGoVer:        "go1.27.4",
			naModVer:       "v0.0.0-20261130002130-cadf3902e013",
			wantPrebuiltGL: false,
			wantPrebuiltNA: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "tools"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "tools", "go.mod"), []byte(tc.toolsMod), 0o600); err != nil {
				t.Fatal(err)
			}
			prebuiltNA := filepath.Join(dir, "bin", "nilaway")
			writeScripts(t, dir, map[string]string{
				"scripts/test-cpus": "#!/bin/sh\n",
				"scripts/lint-tool": string(lintToolScript),
				"bin/golangci-lint": "#!/bin/sh\necho \"prebuilt-gl|$GOFLAGS|$*\" >> \"$EVENTS\"\n",
				"bin/nilaway":       "#!/bin/sh\nexit 0\n",
				"bin/go": `#!/bin/sh
case "$*" in
"env GOFLAGS") echo "$GOFLAGS" ;;
"env GOVERSION") echo "go1.27.4" ;;
"list -m") echo example.com/app ;;
"version -m "*)
	if [ "${FAIL_VERSION_M:-0}" = "1" ]; then
		exit 1
	fi
	case "$3" in
	*/golangci-lint)
		printf '%s: %s\n\tpath\tgithub.com/golangci/golangci-lint/v2/cmd/golangci-lint\n\tmod\tgithub.com/golangci/golangci-lint/v2\t%s\th1:abc=\n\tdep\thonnef.co/go/tools\t%s\th1:def=\n' "$3" "$GL_GO_VER" "$GL_MOD_VER" "$GL_DEP_VER"
		;;
	*/nilaway)
		printf '%s: %s\n\tpath\tgo.uber.org/nilaway/cmd/nilaway\n\tmod\tgo.uber.org/nilaway\t%s\th1:ghi=\n\tdep\tgolang.org/x/tools\tv0.52.0\th1:jkl=\n' "$3" "$NA_GO_VER" "$NA_MOD_VER"
		;;
	*) exit 1 ;;
	esac
	;;
"tool -modfile=tools/go.mod golangci-lint run ./...")
	echo "fallback-gl|$GOFLAGS" >> "$EVENTS"
	;;
"tool -modfile=tools/go.mod -n nilaway")
	echo "fallback-na-tool|$GOFLAGS" >> "$EVENTS"
	echo "/fallback/nilaway"
	;;
"vet -vettool="*)
	echo "vet|$GOFLAGS|$*" >> "$EVENTS"
	;;
*)
	echo "unexpected: go $*" >&2
	exit 1
	;;
esac
`,
			})

			events := filepath.Join(dir, "events")
			failVM := "0"
			if tc.failVersionM {
				failVM = "1"
			}
			cmd := exec.Command(makeBin, "-s", "INTELLIGENCE_NO_BUN=1", "lint-go")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"MAKEFLAGS=", "MFLAGS=",
				"EVENTS="+events,
				"GOFLAGS=-tags=mine",
				"GL_GO_VER="+tc.glGoVer,
				"GL_MOD_VER="+tc.glModVer,
				"GL_DEP_VER="+tc.glDepVer,
				"NA_GO_VER="+tc.naGoVer,
				"NA_MOD_VER="+tc.naModVer,
				"FAIL_VERSION_M="+failVM,
				"PATH="+filepath.Join(dir, "bin")+string(filepath.ListSeparator)+os.Getenv("PATH"),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("make lint-go: %v\n%s", err, out)
			}
			logBytes, err := os.ReadFile(events)
			if err != nil {
				t.Fatal(err)
			}
			log := string(logBytes)

			if tc.wantPrebuiltGL {
				if !strings.Contains(log, "prebuilt-gl|") || strings.Contains(log, "fallback-gl|") {
					t.Errorf("wanted prebuilt golangci-lint, got:\n%s", log)
				}
			} else {
				if !strings.Contains(log, "fallback-gl|") || strings.Contains(log, "prebuilt-gl|") {
					t.Errorf("wanted fallback golangci-lint, got:\n%s", log)
				}
			}

			wantVettool := "-vettool=/fallback/nilaway"
			if tc.wantPrebuiltNA {
				wantVettool = "-vettool=" + prebuiltNA
				if strings.Contains(log, "fallback-na-tool|") {
					t.Errorf("unexpected fallback go tool -n nilaway:\n%s", log)
				}
			} else {
				if !strings.Contains(log, "fallback-na-tool|") {
					t.Errorf("wanted fallback go tool -n nilaway:\n%s", log)
				}
			}
			if !strings.Contains(log, wantVettool) {
				t.Errorf("wanted %q in vet call, got:\n%s", wantVettool, log)
			}

			// LINT_GOFLAGS (-trimpath, -gcflags, and caller GOFLAGS) must stay intact on every call.
			for line := range strings.Lines(log) {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				parts := strings.SplitN(line, "|", 3)
				if len(parts) < 2 {
					continue
				}
				gf := parts[1]
				if !strings.Contains(gf, "-tags=mine") || !strings.Contains(gf, "-trimpath") ||
					!strings.Contains(gf, "-gcflags=github.com/zachlatta/intelligence/...=-dwarf=false -l") {
					t.Errorf("%s lost LINT_GOFLAGS: %q", parts[0], gf)
				}
			}
		})
	}
}
