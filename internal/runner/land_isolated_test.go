package runner

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a land decides and pushes comes from the runner's own Git configuration and the repository on
// record, whatever the run's checkout is set to.

// hookMarks gives dir's checkout one of each client hook a land could meet, and returns the file they
// add their names to.
func hookMarks(t *testing.T, dir string) string {
	t.Helper()
	mark := filepath.Join(t.TempDir(), "hooks-ran")
	hooks := gitT(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pre-push", "post-checkout", "reference-transaction", "post-commit", "post-rewrite", "post-index-change"} {
		if err := os.WriteFile(filepath.Join(hooks, name), []byte("#!/bin/sh\necho "+name+" >> '"+mark+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return mark
}

func TestLandRunsNoHookOfTheCheckout(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"})
	g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	mark := hookMarks(t, g.clone)
	res := g.land(sha, sha, nil)
	if res.Outcome != LandLanded || res.Landed != g.remoteMain() {
		t.Fatalf("land: %+v", res)
	}
	if ran, err := os.ReadFile(mark); err == nil {
		t.Fatalf("the land ran hooks of the run's checkout: %s", ran)
	}
}

// otherRepository is a repository with a main of its own, that dir's checkout is set to read and push
// in the place of the one on record.
func otherRepository(t *testing.T, g *landRig, dir string) string {
	t.Helper()
	other := newLandRig(t, landGates)
	other.moveMain("elsewhere", map[string]string{"elsewhere.txt": "x\n"})
	for _, from := range []string{"file://" + g.remote, g.remote} {
		gitT(t, dir, "config", "--add", "url."+other.remote+".insteadOf", from)
	}
	return other.remote
}

func TestLandReadsAndPushesTheRepositoryOnRecord(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	c, clone := landConfig(t, g)
	sha := g.commit(clone, "add a", map[string]string{"a.txt": "a\n"})
	base := g.moveMain("add b", map[string]string{"b.txt": "b\n"})
	other := otherRepository(t, g, clone)
	was := gitT(t, other, "rev-parse", "main")
	res, err := mainLand(context.Background(), c, sha, sha, filepath.Join(c.IO, "land-1"), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != LandLanded || res.Base != base || res.Landed != g.remoteMain() {
		t.Errorf("land %+v: want base %s, and the landed commit on the repository on record (at %s)", res, short(base), short(g.remoteMain()))
	}
	if now := gitT(t, other, "rev-parse", "main"); now != was {
		t.Errorf("the land pushed %s to another repository", short(now))
	}
}

// holds lists the files under dirs whose content has text.
func holds(t *testing.T, text string, dirs ...string) []string {
	t.Helper()
	var out []string
	for _, d := range dirs {
		_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				if b, rerr := os.ReadFile(p); rerr == nil && strings.Contains(string(b), text) {
					out = append(out, p)
				}
			}
			return nil
		})
	}
	return out
}

// Only the host has a land's push token: no directory or command of the run's container does.
func TestLandLeavesNoPushTokenWhereTheRunCanRead(t *testing.T) {
	t.Parallel()
	h := newLandHost(t, "https://github.com/acme/app")
	h.eng.exec = func(_ context.Context, argv []string, out string) (ExecResult, error) {
		if at := holds(t, "igt_landtoken", filepath.Join(h.dir, "io"), filepath.Join(h.dir, "work")); len(at) > 0 {
			t.Errorf("the push token is in %v while the container runs the land", at)
		}
		if s := strings.Join(argv, " "); strings.Contains(s, "igt_landtoken") {
			t.Errorf("the push token is in the command: %s", s)
		}
		writeLand(t, out, LandResult{Outcome: LandNotRun, Sha: landSha, Protocol: LandProtocol, Detail: "stopped"})
		return ExecResult{ExitCode: 1}, nil
	}
	if _, err := h.m.Land(t.Context(), landReq(landCmd)); err != nil {
		t.Fatal(err)
	}
}
