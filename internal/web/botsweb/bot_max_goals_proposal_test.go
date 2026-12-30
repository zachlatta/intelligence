package botsweb

import (
	"encoding/json"
	"html"
	"net/http"
	"strings"
	"testing"
)

// How many goals a bot works on at once is set as its other settings are: by the owner's PUT, and by a
// proposal, from the propose_mutation tool or the command line, whose page says in plain words what it does
// and that turns which share a checkout keep the bot to one. Undo goes back to what it was.
func TestABotsGoalsAtOnceAreSetAndProposed(t *testing.T) {
	t.Parallel()
	for name, propose := range map[string]func(t *testing.T, h http.Handler) string{
		"with the tool": func(t *testing.T, h http.Handler) string {
			_, token := mintMCP(t, h)
			return mcpOK(t, h, token, "propose_mutation", map[string]any{
				"operation": "bot_update", "botSlug": "helper", "summary": "Let Helper work on three goals", "bot": map[string]any{"maxGoals": 3}})
		},
		"with the command line": func(t *testing.T, h http.Handler) string {
			return proposeFromCLI(t, h, "helper", "--max-goals", "3", "--summary", "Let Helper work on three goals")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServerWithPublicURL(t, "https://intel.example.com")
			if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"helper","name":"Helper","provider":"claude","model":"claude-opus-5-5","maxGoals":4}`, sameOriginFetch); rec.Code != http.StatusCreated {
				t.Fatalf("create = %d %s", rec.Code, rec.Body)
			}
			check := func(when, want string) {
				t.Helper()
				var got string
				if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(max_goals::text, 'default') FROM bots WHERE slug = 'helper'`).Scan(&got); err != nil || got != want {
					t.Fatalf("%s: helper works on %s goals at once (%v), want %s", when, got, err, want)
				}
			}
			check("once made", "4")
			for body, want := range map[string]int{`{"maxGoals":6}`: http.StatusBadRequest, `{"maxGoals":-1}`: http.StatusBadRequest, `{"maxGoals":0}`: http.StatusOK} {
				if rec := call(t, h, http.MethodPut, "/api/bots/helper", body, sameOriginFetch); rec.Code != want {
					t.Fatalf("PUT %s = %d %s, want %d", body, rec.Code, rec.Body, want)
				}
			}
			check("reset", "default")
			var p struct {
				ID string `json:"id"`
			}
			if res := propose(t, h); json.Unmarshal([]byte(res), &p) != nil || p.ID == "" {
				t.Fatalf("proposal = %s", res)
			}
			check("before approval", "default")
			rec := call(t, h, http.MethodGet, "/workflow-proposals/"+p.ID, "", nil)
			page := html.UnescapeString(rec.Body.String())
			for _, want := range []string{"Goals at once", "2 (default)", "Works on up to 3 goals at once; the others wait, oldest first.", "share a checkout"} {
				if !strings.Contains(page, want) {
					t.Errorf("the review page (%d) does not say %q", rec.Code, want)
				}
			}
			for _, step := range [][2]string{{"approve", "3"}, {"undo", "default"}} {
				if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/"+step[0], `{}`, sameOriginFetch); rec.Code != http.StatusOK {
					t.Fatalf("%s = %d %s", step[0], rec.Code, rec.Body)
				}
				check("after "+step[0], step[1])
			}
		})
	}
}
