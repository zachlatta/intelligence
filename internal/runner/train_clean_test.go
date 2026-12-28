package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func age(t *testing.T, d time.Duration, paths ...string) {
	t.Helper()
	at := time.Now().Add(-d)
	for _, p := range paths {
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTrainCheckoutsGo: what tested and abandoned releases left on the host goes, and nothing that a
// release still has, a command still uses, a new release just made or a delivery is proven by.
func TestTrainCheckoutsGo(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	h, _ := localTrainService(t, g, local.Rules, "green")
	checkout := func(c string) string {
		id := strings.Repeat(c, 64)
		dir := filepath.Join(h.Dir, id)
		if err := os.MkdirAll(filepath.Join(dir, "deps", "module"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{filepath.Join(dir, "deps", "module", "file"), dir + ".build", dir + ".proof"} {
			if err := os.WriteFile(name, []byte("x"), 0o400); err != nil {
				t.Fatal(err)
			}
		}
		// Package managers leave folders nobody may write.
		if err := os.Chmod(filepath.Join(dir, "deps", "module"), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "deps", "module"), 0o700) })
		age(t, time.Hour, dir, dir+".build", dir+".proof")
		return id
	}
	made := func(name string, d time.Duration) string {
		p := filepath.Join(h.Dir, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		age(t, d, p)
		return name
	}
	tested, live, inUse, fresh := checkout("a"), checkout("b"), checkout("c"), checkout("d")
	age(t, time.Minute, filepath.Join(h.Dir, fresh+".build"))
	buildOnly := strings.Repeat("e", 64) + ".build" // assembled, never tested
	if err := os.WriteFile(filepath.Join(h.Dir, buildOnly), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	age(t, time.Hour, filepath.Join(h.Dir, buildOnly))
	gone := []string{tested, tested + ".build", tested + ".proof", buildOnly, made("triage-1", 7*time.Hour), made("incoming-1", 7*time.Hour)}
	stay := []string{live, live + ".build", live + ".proof", inUse, inUse + ".build", inUse + ".proof", fresh, fresh + ".build", fresh + ".proof",
		made("triage-2", time.Hour), made("triage-3", 7*time.Hour), made("history.git", 100*time.Hour), made("0123456789abcdef.git", 100*time.Hour), made("other", 100*time.Hour)}
	send := "send-00000000-0000-4000-8000-000000000001"
	for _, name := range []string{send, send + ".lock"} {
		if err := os.WriteFile(filepath.Join(h.Dir, name), []byte("sent"), 0o600); err != nil {
			t.Fatal(err)
		}
		age(t, 1000*time.Hour, filepath.Join(h.Dir, name))
		stay = append(stay, name)
	}
	for _, name := range []string{inUse, "triage-3"} {
		unlock, err := useCheckout(filepath.Join(h.Dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
	}
	there := func() (names []string) {
		all, err := os.ReadDir(h.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range all {
			names = append(names, d.Name())
		}
		return names
	}
	if err := h.Clean(t.Context(), []string{live}); err != nil {
		t.Fatal(err)
	}
	h.cleanIdle(t)
	names := there()
	for _, name := range gone {
		if slices.Contains(names, name) {
			t.Errorf("%s stayed", name)
		}
	}
	for _, name := range stay {
		if !slices.Contains(names, name) {
			t.Errorf("%s is gone", name)
		}
	}
	for _, name := range names {
		if strings.HasPrefix(name, "trash-") {
			t.Errorf("%s was not deleted", name)
		}
	}
}

// cleanIdle waits until nothing is being deleted.
func (h GitHubTrain) cleanIdle(t *testing.T) {
	t.Helper()
	unlock, err := lockFile(t.Context(), filepath.Join(h.Dir, "clean.lock"))
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

type cleaningIsolation struct {
	TrainIsolation
	check func()
}

func (i cleaningIsolation) Run(ctx context.Context, before func(context.Context) error, dir string, env []string, c GateCheck) (GateOutcome, error) {
	i.check()
	return i.TrainIsolation.Run(ctx, before, dir, env, c)
}

// TestTrainCleanDuringTest: a checkout that is being tested is never removed, even when the server no
// longer has its release (it stopped) and the test has run for hours.
func TestTrainCleanDuringTest(t *testing.T) {
	t.Parallel()
	g, local := releaseRig(t, "true")
	h, _ := localTrainService(t, g, local.Rules, "green")
	g.signed("one", map[string]string{"one.txt": "1\n"})
	b, _, err := h.Assemble(t.Context(), g.items, local.Bundle)
	if err != nil || b.Checkout == "" {
		t.Fatal(err)
	}
	dir := filepath.Join(h.Dir, b.Checkout)
	ran := 0
	h.Isolation = cleaningIsolation{h.Isolation, func() {
		ran++
		age(t, 100*time.Hour, dir, dir+".build")
		if err := h.Clean(t.Context(), nil); err != nil {
			t.Error(err)
		}
		h.cleanIdle(t)
	}}
	p, err := h.Test(t.Context(), b)
	if err != nil || !p.Green(b) || ran != len(b.Checks) {
		t.Fatalf("the test lost its checkout after %d checks: %v", ran, err)
	}
	age(t, time.Hour, dir, dir+".build", dir+".proof")
	if err := h.Clean(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	h.cleanIdle(t)
	if left, _ := filepath.Glob(dir + "*"); len(left) != 0 {
		t.Fatalf("the finished test's checkout stayed: %v", left)
	}
}
