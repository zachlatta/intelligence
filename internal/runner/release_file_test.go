package runner

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// This repository's own release rules, as the server and a release host read them.
func repoReleaseRules(t *testing.T) ([]byte, ReleaseRules) {
	t.Helper()
	src, err := os.ReadFile("../../" + ReleaseFile)
	if err != nil {
		t.Fatal(err)
	}
	var rules ReleaseRules
	d := json.NewDecoder(bytes.NewReader(src))
	d.DisallowUnknownFields()
	if err := d.Decode(&rules); err != nil {
		t.Fatalf("%s: %v", ReleaseFile, err)
	}
	return src, rules
}

// The file is public: it names no host. Its commands are ones a shell can read.
func TestRepositoryReleaseFile(t *testing.T) {
	t.Parallel()
	src, rules := repoReleaseRules(t)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(src, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		if strings.EqualFold(name, "hosts") {
			t.Errorf("%s names hosts, which the server's own settings do", ReleaseFile)
		}
	}
	if want := "scripts/preflight -fetch=false && make lint-go"; rules.Preflight != want {
		t.Errorf("preflight is %q, want %q: a release's checkout has no network to fetch with", rules.Preflight, want)
	}
	if rules.Suite != "" || rules.Docker != "make test-docker" {
		t.Errorf("the suite is %q and the Docker check %q: a release runs the whole suite once, in make test-docker", rules.Suite, rules.Docker)
	}
	if len(rules.Conditional) != 0 {
		t.Errorf("conditional is %v: it names CI checks to watch after a push, and CI has none that runs only for some paths", rules.Conditional)
	}
	for _, command := range []string{rules.Preflight, rules.Docker, rules.Compatibility} {
		if out, err := exec.CommandContext(t.Context(), "sh", "-n", "-c", command).CombinedOutput(); err != nil {
			t.Errorf("%q: %v: %s", command, err, out)
		}
	}
}

// The sealed policy already scans and lints. The train that introduces the split
// also sees the old public "make preflight" on its base.
func TestRepositoryTrainChecks(t *testing.T) {
	t.Parallel()
	_, rules := repoReleaseRules(t)
	gates, err := os.ReadFile("../../" + GatesFile)
	if err != nil {
		t.Fatal(err)
	}
	const old = "checks:\n  - {name: preflight, run: make preflight, public: true, timeout: 10m}\n"
	for _, policy := range []string{"scripts/preflight -fetch=false && make lint-go", "make preflight"} {
		for phase, base := range map[string]string{"transition": old, "steady": string(gates)} {
			t.Run(policy+"/"+phase, func(t *testing.T) {
				r := rules
				r.Preflight = policy
				want := []GateCheck{{Name: "preflight", Run: policy, Timeout: time.Hour, Required: true, Public: true, Heavy: true}}
				checkTrainPlans(t, r, base, string(gates), want)
			})
		}
	}
	t.Run("other repository", func(t *testing.T) {
		r := rules
		r.Health = "app"
		r.Preflight = "make preflight"
		checkTrainPlans(t, r, old, string(gates), []GateCheck{
			{Name: "preflight", Run: "make preflight", Timeout: time.Hour, Required: true, Public: true},
			{Name: "preflight", Run: "scripts/preflight -fetch=false", Timeout: 10 * time.Minute, Required: true, Public: true},
			{Name: "lint-go", Run: "make lint-go", Timeout: DefaultGateTimeout, Required: true, Heavy: true},
		})
	})
	t.Run("base already covers both", func(t *testing.T) {
		r := rules
		r.Preflight = "make policy-check"
		checkTrainPlans(t, r, old, string(gates), []GateCheck{
			{Name: "preflight", Run: r.Preflight, Timeout: time.Hour, Required: true},
			{Name: "preflight", Run: "make preflight", Timeout: DefaultGateTimeout, Required: true, Public: true, Heavy: true},
		})
	})
	t.Run("additional base check", func(t *testing.T) {
		r := rules
		r.Preflight = "scripts/preflight -fetch=false && make lint-go"
		base := old + "  - {name: lint-go, run: 'make lint-go && make extra'}\n"
		checkTrainPlans(t, r, base, string(gates), []GateCheck{
			{Name: "preflight", Run: r.Preflight, Timeout: time.Hour, Required: true, Public: true, Heavy: true},
			{Name: "lint-go", Run: "make lint-go && make extra", Timeout: DefaultGateTimeout, Required: true},
		})
	})
}

func checkTrainPlans(t *testing.T, rules ReleaseRules, base, tip string, want []GateCheck) {
	t.Helper()
	g := newPlanRig(t, map[string]string{GatesFile: base})
	g.signed("change", map[string]string{GatesFile: tip, "feature.txt": "new\n"})
	plan := g.plan(nil)
	wantCars(t, plan, 0, 1)
	train := plan.Trains[0]
	h := TrainHost{Dir: g.dir, Remote: g.remote, Rules: rules}
	plain, _, err := h.commands(t.Context(), train)
	if err != nil {
		t.Fatal(err)
	}
	container, err := containerTrainChecks(t.Context(), h.env(), h.repo(), rules, train)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(container, want) {
		t.Errorf("container checks: %+v, want %+v", container, want)
	}
	want = append(want, GateCheck{Name: "docker", Run: rules.Docker, Timeout: time.Hour, Required: true})
	if !slices.Equal(plain, want) {
		t.Errorf("plain checks: %+v, want %+v", plain, want)
	}
}

// The file lands nothing by itself. A plan in off or shadow is what it is without the file, and a release
// is refused until the queue file on the base branch says land; then the rules are complete.
func TestRepositoryReleaseFileChangesNothingBeforeLand(t *testing.T) {
	t.Parallel()
	src, rules := repoReleaseRules(t)
	for _, mode := range []string{QueueOff, QueueShadow, QueueLand} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			queue := "mode " + mode + "\nsolo login/ # identity\n"
			plan := func(files map[string]string) (*planRig, PlanResult) {
				g := newPlanRig(t, files)
				g.signed("one", map[string]string{"one.txt": "1\n"})
				g.signed("two", map[string]string{"login/two.txt": "2\n"})
				g.signed("three", map[string]string{"internal/db/migrations/20260102T0000_drop.sql": "ALTER TABLE first DROP COLUMN id;\n"})
				return g, g.plan(nil)
			}
			_, without := plan(map[string]string{QueueFile: queue})
			g, with := plan(map[string]string{QueueFile: queue, ReleaseFile: string(src)})
			if with.Mode != without.Mode || len(with.Trains) != len(without.Trains) || len(with.Out) != len(without.Out) {
				t.Fatalf("the plan changed with the release file:\n%+v\n%+v", without, with)
			}
			for i := range with.Trains {
				wantCars(t, with, i, cars(without, i)...)
			}
			for i, o := range with.Out {
				if was := without.Out[i]; o.RunID != was.RunID || o.State != was.State || o.Why != was.Why {
					t.Errorf("the plan leaves out %+v, without the release file %+v", o, was)
				}
			}
			h := TrainHost{Dir: g.dir, Remote: g.remote, Name: "builder", Rules: rules}
			err := h.policy(t.Context(), g.remoteMain())
			if mode == QueueLand && err != nil {
				t.Fatalf("the rules are not complete: %v", err)
			}
			if mode != QueueLand && (err == nil || !strings.Contains(err.Error(), "did not opt in")) {
				t.Fatalf("a release in %s: %v", mode, err)
			}
		})
	}
}

// This repository's queue opts in to automated landing; the owner's confirmation on /queue still gates live pushes.
func TestRepositoryQueueFileEnablesLand(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../../" + QueueFile)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := ParseQueueFile(src); err != nil || c.Mode != QueueLand {
		t.Fatalf("%s says mode %q (%v), want %q", QueueFile, c.Mode, err, QueueLand)
	}
}
