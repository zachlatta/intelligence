package browsertest

import (
	"bytes"
	"errors"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/whatsnew"
)

// maxDemo is internal/whatsnew's limit on a demo (1.5 MiB): every one is built into the binary.
const maxDemo = 1536 << 10

// TestWhatsNewShot is `make whatsnew-shot`: it captures a What's New demo from a local instance
// with throwaway data, so no one draws a mock-up. It starts the server on its own test database,
// signed in, with host-1 reporting a few workspaces and agents (WorkflowReport) and the What's New
// entries synced (the branch's new one too), devboxes on with the default monthly limit and a fake provider
// that orders nothing, runs the SQL in
// WHATSNEW_SHOT_SEED if set (more throwaway rows for the page to show), then loads
// WHATSNEW_SHOT_PAGE in headless Chromium (testdata/whatsnew_shot.py), types
// WHATSNEW_SHOT_FILL in its first search box when set, clicks
// WHATSNEW_SHOT_CLICK first when set (a panel the page opens on a click), and saves a PNG to
// WHATSNEW_SHOT_OUT: the viewport (WHATSNEW_SHOT_WIDTH by WHATSNEW_SHOT_HEIGHT, 1000 by 760), or
// only the element WHATSNEW_SHOT_SELECTOR matches. It fails when the page answers an error or
// throws, or the PNG is over 1.5 MiB. Skipped unless WHATSNEW_SHOT_PAGE is set.
func TestWhatsNewShot(t *testing.T) {
	t.Parallel()
	page, out := os.Getenv("WHATSNEW_SHOT_PAGE"), os.Getenv("WHATSNEW_SHOT_OUT")
	if page == "" {
		t.Skip("WHATSNEW_SHOT_PAGE not set (make whatsnew-shot PAGE=/path OUT=internal/whatsnew/media/<id>.png)")
	}
	if !strings.HasPrefix(page, "/") {
		t.Fatalf("WHATSNEW_SHOT_PAGE %q: give a path, such as /whats-new", page)
	}
	if !filepath.IsAbs(out) || !strings.HasSuffix(out, ".png") {
		t.Fatalf("WHATSNEW_SHOT_OUT %q: give an absolute path to a .png", out)
	}
	width, height := shotSize(t, "WHATSNEW_SHOT_WIDTH", 1000), shotSize(t, "WHATSNEW_SHOT_HEIGHT", 760)
	if _, err := exec.LookPath("uv"); err != nil {
		t.Fatal("uv is needed to run Playwright: https://docs.astral.sh/uv/")
	}

	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	h := newServer(t, d, func(c *web.Config) {
		c.SecretBox = webtest.SecretBox(t)
		c.DevboxReconciler = &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: devbox.DefaultMonthlyBudgetUSD}
	})
	rep := webtest.WorkflowReport()
	rep.Version = "v" // dbServer's, so no stale-client note crowds the demo
	webtest.SendReport(t, h, rep)
	entries, err := whatsnew.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if err := whatsnew.Sync(t.Context(), d.Owner, entries); err != nil {
		t.Fatal(err)
	}
	if seed := os.Getenv("WHATSNEW_SHOT_SEED"); seed != "" {
		sql, err := os.ReadFile(seed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), string(sql)); err != nil {
			t.Fatalf("WHATSNEW_SHOT_SEED %s: %v", seed, err)
		}
	}

	srv := webtest.Serve(t, h)
	script := filepath.Join("testdata", "whatsnew_shot.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, h.Cookie.Name, h.Cookie.Value,
		page, out, strconv.Itoa(width), strconv.Itoa(height), os.Getenv("WHATSNEW_SHOT_SELECTOR"))
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Fatalf("playwright/chromium unavailable (uv run --with playwright playwright install chromium): %s", bytes.TrimSpace(b))
		}
		t.Fatalf("capture failed: %v\n%s", err, b)
	}

	img, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(img))
	if err != nil {
		t.Fatalf("%s is not a PNG: %v", out, err)
	}
	if len(img) > maxDemo {
		t.Fatalf("%s is %d bytes, over 1.5 MiB: narrow it with WHATSNEW_SHOT_SELECTOR or a smaller WHATSNEW_SHOT_WIDTH", out, len(img))
	}
	t.Logf("saved %s: %dx%d PNG, %d bytes", out, cfg.Width, cfg.Height, len(img))
}

func shotSize(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 200 || n > 4000 {
		t.Fatalf("%s %q: give a number of pixels from 200 to 4000", name, v)
	}
	return n
}
