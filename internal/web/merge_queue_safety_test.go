package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestQueueAuthority(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	g.main(map[string]string{runner.QueueFile: "mode land\n"})
	g.signed(map[string]string{"item": "content"})
	g.settle()
	g.exec("UPDATE repo_queue_settings SET mode='land',file_mode='land'")
	g.exec("UPDATE hosts SET client_version='old'")
	g.pass(g.engine())
	if g.count(assembling) != 0 {
		t.Error("asked old host")
	}
	g.settle()
	g.exec("UPDATE hosts SET client_version=$1", g.engine().Version)
	g.pass(g.engine())
	c := g.asked()
	if _, err := fleet.New(g.d.Owner).Enqueue(t.Context(), "host-1", c.Kind, c.Args, time.Minute, time.Now()); err == nil {
		t.Error("a user sent a plan")
	}
	var q runner.PlanRequest
	if err := json.Unmarshal(c.Args, &q); err != nil {
		t.Fatal(err)
	}
	q.Items[0].Patch = []string{strings.Repeat("é", 600000)}
	huge, _ := json.Marshal(q)
	if _, err := hostclient.ParseCommand(c.Kind, huge); err == nil {
		t.Error("unbounded command")
	}
	succeed(t, g.b, c, g.make(c))
	if err := g.engine().ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if g.count("SELECT count(*) FROM repo_land_requests")+g.count("SELECT count(*) FROM repo_land_leases")+g.count("SELECT count(*) FROM repo_merge_trains WHERE mode='land'") != 0 {
		t.Fatal("activated by existing settings")
	}
}

func TestQueueBotReplacement(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	g.signed(map[string]string{"item": "content"})
	key := keyOf(t, g.h, "host-1")
	_, turn, _ := setupBotWithSession(t, g.h, key, "gardener", "gardener", g.wf, []string{"input"}, "7d")
	_, _, _ = setupBotWithSession(t, g.h, key, "florist", "florist", g.wf, []string{"input"}, "7d")
	body := `{"repo":"` + queueRepo + `","stopBotSlugs":["florist"],"reorderBotSlugs":["florist"]}`
	if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", body, sameOriginFetch); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	old := g.one("SELECT id::text FROM bots WHERE slug='florist'")
	g.exec("UPDATE bots SET slug='retired' WHERE slug='florist'")
	g.exec("UPDATE bots SET slug='florist' WHERE slug='gardener'")
	for _, names := range []string{"stopBotSlugs", "reorderBotSlugs"} {
		stale := `{"repo":"` + queueRepo + `","mode":"off","botIds":{"florist":"` + old + `"},"` + names + `":["florist"]}`
		if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", stale, sameOriginFetch); rec.Code != http.StatusConflict {
			t.Fatalf("stale %s accepted: %d %s", names, rec.Code, rec.Body)
		}
	}
	legacy := `{"repo":"` + queueRepo + `","mode":"off","stopBotSlugs":["florist"],"reorderBotSlugs":["florist"]}`
	if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", legacy, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatal("cached form without displayed identities reassigned grants")
	}
	mode := `{"repo":"` + queueRepo + `","mode":"off"}`
	if rec := call(t, g.h, http.MethodPost, "/api/queue/settings", mode, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if g.one("SELECT (stop_bot_ids=ARRAY[$1::text] AND reorder_bot_ids=ARRAY[$1::text])::text FROM repo_queue_settings", old) != "true" {
		t.Fatal("mode save changed bot identities")
	}
	if code, _ := queuePost(t, g, "host-1", turn, "stop", `{"repo":"`+queueRepo+`"}`); code != http.StatusForbidden {
		t.Errorf("replacement got %d", code)
	}
}
