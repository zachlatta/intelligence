package web

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// TestDevboxProposeBrowser serves a throwaway Grimm session on a server whose devboxes come from
// the fake provider (nothing is ordered) and runs DEVBOX_PROPOSE_SCRIPT (a browser driver) against
// it, for the What's New demo and reviews: DEVBOX_PROPOSE_SCRIPT=driver.py DEVBOX_PROPOSE_OUT=dir
// go test -run TestDevboxProposeBrowser ./internal/web. The script gets the URL, the Grimm session
// id, the session cookie's name and value, and the output directory. Create holds until the test
// ends, so an approved box stays provisioning.
func TestDevboxProposeBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("DEVBOX_PROPOSE_SCRIPT")
	if script == "" {
		t.Skip("DEVBOX_PROPOSE_SCRIPT not set")
	}
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	fake.SetCreateHook(func(ctx context.Context, _ devbox.CreateReq) error {
		select {
		case <-t.Context().Done():
		case <-ctx.Done():
		}
		return ctx.Err()
	})
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: fake.Name(), HostNamePrefix: "zrl-devbox"}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	ensureChanges(h)
	session, _ := readySession(t, h)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE grimm_sessions SET title = 'try a devbox' WHERE id = $1`, session); err != nil {
		t.Fatal(err)
	}

	srv := serve(t, h)
	out := os.Getenv("DEVBOX_PROPOSE_OUT")
	if out == "" {
		out = t.TempDir()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL, session, h.cookie.Name, h.cookie.Value, out)
	b, err := cmd.CombinedOutput()
	fmt.Println(string(b))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
