package web

import (
	"net/http"
	"strings"
	"testing"
)

// Bots get full PDW access without per-bot capability checkboxes: neither New bot (/bots) nor
// Bot Settings (/bots/{slug}) renders a PDW capabilities box.
func TestBotFormsOmitPDWCapabilitiesBox(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"alpha-bot","name":"Alpha","provider":"claude","model":"claude-opus-5-5",
		"bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/bots", "/bots/alpha-bot"} {
		page := get(t, h, path, nil)
		if page.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, page.Code)
		}
		body := page.Body.String()
		for _, forbidden := range []string{`name="pdwCapabilities"`, `PDW capabilities`, `pdw_read`, `skills_read`, `skills_write`} {
			if strings.Contains(body, forbidden) {
				t.Errorf("%s should not contain %q", path, forbidden)
			}
		}
	}
}
