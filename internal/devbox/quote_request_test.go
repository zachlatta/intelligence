package devbox_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// A quote request's own RAM, threads, ceiling, locations and preference replace the provider's
// defaults for that one quote, and the spec records them.
func TestRobotQuoteUsesTheRequestsLimits(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)

	// 128 GiB is only the 5950X, over the provider's $0.40/h: a higher ceiling reaches it.
	spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 128, MinCPUs: 4, MaxHourlyUSD: 0.60})
	if err != nil || spec.ProductID != "1000004" {
		t.Fatalf("128 GiB under $0.60/h = %+v, %v; want 1000004", spec, err)
	}
	if l := spec.Limits; l == nil || l.MinRAMGiB != 128 || l.MinCPUs != 4 || l.MaxHourlyUSD != 0.60 ||
		!slices.Equal(l.Locations, []string{"fsn1", "nbg1", "hel1"}) {
		t.Errorf("limits = %+v", spec.Limits)
	}

	// A lower ceiling skips listings the provider's would allow.
	if s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 13, MaxHourlyUSD: 0.26}); !errors.Is(err, devbox.ErrNoListing) {
		t.Errorf("13 threads under $0.26/h = %+v, %v; want ErrNoListing", s, err)
	}

	// Locations narrow the market: hel1 alone has only the 3700X.
	s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, Locations: []string{"hel1"}})
	if err != nil || s.ProductID != "1000007" || s.Location != "hel1" || !slices.Equal(s.Limits.Locations, []string{"hel1"}) {
		t.Errorf("hel1 quote = %+v, %v", s, err)
	}

	// The fastest CPU under the ceiling.
	if s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, PreferFast: true}); err != nil || s.ProductID != "1000007" || !s.Limits.PreferFast {
		t.Errorf("fast quote = %+v, %v", s, err)
	}

	// The provider's RAM floor and hard price limit still hold.
	p.MaxHourlyLimitUSD = 0.50
	if s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 8, MaxHourlyUSD: 5}); err != nil || s.Limits.MinRAMGiB != 32 || s.Limits.MaxHourlyUSD != 0.50 {
		t.Errorf("floored quote = %+v (limits %+v), %v", s, s.Limits, err)
	}
}

// Nothing fits: the error names what was asked and carries the closest listings, cheapest first:
// the cheapest one over the price ceiling and the best ones with less RAM or fewer threads.
func TestRobotQuoteNoMatchCarriesTheClosestListings(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)

	_, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 128, MinCPUs: 4})
	if !errors.Is(err, devbox.ErrNoListing) {
		t.Fatalf("err = %v, want ErrNoListing", err)
	}
	var nl *devbox.NoListingError
	if !errors.As(err, &nl) {
		t.Fatalf("err = %T, want *NoListingError", err)
	}
	if nl.Request.MinRAMGiB != 128 || nl.Request.MinCPUs != 4 || nl.Request.MaxHourlyUSD != 0.40 {
		t.Errorf("request = %+v", nl.Request)
	}
	if !strings.Contains(err.Error(), ">= 128 GiB RAM") {
		t.Errorf("err = %q", err)
	}
	var ids []string
	for _, s := range nl.Closest {
		ids = append(ids, s.ProductID)
		if s.RAMGiB == 0 || s.CPUs == 0 || s.Location == "" || s.HourlyUSD <= 0 {
			t.Errorf("closest listing missing a field: %+v", s)
		}
	}
	// 1000004 is the only 128 GiB one (over the ceiling); 1000007 and 1000006 are the best 64 GiB
	// ones under it. Never the HDD, unhourly, 16 GiB (under the floor) or out-of-region listings.
	if want := []string{"1000006", "1000007", "1000004"}; !slices.Equal(ids, want) {
		t.Errorf("closest = %v, want %v (cheapest first)", ids, want)
	}
	for i := 1; i < len(nl.Closest); i++ {
		if nl.Closest[i].HourlyUSD < nl.Closest[i-1].HourlyUSD {
			t.Errorf("closest not ordered by price: %v", nl.Closest)
		}
	}

	// Restricted to nbg1, a listing that fits elsewhere is among the closest.
	_, err = p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 12, Locations: []string{"nbg1"}})
	if !errors.As(err, &nl) {
		t.Fatalf("nbg1 err = %v", err)
	}
	found := false
	for _, s := range nl.Closest {
		found = found || s.ProductID == "1000006"
	}
	if !found {
		t.Errorf("closest for nbg1 = %+v, want 1000006 (fits, in fsn1)", nl.Closest)
	}

	// An unreachable auction is a plain error, not a no-match (on a fresh provider without a warm cache).
	pBad := newRobotProvider(t, robot, box)
	pBad.Robot.Password = "wrong-password-not-real"
	if _, err := pBad.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 64}); err == nil || errors.Is(err, devbox.ErrNoListing) {
		t.Errorf("unreachable auction err = %v", err)
	}
}

// The race guard checks a sold listing's substitute against the limits the proposal asked for:
// a ceiling above the provider's, and only the locations it named.
func TestRobotCreateRaceGuardUsesTheRequestsLimits(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box,
		nvme(1000020, "AMD Ryzen 9 5950X", 128, 0.40, "FSN1-DC18", 46000), // approved: $0.5236/h
		nvme(1000021, "AMD Ryzen 9 5950X", 128, 0.41, "HEL1-DC2", 46000),  // +2.5%, but in hel1
		nvme(1000022, "AMD Ryzen 9 5950X", 128, 0.42, "FSN1-DC18", 46000), // +5%: the substitute
	)
	p := newRobotProvider(t, robot, box)
	spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 128, MaxHourlyUSD: 0.60, Locations: []string{"fsn1"}})
	if err != nil || spec.ProductID != "1000020" {
		t.Fatalf("quote = %+v, %v", spec, err)
	}
	robot.with(func() { delete(robot.products, 1000020) })
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-concurrent-limits", Spec: spec,
		HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 5}); err != nil {
		t.Fatal(err)
	}
	if order := findReq(robot, "POST", "/order/server_market/transaction"); order.Form.Get("product_id") != "1000022" {
		t.Errorf("ordered %q, want 1000022 (in fsn1, under the request's $0.60/h)", order.Form.Get("product_id"))
	}

	// Without the request's ceiling, the provider's $0.40/h refuses the same approval.
	box2 := newFakeBox(t)
	robot2 := newFakeRobot(t, box2, nvme(1000020, "AMD Ryzen 9 5950X", 128, 0.40, "FSN1-DC18", 46000))
	p2 := newRobotProvider(t, robot2, box2)
	spec.Limits = nil
	if _, err := p2.Create(context.Background(), devbox.CreateReq{HostName: "devbox-concurrent-nolimits", Spec: spec,
		HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 5}); !errors.Is(err, devbox.ErrSoldOut) {
		t.Errorf("err = %v, want ErrSoldOut", err)
	}
}
