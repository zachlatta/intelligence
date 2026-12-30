package runner

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var pgImage = "docker.io/library/postgres@sha256:" + strings.Repeat("a", 64)

func parseEnv(t *testing.T, src string) Environment {
	t.Helper()
	e, err := ParseEnvironment([]byte(src))
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	return e
}

// The whole format, block and one-line forms, with every key.
func TestParseEnvironment(t *testing.T) {
	t.Parallel()
	e := parseEnv(t, `# how this repository is set up
version: 1
services:
  - name: postgres
    image: `+pgImage+`
    env:
      POSTGRES_PASSWORD: postgres   # not a secret: only this run reaches it
      POSTGRES_DB: "app"
    command: [postgres, -c, "max_connections=400"]
    ready:
      run: pg_isready -h 127.0.0.1 -U postgres
      timeout: 90s
    memoryMB: 1024
  - name: cache
    image: ghcr.io/acme/cache:7@sha256:`+strings.Repeat("b", 64)+`
env:
  DATABASE_URL: postgresql://postgres:postgres@postgres:5432/app
  EMPTY: ""
setup:
  timeout: 25m
  run:
    - uv sync --frozen
    - 'echo "a: b"'
check: make smoke
packages: [libpq-dev, ffmpeg]
inputs:
  - uv.lock
  - "app/go.sum"
resources: {cpus: 4, memoryMB: 8192, diskGB: 40}
secrets:
  - name: maps-key
    why: the map tests call the live service
`)
	want := Environment{Version: 1,
		Services: []Service{
			{Name: "postgres", Image: pgImage, Env: map[string]string{"POSTGRES_PASSWORD": "postgres", "POSTGRES_DB": "app"},
				Command: []string{"postgres", "-c", "max_connections=400"},
				Ready:   &EnvCommand{Run: "pg_isready -h 127.0.0.1 -U postgres", TimeoutSeconds: 90}, MemoryMB: 1024},
			{Name: "cache", Image: "ghcr.io/acme/cache:7@sha256:" + strings.Repeat("b", 64), MemoryMB: DefaultServiceMemoryMB},
		},
		Env:      map[string]string{"DATABASE_URL": "postgresql://postgres:postgres@postgres:5432/app", "EMPTY": ""},
		Setup:    &EnvSetup{Run: []string{"uv sync --frozen", `echo "a: b"`}, TimeoutSeconds: 25 * 60},
		Check:    &EnvCommand{Run: "make smoke", TimeoutSeconds: int(DefaultCheckTimeout / time.Second)},
		Packages: []string{"libpq-dev", "ffmpeg"}, Inputs: []string{"uv.lock", "app/go.sum"},
		Resources: &EnvResources{CPUs: 4, MemoryMB: 8192, DiskGB: 40},
		Secrets:   []SecretNeed{{Name: "maps-key", Why: "the map tests call the live service"}},
	}
	if !reflect.DeepEqual(e, want) {
		t.Fatalf("parsed\n%+v\nwant\n%+v", e, want)
	}
	if got := e.NotApplied(); !reflect.DeepEqual(got, []string{"packages"}) {
		t.Fatalf("not applied %v", got)
	}
	if got := e.ServicesMemoryMB(); got != 1024+DefaultServiceMemoryMB {
		t.Fatalf("services' memory %d", got)
	}
}

// The shortest useful files, and each key's shorthand.
func TestParseEnvironmentShortForms(t *testing.T) {
	t.Parallel()
	if e := parseEnv(t, "version: 1\n"); e.Setup != nil || e.Check != nil || len(e.Services) != 0 || e.NotApplied() != nil {
		t.Fatalf("%+v", e)
	}
	e := parseEnv(t, "version: 1\nsetup:\n- npm ci\n- npm run build\nservices:\n- name: db\n  image: "+pgImage+"\n  ready: pg_isready\ncheck: {run: npm test, timeout: 10m}\n")
	if !reflect.DeepEqual(e.Setup.Run, []string{"npm ci", "npm run build"}) || e.Setup.TimeoutSeconds != 20*60 {
		t.Fatalf("setup %+v", e.Setup)
	}
	if r := e.Services[0].Ready; r.Run != "pg_isready" || r.TimeoutSeconds != int(DefaultReadyTimeout/time.Second) {
		t.Fatalf("ready %+v", r)
	}
	if e.Check.TimeoutSeconds != 600 {
		t.Fatalf("check %+v", e.Check)
	}
	if e := parseEnv(t, "version: 1\nsetup: [make deps]\n"); e.Setup.Run[0] != "make deps" {
		t.Fatalf("%+v", e.Setup)
	}
	if e := parseEnv(t, "version: 1\nsetup: [\"echo a # b\", 'echo c # d'] # a comment\n"); !reflect.DeepEqual(e.Setup.Run, []string{"echo a # b", "echo c # d"}) {
		t.Fatalf("a # in quotes: %q", e.Setup.Run)
	}
}

// A file that is not exactly what it should be is refused, with the line and what is wrong.
func TestParseEnvironmentRefuses(t *testing.T) {
	t.Parallel()
	svc := func(lines string) string {
		return "version: 1\nservices:\n  - name: db\n    image: " + pgImage + "\n" + lines
	}
	many := func(n int, f string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, f, i)
		}
		return b.String()
	}
	for name, tc := range map[string]struct{ src, want string }{
		"empty":                      {"", "version: 1"},
		"no version":                 {"env:\n  A: b\n", "version: 1"},
		"another version":            {"version: 2\n", "line 1: version"},
		"an unknown key":             {"version: 1\nservcies: []\n", `line 2: unknown key "servcies"`},
		"an unknown service key":     {svc("    ports: [5432]\n"), `line 5: unknown key "ports"`},
		"a volume":                   {svc("    volumes: [/srv]\n"), `line 5: unknown key "volumes"`},
		"a repeated key":             {"version: 1\nenv:\n  A: b\n  A: c\n", "line 4: A is given twice"},
		"a tab":                      {"version: 1\nenv:\n\tA: b\n", "line 3: indent with spaces"},
		"a bad indent":               {"version: 1\nenv:\n    A: b\n  B: c\n", "line 4: "},
		"a key with no value":        {"version: 1\ncheck:\n", "line 2: check needs a value"},
		"a block scalar":             {"version: 1\ncheck: |\n  make\n", "line 2: "},
		"an anchor":                  {"version: 1\ncheck: &a make\n", "line 2: "},
		"a mapping for a list":       {"version: 1\nservices: {name: db}\n", "line 2: services is a list"},
		"a list for a mapping":       {"version: 1\nenv: [A]\n", "line 2: env is a mapping"},
		"a mapping for a scalar":     {svc("    memoryMB: {a: 1}\n"), "line 5: memoryMB is one value"},
		"an unquoted colon":          {"version: 1\nsetup:\n  - echo a: b\n", "line 3: "},
		"too large":                  {"version: 1\n#" + strings.Repeat("x", maxEnvironmentFile), "64 KiB"},
		"a service with no name":     {"version: 1\nservices:\n  - image: " + pgImage + "\n", "line 3: a service needs a name"},
		"a service with no image":    {"version: 1\nservices:\n  - name: db\n", "line 3: db needs an image"},
		"a name that is no host":     {"version: 1\nservices:\n  - name: My_DB\n    image: " + pgImage + "\n", "line 3: "},
		"a service called localhost": {"version: 1\nservices:\n  - name: localhost\n    image: " + pgImage + "\n", "line 3: "},
		"a repeated service":         {svc("  - name: db\n    image: " + pgImage + "\n"), "line 5: the name \"db\" is taken"},
		"too many services":          {"version: 1\nservices:\n" + many(MaxServices+1, "  - {name: s%d, image: "+pgImage+", memoryMB: 64}\n"), "more than 8"},
		"an image by tag":            {"version: 1\nservices:\n  - {name: db, image: \"docker.io/library/postgres:18\"}\n", "pinned by digest"},
		"another registry":           {"version: 1\nservices:\n  - {name: db, image: quay.io/a/b@sha256:" + strings.Repeat("a", 64) + "}\n", "docker.io or ghcr.io"},
		"no registry":                {"version: 1\nservices:\n  - {name: db, image: postgres@sha256:" + strings.Repeat("a", 64) + "}\n", "docker.io or ghcr.io"},
		"an image that is an option": {"version: 1\nservices:\n  - {name: db, image: --privileged}\n", "docker.io or ghcr.io"},
		"too little memory":          {svc("    memoryMB: 1\n"), "line 5: "},
		"too much memory":            {svc("    memoryMB: 9999999\n"), "line 5: "},
		"too much memory in all":     {"version: 1\nservices:\n" + many(3, "  - {name: s%d, image: "+pgImage+", memoryMB: 32768}\n"), "in all"},
		"a ready timeout of zero":    {svc("    ready: {run: x, timeout: 0s}\n"), "line 5: "},
		"a ready with no command":    {svc("    ready: {timeout: 5s}\n"), "line 5: ready needs run"},
		"a setup over its limit":     {"version: 1\nsetup: {run: [make], timeout: 3h}\n", "line 2: "},
		"timeouts over a start":      {"version: 1\nsetup: {run: [make], timeout: 45m}\ncheck: {run: make, timeout: 15m}\n", "add up to"},
		"an empty setup":             {"version: 1\nsetup: []\n", "line 2: setup"},
		"an env name":                {"version: 1\nenv: {\"A-B\": c}\n", "line 2: "},
		"an env the runner sets":     {"version: 1\nenv: {INTELLIGENCE_RUN_TOKEN: c}\n", "INTELLIGENCE_RUN_TOKEN"},
		"a provider login":           {"version: 1\nenv: {ANTHROPIC_BASE_URL: c}\n", "ANTHROPIC_BASE_URL"},
		"a PDW route":                {"version: 1\nenv: {PDW_API_URL: c}\n", "PDW_API_URL"},
		"a proxy":                    {"version: 1\nenv: {https_proxy: c}\n", "https_proxy"},
		"PATH":                       {"version: 1\nenv: {PATH: /x}\n", "PATH"},
		"a loader variable":          {"version: 1\nenv: {LD_PRELOAD: /x.so}\n", "LD_PRELOAD"},
		"a token in env":             {"version: 1\nenv:\n  T: ghp_" + strings.Repeat("a", 36) + "\n", "line 3: T looks like a credential"},
		"a token in a service":       {svc("    env: {T: igt_" + strings.Repeat("a", 43) + "}\n"), "line 5: T looks like a credential"},
		"a token in a command":       {"version: 1\ncheck: curl -H ghp_" + strings.Repeat("a", 36) + "\n", "looks like a credential"},
		"too many env values":        {"version: 1\nenv:\n" + many(MaxEnvironmentValues+1, "  A%d: b\n"), "more than 64"},
		"a package that is a path":   {"version: 1\npackages: [../x]\n", "line 2: "},
		"an input outside":           {"version: 1\ninputs: [../x]\n", "line 2: "},
		"an absolute input":          {"version: 1\ninputs: [/etc/passwd]\n", "line 2: "},
		"resources out of range":     {"version: 1\nresources: {cpus: 0}\n", "line 2: "},
		"an unknown resource":        {"version: 1\nresources: {gpus: 1}\n", `unknown key "gpus"`},
		"a secret with a value":      {"version: 1\nsecrets:\n  - {name: k, why: because, value: hunter2}\n", `line 3: unknown key "value"`},
		"a secret's name climbs":     {"version: 1\nsecrets:\n  - {name: acme/../k, why: because}\n", "line 3: a secret's name"},
		"a secret with no reason":    {"version: 1\nsecrets:\n  - {name: k}\n", "line 3: k needs why"},
		"a list nested too deep":     {"version: 1\npackages: [[[[[[[[a]]]]]]]]\n", "line 2: "},
		"an unclosed list":           {"version: 1\npackages: [a, b\n", "line 2: "},
		"an unclosed mapping":        {"version: 1\nenv: {\n", "line 2: "},
		"something after a list":     {"version: 1\npackages: [a] b\n", "line 2: "},
	} {
		_, err := ParseEnvironment([]byte(tc.src))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
			continue
		}
		for _, v := range []string{"hunter2", "ghp_aaaa", "igt_aaaa"} {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%s: the error repeats the value: %v", name, err)
			}
		}
	}
}

// No input panics or hangs the parser.
func FuzzParseEnvironment(f *testing.F) {
	f.Add("version: 1\nservices:\n- name: a\n  image: b\n")
	f.Add("version: 1\nenv: {A: [b, {c: d}]}\n")
	f.Add("A: {")
	f.Add("- - - a\n -\n")
	f.Fuzz(func(_ *testing.T, src string) { _, _ = ParseEnvironment([]byte(src)) })
}

// What `intelligence environment check` prints: what would start, with what, and what is not
// applied yet.
func TestEnvironmentPlan(t *testing.T) {
	t.Parallel()
	e := parseEnv(t, "version: 1\nservices:\n  - name: db\n    image: "+pgImage+"\n    ready: pg_isready\n    memoryMB: 256\n"+
		"env: {A: b}\nsetup: [make deps]\ncheck: make smoke\nsecrets: [{name: maps-key, why: live maps}]\npackages: [ffmpeg]\n")
	plan := e.Plan()
	for _, want := range []string{"db", pgImage, "256 MB", "pg_isready", "A=b", "make deps", "20m", "make smoke", "Not applied yet",
		"maps-key", "live maps", "ffmpeg", "CHOWN"} {
		if !strings.Contains(plan, want) {
			t.Errorf("the plan lacks %q:\n%s", want, plan)
		}
	}
	if plan := parseEnv(t, "version: 1\n").Plan(); !strings.Contains(plan, ".agents/setup") || strings.Contains(plan, "Not applied yet") {
		t.Errorf("an empty file's plan:\n%s", plan)
	}
}

// The runtime docs' example is the format's one description: it parses, and it has every key. The names
// env may not set are all there too.
func TestTheREADMEsEnvironmentParses(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../docs/runtime-and-security.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(b), "### Repository environments (V2)")
	_, rest, _ = strings.Cut(rest, "```yaml\n")
	src, rules, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatal("the README has no example of the file")
	}
	for _, name := range slices.Concat(slices.Sorted(maps.Keys(reservedEnv)), reservedEnvPrefixes) {
		if !strings.Contains(rules, "`"+name+"`") {
			t.Errorf("the README does not say that env may not set %s", name)
		}
	}
	e := parseEnv(t, strings.ReplaceAll(src, "<64 hex digits>", strings.Repeat("a", 64)))
	v := reflect.ValueOf(e)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("the example has no %s", v.Type().Field(i).Name)
		}
	}
	if len(e.Services) != 1 || reflect.ValueOf(e.Services[0]).FieldByName("Ready").IsNil() {
		t.Errorf("the example's service: %+v", e.Services)
	}
}

func TestRepositoryEnvironmentResources(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../" + EnvironmentFile)
	if err != nil {
		t.Fatal(err)
	}
	e := parseEnv(t, string(b))
	if e.Resources == nil || e.Resources.CPUs != 4 || e.Resources.MemoryMB != 8192 {
		t.Fatalf("repository resources = %+v", e.Resources)
	}
	for _, want := range []string{"go.sum", "bun.lock", "tools/go.sum", ".golangci.yml"} {
		if !slices.Contains(e.Inputs, want) {
			t.Errorf("%s inputs %v lacks %q", EnvironmentFile, e.Inputs, want)
		}
	}
	for _, in := range e.Inputs {
		if _, err := os.Stat("../../" + in); err != nil {
			t.Errorf("%s input %q does not exist: %v", EnvironmentFile, in, err)
		}
	}
	for _, k := range []string{"GOCACHE", "GOLANGCI_LINT_CACHE"} {
		if v, ok := e.Env[k]; ok {
			t.Errorf("%s should leave %s at its $HOME/.cache default (packed by saved setups), got %q", EnvironmentFile, k, v)
		}
	}
	if e.Setup == nil || !slices.Contains(e.Setup.Run, "make lint-go") {
		t.Errorf("%s setup %+v does not warm lint caches with make lint-go", EnvironmentFile, e.Setup)
	}
}

func TestEnvironmentResourceLimits(t *testing.T) {
	t.Parallel()
	e := parseEnv(t, "version: 1\nresources: {cpus: 16, memoryMB: 32768, diskGB: 100}\n")
	if plan := e.Plan(); strings.Contains(plan, "Not applied") || !strings.Contains(plan, "cpus 16, memoryMB 32768, diskGB 100") {
		t.Fatal(plan)
	}
	for field, limit := range map[string]string{"cpus: 16.01": "16", "memoryMB: 32769": "32768", "diskGB: 101": "100"} {
		if _, err := ParseEnvironment([]byte("version: 1\nresources: {" + field + "}\n")); err == nil || !strings.Contains(err.Error(), limit) {
			t.Errorf("%s should name its limit %s: %v", field, limit, err)
		}
	}
}
