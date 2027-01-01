package browsertest

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestSharedImagesBrowser shows a sign-off note and step report with a picture from each file share, under the strict
// page policy, in Chromium (testdata/shared_images_browser.py): both pictures show, also after a reload, and no other
// address is asked for, nor let through by the policy. The pictures are drawn by the test: no file share is
// asked. SHARED_IMAGES_SHOT keeps a picture of the note. Skipped without uv or Chromium.
func TestSharedImagesBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) { c.PDWReviewOrigin, c.PDWAccount = "https://pdw.example.com", "someone" })
	demo := webtest.SeedRunPageDemo(t, d, h)
	const pictures = "![Requests each minute](https://files.hackclub.com/example/requests.png)\n\n" +
		"![Garden visits each week](https://files.zachlatta.com/example/garden.png)\n\n"
	var lookalikes string
	for _, host := range []string{"files.hackclub.com", "files.zachlatta.com"} {
		for _, site := range []string{"https://" + host + ".example.com", "https://sub." + host, "https://someone@" + host, "http://" + host, "//" + host} {
			lookalikes += "![not shown](" + site + "/example.png) "
		}
	}
	webtest.Exec(t, d, `UPDATE workflow_runs SET note = $2 WHERE id = $1`, demo.Ask, "Two charts for the sign-off.\n\n"+pictures)
	webtest.Exec(t, d, `UPDATE workflow_run_events SET text = $2 WHERE run_id = $1 AND text LIKE 'Review passed:%'`, demo.Ask, pictures+lookalikes)
	srv := httptest.NewServer(webtest.Anon(h))
	t.Cleanup(srv.Close)
	_, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "shared_images_browser.py"),
		srv.URL, h.Cookie.Name, h.Cookie.Value, "/workflow-runs/"+demo.Ask, os.Getenv("SHARED_IMAGES_SHOT"))
	if err != nil {
		t.Fatal(err)
	}
	t.Log(out)
}
