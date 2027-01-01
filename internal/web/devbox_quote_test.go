package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// Propose takes the person's specs and price ceiling, refuses them out of range, answers a quote
// nothing meets with 200 and the closest listings (no proposal), and an unreachable auction with
// 502. The account's saved defaults go through POST /api/devbox/quote-defaults, read back through
// /api/sql and in GET /api/devboxes.
func TestDevboxProposeQuoteSpecs(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC()}
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	fake.DefaultSpec.HourlyUSD = 0.45
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: clock.Now}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: fake.Name(), Now: clock.Now}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		c.QueueInterval = time.Hour
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	t.Cleanup(det.Wait)
	sendReport(t, h, hostReport("primary-1", "/w/app"))

	// Out of range: 400 with what is allowed, and no quote.
	for body, want := range map[string]string{
		`{"quote":{"minRamGiB":0}}`:                 "RAM",
		`{"quote":{"minCpus":-1}}`:                  "threads",
		`{"quote":{"maxHourlyUsd":2.5}}`:            "$1.00",
		`{"quote":{"maxHourlyUsd":0}}`:              "price",
		`{"quote":{"locations":["fsn1","sin"]}}`:    "sin",
		`{"quote":{"minRamGiB":1.5}}`:               "bad request",
		`{"quote":{"minRamGiB":64,"bogus":true}}`:   "bad request",
		`{"quote":{"locations":["fsn1"],"x":null}}`: "bad request",
	} {
		w := call(t, h, http.MethodPost, "/api/devbox/proposals", body, sameOriginFetch)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s = %d %q, want 400 naming %q", body, w.Code, w.Body.String(), want)
		}
	}
	if n := len(fake.QuoteReqs()); n != 0 {
		t.Fatalf("%d quotes for refused specs", n)
	}

	// Nothing matches: 200, no matches, the closest listings, and no proposal.
	fake.NoMatch = true
	fake.Closest = []devbox.Spec{
		{Provider: "hetzner_auction", ProductID: "1000006", Location: "fsn1", CPUs: 12, RAMGiB: 64, HourlyUSD: 0.24},
		{Provider: "hetzner_auction", ProductID: "1000004", Location: "fsn1", CPUs: 32, RAMGiB: 128, HourlyUSD: 0.52},
	}
	w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"quote":{"minRamGiB":128,"minCpus":4,"maxHourlyUsd":0.30,"locations":["fsn1"]},"reason":"a test"}`, sameOriginFetch)
	if w.Code != http.StatusOK {
		t.Fatalf("no-match propose = %d %s, want 200", w.Code, w.Body.String())
	}
	var nm proposeDevboxResponse
	if err := json.Unmarshal(w.Body.Bytes(), &nm); err != nil {
		t.Fatal(err)
	}
	if nm.ProposalID != "" || nm.Matches == nil || len(nm.Matches) != 0 || len(nm.Closest) != 2 ||
		nm.Closest[0].ProductID != "1000006" || nm.Limits.MinRAMGiB != 128 || nm.Limits.MaxHourlyUSD != 0.30 ||
		!slices.Equal(nm.Limits.Locations, []string{"fsn1"}) || !strings.Contains(nm.Note, "No auction listing matches") {
		t.Fatalf("no-match response = %s", w.Body.String())
	}
	if code, sr := sqlPost(t, h, q(`SELECT count(*) FROM devbox_proposals`)); code != http.StatusOK || sr.Rows[0][0] != float64(0) {
		t.Fatalf("proposals after no match = %d %+v", code, sr)
	}

	// The auction cannot be reached: a real error.
	fake.NoMatch = false
	fake.QuoteErr = errors.New("robot answered 503")
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"reason":"a test"}`, sameOriginFetch); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "try again") {
		t.Fatalf("unreachable propose = %d %q, want 502 saying try again", w.Code, w.Body.String())
	}
	fake.QuoteErr = nil

	// A match: the proposal stores and shows the specs and price it used.
	w = call(t, h, http.MethodPost, "/api/devbox/proposals", `{"quote":{"minRamGiB":128,"minCpus":16,"maxHourlyUsd":0.5,"locations":["hel1"],"preferFast":true},"reason":"a test"}`, sameOriginFetch)
	if w.Code != http.StatusOK {
		t.Fatalf("propose = %d %s", w.Code, w.Body.String())
	}
	var prop proposeDevboxResponse
	if err := json.Unmarshal(w.Body.Bytes(), &prop); err != nil {
		t.Fatal(err)
	}
	if prop.ProposalID == "" || len(prop.Matches) != 1 || prop.RAMGiB != 128 || prop.CPUs != 16 || prop.Limits.MaxHourlyUSD != 0.5 ||
		!prop.Limits.PreferFast || prop.SpendCapUSD != 3.60 {
		t.Fatalf("propose response = %s", w.Body.String())
	}
	code, sr := sqlPost(t, h, q(`SELECT spec_json->'limits'->>'maxHourlyUsd', spec_json->'limits'->'locations'->>0 FROM devbox_proposal_status WHERE id = '`+prop.ProposalID+`'`))
	if code != http.StatusOK || len(sr.Rows) != 1 || sr.Rows[0][0] != "0.5" || sr.Rows[0][1] != "hel1" {
		t.Fatalf("stored limits = %d %+v", code, sr)
	}
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals/"+prop.ProposalID+"/deny", `{}`, sameOriginFetch); w.Code != http.StatusNoContent {
		t.Fatalf("deny = %d", w.Code)
	}

	// Saved defaults.
	if w := call(t, h, http.MethodPost, "/api/devbox/quote-defaults", `{"maxHourlyUsd":7}`, sameOriginFetch); w.Code != http.StatusBadRequest {
		t.Fatalf("saving $7/h = %d %s, want 400", w.Code, w.Body.String())
	}
	w = call(t, h, http.MethodPost, "/api/devbox/quote-defaults", `{"minRamGiB":96,"maxHourlyUsd":0.4,"locations":["nbg1"]}`, sameOriginFetch)
	if w.Code != http.StatusOK {
		t.Fatalf("save defaults = %d %s", w.Code, w.Body.String())
	}
	if code, sr := sqlPost(t, h, q(`SELECT value->'min_ram_gib', value->'max_hourly_usd', value->>'locations' FROM settings WHERE scope = 'devbox' AND key = 'quote_defaults'`)); code != http.StatusOK ||
		len(sr.Rows) != 1 || sr.Rows[0][0] != float64(96) || sr.Rows[0][1] != 0.4 || sr.Rows[0][2] != `["nbg1"]` {
		t.Fatalf("saved defaults SQL = %d %+v", code, sr)
	}
	w = call(t, h, http.MethodGet, "/api/devboxes", "", sameOriginFetch)
	var p devboxesPayload
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.ProposeDefaults == nil {
		t.Fatalf("GET /api/devboxes = %d %s", w.Code, w.Body.String())
	}
	pd := p.ProposeDefaults
	if !pd.Saved || pd.Defaults.MinRAMGiB != 96 || pd.Defaults.MinCPUs != devbox.DefaultMinCPUs || pd.Defaults.MaxHourlyUSD != 0.4 ||
		!slices.Equal(pd.Defaults.Locations, []string{"nbg1"}) || pd.MaxHourlyLimitUSD != 1 ||
		!slices.Equal(pd.Locations, []string{"fsn1", "nbg1", "hel1"}) || pd.HardLifetimeMin != 480 {
		t.Fatalf("propose defaults = %+v", pd)
	}
	if sf := pd.SavedFields; sf.MinRAMGiB == nil || *sf.MinRAMGiB != 96 || sf.MinCPUs != nil || sf.PreferFast != nil {
		t.Fatalf("saved fields = %+v, want RAM alone of the sizes, the rest unset", sf)
	}
	if !strings.Contains(w.Body.String(), `"saved_fields":{"minRamGiB":96,"maxHourlyUsd":0.4,"locations":["nbg1"]}`) {
		t.Errorf("saved_fields on the wire: %s", w.Body.String())
	}
	before := len(fake.QuoteReqs())
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"reason":"a test"}`, sameOriginFetch); w.Code != http.StatusOK {
		t.Fatalf("propose with saved defaults = %d %s", w.Code, w.Body.String())
	}
	if got := fake.QuoteReqs()[before]; got.MinRAMGiB != 96 || got.MaxHourlyUSD != 0.4 || !slices.Equal(got.Locations, []string{"nbg1"}) {
		t.Fatalf("quote with saved defaults = %+v", got)
	}
}
