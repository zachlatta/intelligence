package devbox

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	deploydevbox "github.com/zachlatta/intelligence/deploy/devbox"
	"github.com/zachlatta/intelligence/internal/clientgw"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
)

// ProviderHetznerAuction is the Robot provider's name (devbox_instances.provider).
const ProviderHetznerAuction = "hetzner_auction"

var (
	// ErrNoListing: no live auction listing meets the filters.
	ErrNoListing = errors.New("no hetzner auction listing matches")
	// ErrSoldOut: the approved listing is gone and no equivalent is within the approved price.
	ErrSoldOut = errors.New("approved hetzner auction listing sold and no equivalent within +10% and the spend cap")
	// ErrTestOrder: TestOrders is on, so Robot validated the order and nothing was bought.
	ErrTestOrder = errors.New("hetzner robot test order: validated, not placed")
	// ErrWipeInProgress: the Rescue wipe is still running; call Wipe again to collect it.
	ErrWipeInProgress = errors.New("devbox wipe still running")
)

// RobotImage is the devbox rootfs in object storage and its sha256 (from the build's manifest).
type RobotImage struct {
	Store  ObjectStore
	Key    string        // e.g. devbox/devbox-ubuntu-26.04-<snapshot>-<commit>.tar.zst
	SHA256 string        // 64 lowercase hex
	URLTTL time.Duration // presigned URL lifetime; default 1 h
}

// OverlayFile is a file written into the installed root (on the encrypted disk) by the installer,
// such as the host client's enrollment. Path is relative to /. Parent directories that the image
// lacks are created with the file's owner and mode 0700.
type OverlayFile struct {
	Path     string
	Mode     fs.FileMode
	UID, GID int
	Data     []byte
}

// RobotProvider orders, installs, wipes and cancels Hetzner auction servers on the devboxes
// Robot account. Create installs the devbox image onto LUKS2 from Rescue with a random key that
// exists only in this process's memory, unlocks the box once through its initramfs dropbear,
// and zeroes the key (with Diagnostics set, once the box has joined or its wipe begins). Wipe runs
// the repository's devbox-wipe in Rescue; Delete cancels now.
type RobotProvider struct {
	Robot *RobotClient
	Image RobotImage // the store, and the env image (DEVBOXES_IMAGE_KEY/SHA256) used when ActiveImage has none
	// ActiveImage is the image catalog's active image (Images.Active): its object key and sha256,
	// and false when none is active. Create installs it in place of Image's key and sha256.
	ActiveImage func(ctx context.Context) (key, sha256 string, ok bool, err error)
	SSH         Executor // default SSHExecutor{}

	Locations    []string // allowed datacenter locations; default fsn1, nbg1, hel1 (EU)
	MinRAMGiB    int      // floor under every quote; default 32
	MaxHourlyUSD float64  // price ceiling; default DefaultBoxSpendCapUSD over DefaultHardLifetime
	// MaxHourlyLimitUSD is the highest ceiling a quote request may raise MaxHourlyUSD to; default
	// DefaultMaxHourlyLimitUSD, and never below MaxHourlyUSD.
	MaxHourlyLimitUSD float64
	EURUSD            float64 // USD per EUR for Robot's euro prices; default 1.20 (conservative)
	RaceTolerance     float64 // a replacement may cost up to this much more than approved; default 0.10
	TestOrders        bool    // send Robot's test=true: validate the order, buy nothing (ErrTestOrder)
	// SharedAccount: the Robot account also holds servers that are not devboxes, so only servers
	// named as this install names its boxes (IsHostName with HostNamePrefix) count as ours.
	// Default false: the devboxes account is dedicated, and an unnamed server (an order whose
	// naming never happened) is ours too, so sweeps never leak it.
	SharedAccount bool
	// HostNamePrefix is the prefix of this install's box names (<prefix>-YYYYMMDD-<6 hex>), so a
	// shared account's sweep leaves other people's servers alone; default DefaultHostNamePrefix.
	HostNamePrefix string
	// AllowRescueTOFU accepts a Rescue host key when Robot reports none. Off: such a Rescue is
	// refused, since the LUKS passphrase goes to it.
	AllowRescueTOFU bool
	InitramfsIP     string // kernel ip= for the dropbear network; default dhcp

	// Overlay returns the files to install for a box (enrollment), or nil.
	Overlay func(ctx context.Context, req CreateReq) ([]OverlayFile, error)
	// gatewayProviders are the V1/both providers routed through the gateway by Overlay.
	gatewayProviders []string
	// LiveHeaderWipe, if set, destroys the LUKS header on the running box before the Rescue wipe
	// (devbox-wipe header --live, through the host client). Best effort: its error is logged.
	LiveHeaderWipe func(ctx context.Context, providerID string) error
	// Diagnostics, if set, gets why an unlocked box never joined, scrubbed and bounded, just before
	// its Rescue wipe (diagnose.go). Unset, no key outlives Create and nothing is read. Best effort.
	Diagnostics func(ctx context.Context, providerID, summary string) error

	PollEvery time.Duration // default 15 s
	// CreateTimeout bounds a whole Create; default AuctionProvisionTimeout less ProvisionMargin
	// and a minute, so Create gives up (and cancels its server) before the reconciler's
	// provisioning timeout. Each step timeout below is also cut short by it.
	CreateTimeout time.Duration
	// OrderTimeout bounds the wait from the order to Robot delivering the server; default the
	// Create deadline less RobotPostDeliveryReserve (OrderDeadline).
	OrderTimeout   time.Duration
	BootTimeout    time.Duration // reset to SSH answering (Rescue or dropbear); default 8 min
	InstallTimeout time.Duration // the installer run; default 15 min
	WipeTimeout    time.Duration // one whole wipe job, and its WipeBudget; default DefaultRobotWipeTimeout
	Now            func() time.Time
	Logf           func(format string, args ...any)
	MarketEvery    time.Duration // how often WatchMarket reads the auction; default marketRefreshEvery

	mu    sync.Mutex
	wipes map[string]*wipeJob
	held  map[string]*heldKey // boxes unlocked but not joined yet (holdKey)

	marketMu       sync.Mutex // guards the auction listings Quote reuses (cachedMarketProducts)
	marketProducts []RobotProduct
	marketAt       time.Time
	marketInflight *marketFetch
	marketCleared  chan struct{} // tells WatchMarket the listings were dropped; nil without one
}

// marketCacheTTL is how long Quote reuses the auction's listings. An order always reads them live.
const marketCacheTTL = 5 * time.Minute

// marketRefreshEvery is how often WatchMarket reads the auction: with a minute to spare before the
// listings it read last are too old. That is 15 requests an hour. Hetzner documents a limit of 500 an
// hour for GET /order/server_market/product (https://robot.hetzner.com/doc/webservice/en.html).
const marketRefreshEvery = 4 * time.Minute

// marketClearedGap is the least time between two readings WatchMarket makes because a listing sold.
const marketClearedGap = 10 * time.Second

// marketRefusedWait is how long WatchMarket leaves Hetzner alone after it refuses the login (401 or
// 403). Hetzner blocks an address that goes on trying, and orders and cancellations use the same one.
const marketRefusedWait = 10 * time.Minute

// marketFetch is one read of the auction that concurrent quotes share.
type marketFetch struct {
	done     chan struct{}
	products []RobotProduct
	err      error
}

type wipeJob struct {
	done   chan struct{}
	cancel context.CancelFunc
	res    WipeResult
	err    error
}

var (
	_ Provider      = (*RobotProvider)(nil)
	_ MarketWatcher = (*RobotProvider)(nil)
)

func (p *RobotProvider) Name() string { return ProviderHetznerAuction }

// GatewayProviders are the V1/both providers enrolled boxes route through Intelligence's gateway.
func (p *RobotProvider) GatewayProviders() []string { return slices.Clone(p.gatewayProviders) }

// RobotPostDeliveryReserve is how much of the Create deadline the order wait leaves for the work
// after delivery: Rescue, the install, the reboot and the unlock (4 to 5 minutes when nothing
// is retried; the unlock alone may retry for a BootTimeout).
const RobotPostDeliveryReserve = 12 * time.Minute

// CreateDeadline is the longest one Create may take.
func (p *RobotProvider) CreateDeadline() time.Duration {
	return orDefault(p.CreateTimeout, AuctionProvisionTimeout-ProvisionMargin-time.Minute)
}

// OrderDeadline is the longest Create waits for Robot to deliver an ordered server: OrderTimeout,
// or the Create deadline less RobotPostDeliveryReserve (half the deadline if that is shorter).
// Nothing is billed before delivery, so the wait is as long as the budget allows: Robot usually
// delivers in 3 to 7 minutes, but has taken more than 15.
func (p *RobotProvider) OrderDeadline() time.Duration {
	if p.OrderTimeout > 0 {
		return p.OrderTimeout
	}
	create := p.CreateDeadline()
	if create-RobotPostDeliveryReserve < create/2 {
		return create / 2
	}
	return create - RobotPostDeliveryReserve
}

func (p *RobotProvider) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p *RobotProvider) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (p *RobotProvider) ssh() Executor {
	if p.SSH != nil {
		return p.SSH
	}
	return SSHExecutor{}
}

func orDefault[T int | float64 | time.Duration](v, def T) T {
	if v > 0 {
		return v
	}
	return def
}

func (p *RobotProvider) locations() []string {
	if len(p.Locations) > 0 {
		return p.Locations
	}
	return []string{"fsn1", "nbg1", "hel1"}
}

func (p *RobotProvider) maxHourly() float64 {
	return orDefault(p.MaxHourlyUSD, DefaultBoxSpendCapUSD/DefaultHardLifetime.Hours())
}

// DefaultMaxHourlyLimitUSD is the highest price ceiling a person may ask a quote for by default
// (DEVBOXES_MAX_HOURLY_USD_LIMIT): above almost every auction listing, and 8 h of it is well
// under the default monthly budget.
const DefaultMaxHourlyLimitUSD = 1.00

func (p *RobotProvider) maxHourlyLimit() float64 {
	return max(orDefault(p.MaxHourlyLimitUSD, DefaultMaxHourlyLimitUSD), p.maxHourly())
}

func (p *RobotProvider) minRAMFloor() int { return orDefault(p.MinRAMGiB, 32) }

// QuoteBounds are the provider's quote defaults and the bounds a request may change them within.
func (p *RobotProvider) QuoteBounds() QuoteBounds {
	return QuoteBounds{MinRAMGiB: p.minRAMFloor(), MaxHourlyUSD: p.maxHourly(), MaxHourlyLimitUSD: p.maxHourlyLimit(),
		Locations: slices.Clone(p.locations())}
}

// resolve fills a request's zero fields with the provider's defaults and holds it to its bounds:
// the RAM floor, the hard price limit and the allowed locations (in the provider's order).
func (p *RobotProvider) resolve(q QuoteRequest) QuoteRequest {
	return q.Resolve(p.QuoteBounds())
}

// listing is a market product with its USD prices and what the filters need.
type listing struct {
	product  RobotProduct
	location string
	threads  int
	hourly   float64
	monthly  float64
}

func (l listing) spec() Spec {
	return Spec{
		Provider: ProviderHetznerAuction, ProductID: strconv.Itoa(l.product.ID), Location: l.location,
		CPUs: l.threads, RAMGiB: l.product.MemoryGB, DiskGB: l.product.HDDSizeGB * max(l.product.HDDCount, 1),
		HourlyUSD: l.hourly, MonthlyUSD: l.monthly, BootEstMin: 15,
	}
}

func parsePrice(s *string) (float64, bool) {
	if s == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(*s), 64)
	return v, err == nil && v >= 0
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// usable converts a product to a listing, or false if it is not an hourly-billed NVMe server in
// an allowed location. Prices are the gross (with VAT) figure when Robot gives one, so a ceiling
// is never beaten by a net price.
func (p *RobotProvider) usable(pr RobotProduct) (listing, bool) {
	if !isNVMe(pr) {
		return listing{}, false
	}
	loc := strings.ToLower(strings.SplitN(pr.Datacenter, "-", 2)[0])
	if !slices.Contains(p.locations(), loc) {
		return listing{}, false
	}
	hourly, ok := parsePrice(pr.PriceHourly)
	if !ok {
		return listing{}, false // not billed by the hour
	}
	if v, ok := parsePrice(pr.PriceHourlyVAT); ok && v > hourly {
		hourly = v
	}
	monthly, _ := parsePrice(&pr.Price)
	if v, ok := parsePrice(&pr.PriceVAT); ok && v > monthly {
		monthly = v
	}
	if setup, ok := parsePrice(&pr.PriceSetup); ok && setup > 0 {
		return listing{}, false // a setup fee is not hourly billing
	}
	rate := orDefault(p.EURUSD, 1.20)
	return listing{product: pr, location: loc, threads: cpuThreads(pr.CPU),
		hourly: round4(hourly * rate), monthly: round4(monthly * rate)}, true
}

func isNVMe(pr RobotProduct) bool {
	if strings.Contains(strings.ToLower(pr.HDDText), "nvme") {
		return true
	}
	for _, d := range pr.Description {
		if strings.Contains(strings.ToLower(d), "nvme") {
			return true
		}
	}
	return false
}

// cpuThreads knows the hardware threads of the CPUs common in the auction; 0 is unknown.
func cpuThreads(cpu string) int {
	c := strings.ToLower(cpu)
	for _, k := range cpuTable {
		if strings.Contains(c, k.name) {
			return k.threads
		}
	}
	return 0
}

var cpuTable = []struct {
	name    string
	threads int
}{
	{"i7-6700", 8}, {"i7-7700", 8}, {"i7-8700", 12}, {"i9-9900k", 16}, {"i9-12900k", 24}, {"i5-12500", 12},
	{"i5-13500", 20}, {"i9-13900", 32}, {"e3-1270 v3", 8}, {"e3-1271 v3", 8}, {"e3-1275 v5", 8},
	{"e3-1275 v6", 8}, {"e3-1275v5", 8}, {"e3-1275v6", 8}, {"e5-1650 v3", 12}, {"e5-1650v3", 12},
	{"w-2145", 16}, {"w-2245", 16}, {"w-2295", 36}, {"ryzen 5 3600", 12}, {"ryzen 7 3700x", 16},
	{"ryzen 7 7700", 16}, {"ryzen 9 3900", 24}, {"ryzen 9 5900x", 24}, {"ryzen 9 5950x", 32},
	{"ryzen 9 7950x", 32}, {"epyc 7401p", 48}, {"epyc 7502p", 64},
}

// bigEnough: the listing has the request's RAM and threads (q resolved).
func bigEnough(l listing, q QuoteRequest) bool {
	return l.product.MemoryGB >= q.MinRAMGiB && (q.MinCPUs <= 0 || l.threads >= q.MinCPUs)
}

// fits: the listing meets a resolved request's size, price ceiling and locations.
func fits(l listing, q QuoteRequest) bool {
	return bigEnough(l, q) && l.hourly <= q.MaxHourlyUSD && slices.Contains(q.Locations, l.location)
}

func byPrice(ls []listing) {
	sort.SliceStable(ls, func(i, j int) bool {
		if ls[i].hourly != ls[j].hourly {
			return ls[i].hourly < ls[j].hourly
		}
		return ls[i].product.ID < ls[j].product.ID
	})
}

// invalidateMarketCache drops the cached listings, and keeps a fetch already on its way, which may
// have read the auction before it changed, from being cached.
func (p *RobotProvider) invalidateMarketCache() {
	p.marketMu.Lock()
	p.marketProducts = nil
	p.marketAt = time.Time{}
	p.marketInflight = nil
	select {
	case p.marketCleared <- struct{}{}:
	default: // no watch, or it knows
	}
	p.marketMu.Unlock()
}

// WatchMarket reads the auction every MarketEvery, and at once when a sold listing cleared what was
// kept, until ctx ends, so that a quote does not wait for Hetzner. While a reading fails it tries
// again, sooner at first, but not for marketRefusedWait, whatever sells, once Hetzner refuses the
// login; quotes meanwhile use the last listings until those are marketCacheTTL old, then read the
// auction themselves.
func (p *RobotProvider) WatchMarket(ctx context.Context) {
	cleared := make(chan struct{}, 1)
	p.marketMu.Lock()
	p.marketCleared = cleared
	p.marketMu.Unlock()
	every := orDefault(p.MarketEvery, marketRefreshEvery)
	retry := every / 8
	pause := func(d time.Duration, wake <-chan struct{}) (woken bool) {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-wake:
			return true
		}
		return false
	}
	var lastCleared time.Time
	for ctx.Err() == nil {
		next := every
		if err := p.refreshMarket(ctx); err == nil {
			retry = every / 8
		} else if isRobotCode(err, http.StatusUnauthorized) || isRobotCode(err, http.StatusForbidden) {
			p.logf("devbox: Hetzner refused the login reading the auction in the background, trying again in %s: %v", marketRefusedWait, err)
			pause(marketRefusedWait, nil)
			select {
			case <-cleared: // the next reading is after that sale
			default:
			}
			continue
		} else if ctx.Err() == nil {
			next, retry = retry, min(2*retry, every)
			p.logf("devbox: could not read the auction in the background, trying again in %s: %v", next, err)
		}
		if pause(next, cleared) {
			pause(time.Until(lastCleared.Add(marketClearedGap)), nil)
			lastCleared = time.Now()
		}
	}
}

// refreshMarket reads the auction, however fresh the listings kept are, or waits for a reading that is
// on its way. Its own reading ends with ctx, and before it returns.
func (p *RobotProvider) refreshMarket(ctx context.Context) error {
	p.marketMu.Lock()
	call := p.marketInflight
	joined := call != nil
	if !joined {
		call = p.fetchMarketLocked(ctx)
	}
	p.marketMu.Unlock()
	if !joined {
		<-call.done
		return call.err
	}
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// fetchMarketLocked starts reading the auction, which concurrent callers then share, and keeps the
// listings unless they are cleared meanwhile. The caller holds marketMu.
func (p *RobotProvider) fetchMarketLocked(ctx context.Context) *marketFetch {
	call := &marketFetch{done: make(chan struct{})}
	p.marketInflight = call
	go func() {
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		products, err := p.Robot.MarketProducts(fctx)
		fetchedAt := p.now()
		p.marketMu.Lock()
		if p.marketInflight == call {
			p.marketInflight = nil
			if err == nil {
				p.marketProducts = products
				p.marketAt = fetchedAt
			}
		}
		p.marketMu.Unlock()
		call.products, call.err = products, err
		close(call.done)
	}()
	return call
}

// cachedMarketProducts returns a cached auction snapshot for Quote within marketCacheTTL,
// coalescing concurrent misses into one upstream request and never caching errors.
func (p *RobotProvider) cachedMarketProducts(ctx context.Context) ([]RobotProduct, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := p.now()
	p.marketMu.Lock()
	if !p.marketAt.IsZero() && now.Sub(p.marketAt) < marketCacheTTL {
		out := p.marketProducts
		p.marketMu.Unlock()
		return out, nil
	}
	call := p.marketInflight
	if call == nil {
		call = p.fetchMarketLocked(context.WithoutCancel(ctx))
	}
	p.marketMu.Unlock()
	select {
	case <-call.done:
		return call.products, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Quote returns the cheapest auction listing (read at most marketCacheTTL ago) that is
// hourly-billed NVMe in one of the request's locations with at least its RAM (and the provider's
// floor) and threads, at or under its price ceiling; q.PreferFast picks the highest CPU benchmark
// under the ceiling instead. Zero fields take the provider's defaults. When nothing fits, the
// error is a *NoListingError with the closest listings.
func (p *RobotProvider) Quote(ctx context.Context, q QuoteRequest) (Spec, error) {
	q = p.resolve(q)
	products, err := p.cachedMarketProducts(ctx)
	if err != nil {
		return Spec{}, err
	}
	var all, ok []listing
	for _, pr := range products {
		l, usable := p.usable(pr)
		if !usable || slices.Contains(q.Skip, strconv.Itoa(pr.ID)) {
			continue
		}
		all = append(all, l)
		if fits(l, q) {
			ok = append(ok, l)
		}
	}
	if len(ok) == 0 {
		return Spec{}, &NoListingError{Request: q, Closest: closest(all, q, p.QuoteBounds(), 3)}
	}
	byPrice(ok)
	if q.PreferFast {
		sort.SliceStable(ok, func(i, j int) bool { return ok[i].product.CPUBenchmark > ok[j].product.CPUBenchmark })
	}
	spec := ok[0].spec()
	spec.Limits = &q
	return spec, nil
}

// closest picks up to n listings near a request nothing met, cheapest first: in turn, the
// cheapest big enough one over the ceiling (but under the hard limit), the biggest one under the
// ceiling with less RAM (but at least the floor) or fewer threads, and the cheapest one that fits
// in an allowed location not asked for. Each is one a request may ask for as it is.
func closest(all []listing, q QuoteRequest, b QuoteBounds, n int) []Spec {
	var over, smaller, elsewhere []listing
	for _, l := range all {
		in := slices.Contains(q.Locations, l.location)
		switch {
		case in && bigEnough(l, q) && l.hourly > q.MaxHourlyUSD && l.hourly <= b.MaxHourlyLimitUSD:
			over = append(over, l)
		case in && !bigEnough(l, q) && l.hourly <= q.MaxHourlyUSD && l.threads > 0 && l.product.MemoryGB >= b.MinRAMGiB:
			smaller = append(smaller, l)
		case !in && bigEnough(l, q) && l.hourly <= q.MaxHourlyUSD:
			elsewhere = append(elsewhere, l)
		}
	}
	byPrice(over)
	byPrice(elsewhere)
	byPrice(smaller)
	sort.SliceStable(smaller, func(i, j int) bool {
		a, b := smaller[i], smaller[j]
		if a.product.MemoryGB != b.product.MemoryGB {
			return a.product.MemoryGB > b.product.MemoryGB
		}
		return a.threads > b.threads
	})
	var picked []listing
	for i := 0; len(picked) < n; i++ {
		added := false
		for _, pool := range [][]listing{over, smaller, elsewhere} {
			if i < len(pool) && len(picked) < n {
				picked = append(picked, pool[i])
				added = true
			}
		}
		if !added {
			break
		}
	}
	byPrice(picked)
	out := make([]Spec, len(picked))
	for i, l := range picked {
		out[i] = l.spec()
	}
	return out
}

// affordable applies the race guard: a listing is orderable for an approved spec if it still fits
// the approval's size, is at most RaceTolerance dearer than the approved hourly price, stays under
// the ceiling, and its whole life up to the hard cap stays under the box's spend cap.
func (p *RobotProvider) affordable(l listing, req CreateReq) bool {
	approved := req.Spec.HourlyUSD
	tol := orDefault(p.RaceTolerance, 0.10)
	var lim QuoteRequest
	if req.Spec.Limits != nil {
		lim = *req.Spec.Limits
		lim.Locations = slices.Clone(lim.Locations)
	}
	lim.MinRAMGiB = max(lim.MinRAMGiB, req.Spec.RAMGiB)
	lim.MinCPUs = max(lim.MinCPUs, req.Spec.CPUs)
	if approved <= 0 || l.hourly > round4(approved*(1+tol)) || !fits(l, p.resolve(lim)) {
		return false
	}
	if req.SpendCapUSD > 0 && !req.HardExpiresAt.IsZero() {
		hours := math.Max(1, math.Ceil(req.HardExpiresAt.Sub(p.now()).Hours()))
		if l.hourly*hours > req.SpendCapUSD+1e-9 {
			return false
		}
	}
	return true
}

// productGone: the order failed because the listing is no longer for sale.
func productGone(err error) bool {
	var re *RobotError
	if !errors.As(err, &re) {
		return false
	}
	return re.Status == 404 || re.Status == 409 || re.Status == 400 && slices.Contains(re.Invalid, "product_id")
}

// orderError is what a failed order means: refused (412), perhaps placed (its answer never came, or
// was a server error), or as it is.
func orderError(l listing, err error) error {
	var re *RobotError
	if errors.As(err, &re) {
		switch {
		case re.Status == http.StatusPreconditionFailed:
			return &OrderRefusedError{ProductID: strconv.Itoa(l.product.ID), Code: re.Code, Message: truncate([]byte(re.Message), 300)}
		case re.Status >= 500:
			return fmt.Errorf("%w: %w", ErrMaybeOrdered, err)
		}
		return err
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return err // it never left
	}
	return fmt.Errorf("%w: %w", ErrMaybeOrdered, err)
}

// approvedListing is the approved listing if it is still for sale and may be ordered; false if it
// sold, changed or is one to skip.
func (p *RobotProvider) approvedListing(ctx context.Context, req CreateReq) (listing, bool, error) {
	id, err := strconv.Atoi(req.Spec.ProductID)
	if err != nil {
		return listing{}, false, fmt.Errorf("product id %q is not a Robot market product", req.Spec.ProductID)
	}
	if slices.Contains(req.Skip, req.Spec.ProductID) {
		return listing{}, false, nil
	}
	pr, err := p.Robot.MarketProduct(ctx, id)
	if robotNotFound(err) {
		p.invalidateMarketCache()
		p.logf("devbox: approved auction listing %d sold; looking for an equivalent", id)
		return listing{}, false, nil
	}
	if err != nil {
		return listing{}, false, err
	}
	l, ok := p.usable(pr)
	return l, ok && p.affordable(l, req), nil
}

// pickEquivalent finds the cheapest untried listing the original approval allows.
func (p *RobotProvider) pickEquivalent(ctx context.Context, req CreateReq, tried map[int]bool) (listing, bool, error) {
	products, err := p.Robot.MarketProducts(ctx)
	if err != nil {
		return listing{}, false, err
	}
	if req.RefreshSkip != nil {
		req.Skip, err = req.RefreshSkip(ctx)
		if err != nil {
			return listing{}, false, fmt.Errorf("refreshing refused listings: %w", err)
		}
	}
	var subs []listing
	for _, pr := range products {
		if tried[pr.ID] || slices.Contains(req.Skip, strconv.Itoa(pr.ID)) {
			continue
		}
		if l, ok := p.usable(pr); ok && p.affordable(l, req) {
			subs = append(subs, l)
		}
	}
	if len(subs) == 0 {
		return listing{}, false, nil
	}
	byPrice(subs)
	return subs[0], true, nil
}

// CheckListing reads the market as order would, and orders nothing.
func (p *RobotProvider) CheckListing(ctx context.Context, req CreateReq) error {
	if _, ok, err := p.approvedListing(ctx, req); err != nil || ok {
		return err
	}
	_, ok, err := p.pickEquivalent(ctx, req, nil)
	if err == nil && !ok {
		err = ErrSoldOut
	}
	return err
}

// Robot allows 20 market orders a day. Sold and refused listings share this limit on
// replacements, whether or not we could try the approved listing itself.
const maxOrderReplacements = 3

// order tries the approved listing, then affordable equivalents only when Robot definitely
// placed no order because the listing sold or was refused.
func (p *RobotProvider) order(ctx context.Context, req CreateReq, key func() (string, error)) (transaction RobotTransaction, bought listing, orderErr error) {
	tried := map[int]bool{}
	var lastRefusal *OrderRefusedError
	// Only a POST consumes an attempt. A handover before the first POST can start
	// from scratch. Between confirmed failures it would reset the replacement cap.
	defer func() {
		if len(tried) == 0 || !shouldHandOver(ctx, orderErr) {
			return
		}
		if lastRefusal != nil {
			orderErr = fmt.Errorf("provisioning stopped between auction attempts: %w", lastRefusal)
		} else {
			orderErr = errors.New("provisioning stopped between auction attempts without placing an order")
		}
	}()
	try := func(l listing) (RobotTransaction, bool, error) {
		keyFP, err := key()
		if err != nil {
			return RobotTransaction{}, false, err
		}
		if req.BeforeOrder != nil {
			if err := req.BeforeOrder(ctx); err != nil {
				return RobotTransaction{}, false, err
			}
		}
		// Once sent, an order may be taken: a shutdown must not lose Robot's answer.
		if err := ctx.Err(); err != nil {
			return RobotTransaction{}, false, err
		}
		tried[l.product.ID] = true
		tx, err := p.Robot.OrderMarket(context.WithoutCancel(ctx), l.product.ID, []string{keyFP}, p.TestOrders)
		if err != nil {
			if productGone(err) {
				p.invalidateMarketCache()
				p.logf("devbox: auction listing %d gone at order time: %v", l.product.ID, err)
				if req.OnListingSold != nil {
					if err := req.OnListingSold(ctx, strconv.Itoa(l.product.ID), err.Error()); err != nil {
						return RobotTransaction{}, false, fmt.Errorf("recording sold auction listing %d: %w", l.product.ID, err)
					}
				}
				return RobotTransaction{}, false, nil
			}
			err = orderError(l, err)
			refused, ok := err.(*OrderRefusedError)
			if !ok {
				return RobotTransaction{}, false, err
			}
			p.invalidateMarketCache()
			lastRefusal = refused
			if req.OnOrderRefused != nil {
				if err := req.OnOrderRefused(ctx, refused); err != nil {
					return RobotTransaction{}, false, fmt.Errorf("%w (recording the refusal: %v)", refused, err)
				}
			}
			return RobotTransaction{}, false, nil
		}
		p.invalidateMarketCache()
		// A successful POST without a transaction ID may still have bought a server.
		// Never record an empty ID, which would let a restart order again.
		if !p.TestOrders && strings.TrimSpace(tx.ID) == "" {
			return RobotTransaction{}, false, fmt.Errorf("order response has no transaction ID: %w", ErrMaybeOrdered)
		}
		return tx, true, nil
	}

	l, ok, err := p.approvedListing(ctx, req)
	if err != nil {
		return RobotTransaction{}, listing{}, err
	}
	if ok {
		if tx, ok, err := try(l); err != nil || ok {
			return tx, l, err
		}
	}
	for range maxOrderReplacements {
		if req.OneListing && lastRefusal != nil {
			break
		}
		l, ok, err := p.pickEquivalent(ctx, req, tried)
		if err != nil {
			return RobotTransaction{}, listing{}, err
		}
		if !ok {
			break
		}
		if tx, ok, err := try(l); err != nil || ok {
			return tx, l, err
		}
	}
	if lastRefusal != nil {
		return RobotTransaction{}, listing{}, fmt.Errorf("no equivalent could be ordered within the approved limits (listings tried: %d): %w", len(tried), lastRefusal)
	}
	return RobotTransaction{}, listing{}, ErrSoldOut
}

func newEd25519() (ssh.Signer, string, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, "", err
	}
	return s, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))), nil
}

// tempKey stores a fresh ed25519 key in Robot for one operation and returns a func to remove it.
func (p *RobotProvider) tempKey(ctx context.Context, name string) (ssh.Signer, string, func(), error) {
	signer, pub, err := newEd25519()
	if err != nil {
		return nil, "", nil, err
	}
	fp, err := p.Robot.AddKey(ctx, name, pub+" "+name)
	if err != nil {
		return nil, "", nil, err
	}
	return signer, fp, func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := p.Robot.DeleteKey(dctx, fp); err != nil {
			p.logf("devbox: removing temporary Robot key %s: %v", name, err)
		}
	}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p *RobotProvider) poll() time.Duration { return orDefault(p.PollEvery, 15*time.Second) }

// delivered is the ready order's view of the server: an auction server arrives booted into Rescue
// with the order's authorized key, and the order carries that Rescue's host keys.
type delivered struct {
	number   int
	ip       string
	hostKeys []string
	// interrupted: a Create that is gone held the Rescue's key, so only a fresh Rescue lets us in.
	interrupted bool
}

// waitReady polls the order until Robot delivers its server, for at most OrderDeadline. An
// order still undelivered when the wait ends cannot be cancelled (Robot cancels servers, and
// there is none yet), so the error says so: if Robot delivers it later, the server is unnamed and
// untracked, and the orphan sweep wipes and cancels it.
func (p *RobotProvider) waitReady(ctx context.Context, txID string) (delivered, error) {
	wait := p.OrderDeadline()
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	status := "unknown"
	for {
		tx, err := p.Robot.MarketTransaction(ctx, txID)
		switch {
		case err == nil && tx.Status == "ready" && tx.ServerNumber != nil && tx.ServerIP != "":
			return delivered{number: *tx.ServerNumber, ip: tx.ServerIP, hostKeys: tx.HostKeys()}, nil
		case err == nil && tx.Status == "cancelled":
			return delivered{}, fmt.Errorf("hetzner robot: order %s was cancelled", txID)
		case err == nil:
			status = tx.Status
		case ctx.Err() == nil:
			p.logf("devbox: polling order %s: %v", txID, err)
		}
		if err := sleepCtx(ctx, p.poll()); err != nil {
			waited := time.Since(start).Round(time.Second)
			p.logf("devbox: order %s not delivered after %s (status %q)", txID, waited, status)
			return delivered{}, fmt.Errorf("not delivered after %s (Robot's last status %q; "+
				"if it is delivered later, the orphan sweep cancels it): %w", waited, status, err)
		}
	}
}

// deliveredRescue is SSH into the Rescue the server was delivered in, pinned to the host keys
// its ready order reports; without them, or if that Rescue does not answer with them, it is a
// fresh Rescue (rescue).
func (p *RobotProvider) deliveredRescue(ctx context.Context, d delivered, signer ssh.Signer, keyFP string) (SSHTarget, error) {
	if d.interrupted {
		p.logf("devbox: server %d: resuming; booting a fresh Rescue", d.number)
	} else if len(d.hostKeys) > 0 {
		t := SSHTarget{Addr: sshAddr(d.ip), User: "root", Signer: signer, HostKeys: d.hostKeys}
		err := p.waitSSH(ctx, t, "true")
		if err == nil {
			return t, nil
		}
		var ee *ExitError
		if errors.As(err, &ee) || ctx.Err() != nil {
			return SSHTarget{}, fmt.Errorf("server %d: the delivered Rescue: %w", d.number, err)
		}
		p.logf("devbox: server %d: the delivered Rescue did not answer with the order's host keys (%v); booting a fresh Rescue", d.number, err)
	} else {
		p.logf("devbox: server %d: the order reports no host keys; booting a fresh Rescue", d.number)
	}
	return p.rescue(ctx, d.number, d.ip, signer, keyFP)
}

// rescue arms Rescue with signer's Robot key (keyFP), hardware-resets the server into it and
// waits until Rescue answers SSH with a pinned host key. Robot's docs show activation with
// "host_key": [] (a live one on 2026-12-02 returned none), so without keys there the pins come
// from Robot after the boot (rescueHostKeys), and nothing connects to the box before then.
func (p *RobotProvider) rescue(ctx context.Context, number int, ip string, signer ssh.Signer, keyFP string) (SSHTarget, error) {
	armed, err := p.Robot.ActivateRescue(ctx, number, []string{keyFP})
	if err != nil {
		return SSHTarget{}, err
	}
	t := SSHTarget{Addr: sshAddr(ip), User: "root", Signer: signer, HostKeys: armed.HostKeys}
	if err := p.Robot.Reset(ctx, number, "hw"); err != nil {
		return SSHTarget{}, err
	}
	// One budget for the boot: Robot reporting the host keys, then SSH answering.
	bctx, cancel := context.WithTimeout(ctx, orDefault(p.BootTimeout, 8*time.Minute))
	defer cancel()
	if len(t.HostKeys) > 0 {
		if err := p.waitSSH(bctx, t, "true"); err != nil {
			return SSHTarget{}, fmt.Errorf("server %d: waiting for Rescue: %w", number, err)
		}
		return t, nil
	}
	pins, robotErr := p.rescueHostKeys(bctx, number, keyFP)
	if len(pins) > 0 {
		t.HostKeys = pins
		if err := p.waitSSH(bctx, t, "true"); err != nil {
			return SSHTarget{}, fmt.Errorf("server %d: waiting for Rescue: %w", number, err)
		}
		return t, nil
	}
	if ctx.Err() != nil {
		return SSHTarget{}, ctx.Err()
	}
	why := "none for this activation once it booted"
	if robotErr != nil {
		why = "last Robot error: " + robotErr.Error()
	}
	if !p.AllowRescueTOFU {
		return SSHTarget{}, fmt.Errorf("server %d: Robot reported no Rescue host key to pin (%s); refusing to send a key to it", number, why)
	}
	p.logf("devbox: server %d: Robot reported no Rescue host key (%s); trusting the first one (DEVBOXES_RESCUE_ACCEPT_ANY_HOST_KEY)", number, why)
	t.AcceptAnyHostKey = true
	if err := p.waitSSH(ctx, t, "true"); err != nil {
		return SSHTarget{}, fmt.Errorf("server %d: waiting for Rescue: %w", number, err)
	}
	return t, nil
}

// rescueHostKeys polls Robot for the host keys of the Rescue that keyFP's activation booted. It
// trusts GET /boot/{n}/rescue/last only once GET /boot/{n}/rescue shows the activation consumed
// (active false: the reset has landed and Rescue booted), and only for an activation that
// authorized keyFP: until then /last can describe an earlier Rescue that may still be answering.
// Once ctx is done it returns no pins and the last Robot error, if any.
func (p *RobotProvider) rescueHostKeys(ctx context.Context, number int, keyFP string) (pins []string, lastRobotErr error) {
	note := func(err error) {
		if ctx.Err() == nil {
			lastRobotErr = err
			p.logf("devbox: reading server %d's Rescue host keys: %v", number, err)
		}
	}
	for {
		armed, err := p.Robot.Rescue(ctx, number)
		switch {
		case err != nil:
			note(err)
		case armed.Active:
			// The reset has not landed yet.
		default:
			last, err := p.Robot.LastRescue(ctx, number)
			switch {
			case err != nil:
				note(err)
			case len(last.HostKeys) > 0 && last.For(keyFP):
				return last.HostKeys, nil
			}
		}
		if sleepCtx(ctx, p.poll()) != nil {
			return nil, lastRobotErr
		}
	}
}

func sshAddr(ip string) string {
	if strings.Contains(ip, ":") {
		return "[" + ip + "]:22"
	}
	return ip + ":22"
}

// waitSSH runs cmd until it succeeds. A host key mismatch is retried too: until the reset lands,
// the old system (or the Rescue before the reboot) still answers with a different key.
func (p *RobotProvider) waitSSH(ctx context.Context, t SSHTarget, cmd string) error {
	ctx, cancel := context.WithTimeout(ctx, orDefault(p.BootTimeout, 8*time.Minute))
	defer cancel()
	var last error
	for {
		_, err := p.ssh().Run(ctx, t, cmd, nil)
		if err == nil {
			return nil
		}
		var ee *ExitError
		if errors.As(err, &ee) {
			return err
		}
		last = err
		if err := sleepCtx(ctx, p.poll()); err != nil {
			return fmt.Errorf("%w (last: %v)", err, last)
		}
	}
}

// shq single-quotes s for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func overlayTar(files []OverlayFile) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, f := range files {
		name := path.Clean(strings.TrimPrefix(f.Path, "/"))
		if name == "." || strings.HasPrefix(name, "..") {
			return nil, fmt.Errorf("overlay path %q is not inside the root", f.Path)
		}
		var parents []string
		for d := path.Dir(name); d != "." && !dirs[d]; d = path.Dir(d) {
			parents = append(parents, d)
		}
		for _, d := range slices.Backward(parents) {
			dirs[d] = true
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: 0o700,
				Uid: f.UID, Gid: f.GID, Format: tar.FormatPAX}); err != nil {
				return nil, err
			}
		}
		mode := f.Mode.Perm()
		if mode == 0 {
			mode = 0o600
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: int64(mode), Size: int64(len(f.Data)),
			Uid: f.UID, Gid: f.GID, Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var hexSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

type installOutput struct {
	OK              bool   `json:"ok"`
	ImageSHA256     string `json:"image_sha256"`
	DropbearHostKey string `json:"dropbear_host_key"`
	SSHHostKey      string `json:"ssh_host_key"`
	SSHFingerprint  string `json:"ssh_fingerprint"`
}

// Create orders the server (with the race guard), names it after the host, installs the image on
// LUKS2 from Rescue, reboots it and unlocks it once over its initramfs dropbear. The LUKS
// passphrase is 32 random bytes that live only in this call and are zeroed before it returns, but
// for the copy holdKey keeps of an unlocked box's until it joins. On
// any failure after the order, the server is cancelled (crypto-erased: its key is gone) and the
// error names it; the orphan sweep is the backstop if that cancellation fails too. Handed over
// (ErrHandover), it keeps the server. Resuming (req.Resume), it waits for the order already placed
// or takes the server it delivered, and installs it from a fresh Rescue.
func (p *RobotProvider) Create(ctx context.Context, req CreateReq) (InstanceRef, error) {
	img, err := p.image(ctx)
	if err != nil {
		return InstanceRef{}, err
	}
	if !validHostName(req.HostName) {
		return InstanceRef{}, fmt.Errorf("host name %q is not a DNS label", req.HostName)
	}
	ctx, cancelCreate := context.WithTimeout(ctx, p.CreateDeadline())
	defer cancelCreate()
	// The order and Rescue authorize one temporary key, made only once there is a listing to buy.
	var signer ssh.Signer
	var keyFP string
	removeKey := func() {}
	defer func() { removeKey() }()
	key := func() (string, error) {
		if keyFP != "" {
			return keyFP, nil
		}
		s, fp, rm, err := p.tempKey(ctx, req.HostName+"-rescue")
		if err != nil {
			return "", err
		}
		signer, keyFP, removeKey = s, fp, rm
		return fp, nil
	}

	d, err := p.obtain(ctx, req, key)
	if err != nil {
		if shouldHandOver(ctx, err) && !errors.Is(err, ErrHandover) {
			err = fmt.Errorf("%w: %w", ErrHandover, err)
		}
		return InstanceRef{}, err
	}
	number := d.number
	ref := InstanceRef{ProviderInstanceID: strconv.Itoa(number), IP: d.ip}
	if req.OnOrdered != nil {
		if err = req.OnOrdered(ctx, ref); err != nil {
			err = fmt.Errorf("recording the server: %w", err)
		}
	}
	if err == nil {
		_, err = key() // a resumed Create has placed no order, so has no key yet
	}
	if err == nil {
		var sshHostKey, sshFP string
		sshHostKey, sshFP, err = p.provision(ctx, req, img, d, signer, keyFP)
		ref.SSHHostKey = sshHostKey
		ref.SSHFingerprint = sshFP
	}
	if err != nil {
		if errors.Is(err, ErrHandover) || handedOver(ctx) {
			return InstanceRef{}, fmt.Errorf("devbox server %d (kept): %w: %w", number, ErrHandover, err)
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if cerr := p.Robot.CancelNow(cctx, number); cerr != nil && !robotNotFound(cerr) {
			return InstanceRef{}, fmt.Errorf("devbox server %d: %w (cancelling it failed too: %v)", number, err, cerr)
		}
		return InstanceRef{}, fmt.Errorf("devbox server %d (cancelled): %w", number, err)
	}
	return ref, nil
}

// obtain is the server Create installs: a new order's, once delivered, or when resuming the one
// already ordered or delivered.
func (p *RobotProvider) obtain(ctx context.Context, req CreateReq, key func() (string, error)) (delivered, error) {
	if id := req.Resume.ProviderInstanceID; id != "" {
		n, err := serverNumber(id)
		if err != nil {
			return delivered{}, err
		}
		st, err := p.Status(ctx, id)
		if err != nil && ctx.Err() != nil {
			return delivered{}, err
		}
		if err != nil { // go on with the address recorded: installing shows whether it is there
			p.logf("devbox: server %d: reading its status before resuming: %v", n, err)
		}
		if st.State == "deleted" || st.State == "not_found" {
			return delivered{}, fmt.Errorf("devbox server %d was cancelled while its provisioning was interrupted", n)
		}
		return delivered{number: n, ip: cmp.Or(st.IP, req.Resume.IP), interrupted: true}, nil
	}
	orderID := req.Resume.OrderID
	if orderID == "" {
		req.step(ctx, StepOrder, fmt.Sprintf("ordering a %d GiB auction server near $%.4f/h", req.Spec.RAMGiB, req.Spec.HourlyUSD))
		tx, l, err := p.order(ctx, req, key)
		if err != nil {
			return delivered{}, err
		}
		if p.TestOrders {
			return delivered{}, fmt.Errorf("%w (listing %d, $%.4f/h)", ErrTestOrder, l.product.ID, l.hourly)
		}
		orderID = tx.ID
		p.logf("devbox: ordered auction listing %d ($%.4f/h) for %s: %s", l.product.ID, l.hourly, req.HostName, orderID)
		ordered := l.spec()
		ordered.Limits = req.Spec.Limits
		if err := p.orderPlaced(ctx, req, orderID, ordered); err != nil {
			return delivered{}, err
		}
		req.step(ctx, StepRobotReady, fmt.Sprintf("ordered listing %d ($%.4f/h); waiting for Robot to deliver it", l.product.ID, l.hourly))
	} else {
		req.step(ctx, StepRobotReady, "resumed after a server restart; waiting for Robot to deliver order "+orderID)
	}
	d, err := p.waitReady(ctx, orderID)
	if err != nil {
		return delivered{}, fmt.Errorf("devbox order %s: %w", orderID, err)
	}
	d.interrupted = req.Resume.OrderID != ""
	return d, nil
}

// orderPlaced records a placed order through OnOrderPlaced, even while ctx is ending: an order
// nobody recorded can be neither resumed nor cancelled.
func (p *RobotProvider) orderPlaced(ctx context.Context, req CreateReq, orderID string, ordered Spec) (err error) {
	if req.OnOrderPlaced == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for range 3 {
		if err = req.OnOrderPlaced(rctx, orderID, ordered); err == nil {
			return nil
		}
		if sleepCtx(rctx, p.poll()/15) != nil {
			break
		}
	}
	// Not a context error, whatever stopped it: an order was placed, so this is no clean handover.
	return fmt.Errorf("%w: robot took order %s but recording it failed (cancel its server by hand if it is delivered): %v", ErrMaybeOrdered, orderID, err)
}

// OrderServer is the server an order delivered; false while there is none.
func (p *RobotProvider) OrderServer(ctx context.Context, orderID string) (InstanceRef, bool, error) {
	tx, err := p.Robot.MarketTransaction(ctx, orderID)
	if robotNotFound(err) {
		return InstanceRef{}, false, nil
	}
	if err != nil || tx.Status != "ready" || tx.ServerNumber == nil {
		return InstanceRef{}, false, err
	}
	return InstanceRef{ProviderInstanceID: strconv.Itoa(*tx.ServerNumber), IP: tx.ServerIP}, true, nil
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validHostName(s string) bool { return dnsLabel.MatchString(s) }

// image is the image Create installs: the catalog's active one, else the env one.
func (p *RobotProvider) image(ctx context.Context) (RobotImage, error) {
	img := p.Image
	if p.ActiveImage != nil {
		key, sha, ok, err := p.ActiveImage(ctx)
		if err != nil {
			return RobotImage{}, fmt.Errorf("reading the active devbox image: %w", err)
		}
		if ok {
			img.Key, img.SHA256 = key, sha
		}
	}
	if !hexSHA.MatchString(img.SHA256) || img.Key == "" {
		return RobotImage{}, errors.New("no devbox image: none is active in devbox_images and DEVBOXES_IMAGE_KEY/DEVBOXES_IMAGE_SHA256 are not set")
	}
	return img, nil
}

func (p *RobotProvider) provision(ctx context.Context, req CreateReq, img RobotImage, d delivered, signer ssh.Signer, keyFP string) (string, string, error) {
	number, ip := d.number, d.ip
	if err := p.Robot.SetServerName(ctx, number, req.HostName); err != nil {
		return "", "", err
	}
	var overlay []byte
	if p.Overlay != nil {
		files, err := p.Overlay(ctx, req)
		if err != nil {
			return "", "", fmt.Errorf("overlay: %w", err)
		}
		if len(files) > 0 {
			if overlay, err = overlayTar(files); err != nil {
				return "", "", err
			}
			defer clear(overlay)
		}
	}
	imageURL, err := img.Store.PresignGet(img.Key, orDefault(img.URLTTL, time.Hour))
	if err != nil {
		return "", "", err
	}
	unlockSigner, unlockPub, err := newEd25519()
	if err != nil {
		return "", "", err
	}

	// The LUKS passphrase: 64 hex characters of 32 random bytes, zeroed on every path out.
	raw := make([]byte, 32)
	pass := make([]byte, 64)
	line := make([]byte, 65)
	defer func() { clear(raw); clear(pass); clear(line) }()
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	hex.Encode(pass, raw)
	clear(raw)
	copy(line, pass)
	line[64] = '\n'

	req.step(ctx, StepRescue, fmt.Sprintf("server %d delivered; reaching its Rescue system", number))
	rescue, err := p.deliveredRescue(ctx, d, signer, keyFP)
	if err != nil {
		return "", "", err
	}
	x := p.ssh()
	req.step(ctx, StepInstall, "installing image "+img.SHA256[:12])
	if _, err := x.Run(ctx, rescue, "umask 077 && cat > /root/devbox-install && chmod 700 /root/devbox-install", deploydevbox.InstallScript); err != nil {
		return "", "", fmt.Errorf("copying devbox-install: %w", err)
	}
	// devbox-install puts devbox-unlock (beside it) in the initramfs as dropbear's forced command.
	if _, err := x.Run(ctx, rescue, "umask 077 && cat > /root/devbox-unlock && chmod 700 /root/devbox-unlock", deploydevbox.UnlockScript); err != nil {
		return "", "", fmt.Errorf("copying devbox-unlock: %w", err)
	}
	cmd := []string{"/root/devbox-install", "--yes", "--image-url", shq(imageURL), "--image-sha256", img.SHA256,
		"--unlock-key", shq(unlockPub + " intelligence-unlock"), "--hostname", req.HostName,
		"--json", "/root/devbox-install.json"}
	if p.InitramfsIP != "" {
		cmd = append(cmd, "--ip", shq(p.InitramfsIP))
	}
	if req.Runtime == RuntimeContainer || req.Runtime == RuntimeBoth {
		pool := req.Pool
		if pool == "" {
			pool = DefaultContainerPool
		}
		cmd = append(cmd, "--runtime", shq(req.Runtime), "--pool", shq(pool))
	}
	if overlay != nil {
		if _, err := x.Run(ctx, rescue, "rm -rf /root/devbox-overlay && mkdir -m 700 /root/devbox-overlay && tar -x --numeric-owner -p -C /root/devbox-overlay", overlay); err != nil {
			return "", "", fmt.Errorf("copying the overlay: %w", err)
		}
		cmd = append(cmd, "--overlay", "/root/devbox-overlay")
	}
	ictx, cancel := context.WithTimeout(ctx, orDefault(p.InstallTimeout, 15*time.Minute))
	out, err := x.Run(ictx, rescue, strings.Join(cmd, " "), line)
	cancel()
	clear(line)
	if err != nil {
		return "", "", fmt.Errorf("devbox-install: %w", err)
	}
	var res installOutput
	if err := json.Unmarshal(lastLine(out), &res); err != nil || !res.OK {
		return "", "", fmt.Errorf("devbox-install did not report success: %q", truncate(out, 500))
	}
	if res.ImageSHA256 != img.SHA256 {
		return "", "", fmt.Errorf("devbox-install installed image %s, want %s", res.ImageSHA256, img.SHA256)
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(res.DropbearHostKey)); err != nil {
		return "", "", errors.New("devbox-install printed no dropbear host key to pin")
	}
	var sshHostKey, sshFP string
	if strings.TrimSpace(res.SSHHostKey) != "" {
		k, fp, err := hostclient.NormalizeSSHPublicKey(res.SSHHostKey)
		if err != nil {
			return "", "", fmt.Errorf("devbox-install printed invalid ssh host key: %w", err)
		}
		sshHostKey, sshFP = k, fp
		if req.OnInstalled != nil {
			req.OnInstalled(ctx, sshHostKey, sshFP)
		}
	}

	// Out of Rescue (it is armed for one boot only) into the initramfs, then unlock.
	req.step(ctx, StepReboot, "rebooting out of Rescue")
	if _, err := x.Run(ctx, rescue, "reboot", nil); err != nil {
		var ee *ExitError
		if errors.As(err, &ee) {
			return "", "", fmt.Errorf("reboot: %w", err)
		}
	}
	unlock := SSHTarget{Addr: sshAddr(ip), User: "root", Signer: unlockSigner, HostKeys: []string{res.DropbearHostKey}}
	req.step(ctx, StepUnlock, "unlocking the encrypted disk over dropbear")
	if err := p.unlock(ctx, req.HostName, unlock, pass); err != nil {
		return "", "", err
	}
	p.holdKey(strconv.Itoa(number), pass)
	clear(pass)
	req.step(ctx, StepConnect, "unlocked; waiting for the host to join")
	return sshHostKey, sshFP, nil
}

// The unlock command is devbox-unlock (deploy/devbox/install/devbox-unlock), dropbear's forced
// command in the initramfs. It hands stdin to cryptroot-unlock (cryptsetup-initramfs), which in
// non-interactive mode runs:
//
//	wait_for_prompt || exit 1
//	echo "Please unlock disk $CRYPTTAB_NAME"
//	cat >"$PASSFIFO"
//	wait_for_answer || exit 1
//
// Before the prompt line it has read nothing, so an exit 1 there is a box still booting
// ("Try again later", "Timeout reached while waiting for askpass", or nothing at all when it
// finds askpass before /sbin/cryptsetup has started), except for cryptrootUnlockFatal. After it,
// the passphrase went to cryptsetup and only "Timeout reached while waiting for PID" (no verdict
// yet) is worth another try; a wrong key ends in "bad password" or "maximum number of tries".
//
// When cryptroot's cryptsetup exited before reading a key, askpass waits forever and
// cryptroot-unlock exits 1 silently on every attempt; devbox-unlock then opens the volume itself,
// and a wrong key reads as cryptsetup's own "No key available with this passphrase". On any
// failure devbox-unlock adds a "state:" line about the box to stderr.
const cryptrootPrompt = "Please unlock disk"

var (
	cryptrootUnlockFatal = []string{"Refusing to process unknown device", "bad password", "maximum number of tries",
		"No key available with this passphrase"}
	cryptrootAnswerLate = "Timeout reached while waiting for PID"
)

// unlock sends the passphrase (no newline: cryptroot-unlock takes every byte) to the dropbear
// pinned by the installer, retrying while the box boots, including while cryptsetup is not yet
// asking for it. It logs the first answer and every changed one (never the passphrase: neither
// stdout nor stderr holds it), and when the boot timeout ends it, the error carries the last
// answer the box gave, not the deadline that cut the final attempt short.
func (p *RobotProvider) unlock(ctx context.Context, name string, t SSHTarget, pass []byte) error {
	ctx, cancel := context.WithTimeout(ctx, orDefault(p.BootTimeout, 8*time.Minute))
	defer cancel()
	var last error
	var lastLogged string
	for attempt := 1; ; attempt++ {
		out, err := p.ssh().Run(ctx, t, "devbox-unlock", pass)
		if err == nil {
			p.logf("devbox: %s: unlocked over dropbear after %d attempts: %q", name, attempt, truncate(bytes.TrimSpace(out), 512))
			return nil
		}
		if ctx.Err() != nil {
			return unlockGaveUp(ctx.Err(), attempt, last)
		}
		var ee *ExitError
		if errors.As(err, &ee) {
			// stdout never holds the passphrase: it goes to askpass's FIFO or cryptsetup's stdin.
			err = fmt.Errorf("%w (stdout: %q)", err, truncate(bytes.TrimSpace(out), 512))
			prompted := bytes.Contains(out, []byte(cryptrootPrompt))
			if slices.ContainsFunc(cryptrootUnlockFatal, func(s string) bool { return strings.Contains(ee.Stderr, s) }) ||
				prompted && !strings.Contains(ee.Stderr, cryptrootAnswerLate) {
				p.logf("devbox: %s: unlock attempt %d refused: %v", name, attempt, err)
				return fmt.Errorf("devbox-unlock refused the key (attempt %d): %w", attempt, err)
			}
		}
		if msg := err.Error(); msg != lastLogged {
			p.logf("devbox: %s: unlock attempt %d over dropbear failed, retrying: %v", name, attempt, err)
			lastLogged = msg
		}
		last = err
		if err := sleepCtx(ctx, p.poll()); err != nil {
			return unlockGaveUp(err, attempt, last)
		}
	}
}

func unlockGaveUp(err error, attempts int, last error) error {
	if last == nil {
		return fmt.Errorf("unlocking over dropbear: %w after %d attempts (no answer from the box before that)", err, attempts)
	}
	return fmt.Errorf("unlocking over dropbear: %w after %d attempts (last answer: %v)", err, attempts, last)
}

func lastLine(b []byte) []byte {
	b = bytes.TrimSpace(b)
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		return b[i+1:]
	}
	return b
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

func serverNumber(providerID string) (int, error) {
	n, err := strconv.Atoi(providerID)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a Robot server number", providerID)
	}
	return n, nil
}

// Status reports a server: provisioning (in process), running, deleted (cancelled) or not_found.
func (p *RobotProvider) Status(ctx context.Context, providerID string) (ProviderStatus, error) {
	n, err := serverNumber(providerID)
	if err != nil {
		return ProviderStatus{}, err
	}
	s, err := p.Robot.Server(ctx, n)
	switch {
	case robotNotFound(err):
		return ProviderStatus{State: "not_found"}, nil
	case err != nil:
		return ProviderStatus{}, err
	case s.Cancelled:
		return ProviderStatus{State: "deleted", IP: s.ServerIP}, nil
	case s.Status == "ready":
		return ProviderStatus{State: "running", IP: s.ServerIP}, nil
	default:
		return ProviderStatus{State: "provisioning", IP: s.ServerIP}, nil
	}
}

// ListActive lists the account's servers that are not cancelled.
func (p *RobotProvider) ListActive(ctx context.Context) ([]ProviderInstance, error) {
	servers, err := p.Robot.Servers(ctx)
	if err != nil {
		return nil, err
	}
	out := []ProviderInstance{}
	for _, s := range servers {
		if s.Cancelled {
			continue
		}
		out = append(out, ProviderInstance{
			ProviderInstanceID: strconv.Itoa(s.ServerNumber),
			HostName:           s.ServerName,
			IP:                 s.ServerIP,
			Managed:            !p.SharedAccount || IsHostName(p.HostNamePrefix, s.ServerName),
		})
	}
	return out, nil
}

// Delete cancels the server now (reserve_location=false) and stops any wipe still running on it.
// A server that is already cancelled or unknown is deleted.
func (p *RobotProvider) Delete(ctx context.Context, providerID string) error {
	n, err := serverNumber(providerID)
	if err != nil {
		return err
	}
	p.ForgetKey(providerID)
	p.mu.Lock()
	if j := p.wipes[providerID]; j != nil {
		j.cancel()
	}
	p.mu.Unlock()
	err = p.Robot.CancelNow(ctx, n)
	switch {
	case err == nil, robotNotFound(err):
		return nil
	case isRobotCode(err, 409):
		cancelled, gerr := p.Robot.Cancelled(ctx, n)
		if gerr == nil && cancelled || robotNotFound(gerr) {
			return nil
		}
		return err
	default:
		return err
	}
}

// Wipe destroys the box's data and proves it before cancellation: the optional live header wipe,
// then Rescue (hardware reset) and the repository's devbox-wipe over every disk, which must
// verify every disk. A wipe takes minutes, longer than one reconcile tick: it runs on its own
// context, a call returns ErrWipeInProgress if ctx ends first, and the next call collects it.
// A server that is gone or cancelled is crypto_erase_only: its key was only ever in memory.
func (p *RobotProvider) Wipe(ctx context.Context, providerID string) (WipeResult, error) {
	n, err := serverNumber(providerID)
	if err != nil {
		return WipeResult{}, err
	}
	p.mu.Lock()
	if p.wipes == nil {
		p.wipes = map[string]*wipeJob{}
	}
	j := p.wipes[providerID]
	if j == nil {
		jctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.WipeBudget())
		j = &wipeJob{done: make(chan struct{}), cancel: cancel}
		p.wipes[providerID] = j
		go func() {
			defer cancel()
			j.res, j.err = p.wipe(jctx, providerID, n)
			close(j.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-j.done:
		p.mu.Lock()
		if p.wipes[providerID] == j {
			delete(p.wipes, providerID)
		}
		p.mu.Unlock()
		return j.res, j.err
	case <-ctx.Done():
		return WipeResult{}, fmt.Errorf("server %d: %w", n, ErrWipeInProgress)
	}
}

type wipeOutput struct {
	OK         bool   `json:"ok"`
	Action     string `json:"action"`
	WipeMethod string `json:"wipe_method"`
	Disks      []struct {
		Device   string   `json:"device"`
		Method   string   `json:"method"`
		Verified bool     `json:"verified"`
		Errors   []string `json:"errors"`
	} `json:"disks"`
}

func (p *RobotProvider) wipe(ctx context.Context, providerID string, n int) (WipeResult, error) {
	s, err := p.Robot.Server(ctx, n)
	if robotNotFound(err) || err == nil && s.Cancelled {
		return WipeResult{Method: WipeCryptoEraseOnly, VerifiedAt: p.now()}, nil
	}
	if err != nil {
		return WipeResult{}, err
	}
	if p.LiveHeaderWipe != nil {
		if err := p.LiveHeaderWipe(ctx, providerID); err != nil {
			p.logf("devbox: live LUKS header wipe on server %d: %v (the Rescue wipe follows)", n, err)
		}
	}
	name := s.ServerName
	if !validHostName(name) {
		name = hostNamePrefixOrDefault(p.HostNamePrefix) + "-" + providerID
	}
	signer, keyFP, removeKey, err := p.tempKey(ctx, name+"-wipe")
	if err != nil {
		return WipeResult{}, err
	}
	defer removeKey()
	rescue, err := p.rescue(ctx, n, s.ServerIP, signer, keyFP)
	if err != nil {
		return WipeResult{}, err
	}
	p.diagnose(ctx, providerID, rescue)
	x := p.ssh()
	if _, err := x.Run(ctx, rescue, "umask 077 && cat > /root/devbox-wipe && chmod 700 /root/devbox-wipe", deploydevbox.WipeScript); err != nil {
		return WipeResult{}, fmt.Errorf("copying devbox-wipe: %w", err)
	}
	out, runErr := x.Run(ctx, rescue,
		`/root/devbox-wipe --json /root/devbox-wipe.json wipe $(lsblk -dnpo NAME,TYPE | awk '$2=="disk"{print $1}')`, nil)
	var res wipeOutput
	if err := json.Unmarshal(lastLine(out), &res); err != nil {
		if runErr != nil {
			return WipeResult{}, fmt.Errorf("server %d: devbox-wipe: %w", n, runErr)
		}
		return WipeResult{}, fmt.Errorf("server %d: devbox-wipe printed no result: %q", n, truncate(out, 300))
	}
	var bad []string
	for _, d := range res.Disks {
		if !d.Verified {
			bad = append(bad, fmt.Sprintf("%s (%s)", d.Device, strings.Join(d.Errors, "; ")))
		}
	}
	switch {
	case len(bad) > 0:
		return WipeResult{}, fmt.Errorf("server %d: wipe did not verify %s", n, strings.Join(bad, ", "))
	case runErr != nil || !res.OK:
		return WipeResult{}, fmt.Errorf("server %d: devbox-wipe failed: %v", n, runErr)
	case len(res.Disks) == 0:
		return WipeResult{}, fmt.Errorf("server %d: devbox-wipe found no disks", n)
	case res.WipeMethod != WipeNVMeCrypto && res.WipeMethod != WipeNVMeUser && res.WipeMethod != WipeBlkdiscard:
		return WipeResult{}, fmt.Errorf("server %d: devbox-wipe reported method %q", n, res.WipeMethod)
	}
	p.logf("devbox: server %d wiped (%s, %d disks verified)", n, res.WipeMethod, len(res.Disks))
	return WipeResult{Method: res.WipeMethod, VerifiedAt: p.now()}, nil
}

// RobotProviderFromEnv builds the provider from the devboxes account's settings, with the
// enrollment overlay (Enrollment) that makes each box join the tailnet and Intelligence as a
// host. The Robot, object storage and Tailscale credentials are never committed: they reach the
// process environment from a secret store (Coolify, or `intelligence secret env` on a workflow run).
// The caller sets LiveHeaderWipe (Reconciler.HostHeaderWipe), which needs the database.
//
//	DEVBOXES_ROBOT_USER, DEVBOXES_ROBOT_PASSWORD     Robot webservice login (required)
//	DEVBOXES_ROBOT_URL                               default DefaultRobotURL
//	DEVBOXES_S3_ENDPOINT, DEVBOXES_S3_BUCKET         object storage holding the image (required)
//	DEVBOXES_S3_REGION                               default the endpoint's first label
//	DEVBOXES_S3_ACCESS_KEY_ID, DEVBOXES_S3_SECRET_ACCESS_KEY   (required)
//	DEVBOXES_IMAGE_KEY, DEVBOXES_IMAGE_SHA256        the image object and its sha256, used while no image
//	                                                 is active in devbox_images (both or neither)
//	DEVBOXES_SERVER_URL                              the server's HTTPS origin on the tailnet, which
//	                                                 a box's host client and probe use; default PUBLIC_URL
//	                                                 (one of the two is required)
//	DEVBOXES_TAILSCALE_AUTH_KEY                      a reusable, ephemeral, pre-approved, tagged
//	                                                 Tailscale auth key each box joins the tailnet with (required)
//	DEVBOXES_AGENT_PROXY_URL                         the HTTP CONNECT proxy (http://<host>:<port>, on the
//	                                                 tailnet, on a US network) each box's agents reach
//	                                                 their providers through; default none (direct)
//	DEVBOXES_AGENT_NO_PROXY                          extra hosts (comma-separated) the agents reach
//	                                                 directly, beyond hostclient.AgentProxyEnv's and
//	                                                 PDW's (DEVBOXES_PDW_URL, else PDW_URL), always direct
//	DEVBOXES_EUR_USD                                 USD per EUR; default 1.20
//	DEVBOXES_MAX_HOURLY_USD                          price ceiling; default $2.50 / 8 h
//	DEVBOXES_MAX_HOURLY_USD_LIMIT                    the highest ceiling a person may ask a quote
//	                                                 for on the Hosts page; default $1.00
//	DEVBOXES_MIN_RAM_GIB                             default 32
//	DEVBOXES_LOCATIONS                               default fsn1,nbg1,hel1
//	DEVBOXES_ROBOT_TEST_ORDERS=1                     validate orders only
//	DEVBOXES_NAME_PREFIX                             box names <prefix>-YYYYMMDD-<6 hex>; default devbox
//	DEVBOXES_SHARED_ACCOUNT=1                        only servers named that way are ours
//	DEVBOXES_RESCUE_ACCEPT_ANY_HOST_KEY=1            trust an unpinned Rescue (off by default)
func RobotProviderFromEnv(getenv func(string) string, x Executor) (*RobotProvider, error) {
	var missing []string
	need := func(k string) string {
		v := strings.TrimSpace(getenv(k))
		if v == "" {
			missing = append(missing, k)
		}
		return v
	}
	p := &RobotProvider{
		Robot: &RobotClient{BaseURL: getenv("DEVBOXES_ROBOT_URL"), User: need("DEVBOXES_ROBOT_USER"),
			Password: need("DEVBOXES_ROBOT_PASSWORD")},
		Image: RobotImage{
			Store: ObjectStore{Endpoint: need("DEVBOXES_S3_ENDPOINT"), Bucket: need("DEVBOXES_S3_BUCKET"),
				Region: getenv("DEVBOXES_S3_REGION"), AccessKeyID: need("DEVBOXES_S3_ACCESS_KEY_ID"),
				SecretAccessKey: need("DEVBOXES_S3_SECRET_ACCESS_KEY")},
			Key: strings.TrimSpace(getenv("DEVBOXES_IMAGE_KEY")), SHA256: strings.TrimSpace(getenv("DEVBOXES_IMAGE_SHA256")),
		},
		SSH:             x,
		TestOrders:      getenv("DEVBOXES_ROBOT_TEST_ORDERS") == "1",
		SharedAccount:   getenv("DEVBOXES_SHARED_ACCOUNT") == "1",
		AllowRescueTOFU: getenv("DEVBOXES_RESCUE_ACCEPT_ANY_HOST_KEY") == "1",
	}
	serverURL := strings.TrimSpace(getenv("DEVBOXES_SERVER_URL"))
	if serverURL == "" {
		serverURL = strings.TrimSpace(getenv("PUBLIC_URL"))
	}
	if serverURL == "" {
		missing = append(missing, "DEVBOXES_SERVER_URL")
	}
	tsKey := need("DEVBOXES_TAILSCALE_AUTH_KEY")
	if len(missing) > 0 {
		return nil, fmt.Errorf("devboxes robot provider: set %s", strings.Join(missing, ", "))
	}
	enroll, err := NewEnrollment(serverURL, tsKey)
	if err != nil {
		return nil, err
	}
	if enroll.AgentProxy, err = hostclient.ParseAgentProxy(getenv("DEVBOXES_AGENT_PROXY_URL")); err != nil {
		return nil, fmt.Errorf("DEVBOXES_AGENT_PROXY_URL: %w", err)
	}
	if enroll.AgentNoProxy, err = hostclient.ParseNoProxy(getenv("DEVBOXES_AGENT_NO_PROXY")); err != nil {
		return nil, fmt.Errorf("DEVBOXES_AGENT_NO_PROXY: %w", err)
	}
	if enroll.AgentProxy == "" && len(enroll.AgentNoProxy) > 0 {
		return nil, errors.New("DEVBOXES_AGENT_NO_PROXY is set without DEVBOXES_AGENT_PROXY_URL")
	}
	// PDW is not a provider, so the agent proxy refuses it (CONNECT 403): agents reach the
	// warehouse the server knows (DEVBOXES_PDW_URL, else PDW_URL) directly
	if pdw := pdwHost(getenv); enroll.AgentProxy != "" && pdw != "" && !slices.Contains(enroll.AgentNoProxy, pdw) {
		enroll.AgentNoProxy = append(enroll.AgentNoProxy, pdw)
	}
	if raw := strings.TrimSpace(getenv("DEVBOXES_SSH_AUTHORIZED_KEYS")); raw != "" {
		keys, err := ParseAuthorizedKeys(raw)
		if err != nil {
			return nil, fmt.Errorf("DEVBOXES_SSH_AUTHORIZED_KEYS: %w", err)
		}
		enroll.SSHAuthorizedKeys = keys
	}
	enroll.GitUserName = strings.TrimSpace(getenv("DEVBOXES_GIT_USER_NAME"))
	enroll.GitUserEmail = strings.TrimSpace(getenv("DEVBOXES_GIT_USER_EMAIL"))
	enroll.RunnerGatewayURL = strings.TrimSpace(getenv("DEVBOXES_RUNNER_GATEWAY_URL"))
	enroll.RunnerGatewayProxy = strings.TrimSpace(getenv("DEVBOXES_RUNNER_GATEWAY_PROXY"))
	enroll.RunnerGatewayAddrs = strings.TrimSpace(getenv("DEVBOXES_RUNNER_GATEWAY_ADDRS"))
	enroll.RunnerNFT = strings.TrimSpace(getenv("DEVBOXES_RUNNER_NFT"))
	enroll.RunnerToolsDir = strings.TrimSpace(getenv("DEVBOXES_RUNNER_TOOLS_DIR"))
	if rawCA := strings.TrimSpace(getenv("DEVBOXES_GATEWAY_CA")); rawCA != "" {
		ca := []byte(rawCA + "\n")
		if _, err := clientgw.CheckCA(ca); err != nil {
			return nil, fmt.Errorf("DEVBOXES_GATEWAY_CA: %w", err)
		}
		enroll.GatewayCA = ca
	}
	p.gatewayProviders = enroll.GatewayProviders()
	p.Overlay = func(_ context.Context, req CreateReq) ([]OverlayFile, error) { return enroll.Files(req) }
	if p.Robot.BaseURL == "" {
		p.Robot.BaseURL = DefaultRobotURL
	}
	p.HostNamePrefix = DefaultHostNamePrefix
	if v := strings.TrimSpace(getenv("DEVBOXES_NAME_PREFIX")); v != "" {
		if err := ValidateHostNamePrefix(v); err != nil {
			return nil, fmt.Errorf("DEVBOXES_NAME_PREFIX: %w", err)
		}
		p.HostNamePrefix = v
	}
	// The env image is optional (the image catalog's active one wins); set both or neither.
	switch {
	case p.Image.Key == "" && p.Image.SHA256 == "":
	case p.Image.Key == "":
		return nil, errors.New("devboxes robot provider: set DEVBOXES_IMAGE_KEY (with DEVBOXES_IMAGE_SHA256), or neither")
	case p.Image.SHA256 == "":
		return nil, errors.New("devboxes robot provider: set DEVBOXES_IMAGE_SHA256 (with DEVBOXES_IMAGE_KEY), or neither")
	case !hexSHA.MatchString(p.Image.SHA256):
		return nil, errors.New("DEVBOXES_IMAGE_SHA256 must be 64 lowercase hex characters")
	}
	if _, err := (ObjectStore{Endpoint: p.Image.Store.Endpoint, Bucket: p.Image.Store.Bucket, AccessKeyID: "x",
		SecretAccessKey: "x"}).PresignGet("x", time.Minute); err != nil {
		return nil, fmt.Errorf("DEVBOXES_S3_ENDPOINT/DEVBOXES_S3_BUCKET: %w", err)
	}
	num := func(k string, def float64) (float64, error) {
		v := strings.TrimSpace(getenv(k))
		if v == "" {
			return def, nil
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || math.IsInf(f, 0) {
			return 0, fmt.Errorf("%s must be a positive number", k)
		}
		return f, nil
	}
	if p.EURUSD, err = num("DEVBOXES_EUR_USD", 1.20); err != nil {
		return nil, err
	}
	if p.MaxHourlyUSD, err = num("DEVBOXES_MAX_HOURLY_USD", DefaultBoxSpendCapUSD/DefaultHardLifetime.Hours()); err != nil {
		return nil, err
	}
	if p.MaxHourlyLimitUSD, err = num("DEVBOXES_MAX_HOURLY_USD_LIMIT", DefaultMaxHourlyLimitUSD); err != nil {
		return nil, err
	}
	if p.MaxHourlyLimitUSD < p.MaxHourlyUSD {
		return nil, errors.New("DEVBOXES_MAX_HOURLY_USD_LIMIT must be at least DEVBOXES_MAX_HOURLY_USD")
	}
	ram, err := num("DEVBOXES_MIN_RAM_GIB", 32)
	if err != nil {
		return nil, err
	}
	p.MinRAMGiB = int(ram)
	p.Locations = []string{"fsn1", "nbg1", "hel1"}
	if v := getenv("DEVBOXES_LOCATIONS"); strings.TrimSpace(v) != "" {
		p.Locations = nil
		for _, l := range strings.Split(v, ",") {
			if l = strings.ToLower(strings.TrimSpace(l)); l != "" {
				p.Locations = append(p.Locations, l)
			}
		}
	}
	return p, nil
}

// DefaultRobotWipeTimeout bounds one Robot wipe: the hardware reset, the Rescue boot (minutes),
// then devbox-wipe over every disk.
const DefaultRobotWipeTimeout = 20 * time.Minute

// WipeBudget is the reconciler's budget for this provider's Wipe (WipeBudgeter): its own wipe
// job's timeout, so the reconciler falls back to crypto_erase_only only after the whole Rescue
// wipe could have run, and starts hard-cap teardowns that long before the cap.
func (p *RobotProvider) WipeBudget() time.Duration {
	return orDefault(p.WipeTimeout, DefaultRobotWipeTimeout)
}

// pdwHost is the host name of the PDW the server knows (DEVBOXES_PDW_URL, else PDW_URL), or "".
func pdwHost(getenv func(string) string) string {
	if u, err := url.Parse(pdwtokens.URL(getenv)); err == nil && u.Scheme == "https" {
		return u.Hostname()
	}
	return ""
}
