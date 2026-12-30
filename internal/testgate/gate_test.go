package testgate

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type fixture struct {
	t        *testing.T
	root     string
	env      map[string]string
	log      bytes.Buffer
	commands []command
	docker   bool
}

func repo(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, root: t.TempDir(), env: map[string]string{}}
	f.git("init", "-q", "-b", "main")
	f.git("config", "user.name", "Builder")
	f.git("config", "user.email", "builder@example.com")
	f.write(".gitignore", "ignored/\n")
	f.write("internal/runner/base.go", "package example")
	f.write("internal/web/base.go", "package example")
	f.git("add", ".")
	f.git("commit", "-qm", "base")
	f.git("checkout", "-qb", "topic")
	return f
}

// Setup and discovery share a clean environment, including no inherited
// Git command settings, identity or repository paths.
func fixtureGitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	c := exec.Command("git", append([]string{"-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	c.Env = fixtureGitEnv()
	c.Dir = f.root
	b, err := c.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func (f *fixture) write(path, body string) {
	f.t.Helper()
	name := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) v2() {
	f.env["INTELLIGENCE_RUNNER_IO"] = "/run/intelligence/sock"
	f.env["INTELLIGENCE_RUNNER_WORK"] = "/work"
	f.env["INTELLIGENCE_RUN_ID"] = "example"
}

func (f *fixture) check() error {
	f.log.Reset()
	f.commands = nil
	g := gate{root: f.root, gitEnv: fixtureGitEnv(), out: &f.log, getenv: func(k string) string { return f.env[k] },
		docker: func() bool { return f.docker },
		run: func(c command) error {
			f.commands = append(f.commands, c)
			return nil
		}}
	return g.check([]string{"-p", "1", "-timeout=30m"})
}

const (
	web      = "./internal/web"
	browsers = "./internal/web/browsertest"
	runner   = "./internal/runner"
	gates    = "./internal/web (Docker)" // the web package again, for its Docker tests
)

func (f *fixture) host(packages ...string) []command {
	f.t.Helper()
	if err := f.check(); err != nil {
		f.t.Fatal(err)
	}
	if len(packages) == 0 {
		const nothing = "No host-only browser or Docker tests needed for these changes.\n"
		if len(f.commands) != 0 || f.log.String() != nothing {
			f.t.Fatalf("unexpected commands %v or output %q", f.commands, f.log.String())
		}
		return nil
	}
	tests := f.commands
	if slices.Contains(packages, web) {
		f.wantDeps()
		tests = tests[1:]
	}
	if len(tests) != len(packages) {
		f.t.Fatalf("want one test command per package %v, got %v", packages, tests)
	}
	wrapper := "scripts/with-test-postgres"
	if f.env["TEST_DATABASE_URL"] != "" {
		wrapper = "scripts/with-test-capacity"
	}
	for i, pkg := range packages {
		c := tests[i]
		run := "-run="
		docker := pkg == runner || pkg == gates
		switch pkg {
		case gates:
			run += "^(" + strings.Join(webDockerTests, "|") + ")$"
			pkg = web
		case web:
			run += "^(" + strings.Join(webTests, "|") + ")$"
		case runner:
			run += "^(" + strings.Join(dockerTests, "|") + ")$"
		}
		want := []string{wrapper, "--package", "go", "test", "-p", "1", "-timeout=30m", run, "-skip=", "-list=", "-count=1", "-json", pkg}
		if !slices.Equal(c.args, want) {
			f.t.Fatalf("got %v, want %v", c.args, want)
		}
		if slices.Contains(c.env, "BOT_CHAT_MCP_APP_BROWSER=1") == docker ||
			slices.Contains(c.env, "INTELLIGENCE_WEB_GROUPS=1") == docker ||
			slices.Contains(c.env, "INTELLIGENCE_REQUIRE_RUNNER_DOCKER_TESTS=1") != docker {
			f.t.Fatalf("wrong environment for %s: %+v", pkg, c)
		}
		if err := c.verify(strings.NewReader(""), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), strings.TrimPrefix(pkg, "./internal/")+"/Test") {
			f.t.Fatalf("missing evidence requirement for %s: %v", pkg, err)
		}
	}
	return tests
}

func (f *fixture) wantDeps() {
	f.t.Helper()
	if len(f.commands) < 2 || !slices.Equal(f.commands[0].args, []string{"make", "node_modules/.installed"}) {
		f.t.Fatalf("missing dependencies: %v", f.commands)
	}
}

func TestFixtureIgnoresSigning(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgSign")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	t.Setenv("GIT_CONFIG_KEY_1", "gpg.program")
	t.Setenv("GIT_CONFIG_VALUE_1", "/bin/false")
	f := repo(t)
	if got := f.git("log", "-1", "--format=%an <%ae>"); got != "Builder <builder@example.com>" {
		t.Fatal(got)
	}
}

func TestFixtureDiscoveryIgnoresExternalExcludes(t *testing.T) {
	for _, source := range []string{"global", "command", "both"} {
		t.Run(source, func(t *testing.T) {
			f := repo(t)
			const asset = "internal/web/assets/new.sql"
			f.write(asset, "select 1")
			f.write(".git/excludes", "*.sql\n")
			excludes := filepath.Join(f.root, ".git", "excludes")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_COUNT", "0")
			if source != "command" {
				f.write(".git/global", "[core]\n\texcludesFile = \""+excludes+"\"\n")
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(f.root, ".git", "global"))
			}
			if source != "global" {
				t.Setenv("GIT_CONFIG_COUNT", "1")
				t.Setenv("GIT_CONFIG_KEY_0", "core.excludesFile")
				t.Setenv("GIT_CONFIG_VALUE_0", excludes)
			}
			// A developer's gate must still respect the external ignore rule.
			dev := gate{root: f.root}
			if files, err := dev.git("ls-files", "--others", "--exclude-standard"); err != nil || strings.Contains(files, asset) {
				t.Fatalf("developer excludes ineffective: %q, %v", files, err)
			}
			f.host(web, browsers)
		})
	}
}

func TestHostUnrelatedChanges(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.host()
	for _, path := range []string{"README.md", "go.mod", "Makefile", "scripts/with-test-postgres",
		"scripts/with-test-capacity", "internal/testgate/change.go", "cmd/testgate/main.go",
		"internal/webhook/new.go", "internal/bots/new.go", "internal/runners/new.go", "internal/db/base.go"} {
		f.write(path, "changed")
	}
	f.host()
}

func TestHostBrowser(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"internal/web/templates/a b.html", "internal/bot/sub/change_test.go"} {
		f := repo(t)
		f.write(file, "changed")
		f.write("other/base.go", "changed")
		f.host(web, browsers)
	}
}

func TestHostRanges(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.docker = true
	f.write("internal/runner/base.go", "first")
	f.git("commit", "-qam", "first")
	first := f.git("rev-parse", "HEAD")
	f.git("update-ref", "refs/remotes/origin/main", first)
	f.write("internal/web/base.go", "second")
	f.git("commit", "-qam", "second")
	f.write("internal/runner/base.go", "unstaged")
	f.host(web, browsers, runner, gates)
	f.env["INTELLIGENCE_GATE_SHA"] = f.git("rev-parse", "HEAD")
	f.host(web, browsers)
	f.env["INTELLIGENCE_GATE_BASE"] = "main"
	f.host(web, browsers, runner, gates)
	f.env["INTELLIGENCE_LAND_BASE"] = first
	f.host(web, browsers)
	f.env["INTELLIGENCE_LAND_RANGE"] = "main.." + first
	f.host(runner, gates)
}

func TestHostMovesAndStagedEdits(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.docker = true
	f.write("internal/web/base.go", "edited")
	f.git("add", ".")
	f.write("internal/web/base.go", "package example")
	f.host(web, browsers)
	f.git("mv", "internal/runner/base.go", "internal/web/moved.go")
	f.git("commit", "-qam", "move")
	f.host(web, browsers, runner, gates)
}

func TestHostPostgres(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("internal/web/base.go", "changed")
	f.env["TEST_DATABASE_URL"] = "existing"
	f.host(web, browsers)
	delete(f.env, "TEST_DATABASE_URL")
	f.v2()
	for _, c := range f.host(web, browsers) {
		if !slices.Contains(c.env, "INTELLIGENCE_TEST_PG_LOCAL=1") {
			t.Fatalf("V2 with a broken Docker CLI needs local Postgres: %+v", c)
		}
	}
}

func TestUnknownCommittedChanges(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"no base", "bad range", "failed diff"} {
		t.Run(scenario, func(t *testing.T) {
			f := repo(t)
			f.write("internal/runner/change.go", "package example")
			f.git("add", ".")
			f.git("commit", "-qm", "change")
			f.git("checkout", "-q", "--detach")
			f.env["INTELLIGENCE_GATE_SHA"] = f.git("rev-parse", "HEAD")
			switch scenario {
			case "no base":
				f.git("branch", "-D", "main")
			case "bad range":
				f.env["INTELLIGENCE_LAND_RANGE"] = "main...HEAD"
			case "failed diff":
				f.env["INTELLIGENCE_LAND_RANGE"] = "missing..HEAD"
			}
			f.docker = true
			f.host(web, browsers, runner, gates)
			if !strings.Contains(f.log.String(), "both") || strings.Contains(f.log.String(), "./...") {
				t.Fatalf("unexpected fallback: %s", f.log.String())
			}
			f.v2()
			f.docker = false
			if err := f.check(); err == nil || !strings.Contains(err.Error(), "land this change with a V1 run") || len(f.commands) != 0 {
				t.Errorf("unknown paths: %v %v", err, f.commands)
			}
		})
	}
}

func TestRunnerRequiresDocker(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("internal/runner/netfw/new.go", "package example")
	if err := f.check(); err == nil || !strings.Contains(err.Error(), "Docker") || len(f.commands) > 0 {
		t.Fatalf("missing Docker: %v %v", err, f.commands)
	}
	f.docker = true
	f.host(runner, gates)
	f.v2()
	f.docker = false
	if err := f.check(); err == nil || !strings.Contains(err.Error(), "land this change with a V1 run") || len(f.commands) > 0 {
		t.Fatalf("%v %v", err, f.commands)
	}
}

// The gate's real Docker test is in internal/web, and its code in several packages.
func TestHostBotGateCode(t *testing.T) {
	t.Parallel()
	for path, packages := range map[string][]string{
		"internal/runner/bot_gate.go":                {runner, gates},
		"internal/runner/netfw/netfw.go":             {runner, gates},
		"internal/cli/sqlcli.go":                     {gates},
		"internal/hostclient/bot_containers.go":      {gates},
		"internal/hostclient/bots.go":                {gates},
		"internal/runcreds/runcreds.go":              {gates},
		"internal/secretbroker/broker.go":            {gates},
		"internal/secretbroker/pdw.go":               {gates},
		"internal/web/bot_containers.go":             {web, browsers, gates},
		"internal/web/bot_transcript.go":             {web, browsers, gates},
		"internal/web/bot_transcript_docker_test.go": {web, browsers, gates},
		"internal/fleet/bot_transcript.go":           {gates},
		"internal/hostclient/bot_transcript.go":      {gates},
		"internal/web/bot_gate_docker_test.go":       {web, browsers, gates},
		"internal/web/run_credentials.go":            {web, browsers, gates},
		"internal/web/bots.go":                       {web, browsers},
		"internal/secretbroker/workflow_pdw.go":      nil,
		"internal/gateway/secrets.go":                nil,
		"internal/hostclient/commands.go":            nil,
		"internal/hostclient/bot_containers_test.go": nil,
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := repo(t)
			f.docker = true
			f.write(path, "package example")
			f.host(packages...)
			if len(packages) == 0 || packages[len(packages)-1] != gates {
				return
			}
			f.docker = false
			if err := f.check(); err == nil || !strings.Contains(err.Error(), "changed. Real Docker tests require") || len(f.commands) > 0 {
				t.Fatalf("missing Docker: %v %v", err, f.commands)
			}
		})
	}
	for _, path := range botGateCode { // a renamed file must not leave the list silently
		if _, err := os.Stat(filepath.Join("../..", path)); err != nil {
			t.Error(err)
		}
	}
}
