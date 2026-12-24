package devbox

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// FakeEvent records one provider operation for test assertions (e.g. wipe-before-delete order).
type FakeEvent struct {
	Op         string // "quote", "create", "status", "wipe", "delete", "list"
	ProviderID string
}

// FakeProvider is an in-memory Provider implementation for unit tests. It orders no real servers.
type FakeProvider struct {
	mu           sync.Mutex
	name         string
	nextID       int
	instances    map[string]ProviderInstance
	events       []FakeEvent
	wipeCounts   map[string]int
	deleteCounts map[string]int
	createReqs   []CreateReq
	quoteReqs    []QuoteRequest

	DefaultSpec Spec
	Now         func() time.Time
	// Bounds are the quote bounds (QuoteBounds); zero fields take the Robot provider's defaults.
	Bounds QuoteBounds
	// NoMatch makes Quote find nothing: a *NoListingError carrying Closest. MaxRAMGiB > 0 does
	// the same for a request asking for more RAM than it.
	NoMatch   bool
	MaxRAMGiB int
	Closest   []Spec

	// Optional fault-injection hooks.
	QuoteErr   error
	CreateErr  error
	StatusErr  error
	CheckErr   error // CheckListing's answer
	ListErr    error
	createHook func(ctx context.Context, req CreateReq) error
	wipeHook   func(providerID string) (WipeResult, error)
	deleteHook func(providerID string) error
}

// NewFakeProvider creates a FakeProvider with realistic default auction specs.
func NewFakeProvider(name string) *FakeProvider {
	if name == "" {
		name = "fake"
	}
	return &FakeProvider{
		name:         name,
		instances:    map[string]ProviderInstance{},
		wipeCounts:   map[string]int{},
		deleteCounts: map[string]int{},
		DefaultSpec: Spec{
			Provider:   name,
			ProductID:  "auction-i7-64g",
			Location:   "fsn1",
			CPUs:       6,
			RAMGiB:     64,
			DiskGB:     1024,
			HourlyUSD:  0.18,
			MonthlyUSD: 111.0,
			BootEstMin: 10,
		},
	}
}

func (f *FakeProvider) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now().UTC()
}

func (f *FakeProvider) Name() string { return f.name }

// SetCreateHook installs or clears a hook Create calls first, outside the provider's lock, with
// Create's own context (e.g. to hold Create open or fail it); its error fails Create.
func (f *FakeProvider) SetCreateHook(fn func(ctx context.Context, req CreateReq) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createHook = fn
}

// SetWipeHook installs or clears a custom Wipe hook (e.g. to inject transient failures).
func (f *FakeProvider) SetWipeHook(fn func(providerID string) (WipeResult, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wipeHook = fn
}

// SetDeleteHook installs or clears a custom Delete hook (e.g. to simulate crash mid-teardown).
func (f *FakeProvider) SetDeleteHook(fn func(providerID string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteHook = fn
}

// InjectOrphan adds a server directly to the fake provider's active map.
func (f *FakeProvider) InjectOrphan(inst ProviderInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instances[inst.ProviderInstanceID] = inst
}

// Events returns a copy of all recorded provider operations in order.
func (f *FakeProvider) Events() []FakeEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeEvent(nil), f.events...)
}

// WipeCount returns how many times Wipe succeeded or was attempted for providerID.
func (f *FakeProvider) WipeCount(providerID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wipeCounts[providerID]
}

// DeleteCount returns how many times Delete was called for providerID.
func (f *FakeProvider) DeleteCount(providerID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleteCounts[providerID]
}

// QuoteBounds are Bounds, with the Robot provider's defaults for its zero fields.
func (f *FakeProvider) QuoteBounds() QuoteBounds {
	b := f.Bounds
	b.MinRAMGiB = orDefault(b.MinRAMGiB, 32)
	b.MaxHourlyUSD = orDefault(b.MaxHourlyUSD, DefaultBoxSpendCapUSD/DefaultHardLifetime.Hours())
	b.MaxHourlyLimitUSD = max(orDefault(b.MaxHourlyLimitUSD, DefaultMaxHourlyLimitUSD), b.MaxHourlyUSD)
	if len(b.Locations) == 0 {
		b.Locations = []string{"fsn1", "nbg1", "hel1"}
	}
	return b
}

// Quote returns DefaultSpec grown to the request's RAM and threads (its price is never checked
// against the ceiling), or a no-match when NoMatch is set. It records each request (QuoteReqs).
func (f *FakeProvider) Quote(_ context.Context, q QuoteRequest) (Spec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, FakeEvent{Op: "quote"})
	f.quoteReqs = append(f.quoteReqs, q)
	if f.QuoteErr != nil {
		return Spec{}, f.QuoteErr
	}
	r := q.Resolve(f.QuoteBounds())
	if f.NoMatch || slices.Contains(q.Skip, f.DefaultSpec.ProductID) || (f.MaxRAMGiB > 0 && r.MinRAMGiB > f.MaxRAMGiB) {
		return Spec{}, &NoListingError{Request: r, Closest: append([]Spec(nil), f.Closest...)}
	}
	spec := f.DefaultSpec
	spec.Provider = f.name
	if spec.RAMGiB < r.MinRAMGiB {
		spec.RAMGiB = r.MinRAMGiB
	}
	if spec.CPUs < r.MinCPUs {
		spec.CPUs = r.MinCPUs
	}
	spec.Limits = &r
	return spec, nil
}

// CheckListing answers CheckErr.
func (f *FakeProvider) CheckListing(context.Context, CreateReq) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.CheckErr
}

// QuoteReqs returns every request Quote received, in order.
func (f *FakeProvider) QuoteReqs() []QuoteRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]QuoteRequest(nil), f.quoteReqs...)
}

// CreateReqs returns every request Create received, in order.
func (f *FakeProvider) CreateReqs() []CreateReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]CreateReq(nil), f.createReqs...)
}

func (f *FakeProvider) Create(ctx context.Context, req CreateReq) (InstanceRef, error) {
	f.mu.Lock()
	hook := f.createHook
	f.mu.Unlock()
	var hookErr error
	if hook != nil {
		hookErr = hook(ctx, req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createReqs = append(f.createReqs, req)
	if err := cmp.Or(hookErr, f.CreateErr); err != nil {
		f.events = append(f.events, FakeEvent{Op: "create"})
		return InstanceRef{}, err
	}
	f.nextID++
	id := cmp.Or(req.Resume.ProviderInstanceID, fmt.Sprintf("%s-%d", f.name, f.nextID))
	// RFC 5737 documentation IP range (public-repo hygiene safe).
	ip := fmt.Sprintf("192.0.2.%d", (f.nextID%250)+1)
	f.instances[id] = ProviderInstance{
		ProviderInstanceID: id,
		HostName:           req.HostName,
		IP:                 ip,
		CreatedAt:          f.now(),
		Managed:            true,
	}
	f.events = append(f.events, FakeEvent{Op: "create", ProviderID: id})
	return InstanceRef{ProviderInstanceID: id, IP: ip}, nil
}

func (f *FakeProvider) Status(_ context.Context, providerID string) (ProviderStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, FakeEvent{Op: "status", ProviderID: providerID})
	if f.StatusErr != nil {
		return ProviderStatus{}, f.StatusErr
	}
	inst, ok := f.instances[providerID]
	if !ok {
		return ProviderStatus{State: "not_found"}, nil
	}
	return ProviderStatus{State: "running", IP: inst.IP}, nil
}

func (f *FakeProvider) Wipe(_ context.Context, providerID string) (WipeResult, error) {
	f.mu.Lock()
	hook := f.wipeHook
	now := f.now()
	f.events = append(f.events, FakeEvent{Op: "wipe", ProviderID: providerID})
	f.mu.Unlock()

	if hook != nil {
		res, err := hook(providerID)
		if err != nil {
			return WipeResult{}, err
		}
		f.mu.Lock()
		f.wipeCounts[providerID]++
		f.mu.Unlock()
		return res, nil
	}

	f.mu.Lock()
	f.wipeCounts[providerID]++
	f.mu.Unlock()
	return WipeResult{
		Method:     WipeNVMeCrypto,
		VerifiedAt: now,
	}, nil
}

func (f *FakeProvider) Delete(_ context.Context, providerID string) error {
	f.mu.Lock()
	hook := f.deleteHook
	f.events = append(f.events, FakeEvent{Op: "delete", ProviderID: providerID})
	f.deleteCounts[providerID]++
	f.mu.Unlock()

	if hook != nil {
		if err := hook(providerID); err != nil {
			return err
		}
	}

	f.mu.Lock()
	delete(f.instances, providerID)
	f.mu.Unlock()
	return nil
}

func (f *FakeProvider) ListActive(_ context.Context) ([]ProviderInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, FakeEvent{Op: "list"})
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	out := make([]ProviderInstance, 0, len(f.instances))
	for _, inst := range f.instances {
		out = append(out, inst)
	}
	return out, nil
}
