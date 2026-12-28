package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func releaseRig(t *testing.T, suite string) (*planRig, TrainHost) {
	rules := ReleaseRules{Branch: "main", Lane: "shared", Watch: "3m", MigrationOrder: "timestamp", Migrations: []string{"schema/"}, Schema: []string{"models/*.py", "*.go"}, Ancestors: []string{}, Compatibility: "test -n \"$INTELLIGENCE_LAND_RANGE\"", Preflight: "test -f README.md", Suite: suite, Docker: "test -f app.txt", CI: []string{"build"}, Conditional: map[string]string{"models/*.py": "python"}, Health: "service", BotStart: "worker", Post: []string{"smoke"}}
	b, _ := json.Marshal(rules)
	g := newPlanRig(t, map[string]string{ReleaseFile: string(b), QueueFile: "mode land\nsolo login/ # identity\n", GatesFile: landGates})
	for _, k := range []string{"receive.denyDeletes", "receive.denyNonFastForwards"} {
		gitT(t, g.remote, "config", k, "true")
	}
	return g, TrainHost{Dir: g.dir, Remote: g.remote, Name: "builder", Rules: rules, Bundle: func(_ context.Context, id string) (string, error) { return g.files[id], nil }}
}

func TestReleaseRefusesEnvironmentFile(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	g.signed("setup", map[string]string{EnvironmentFile: "version: 1\n"})
	g.items[0].Patch = nil // the host must inspect the actual change too
	g.signed("ordinary", map[string]string{"one": "a"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Out) != 1 || b.Out[0].RunID != g.items[0].RunID || b.Out[0].Why != EnvironmentLandReason ||
		len(b.Train.Items) != 1 || b.Train.Items[0].RunID != g.items[1].RunID {
		t.Fatalf("unexpected assembly: %+v", b)
	}
	setup := PlannedTrain{Base: g.items[0].Base, Tip: g.items[0].Sha}
	if _, _, err := h.commands(t.Context(), setup); !errors.Is(err, ErrTrainMismatch) || !strings.Contains(err.Error(), EnvironmentFile) || !strings.Contains(err.Error(), "ordinary way") {
		t.Fatalf("expected the assembled range to require ordinary land, got %v", err)
	}
}

// TestReleaseRefusesWorkflowFiles: the host looks at the real range, whatever the signed file list says.
func TestReleaseRefusesWorkflowFiles(t *testing.T) {
	t.Parallel()
	for path, refused := range map[string]bool{
		".github/workflows/ci.yml":          true,
		".github/workflows/shared/part.yml": true,
		".github/workflows":                 true,
		".GitHub/Workflows/ci.yml":          true,
		".github/WORKFLOWS/shared/part.yml": true,
		".github":                           false,
		".github/workflows-old/ci.yml":      false,
		"workflows/ci.yml":                  false,
		".github/workflows.md":              false,
		".github/CODEOWNERS":                false,
		"docs/.github/workflows/ci.yml":     false,
	} {
		if IsWorkflowFile(path) != refused {
			t.Errorf("IsWorkflowFile(%q) is %t", path, !refused)
		}
	}
	g, h := releaseRig(t, "true")
	g.moveMain("a workflow", map[string]string{".github/workflows/old.yml": "on: push\n", "draft.yml": "on: pull_request\n"})
	inside := g.signed("inside", map[string]string{".GitHub/Workflows/nested/ci.yml": "on: push\n"}).RunID
	renamed := func(from, to string) string {
		work := filepath.Join(t.TempDir(), "work")
		gitT(t, filepath.Dir(work), "clone", "-q", g.remote, work)
		if err := os.MkdirAll(filepath.Join(work, filepath.Dir(to)), 0o700); err != nil {
			t.Fatal(err)
		}
		gitT(t, work, "mv", from, to)
		gitT(t, work, "commit", "-qm", "rename")
		return g.handOver(work).RunID
	}
	out := renamed(".github/workflows/old.yml", "old.yml")
	in := renamed("draft.yml", ".github/workflows/draft.yml")
	ordinary := g.signed("ordinary", map[string]string{"one": "a"}).RunID
	for i := range g.items {
		g.items[i].Patch = nil // the signed list says nothing of it
	}
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Train.Items) != 1 || b.Train.Items[0].RunID != ordinary || len(b.Out) != 3 {
		t.Fatalf("only the ordinary change goes on: %+v", b)
	}
	for _, o := range b.Out {
		if !slices.Contains([]string{inside, out, in}, o.RunID) || o.State != PlanChanged || o.Why != WorkflowLandReason {
			t.Errorf("a change of a workflow file is out with %+v", o)
		}
	}
	for _, it := range g.items[:3] {
		_, _, err := h.commands(t.Context(), PlannedTrain{Base: it.Base, Tip: it.Sha})
		if !errors.Is(err, ErrTrainMismatch) || !strings.Contains(err.Error(), ".github/workflows, which must land the ordinary way") {
			t.Errorf("a range that changes a workflow file: %v", err)
		}
	}
}

// TestReleaseRulesNameNoHost: the public file has no host names. One that still has them is not the policy.
func TestReleaseRulesNameNoHost(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	b, err := json.Marshal(h.Rules)
	if err != nil || strings.Contains(string(b), "Hosts") || strings.Contains(string(b), h.Name) {
		t.Fatalf("the rules name a host: %s %v", b, err)
	}
	if err := h.policy(t.Context(), g.remoteMain()); err != nil {
		t.Fatal(err)
	}
	h.Name = "second" // no rule changes with the host
	if _, err := h.Current(t.Context()); err != nil {
		t.Fatal(err)
	}
	old := `{"Hosts":["builder"],` + strings.TrimPrefix(string(b), "{")
	if err := h.policy(t.Context(), g.moveMain("old rules", map[string]string{ReleaseFile: old})); !errors.Is(err, ErrTrainMismatch) {
		t.Fatalf("a file with hosts: %v", err)
	}
}

func TestPlanKeepsEnvironmentFileSolo(t *testing.T) {
	t.Parallel()
	// Even a repository that requests land mode can be planned in shadow.
	for _, mode := range []string{QueueShadow, QueueLand} {
		t.Run(mode, func(t *testing.T) {
			g := newPlanRig(t, map[string]string{QueueFile: "mode " + mode + "\nsolo .intelligence/ # repository policy\n"})
			g.signed("setup", map[string]string{EnvironmentFile: "version: 1\n"})
			g.signed("ordinary", map[string]string{"one": "a"})
			res := g.plan(nil)
			wantCars(t, res, 0, 1)
			wantCars(t, res, 1, 2)
			if len(res.Out) != 0 || res.Trains[0].SoloWhy != "repository policy (.intelligence/)" {
				t.Fatalf("expected a solo plan for the signed setup change: %+v", res)
			}
		})
	}
}

func TestReleaseBundleEvidence(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	g.signed("first", map[string]string{"one": "a"})
	fetch := h.Bundle
	h.Bundle = func(context.Context, string) (string, error) { return "", errors.New("download interrupted") }
	if b, err := h.Assemble(t.Context(), g.items); err == nil || len(b.Out) != 0 {
		t.Fatal("failed transport produced a member verdict")
	}
	shadow := g.plan(func(o *PlanOptions) { o.Bundle = h.Bundle })
	if len(shadow.Out) != 1 || shadow.Out[0].State != PlanNoCommits {
		t.Fatal("shadow plan lost the download diagnostic")
	}
	h.Bundle = func(context.Context, string) (string, error) { return filepath.Join(g.dir, "missing"), nil }
	if b, err := h.Assemble(t.Context(), g.items); err == nil || len(b.Out) != 0 {
		t.Fatal("missing download produced a member verdict")
	}
	h.Bundle = fetch
	g.items[0].Bytes++
	if b, err := h.Assemble(t.Context(), g.items); err != nil || len(b.Out) != 1 || b.Out[0].State != PlanNoCommits {
		t.Fatal("invalid bytes must still fail validation", err)
	}
}

func TestReleaseRangeEvidence(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	g.signed("first", map[string]string{"one": "a"})
	g.signed("second", map[string]string{"two": "b"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Train.Items) != 2 {
		t.Fatal("assembly", err)
	}
	ctx := t.Context()
	if err := h.CheckRange(ctx, b); err != nil {
		t.Fatal(err)
	}
	changed := b
	changed.Train.Tip = strings.Repeat("f", 40)
	if err := h.CheckRange(ctx, changed); err == nil || errors.Is(err, ErrTrainMismatch) {
		t.Fatal("missing object is not evidence of a mismatch", err)
	}
	changed.Train.Base, changed.Train.Tip = b.Train.Tip, b.Train.Base
	if err := h.checkRange(ctx, h.repo(), changed); !errors.Is(err, ErrTrainMismatch) {
		t.Fatal("reverse ancestry must fail positively", err)
	}
	changed = b
	changed.Post = []string{"different"}
	if err := h.CheckRange(ctx, changed); !errors.Is(err, ErrTrainMismatch) {
		t.Fatal("different post checks must fail positively", err)
	}
	h.Rules.Suite = "different"
	b.Rules = h.Rules
	if err := h.CheckRange(ctx, b); !errors.Is(err, ErrTrainMismatch) {
		t.Fatal("policy differs from the base", err)
	}
}

func TestReleaseExactGreen(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "test -f one")
	g.signed("first", map[string]string{"one": "a"})
	g.signed("second", map[string]string{"two": "b"})
	ctx := t.Context()
	build, err := h.Assemble(ctx, g.items)
	if err != nil {
		t.Fatal(err)
	}
	if len(build.Train.Items) != 2 {
		t.Fatalf("%+v", build)
	}
	proof, err := h.Test(ctx, build)
	if err != nil || !proof.Green(build) {
		t.Fatalf("%+v %v", proof, err)
	}
	for _, spoil := range []func(*TrainProof){
		func(p *TrainProof) { p.Head = p.Base }, func(p *TrainProof) { p.Base = p.Head }, func(p *TrainProof) { p.Checkout += "x" }, func(p *TrainProof) { p.Outcomes = p.Outcomes[:1] }, func(p *TrainProof) { p.Outcomes[0].Run = "true" }, func(p *TrainProof) { p.Outcomes[0].Result = GateFail },
	} {
		p := proof
		p.Outcomes = slices.Clone(proof.Outcomes)
		spoil(&p)
		if h.Push(ctx, build, p) == nil || g.remoteMain() != build.Train.Base {
			t.Fatal("pushed with a mismatched receipt")
		}
	}
	gitT(t, g.remote, "config", "receive.denyDeletes", "false")
	if h.Push(ctx, build, proof) == nil {
		t.Error("pushed with missing protection")
	}
	gitT(t, g.remote, "config", "receive.denyDeletes", "true")
	// A build can leave a hook in the shared repository.
	hooks := filepath.Join(h.repo(), "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	gitT(t, h.repo(), "config", "core.hooksPath", hooks)
	if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\n: > hook-ran\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := h.Push(ctx, build, proof); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.repo(), "hook-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("release ran the local hook")
	}
	if g.remoteMain() != build.Train.Tip || h.Push(ctx, build, proof) == nil {
		t.Fatal("bad tip or repeated dispatch")
	}
	revert, err := h.TakeBack(ctx, build, build.Train.Items[0].RunID)
	if err != nil {
		t.Fatal(err)
	}
	const identity = "Intelligence <intelligence@local>"
	if got := gitT(t, h.repo(), "show", "-s", "--format=%an <%ae> %cn <%ce>", revert); got != identity+" "+identity {
		t.Fatalf("revert identity: %s", got)
	}
	paths := gitT(t, h.repo(), "diff", "--name-only", build.Train.Tip, revert)
	if paths != "one" || g.remoteMain() != build.Train.Tip {
		t.Fatalf("revert %q", paths)
	}
}

func TestReleaseTriage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, suite string
		culprit     int
		reason      string
	}{
		{"edge", "test ! -e two", 2, "change"}, {"base", "test -e missing", 0, "base"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g, h := releaseRig(t, tt.suite)
			for _, name := range []string{"one", "two", "three"} {
				g.signed(name, map[string]string{name: name})
			}
			b, err := h.Assemble(t.Context(), g.items)
			if err != nil {
				t.Fatal(err)
			}
			p, err := h.Test(t.Context(), b)
			if err != nil || p.Green(b) || p.Failed == "" {
				t.Fatalf("%+v %v", p, err)
			}
			id, why, err := h.Triage(t.Context(), b, p)
			if err != nil || runNumber(id) != tt.culprit || !strings.Contains(why, tt.reason) {
				t.Fatalf("%q %q %v", id, why, err)
			}
			if id != "" {
				b, err = h.Assemble(t.Context(), []PlanItem{g.items[0], g.items[2]})
				if err != nil {
					t.Fatal(err)
				}
				p, err = h.Test(t.Context(), b)
				if err != nil || !p.Green(b) {
					t.Fatal(p, err)
				}
			}
		})
	}
}

func TestReleaseSecondRepository(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "test -f README.md")
	g.signed("schema", map[string]string{"models/model.py": "x=1"})
	g.signed("unrelated", map[string]string{"other": "x"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Train.Items) != 1 || !slices.Contains(b.Post, "ci:python") || !slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
		t.Fatal(b)
	}
	for _, bad := range []func(*TrainHost){func(h *TrainHost) { h.Rules.Lane = "" }, func(h *TrainHost) { h.Name = "" }, func(h *TrainHost) { h.Remote = "https://example.com/group/app" }, func(h *TrainHost) { h.Rules.Ancestors = []string{strings.Repeat("a", 40)} }} {
		other := h
		bad(&other)
		if _, err := other.Assemble(t.Context(), g.items); err == nil {
			t.Fatal("missing or unapproved rule")
		}
	}
	p, err := h.Test(t.Context(), b)
	if err != nil || !p.Green(b) {
		t.Fatal(p, err)
	}
	if err := os.WriteFile(filepath.Join(p.Checkout, "edited"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := h.Push(t.Context(), b, p); !errors.Is(err, ErrTrainUnsent) {
		t.Fatalf("dirty checkout: %v", err)
	}
	g.moveMain("remove rules", map[string]string{ReleaseFile: "{}"})
	if _, err := h.Assemble(t.Context(), g.items); err == nil {
		t.Fatal("no rules")
	}
}

func TestReleaseRebuildAndSchema(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "test -f file")
	g.moveMain("build", map[string]string{LandListFile: testLandList + "#!build cat source > dist/app\n", "source": "old", "dist/app": "old"})
	g.signed("built", map[string]string{"source": "new", "dist/app": "hand"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, h.repo(), "show", b.Train.Tip+":dist/app"); got != "new" {
		t.Fatal("stale build", got)
	}
	g.items = nil
	g.signed("migration", map[string]string{"schema/20260101T0001_second.sql": "ALTER TABLE first DROP COLUMN id;"})
	b, err = h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Out) != 1 || b.Out[0].State != PlanSchema || b.Train.Tip != "" {
		t.Fatalf("unsafe migration: %+v %v", b, err)
	}
	g.items = nil
	g.signed("migration", map[string]string{"schema/20260101T0002_third.sql": "CREATE TABLE third (id int);"})
	b, err = h.Assemble(t.Context(), g.items)
	if err != nil || !slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
		t.Fatal("missing compatibility gate", err)
	}
}

func TestReleaseIndependentLayout(t *testing.T) {
	t.Parallel()
	g, h := releaseRig(t, "true")
	const file = "internal/db/migrations/20260101T0000_archive.sql"
	g.signed("archive", map[string]string{file: "DROP TABLE archived;"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Train.Items) != 1 || len(b.Train.Items[0].Migrations) != 0 ||
		slices.ContainsFunc(b.Checks, func(c GateCheck) bool { return c.Name == "compatibility" }) {
		t.Fatalf("inherited unrelated migration policy: %+v %v", b, err)
	}
	if got := gitT(t, h.repo(), "show", b.Train.Tip+":"+file); got != "DROP TABLE archived;" {
		t.Fatal(got)
	}
}

func TestReleaseRangeInverse(t *testing.T) {
	t.Parallel()
	t.Run("host failures still abort planning", func(t *testing.T) {
		g := newBuildRig(t, nil)
		env := withEnv(g.env(), EnvCheckEnvironment+"={")
		r := rebaser{dir: g.clone, env: g.env(), buildEnv: env, list: LandList{Build: "true"}}
		_, err := r.build(t.Context())
		var failed *BuildError
		if !errors.As(err, &failed) || failed == nil || failed.Outcome.Result != GateError || changeBuildFailed(err) {
			t.Fatalf("invalid environment blamed on change: %v", err)
		}
		r.buildEnv, r.list.Build = g.env(), "exit 3"
		_, err = r.build(t.Context())
		if !changeBuildFailed(errors.Join(err, nil)) || changeBuildFailed(errors.Join(err, errors.New("checkout restoration failed"))) {
			t.Fatalf("misclassified build or restoration failure: %v", err)
		}
		// A zero check deadline expires immediately, without waiting for a real build.
		out := runCheck(t.Context(), g.env(), g.clone, GateCheck{Name: "build", Run: "true", Timeout: 0, Required: true})
		if out.Result != GateTimeout || changeBuildFailed(&BuildError{Command: out.Run, Outcome: out}) {
			t.Fatalf("timeout blamed on change: %+v", out)
		}

		base := g.remoteMain()
		sha := g.commit(g.clone, "generated output", map[string]string{"dist/app.js": "changed"})
		res := g.landEnv(sha, "", env, nil)
		if res.Outcome != LandNotRun || checkResults(res) != "build:"+GateError || res.Pushed || g.remoteMain() != base || LandEvidenceProblem(res) != "" {
			t.Fatalf("ordinary land lost the host error: %+v", res)
		}
	})
	t.Run("later build removes an added output", func(t *testing.T) {
		g, h := releaseRig(t, "true")
		const build = "mkdir -p dist && git rm -q -f --ignore-unmatch dist/trigger && if test -f enabled && ! test -f disabled; then echo yes > dist/feature; else git rm -q -f --ignore-unmatch dist/feature; fi"
		g.moveMain("build", map[string]string{LandListFile: testLandList + "#!build " + build + "\n"})
		g.signed("add", map[string]string{"enabled": "yes", "dist/feature": "yes\n"})
		g.signed("remove", map[string]string{"disabled": "yes", "dist/trigger": "rebuild"})
		ctx := t.Context()
		b, err := h.Assemble(ctx, g.items)
		if err != nil || len(b.Train.Items) != 2 {
			t.Fatalf("assembly: %+v %v", b, err)
		}
		if got := gitT(t, h.repo(), "ls-tree", "--name-only", b.Train.Tip, "--", "dist/feature"); got != "" {
			t.Fatal("second build did not remove the first output")
		}
		p, err := h.Test(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Push(ctx, b, p); err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{"", "dist/feature"} {
			back, err := h.TakeBack(ctx, b, b.Train.Items[i].RunID)
			if err != nil {
				t.Fatal(err)
			}
			if got := gitT(t, h.repo(), "ls-tree", "--name-only", back, "--", "dist/feature"); got != want {
				t.Fatalf("inverse output %q, want %q", got, want)
			}
		}
	})
	for _, command := range []string{"", "#!build false\n", "#!build test -f enabled\n"} {
		t.Run("unrebuildable change "+command, func(t *testing.T) {
			g, h := releaseRig(t, "true")
			g.moveMain("build", map[string]string{LandListFile: testLandList + command + "# policy\n"})
			g.signed("broken", map[string]string{"enabled": "yes", "dist/app": "output"})
			g.signed("other", map[string]string{"unrelated": "ok"})
			b, err := h.Assemble(t.Context(), g.items)
			if err != nil || len(b.Out) != 1 || b.Out[0].RunID != g.items[0].RunID || b.Out[0].State != PlanChanged ||
				len(b.Train.Items) != 1 || b.Train.Items[0].RunID != g.items[1].RunID {
				t.Fatalf("did not isolate bad build: %+v %v", b, err)
			}
		})
	}
	g, h := releaseRig(t, "true")
	g.moveMain("build", map[string]string{LandListFile: testLandList + "#!build cat a b > dist/app\n", "a": "A", "b": "B", "dist/app": "AB"})
	dir := t.TempDir()
	gitT(t, dir, "clone", "-q", g.remote, ".")
	gitT(t, dir, "checkout", "-qb", "side")
	g.commit(dir, "source", map[string]string{"a": "X", "dist/app": "XB"})
	gitT(t, dir, "checkout", "-q", "main")
	g.commit(dir, "extra", map[string]string{"extra": "included"})
	gitT(t, dir, "merge", "--no-edit", "side")
	g.handOver(dir)
	g.signed("other", map[string]string{"b": "Y", "dist/app": "AY"})
	b, err := h.Assemble(t.Context(), g.items)
	if err != nil || len(b.Train.Items) != 2 {
		t.Fatalf("range assembly: %+v %v", b, err)
	}
	p, err := h.Test(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Push(t.Context(), b, p); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"AY", "XB"} {
		back, err := h.TakeBack(t.Context(), b, b.Train.Items[i].RunID)
		if err != nil {
			t.Fatal(err)
		}
		if got := gitT(t, h.repo(), "show", back+":dist/app"); got != want {
			t.Fatalf("generated output %q, want %q", got, want)
		}
		if got := gitT(t, h.repo(), "ls-tree", "--name-only", back, "--", "extra"); (got == "") != (i == 0) {
			t.Fatal("merge history restored incorrectly")
		}
	}
}
