package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// ClaudeUsageURL is Claude's subscription meter, the one cswap and T3 Code's hub read.
const ClaudeUsageURL = "https://api.anthropic.com/api/oauth/usage"

// claudeMeterInterval is how often ClaudeMeter reads each login: as often as hosts' meters do.
const claudeMeterInterval = 5 * time.Minute

// ClaudeMeter reads every enabled Claude broker login's subscription meter on a timer, with the
// login's own access token, and writes its week (7d) and model-scoped weeks (fable/7d) to
// usage_readings (source gateway), as the quota headers of the gateway's responses are.
//
// A host routed through the gateway runs no cswap, and the headers come only with traffic: a login
// the router sends nothing to (it prefers another, or every run waits on quota) would otherwise
// have a stale week forever, and model_group_candidates would never offer it. The 5h window is not
// written, as with the headers (quotaWindows). A login whose token ended, or that the meter
// refuses, is refreshed by the broker (Refresher, under its advisory lock) and read once more; the
// meter never spends a refresh token itself. No token reaches a log or an error.
type ClaudeMeter struct {
	DB  *pgxpool.Pool
	Box *secretbox.Box
	// Refresher refreshes a login whose token ended or was refused; nil: such a login is skipped.
	Refresher Refresher
	// URL is the meter; default ClaudeUsageURL.
	URL string
	// Interval is the time between reads; default 5 minutes.
	Interval time.Duration
	// Transport carries the meter's requests; nil is a shared one with no proxy (the gateway is
	// the egress).
	Transport http.RoundTripper
	Now       func() time.Time
	Logf      func(format string, args ...any)

	transportOnce sync.Once
	transport     http.RoundTripper
}

func (m *ClaudeMeter) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *ClaudeMeter) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (m *ClaudeMeter) client() *http.Client {
	m.transportOnce.Do(func() {
		m.transport = m.Transport
		if m.transport == nil {
			t := http.DefaultTransport.(*http.Transport).Clone()
			t.Proxy = nil
			m.transport = t
		}
	})
	return &http.Client{Transport: m.transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Run reads the meters at once, then every Interval, until ctx ends.
func (m *ClaudeMeter) Run(ctx context.Context) {
	every := m.Interval
	if every <= 0 {
		every = claudeMeterInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		m.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type meterLogin struct {
	id, login, plan string
	account         int64
	expires         time.Time
	cred            subbroker.Credential
}

// Poll reads each enabled Claude broker login's meter once and records what it reports. A login
// it cannot read is logged and left for the next poll.
func (m *ClaudeMeter) Poll(ctx context.Context) {
	logins, err := m.logins(ctx, "")
	if err != nil {
		m.logf("gateway: claude meter: listing logins: %v", err)
		return
	}
	for _, l := range logins {
		if ctx.Err() != nil {
			return
		}
		if err := m.read(ctx, l); err != nil {
			m.logf("gateway: claude meter: %s: %v", l.id, err)
		}
	}
}

// logins is every enabled, enrolled Claude broker login (only id's, when id is set), opened.
func (m *ClaudeMeter) logins(ctx context.Context, id string) ([]meterLogin, error) {
	rows, err := m.DB.Query(ctx, `SELECT id::text, account_id, login, plan, sealed, access_expires_at FROM broker_provider_logins
		WHERE provider = $1 AND enabled AND status <> 'needs_enroll' AND ($2 = '' OR id::text = $2) ORDER BY account_id, login`, subbroker.Claude, id)
	if err != nil {
		return nil, err
	}
	type row struct {
		l      meterLogin
		sealed []byte
	}
	rs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.l.id, &x.l.account, &x.l.login, &x.l.plan, &x.sealed, &x.l.expires)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]meterLogin, 0, len(rs))
	for _, x := range rs {
		c, err := subbroker.Open(m.Box, x.sealed, x.l.id, x.l.account, subbroker.Claude, x.l.login)
		if err != nil {
			m.logf("gateway: claude meter: %s: opening the login: %v", x.l.id, err)
			continue
		}
		x.l.cred = c
		out = append(out, x.l)
	}
	return out, nil
}

var errMeterRefused = errors.New("the meter refused the login's token")

// read reads l's meter, refreshing it first if its token has ended and once more if refused, and
// records the windows.
func (m *ClaudeMeter) read(ctx context.Context, l meterLogin) error {
	if !l.expires.After(m.now()) || l.cred.AccessToken == "" {
		var err error
		if l, err = m.refresh(ctx, l); err != nil {
			return err
		}
	}
	body, err := m.fetch(ctx, l)
	if errors.Is(err, errMeterRefused) {
		if l, err = m.refresh(ctx, l); err != nil {
			return err
		}
		body, err = m.fetch(ctx, l)
	}
	if err != nil {
		return err
	}
	ws, err := claudeUsageWindows(body)
	if err != nil {
		return err
	}
	seen := m.now()
	return pgx.BeginFunc(ctx, m.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, ensureUsageAccount, l.id, l.plan, seen); err != nil {
			return err
		}
		for _, w := range ws {
			if _, err := tx.Exec(ctx, recordReading, l.id, w.ID, w.Seconds, w.UsedPct, w.ResetsAt, seen); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *ClaudeMeter) refresh(ctx context.Context, l meterLogin) (meterLogin, error) {
	if m.Refresher == nil {
		return l, errors.New("its token has ended or was refused, and there is no refresher")
	}
	if _, err := m.Refresher.RefreshIfStale(ctx, l.account, l.id, l.cred.AccessToken); err != nil {
		return l, fmt.Errorf("refreshing: %w", err)
	}
	ls, err := m.logins(ctx, l.id)
	if err != nil {
		return l, err
	}
	if len(ls) != 1 || ls[0].cred.AccessToken == "" || !ls[0].expires.After(m.now()) {
		return l, errors.New("the login holds no live access token")
	}
	return ls[0], nil
}

func (m *ClaudeMeter) fetch(ctx context.Context, l meterLogin) ([]byte, error) {
	url := m.URL
	if url == "" {
		url = ClaudeUsageURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+l.cred.AccessToken)
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	req.Header.Set("Accept", "application/json")
	resp, err := m.client().Do(req)
	if err != nil {
		return nil, errors.New(redact(err.Error(), l.cred.AccessToken))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errMeterRefused
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the meter answered %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxHubResponse+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxHubResponse {
		return nil, errors.New("the answer is too large")
	}
	return b, nil
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// meterSlug names a scoped window as hosts' meters do (internal/usage's slug): "Fable" is fable.
func meterSlug(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), " and ", " ")
	return strings.Trim(nonSlug.ReplaceAllString(s, "-"), "-")
}

// claudeUsageWindows reads the meter's answer as hosts' meters name its windows: seven_day as 7d,
// and each weekly_scoped limit as <model>/7d, in whole percents as cswap reports them, resets to
// the minute.
func claudeUsageWindows(raw []byte) ([]quotaWindow, error) {
	var a struct {
		SevenDay *struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    string   `json:"resets_at"`
		} `json:"seven_day"`
		Limits []struct {
			Kind     string   `json:"kind"`
			Percent  *float64 `json:"percent"`
			ResetsAt string   `json:"resets_at"`
			Scope    *struct {
				Model *struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, errors.New("unreadable answer")
	}
	if a.SevenDay == nil || a.SevenDay.Utilization == nil {
		return nil, errors.New("the answer has no week")
	}
	week := func(id string, used float64, resets string) quotaWindow {
		w := quotaWindow{ID: id, Seconds: 7 * 86400, UsedPct: used}
		if t, err := time.Parse(time.RFC3339Nano, resets); err == nil {
			t = t.UTC().Round(time.Minute)
			w.ResetsAt = &t
		}
		return w
	}
	out := []quotaWindow{week("7d", *a.SevenDay.Utilization, a.SevenDay.ResetsAt)}
	for _, l := range a.Limits {
		if l.Kind != "weekly_scoped" || l.Percent == nil || l.Scope == nil || l.Scope.Model == nil {
			continue
		}
		if name := meterSlug(l.Scope.Model.DisplayName); name != "" {
			out = append(out, week(name+"/7d", *l.Percent, l.ResetsAt))
		}
	}
	return out, nil
}
