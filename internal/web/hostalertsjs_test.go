package web

import (
	"net/http"
	"strings"
	"testing"
)

func TestHostAlertsScriptShowsARedBannerPerSilentHost(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/hostalerts.test.ts", "")
}

func TestEveryPageLoadsTheHostAlerts(t *testing.T) {
	t.Parallel()
	h, _ := cmdServer(t)
	if js := get(t, h, "/hostalerts.js", nil); js.Code != http.StatusOK || !strings.Contains(js.Body.String(), "host_silence_current") {
		t.Fatalf("hostalerts.js: %d", js.Code)
	}
	if !strings.Contains(layoutHTML, `<script src="/hostalerts.js" defer></script>`) {
		t.Fatal("the layout does not load hostalerts.js")
	}
}
