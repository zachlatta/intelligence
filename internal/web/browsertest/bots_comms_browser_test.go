package browsertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestChannelsBrowser runs testdata/bots_comms_browser.py in headless Chromium against Channels, each
// part on a server of its own with TestBotsNextBrowser's throwaway bots. It is skipped, or required, as that is.
func TestChannelsBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	for _, part := range []string{"desktop", "phone", "middle", "live", "acts", "switches", "needs", "posts", "cards", "contrast"} {
		t.Run(part, func(t *testing.T) {
			t.Parallel()
			demo := newBotsNextDemo(t)
			skipped, out, err := runner.RunWatched(t.Context(), demo.watched, filepath.Join("testdata", "bots_comms_browser.py"),
				demo.URL, demo.CookieName, demo.CookieValue, part)
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))
		})
	}
}
