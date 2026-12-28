package browsertest

import (
	"os"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestChannelsBrowser runs testdata/bots_comms_browser.py in headless Chromium against Channels, each
// part on a server of its own with TestBotsNextBrowser's throwaway bots, reusing the shared warm
// Chromium worker pool. It is skipped, or required, as that is.
func TestChannelsBrowser(t *testing.T) {
	t.Parallel()
	require := webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))
	runner := webtest.PlaywrightRunner{Require: require}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	pool := sharedBotsPool(require)
	for _, part := range []string{"contrast", "desktop", "phone", "middle", "live", "acts", "switches", "needs", "posts", "cards"} {
		t.Run(part, func(t *testing.T) {
			t.Parallel()
			runPooledBotsPart(t, pool, "bots_comms_browser", part)
		})
	}
}
