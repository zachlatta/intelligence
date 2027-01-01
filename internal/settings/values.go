package settings

import (
	"errors"
	"fmt"
	"math"
	"regexp"
)

// Provider is whether agents may be started with a provider, on the whole server. One with no row is on.
type Provider struct {
	Name    string `json:"-"`
	Enabled bool   `json:"enabled"`
}

func (p Provider) place() place { return place{scope: "provider", key: p.Name, server: true} }

func (p Provider) check() error {
	if p.Name == "" {
		return errors.New("a provider has a name")
	}
	return nil
}

// MaxActiveDevboxes is the most devboxes at once an account may save: more is no one's intent.
const MaxActiveDevboxes = 50

// DevboxLimits are the burst devbox limits an account's owner saved. Nil is the server's value.
type DevboxLimits struct {
	MonthlyUSD  *float64 `json:"monthly_usd"`  // what all its devboxes may cost in a UTC month
	BoxUSD      *float64 `json:"box_usd"`      // what one may cost before it is torn down
	MaxActive   *int     `json:"max_active"`   // how many may be active at once
	AutoApprove bool     `json:"auto_approve"` // proposals within the limits are approved with no one asked
}

func (DevboxLimits) place() place { return place{scope: "devbox", key: "limits"} }

func (l DevboxLimits) check() error {
	for _, usd := range []*float64{l.MonthlyUSD, l.BoxUSD} {
		if usd != nil && !(*usd > 0 && !math.IsInf(*usd, 0)) {
			return fmt.Errorf("a limit of $%v is no amount above $0", *usd)
		}
	}
	if l.MaxActive != nil && (*l.MaxActive < 1 || *l.MaxActive > MaxActiveDevboxes) {
		return fmt.Errorf("%d devboxes at once: from 1 to %d", *l.MaxActive, MaxActiveDevboxes)
	}
	return nil
}

// DevboxServerLimits are the server's own limits, for accounts that saved none, where SQL can read them.
type DevboxServerLimits struct {
	MonthlyUSD float64 `json:"monthly_usd"`
	BoxUSD     float64 `json:"box_usd"`
	MaxActive  *int    `json:"max_active"`
}

func (DevboxServerLimits) place() place {
	return place{scope: "devbox", key: "server_limits", server: true}
}

func (DevboxServerLimits) check() error { return nil }

// DevboxQuoteDefaults are an account's saved defaults for a devbox quote. Nil is the server's value.
type DevboxQuoteDefaults struct {
	MinRAMGiB    *int     `json:"min_ram_gib"`
	MinCPUs      *int     `json:"min_cpus"`
	MaxHourlyUSD *float64 `json:"max_hourly_usd"`
	Locations    []string `json:"locations"`
	PreferFast   *bool    `json:"prefer_fast"`
}

func (DevboxQuoteDefaults) place() place { return place{scope: "devbox", key: "quote_defaults"} }

func (q DevboxQuoteDefaults) check() error {
	switch {
	case q.MinRAMGiB != nil && *q.MinRAMGiB < 1, q.MinCPUs != nil && *q.MinCPUs < 1:
		return errors.New("the least RAM and CPUs are above 0")
	case q.MaxHourlyUSD != nil && !(*q.MaxHourlyUSD > 0 && !math.IsInf(*q.MaxHourlyUSD, 0)):
		return errors.New("the most per hour is an amount above $0")
	case q.Locations != nil && len(q.Locations) == 0:
		return errors.New("locations name at least one, or are left out")
	}
	return nil
}

// DevboxDeviceIDs are the device an account's devboxes present to the providers, each in its CLI's own format.
type DevboxDeviceIDs struct {
	ClaudeMachineID           string `json:"claude_machine_id"`
	ClaudeUserID              string `json:"claude_user_id"`
	CodexInstallationID       string `json:"codex_installation_id"`
	AntigravityInstallationID string `json:"antigravity_installation_id"`
}

func (DevboxDeviceIDs) place() place { return place{scope: "devbox", key: "device_ids"} }

var (
	hex64  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func (d DevboxDeviceIDs) check() error {
	if !hex64.MatchString(d.ClaudeMachineID) || !hex64.MatchString(d.ClaudeUserID) {
		return errors.New("an id of Claude's is 64 hex digits")
	}
	if !uuidV4.MatchString(d.CodexInstallationID) || !uuidV4.MatchString(d.AntigravityInstallationID) {
		return errors.New("an installation id is a version 4 UUID")
	}
	return nil
}

// DevboxWork is work the system may put on a burst devbox by itself: a workflow on a GitHub repository, known to need
// no login of the account's. Each has a row of its own, whose updated_by is who listed it and updated_at when. SQL
// finds it by its key, <workflow id>/<owner>/<name> (the function devbox_allows).
type DevboxWork struct {
	WorkflowID string `json:"workflow_id"`
	Repository string `json:"repository"` // owner/name in lower case
}

func (w DevboxWork) place() place {
	return place{scope: "devbox_work", key: w.WorkflowID + "/" + w.Repository}
}

var (
	uuid             = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	githubRepository = regexp.MustCompile(`^[a-z0-9._-]+/[a-z0-9._-]+$`)
)

func (w DevboxWork) check() error {
	if !uuid.MatchString(w.WorkflowID) {
		return errors.New("a workflow is named by its id")
	}
	if !githubRepository.MatchString(w.Repository) {
		return errors.New("a repository is a GitHub owner/name in lower case")
	}
	return nil
}

// BotWakes is whether a bot's post in a topic wakes no other bot of the account. With no row it wakes none.
type BotWakes struct {
	Paused bool `json:"paused"`
}

func (BotWakes) place() place { return place{scope: "channels", key: "bot_wakes"} }

func (BotWakes) check() error { return nil }

// OwnerTimeZone is the time zone the account's owner was last in, as their phone or browser reported it with a
// message to a bot. updated_at is when that was sent.
type OwnerTimeZone struct {
	TimeZone string `json:"time_zone"` // an IANA name, such as Europe/Berlin
}

func (OwnerTimeZone) place() place { return place{scope: "owner", key: "time_zone"} }

func (z OwnerTimeZone) check() error {
	if z.TimeZone == "" {
		return errors.New("a time zone has a name")
	}
	return nil
}
