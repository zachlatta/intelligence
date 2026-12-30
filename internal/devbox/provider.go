// Package devbox manages the lifecycle, budget rails, wipe verification, and orphan sweeps
// for on-demand ephemeral burst devboxes.
package devbox

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Devbox runtime modes stored in devbox_proposals.runtime, devbox_instances.runtime and hosts.runtime.
const (
	RuntimePaseo     = "paseo"
	RuntimeContainer = "container"
	RuntimeBoth      = "both"
)

// DefaultContainerPool is the default V2 container scheduler pool when none is specified.
const DefaultContainerPool = "default"

// ErrInvalidRuntime is returned when a devbox runtime or pool name is invalid.
var ErrInvalidRuntime = errors.New("invalid devbox runtime or pool")

var poolNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*$`)

func normalizeRuntimeAndPool(runtime, pool string) (string, string, error) {
	rt := strings.TrimSpace(runtime)
	if rt == "" {
		rt = RuntimePaseo
	}
	switch rt {
	case RuntimePaseo, RuntimeContainer, RuntimeBoth:
	default:
		return "", "", fmt.Errorf("%w: runtime %q (want paseo, container or both)", ErrInvalidRuntime, rt)
	}
	p := strings.TrimSpace(pool)
	if rt == RuntimePaseo {
		if p != "" && !poolNameRE.MatchString(p) {
			return "", "", fmt.Errorf("%w: pool %q", ErrInvalidRuntime, p)
		}
		return rt, "", nil
	}
	if p == "" {
		p = DefaultContainerPool
	}
	if !poolNameRE.MatchString(p) {
		return "", "", fmt.Errorf("%w: pool %q (want lowercase letters, digits and . _ - /)", ErrInvalidRuntime, p)
	}
	return rt, p, nil
}

// Wipe method values persisted in devbox_instances.wipe_method before server deletion.
const (
	WipeNVMeCrypto      = "nvme_crypto"
	WipeNVMeUser        = "nvme_user"
	WipeBlkdiscard      = "blkdiscard"
	WipeCryptoEraseOnly = "crypto_erase_only"
)

// Spec describes a quoted or provisioned devbox configuration and its pricing.
type Spec struct {
	Provider   string  `json:"provider"`
	ProductID  string  `json:"productId"`
	Location   string  `json:"location"`
	CPUs       int     `json:"cpus"`
	RAMGiB     int     `json:"ramGiB"`
	DiskGB     int     `json:"diskGB"`
	HourlyUSD  float64 `json:"hourlyUsd"`
	MonthlyUSD float64 `json:"monthlyUsd"`
	BootEstMin int     `json:"bootEstMin"`
	// Limits is what the quote had to meet (the request with the provider's defaults filled in), so a
	// proposal shows and an approval's race guard checks the specs and ceiling actually asked for.
	// Nil: the provider's defaults (a spec quoted before requests carried limits).
	Limits *QuoteRequest `json:"limits,omitempty"`
}

// QuoteRequest is what a quote must meet. A zero field takes the provider's default: its RAM
// floor, its price ceiling (DEVBOXES_MAX_HOURLY_USD) and its locations (DEVBOXES_LOCATIONS).
type QuoteRequest struct {
	MinRAMGiB    int      `json:"minRamGiB"`
	MinCPUs      int      `json:"minCpus"`      // hardware threads
	MaxHourlyUSD float64  `json:"maxHourlyUsd"` // the price ceiling, USD per hour
	Locations    []string `json:"locations"`
	PreferFast   bool     `json:"preferFast"` // the fastest CPU under the ceiling, not the cheapest listing
	// Skip are listings never to quote: the provider refused to sell them lately.
	Skip []string `json:"-"`
}

// QuoteBounds are a provider's quote defaults and the bounds a person may change them within.
type QuoteBounds struct {
	MinRAMGiB         int      // the RAM floor under every quote
	MaxHourlyUSD      float64  // the default price ceiling
	MaxHourlyLimitUSD float64  // the highest ceiling a person may ask for
	Locations         []string // the locations a quote may use, in order
}

// Provisioning steps a Provider reports through CreateReq.OnStep, in order (devbox_instances.step).
const (
	StepOrder      = "order"       // ordering a listing
	StepRobotReady = "robot_ready" // ordered: waiting for the provider to deliver the server
	StepRescue     = "rescue"      // delivered: reaching its Rescue system
	StepInstall    = "install"     // installing the devbox image
	StepReboot     = "reboot"      // rebooting out of Rescue
	StepUnlock     = "unlock"      // unlocking the encrypted disk over dropbear
	StepConnect    = "connect"     // booted: waiting for the host to join Intelligence
	StepRepos      = "repos"       // cloning and registering requested repositories
	StepVerify     = "verify"      // running automatic end-to-end readiness gate checks
)

// Steps lists the provisioning steps in the order a Provider reports them; the reconciler refuses
// any other step name, so devbox_instances.step stays within its CHECK constraint.
var Steps = []string{StepOrder, StepRobotReady, StepRescue, StepInstall, StepReboot, StepUnlock, StepConnect, StepRepos, StepVerify}

// CreateReq carries the parameters needed to order a new server from a Provider.
type CreateReq struct {
	DevboxID      string
	HostName      string
	Runtime       string // paseo (default), container, or both
	Pool          string // target V2 container pool when Runtime is container or both
	Spec          Spec
	HardExpiresAt time.Time
	// SpendCapUSD is the box's spend cap: a provider that substitutes a listing never picks
	// one whose price up to HardExpiresAt would exceed it. 0: no cap check.
	SpendCapUSD float64
	// Skip are listings never to order (QuoteRequest.Skip).
	Skip []string
	// OneListing stops at the first listing that the provider refuses to sell, instead of trying others.
	OneListing bool
	// RefreshSkip reloads provider cooldowns before choosing each replacement.
	RefreshSkip func(context.Context) ([]string, error)
	// Resume is set when a Create for this box was interrupted (its server process restarted): go on
	// with the order or server it names, and never place another order. The LUKS passphrase died with
	// the process, so a server that was already installed is installed again.
	Resume Resume
	// BeforeOrder checks the order step and lease before each order POST, including replacements.
	BeforeOrder func(context.Context) error
	// OnListingSold records a sale reported by an order attempt before trying another listing.
	OnListingSold func(ctx context.Context, productID, message string) error
	// OnOrderRefused records each refusal before trying another listing. An error stops Create.
	OnOrderRefused func(ctx context.Context, refused *OrderRefusedError) error
	// OnOrderPlaced records the order and the listing actually bought before waiting for delivery,
	// so an interrupted Create can be resumed and a late delivery recognized.
	OnOrderPlaced func(ctx context.Context, orderID string, ordered Spec) error
	// OnOrdered, if set, is called once the provider knows the server's id and address, before
	// it installs anything (minutes, for a Robot box), so the caller can record it and the orphan
	// sweep never mistakes the box for a leak. An error stops Create, which then cancels the server.
	OnOrdered func(ctx context.Context, ref InstanceRef) error
	// OnStep, if set, is called as each provisioning step begins (one of Steps, in order), with a
	// short human-readable detail, so the caller can show the box's progress live. It records
	// best-effort: it never fails Create. A provider may skip steps it does not have.
	OnStep func(ctx context.Context, step, detail string)
	// HostKey is the box's Intelligence host key ("ibk_..."), whose hash Provision stored in
	// host_keys. It exists only in this request: the provider installs it on the box (Enrollment)
	// and never logs or keeps it.
	HostKey string
	// ClientGatewayToken is a host-scoped client gateway token ("igt_...") minted for a V1/both
	// box so Paseo agents and interactive CLIs route through Intelligence's gateway instead of
	// local leased credentials. Installed by Enrollment and never logged or kept.
	ClientGatewayToken string
	// DeviceIDs is the account's synthetic device (Reconciler.DeviceIDs), which the provider
	// installs on the box (Enrollment) before its first boot. Zero: none.
	DeviceIDs DeviceIDs
	// SSHAuthorizedKeys are validated OpenSSH public keys (fleet hosts + configured keys) to write
	// into the devbox user's ~/.ssh/authorized_keys during provisioning.
	SSHAuthorizedKeys []string
	// ClaudeModels are the Claude models the account's permanent hosts offer, for the box's Paseo to
	// offer too (Enrollment).
	ClaudeModels []hostclient.Model
	// OnInstalled, if set, is called as soon as devbox-install prints the box's OpenSSH host key
	// and SHA256 fingerprint, before reboot/unlock, so Intelligence records and distributes it to
	// fleet hosts' known_hosts right away.
	OnInstalled func(ctx context.Context, sshHostKey, sshFingerprint string)
}

// step reports a provisioning step through OnStep, if set.
func (r CreateReq) step(ctx context.Context, step, detail string) {
	if r.OnStep != nil {
		r.OnStep(ctx, step, detail)
	}
}

// InstanceRef identifies a newly created server at its provider.
type InstanceRef struct {
	ProviderInstanceID string
	IP                 string
	SSHHostKey         string
	SSHFingerprint     string
}

// ProviderStatus reports the provider-side status of a server.
type ProviderStatus struct {
	State string // provisioning, running, deleted, not_found
	IP    string
}

// WipeResult records the verified disk-erasure method and completion timestamp
// obtained before cancelling a server at the provider.
type WipeResult struct {
	Method     string
	VerifiedAt time.Time
}

// ProviderInstance is one server returned by Provider.ListActive for orphan sweeps.
type ProviderInstance struct {
	ProviderInstanceID string
	HostName           string
	IP                 string
	CreatedAt          time.Time
	Managed            bool // true if tagged/prefixed as an Intelligence-managed devbox
}

// ListingChecker is a Provider that can say, ordering nothing, whether Create would find the box req
// describes for sale. ErrSoldOut: it would not. Any other error: it could not tell.
type ListingChecker interface {
	CheckListing(ctx context.Context, req CreateReq) error
}

// MarketWatcher is a provider that keeps what Quote reads fresh in the background, until ctx ends.
type MarketWatcher interface {
	WatchMarket(ctx context.Context)
}

// Provider abstracts a cloud or bare-metal provider for on-demand devboxes.
type Provider interface {
	Name() string
	// Quote returns the listing that best meets q: the cheapest, or the fastest CPU when
	// q.PreferFast. When none does, the error is a *NoListingError (errors.Is ErrNoListing).
	Quote(ctx context.Context, q QuoteRequest) (Spec, error)
	// QuoteBounds are the defaults a zero QuoteRequest field takes and the bounds on the rest.
	QuoteBounds() QuoteBounds
	// Create orders and installs the box. A failure cancels its server, unless ctx was cancelled
	// with ErrHandover (or a callback returned it): then the server is kept for the Create that
	// resumes, and the error wraps ErrHandover.
	Create(ctx context.Context, req CreateReq) (InstanceRef, error)
	Status(ctx context.Context, providerID string) (ProviderStatus, error)
	// Wipe performs disk erasure and verification before cancellation. Must be idempotent.
	Wipe(ctx context.Context, providerID string) (WipeResult, error)
	// Delete cancels or destroys the server at the provider. Must be idempotent (not-found == nil).
	Delete(ctx context.Context, providerID string) error
	// ListActive lists active servers at the provider so the orphan sweep can detect leaks.
	ListActive(ctx context.Context) ([]ProviderInstance, error)
}
