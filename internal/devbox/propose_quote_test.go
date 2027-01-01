package devbox_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

func ptr[T any](v T) *T { return &v }

// A proposal by hand with its own specs and ceiling quotes with them, stores them on the proposal
// (spec_json.limits), raises the box's spend cap to cover its hard lifetime at that price, and
// approval hands the same limits to Create, whose race guard checks against them.
func TestProposeWithQuoteOverridesStoresAndApprovesThem(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.DefaultSpec.HourlyUSD = 0.45
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()

	p, err := det.ProposeWithOpts(ctx, f.accountID, "zach", devbox.ProposeOpts{Reason: "a test", Quote: devbox.QuoteOverrides{
		MinRAMGiB: ptr(128), MinCPUs: ptr(16), MaxHourlyUSD: ptr(0.50), Locations: []string{"hel1", "fsn1"}, PreferFast: ptr(true),
	}})
	if err != nil {
		t.Fatalf("ProposeWithOpts: %v", err)
	}
	want := devbox.QuoteRequest{MinRAMGiB: 128, MinCPUs: 16, MaxHourlyUSD: 0.50, Locations: []string{"fsn1", "hel1"}, PreferFast: true}
	reqs := fake.QuoteReqs()
	if len(reqs) != 1 || !quoteReqEqual(reqs[0], want) {
		t.Fatalf("quote requests = %+v, want [%+v]", reqs, want)
	}
	if p.Spec.Limits == nil || !quoteReqEqual(*p.Spec.Limits, want) || p.Spec.RAMGiB != 128 || p.Spec.CPUs != 16 {
		t.Fatalf("proposal spec = %+v (limits %+v)", p.Spec, p.Spec.Limits)
	}
	// 8 h at $0.45/h is $3.60: the default $2.50 cap would stop the box early.
	if p.SpendCapUSD != 3.60 {
		t.Errorf("spend cap = %v, want 3.60", p.SpendCapUSD)
	}
	var ram, cpus int
	var maxHourly float64
	var locs []string
	var fast bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT (spec_json->'limits'->>'minRamGiB')::int, (spec_json->'limits'->>'minCpus')::int,
		(spec_json->'limits'->>'maxHourlyUsd')::float8, ARRAY(SELECT jsonb_array_elements_text(spec_json->'limits'->'locations')),
		(spec_json->'limits'->>'preferFast')::bool FROM devbox_proposals WHERE id = $1`, p.ID).Scan(&ram, &cpus, &maxHourly, &locs, &fast); err != nil {
		t.Fatal(err)
	}
	if ram != 128 || cpus != 16 || maxHourly != 0.50 || !slices.Equal(locs, []string{"fsn1", "hel1"}) || !fast {
		t.Errorf("stored limits = %d GiB, %d threads, $%v/h, %v, fast %v", ram, cpus, maxHourly, locs, fast)
	}

	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	det.Wait()
	creates := fake.CreateReqs()
	if len(creates) != 1 || creates[0].Spec.Limits == nil || !quoteReqEqual(*creates[0].Spec.Limits, want) || creates[0].SpendCapUSD != 3.60 {
		t.Fatalf("create requests = %+v", creates)
	}
}

func quoteReqEqual(a, b devbox.QuoteRequest) bool {
	return a.MinRAMGiB == b.MinRAMGiB && a.MinCPUs == b.MinCPUs && a.MaxHourlyUSD == b.MaxHourlyUSD &&
		slices.Equal(a.Locations, b.Locations) && a.PreferFast == b.PreferFast
}

// Out-of-range specs are refused before any quote, each with a message saying what is allowed.
func TestProposeRefusesOutOfRangeQuoteOverrides(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	for _, tc := range []struct {
		name string
		q    devbox.QuoteOverrides
		want string
	}{
		{"zero RAM", devbox.QuoteOverrides{MinRAMGiB: ptr(0)}, "RAM"},
		{"negative threads", devbox.QuoteOverrides{MinCPUs: ptr(-2)}, "threads"},
		{"huge RAM", devbox.QuoteOverrides{MinRAMGiB: ptr(1 << 20)}, "RAM"},
		{"zero price", devbox.QuoteOverrides{MaxHourlyUSD: ptr(0.0)}, "price"},
		{"NaN price", devbox.QuoteOverrides{MaxHourlyUSD: ptr(math.NaN())}, "price"},
		{"over the hard limit", devbox.QuoteOverrides{MaxHourlyUSD: ptr(1.50)}, "$1.00"},
		{"unknown location", devbox.QuoteOverrides{Locations: []string{"fsn1", "ash"}}, "ash"},
	} {
		_, err := det.ProposeWithOpts(context.Background(), f.accountID, "zach", devbox.ProposeOpts{Reason: "a test", Quote: tc.q})
		if !errors.Is(err, devbox.ErrInvalidQuote) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want ErrInvalidQuote naming %q", tc.name, err, tc.want)
		}
	}
	if n := len(fake.QuoteReqs()); n != 0 {
		t.Errorf("%d quotes for refused specs, want 0", n)
	}
}

// Saved defaults replace the env defaults for every proposal of the account; a proposal's own
// values still win, and saving nothing clears them.
func TestSavedQuoteDefaults(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()

	d, err := det.ProposeDefaults(ctx, f.accountID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Saved || d.Defaults.MinRAMGiB != devbox.DefaultMinRAMGiB || d.Defaults.MinCPUs != devbox.DefaultMinCPUs ||
		d.Defaults.MaxHourlyUSD != 0.3125 || d.MaxHourlyLimitUSD != 1.00 || !slices.Equal(d.Locations, []string{"fsn1", "nbg1", "hel1"}) {
		t.Fatalf("env defaults = %+v", d)
	}

	if err := det.SaveQuoteDefaults(ctx, f.accountID, "zach", devbox.QuoteOverrides{MaxHourlyUSD: ptr(9.0)}); !errors.Is(err, devbox.ErrInvalidQuote) {
		t.Fatalf("saving $9/h: %v, want ErrInvalidQuote", err)
	}
	if err := det.SaveQuoteDefaults(ctx, f.accountID, "zach", devbox.QuoteOverrides{
		MinRAMGiB: ptr(96), MaxHourlyUSD: ptr(0.40), Locations: []string{"fsn1"}, PreferFast: ptr(true),
	}); err != nil {
		t.Fatal(err)
	}
	var ram int
	var by string
	if err := f.d.Owner.QueryRow(ctx, `SELECT (value->>'min_ram_gib')::int, updated_by FROM settings WHERE account_id = $1 AND scope = 'devbox' AND key = 'quote_defaults'`, f.accountID).Scan(&ram, &by); err != nil || ram != 96 || by != "zach" {
		t.Fatalf("saved row = %d by %q, %v", ram, by, err)
	}
	if d, err = det.ProposeDefaults(ctx, f.accountID); err != nil || !d.Saved || d.Defaults.MinRAMGiB != 96 ||
		d.Defaults.MinCPUs != devbox.DefaultMinCPUs || d.Defaults.MaxHourlyUSD != 0.40 || !d.Defaults.PreferFast {
		t.Fatalf("saved defaults = %+v, %v", d, err)
	}

	p, err := det.ProposeWithOpts(ctx, f.accountID, "zach", devbox.ProposeOpts{Reason: "a test", Quote: devbox.QuoteOverrides{MinCPUs: ptr(8)}})
	if err != nil {
		t.Fatal(err)
	}
	want := devbox.QuoteRequest{MinRAMGiB: 96, MinCPUs: 8, MaxHourlyUSD: 0.40, Locations: []string{"fsn1"}, PreferFast: true}
	if got := fake.QuoteReqs(); len(got) != 1 || !quoteReqEqual(got[0], want) {
		t.Fatalf("quote with saved defaults = %+v, want %+v", got, want)
	}
	if err := det.DenyProposal(ctx, f.accountID, p.ID, "zach"); err != nil {
		t.Fatal(err)
	}

	if err := det.SaveQuoteDefaults(ctx, f.accountID, "zach", devbox.QuoteOverrides{}); err != nil {
		t.Fatal(err)
	}
	if d, err = det.ProposeDefaults(ctx, f.accountID); err != nil || d.Saved || d.Defaults.MinRAMGiB != devbox.DefaultMinRAMGiB {
		t.Fatalf("after clearing = %+v, %v", d, err)
	}
}

// When no listing fits, Propose records nothing and returns the no-match with its closest
// listings; an auction it cannot reach is ErrAuctionUnreachable.
func TestProposeNoMatchAndUnreachable(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.NoMatch = true
	fake.Closest = []devbox.Spec{{Provider: "hetzner_auction", ProductID: "1000006", Location: "fsn1", CPUs: 12, RAMGiB: 64, HourlyUSD: 0.24}}
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()

	_, err := det.ProposeWithOpts(ctx, f.accountID, "zach", devbox.ProposeOpts{Reason: "a test", Quote: devbox.QuoteOverrides{MinRAMGiB: ptr(256)}})
	var nl *devbox.NoListingError
	if !errors.As(err, &nl) || len(nl.Closest) != 1 || nl.Request.MinRAMGiB != 256 {
		t.Fatalf("err = %v, want a NoListingError for 256 GiB with 1 closest listing", err)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM devbox_proposals`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d proposals after no match, %v", n, err)
	}

	fake.NoMatch = false
	fake.QuoteErr = errors.New("robot is down")
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrAuctionUnreachable) || !strings.Contains(err.Error(), "robot is down") {
		t.Fatalf("err = %v, want ErrAuctionUnreachable", err)
	}
}

// Saving one field leaves the rest unset: the env defaults still reach the account, and the
// detector's automatic proposals still scale RAM with the queue (64 GiB light, 128 GiB heavy).
func TestSavedQuoteDefaultsKeepTheFallbacks(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()

	if err := det.SaveQuoteDefaults(ctx, f.accountID, "zach", devbox.QuoteOverrides{MaxHourlyUSD: ptr(0.40)}); err != nil {
		t.Fatal(err)
	}
	var row string
	if err := f.d.Owner.QueryRow(ctx, `SELECT value::text FROM settings WHERE account_id = $1 AND scope = 'devbox' AND key = 'quote_defaults'`,
		f.accountID).Scan(&row); err != nil || row != `{"min_cpus": null, "locations": null, "min_ram_gib": null, "prefer_fast": null, "max_hourly_usd": 0.4}` {
		t.Fatalf("saved row = %s, %v; want all but the price null", row, err)
	}
	d, err := det.ProposeDefaults(ctx, f.accountID)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Saved || d.SavedFields.MaxHourlyUSD == nil || *d.SavedFields.MaxHourlyUSD != 0.40 || d.SavedFields.MinRAMGiB != nil ||
		d.SavedFields.MinCPUs != nil || d.SavedFields.Locations != nil || d.SavedFields.PreferFast != nil {
		t.Fatalf("saved fields = %+v", d.SavedFields)
	}

	// Light queue: the detector's 64 GiB, with the saved ceiling.
	f.queueForBox(now.Add(-12 * time.Minute))
	props, err := det.Detect(ctx)
	if err != nil || len(props) != 1 {
		t.Fatalf("light Detect = %d, %v", len(props), err)
	}
	if l := props[0].Spec.Limits; l.MinRAMGiB != devbox.DefaultMinRAMGiB || l.MinCPUs != devbox.DefaultMinCPUs || l.MaxHourlyUSD != 0.40 ||
		!slices.Equal(l.Locations, []string{"fsn1", "nbg1", "hel1"}) {
		t.Fatalf("light limits = %+v", l)
	}
	if err := det.DenyProposal(ctx, f.accountID, props[0].ID, "zach"); err != nil {
		t.Fatal(err)
	}

	// Heavy queue (by hand, so the denial cooldown does not apply): 128 GiB.
	for range devbox.DefaultHeavyQueueRuns {
		f.queueForBox(now.Add(-12 * time.Minute))
	}
	p, err := det.Propose(ctx, f.accountID, "zach", "a test")
	if err != nil {
		t.Fatal(err)
	}
	if l := p.Spec.Limits; l.MinRAMGiB != devbox.DefaultHeavyRAMGiB || l.MaxHourlyUSD != 0.40 {
		t.Fatalf("heavy limits = %+v", l)
	}
}
