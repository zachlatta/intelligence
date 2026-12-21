package devbox

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

var (
	// ErrInvalidQuote is returned when a person's specs or price ceiling for a quote are out of range.
	ErrInvalidQuote = errors.New("invalid devbox specs")
	// ErrAuctionUnreachable is returned when the provider's market could not be read for a quote.
	ErrAuctionUnreachable = errors.New("could not reach the devbox auction")
)

// MaxQuoteRAMGiB and MaxQuoteCPUs bound the RAM and threads a person may ask a quote for.
const (
	MaxQuoteRAMGiB = 4096
	MaxQuoteCPUs   = 512
)

// NoListingError is a quote nothing met: the request (with the provider's defaults filled in) and
// the closest listings to it, cheapest first, each one a request could ask for as it is.
type NoListingError struct {
	Request QuoteRequest
	Closest []Spec
}

func (e *NoListingError) Error() string {
	q := e.Request
	return fmt.Sprintf("%v: NVMe, >= %d GiB RAM, >= %d threads, <= $%.4f/h in %s",
		ErrNoListing, q.MinRAMGiB, q.MinCPUs, q.MaxHourlyUSD, strings.Join(q.Locations, ","))
}

func (e *NoListingError) Unwrap() error { return ErrNoListing }

// Resolve fills a request's zero fields with b's defaults and holds it to b: the RAM floor, the
// hard price limit, and b's locations (kept in b's order; none left means all of them).
func (q QuoteRequest) Resolve(b QuoteBounds) QuoteRequest {
	q.MinRAMGiB = max(q.MinRAMGiB, b.MinRAMGiB)
	q.MinCPUs = max(q.MinCPUs, 0)
	if !(q.MaxHourlyUSD > 0) || math.IsInf(q.MaxHourlyUSD, 0) {
		q.MaxHourlyUSD = b.MaxHourlyUSD
	}
	if b.MaxHourlyLimitUSD > 0 && q.MaxHourlyUSD > b.MaxHourlyLimitUSD {
		q.MaxHourlyUSD = b.MaxHourlyLimitUSD
	}
	var locs []string
	for _, l := range b.Locations {
		if slices.Contains(q.Locations, l) {
			locs = append(locs, l)
		}
	}
	if len(locs) == 0 {
		locs = slices.Clone(b.Locations)
	}
	q.Locations = locs
	return q
}

// QuoteOverrides are a person's specs and price ceiling for a quote (one proposal, or saved as the
// account's defaults): each set field replaces the default, and nil or empty keeps it.
type QuoteOverrides struct {
	MinRAMGiB    *int     `json:"minRamGiB,omitempty"`
	MinCPUs      *int     `json:"minCpus,omitempty"`
	MaxHourlyUSD *float64 `json:"maxHourlyUsd,omitempty"`
	Locations    []string `json:"locations,omitempty"`
	PreferFast   *bool    `json:"preferFast,omitempty"`
}

// Empty: no field is set.
func (o QuoteOverrides) Empty() bool {
	return o.MinRAMGiB == nil && o.MinCPUs == nil && o.MaxHourlyUSD == nil && len(o.Locations) == 0 && o.PreferFast == nil
}

// Normalize checks the overrides against b and returns them with their locations lowercased,
// de-duplicated and in b's order. Each error is ErrInvalidQuote and says what is allowed.
func (o QuoteOverrides) Normalize(b QuoteBounds) (QuoteOverrides, error) {
	bad := func(format string, args ...any) (QuoteOverrides, error) {
		return QuoteOverrides{}, fmt.Errorf("%w: "+format, append([]any{ErrInvalidQuote}, args...)...)
	}
	if o.MinRAMGiB != nil && (*o.MinRAMGiB < 1 || *o.MinRAMGiB > MaxQuoteRAMGiB) {
		return bad("minimum RAM must be a whole number of GiB from 1 to %d", MaxQuoteRAMGiB)
	}
	if o.MinCPUs != nil && (*o.MinCPUs < 1 || *o.MinCPUs > MaxQuoteCPUs) {
		return bad("minimum CPU threads must be a whole number from 1 to %d", MaxQuoteCPUs)
	}
	if v := o.MaxHourlyUSD; v != nil {
		if math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 || (b.MaxHourlyLimitUSD > 0 && *v > b.MaxHourlyLimitUSD+1e-9) {
			return bad("maximum price must be above $0 and at most $%.2f per hour", b.MaxHourlyLimitUSD)
		}
	}
	if len(o.Locations) > 0 {
		var want []string
		for _, l := range o.Locations {
			l = strings.ToLower(strings.TrimSpace(l))
			if !slices.Contains(b.Locations, l) {
				return bad("unknown location %q (allowed: %s)", l, strings.Join(b.Locations, ", "))
			}
			want = append(want, l)
		}
		var locs []string
		for _, l := range b.Locations {
			if slices.Contains(want, l) {
				locs = append(locs, l)
			}
		}
		o.Locations = locs
	}
	return o, nil
}

// Apply returns base with each set override in place of its field.
func (o QuoteOverrides) Apply(base QuoteRequest) QuoteRequest {
	if o.MinRAMGiB != nil {
		base.MinRAMGiB = *o.MinRAMGiB
	}
	if o.MinCPUs != nil {
		base.MinCPUs = *o.MinCPUs
	}
	if o.MaxHourlyUSD != nil {
		base.MaxHourlyUSD = *o.MaxHourlyUSD
	}
	if len(o.Locations) > 0 {
		base.Locations = slices.Clone(o.Locations)
	}
	if o.PreferFast != nil {
		base.PreferFast = *o.PreferFast
	}
	return base
}
