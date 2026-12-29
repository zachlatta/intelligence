package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// `runner land` in a container stand-in: Config on a local bare origin and a clone of it.
func landConfig(t *testing.T, g *landRig) (*Config, string) {
	t.Helper()
	work := t.TempDir()
	repo := "file://" + g.remote
	_, name, err := CloneURL(repo)
	if err != nil {
		t.Fatal(err)
	}
	gitT(t, work, "clone", "-q", g.remote, filepath.Join(work, name))
	c := &Config{Repo: repo, Work: work, IO: t.TempDir(), Environ: g.env(), GitName: "Run", GitEmail: "run@example.com"}
	return c, filepath.Join(work, name)
}

// failWrites makes the first n result writes fail, as a full disk or a file size limit would.
func failWrites(t *testing.T, n int) {
	t.Helper()
	orig := writeLandResult
	calls := 0
	writeLandResult = func(path string, b []byte) error {
		calls++
		if calls <= n {
			return errors.New("file too large")
		}
		return orig(path, b)
	}
	t.Cleanup(func() { writeLandResult = orig })
}

// The review's reproduction, deterministic: a changed-base land pushes, then recording its result
// fails. The push happened, so the land must never be recorded as not run: the runner records a
// compact uncertain result when it can, and nothing when it cannot (which the host reports
// uncertain too). Not parallel: it swaps the result writer.
func TestRunnerLandFailingToRecordAfterAPushIsNeverNotRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails int
	}{{"compact record", 1}, {"no record at all", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newLandRig(t, landGates)
			c, clone := landConfig(t, g)
			sha := g.commit(clone, "add a", map[string]string{"a.txt": "a\n"})
			g.moveMain("add b", map[string]string{"b.txt": "b\n"})
			before := g.remoteMain()
			failWrites(t, tc.fails)
			out := filepath.Join(c.IO, "land-1-"+sha)
			res, err := mainLand(context.Background(), c, sha, sha, out, false)
			if err == nil || !res.Pushed || res.Outcome != LandLanded {
				t.Fatalf("land: %+v %v", res, err)
			}
			if g.remoteMain() == before || g.remoteMain() != res.Landed {
				t.Fatalf("remote %s: the land did not push", g.remoteMain())
			}
			got, rerr := ReadLandResult(out)
			switch tc.fails {
			case 1:
				if rerr != nil || got.Outcome != LandUncertain || got.Protocol != LandProtocol {
					t.Fatalf("recorded %+v %v, want uncertain", got, rerr)
				}
			default:
				if !os.IsNotExist(rerr) {
					t.Fatalf("recorded %+v %v, want nothing", got, rerr)
				}
			}
			if got.Outcome == LandNotRun {
				t.Fatal("a land that pushed was recorded as not run")
			}
		})
	}
}

// The control: a land that fails before any push (the commit is not in the checkout) is recorded
// not run, and pushes nothing.
func TestRunnerLandFailingBeforeAPushIsNotRun(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	c, _ := landConfig(t, g)
	sha := g.commit(g.clone, "add a", map[string]string{"a.txt": "a\n"}) // in another clone only
	before := g.remoteMain()
	out := filepath.Join(c.IO, "land-1-"+sha)
	if _, err := mainLand(context.Background(), c, sha, "", out, false); err == nil {
		t.Fatal("a land of a commit the checkout lacks ran")
	}
	got, err := ReadLandResult(out)
	if err != nil || got.Outcome != LandNotRun || got.Protocol != LandProtocol || g.remoteMain() != before {
		t.Fatalf("recorded %+v %v (remote %s, was %s)", got, err, g.remoteMain(), before)
	}
}
