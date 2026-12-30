package browsertest

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// Every page works with the strict policy that PDW's review app brings: in Chromium nothing it does is stopped, and a
// script or handler put into it by someone does not run. Without the policy both do
// (testdata/strict_pages_browser.py). Skipped without uv or Chromium.
func TestStrictPagesBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	const examplePDW = "https://pdw.example.com"
	const pdwSigninPath = "/app-signin/pdw"
	for name, origin := range map[string]string{"on": examplePDW, "off": ""} {
		if origin == "" && os.Getenv(web.StrictPagesEnv) != "" {
			continue // no app is without it then
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := dbtest.New(t)
			srv := httptest.NewUnstartedServer(nil)
			t.Cleanup(srv.Close)
			base := "http://" + srv.Listener.Addr().String()
			h := newServer(t, d, func(c *web.Config) {
				c.Version = "test"
				c.PublicURL, c.PDWReviewOrigin, c.PDWAccount, c.EmbedSigningKey = base, origin, "someone", []byte("test-embed-signing-key-32-bytes!!")
				c.AssemblyAIKey = "throwaway"
			})
			site := webtest.SeedSitePages(t, h)
			srv.Config.Handler = webtest.Anon(h)
			srv.Start()
			paths := []string{"/gmail/callback", "/nothing-here", "/bots/nobody", "/whats-new/media/bots-one-tap-signoff.png", "/icon.svg",
				"/workflow-runs/" + site.Run + "?embed=1", "/workflow-proposals/" + site.Proposal + "?embed=1", "/bots?about=1",
				"/embed/workflow-proposals/" + site.Proposal, "/embed/signoffs/" + site.Run}
			for _, path := range site.Pages {
				paths = append(paths, path)
			}
			if origin != "" {
				paths = append(paths, pdwSigninPath)
			}
			slices.Sort(paths)
			list, _ := json.Marshal(paths)
			_, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "strict_pages_browser.py"), base, h.Cookie.Name, h.Cookie.Value, name, string(list))
			if err != nil {
				t.Fatal(err)
			}
			t.Log(out)
		})
	}
}
