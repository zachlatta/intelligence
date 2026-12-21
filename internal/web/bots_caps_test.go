package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// The bot forms offer the secret broker's PDW capabilities, every one and nothing else, each with a
// label of its own: a bot made or saved with every choice ticked is accepted (a choice the server
// refused would make the form fail with 400), and skills_write is last, marked opt-in and never
// ticked for a new bot.
func TestBotFormOffersExactlyTheBrokersPDWCapabilities(t *testing.T) {
	t.Parallel()
	var keys []string
	for _, c := range pdwCapabilityChoices {
		if strings.TrimSpace(c.Label) == "" || c.Label == c.Key {
			t.Fatalf("capability %s has no label of its own: %q", c.Key, c.Label)
		}
		keys = append(keys, c.Key)
	}
	if !slices.Equal(slices.Sorted(slices.Values(keys)), secretbroker.PDWCapabilities) {
		t.Fatalf("the form offers %v, want the broker's %v", keys, secretbroker.PDWCapabilities)
	}
	last := pdwCapabilityChoices[len(pdwCapabilityChoices)-1]
	if last.Key != secretbroker.CapSkillsWrite || !strings.Contains(strings.ToLower(last.Label), "opt-in") {
		t.Fatalf("the last choice is %+v, want skills_write marked opt-in", last)
	}

	h, _ := dbServer(t)
	all, _ := json.Marshal(keys)
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"every","name":"Every","provider":"claude","model":"claude-opus-5-5",
		"bgProvider":"claude","bgModel":"claude-haiku-5-5","pdwCapabilities":`+string(all)+`}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("a bot with every offered capability = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	if !slices.Equal(slices.Sorted(slices.Values(b.PDWCapabilities)), secretbroker.PDWCapabilities) {
		t.Fatalf("the bot's capabilities = %v", b.PDWCapabilities)
	}
	for _, k := range keys {
		body, _ := json.Marshal(map[string][]string{"pdwCapabilities": {k}})
		if rec := call(t, h, http.MethodPut, "/api/bots/every", string(body), sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("saving the bot with %s = %d %s", k, rec.Code, rec.Body)
		}
	}

	// A new bot's form ticks the read-only default only.
	page := get(t, h, "/bots", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("/bots = %d", page.Code)
	}
	for _, k := range keys {
		ticked := strings.Contains(page.Body.String(), `value="`+k+`" checked`)
		if want := k == secretbroker.CapPDWRead || k == secretbroker.CapSkillsRead; ticked != want {
			t.Fatalf("the new bot form ticks %s: %v, want %v", k, ticked, want)
		}
	}
}
