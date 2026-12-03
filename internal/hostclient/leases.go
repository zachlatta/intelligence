package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// LeaseSync keeps a devbox's leased subscription credentials (internal/subbroker) current in its
// RAM-only directory: every interval it asks the server what it may hold and writes exactly that,
// so a refreshed token arrives within a minute and a revoked lease is wiped. It never refreshes.
type LeaseSync struct {
	Dir   devboxsecrets.Dir
	Fetch func(context.Context) ([]devboxsecrets.Lease, error)
	// Changed runs after the files change (a new token, a lease added or ended), to send a fresh
	// usage read so the server knows the devbox's logins.
	Changed func(context.Context)
	Every   time.Duration // default 1m
	Logf    func(format string, args ...any)
}

// SyncOnce fetches the leases and applies them. A failed fetch changes nothing: the files the
// devbox holds stay good until their tokens end.
func (s *LeaseSync) SyncOnce(ctx context.Context) error {
	ls, err := s.Fetch(ctx)
	if err != nil {
		return err
	}
	changed, err := s.Dir.Apply(ls, time.Now())
	if err != nil {
		return err
	}
	if changed && s.Changed != nil {
		s.Changed(ctx)
	}
	return nil
}

// Run syncs until ctx ends.
func (s *LeaseSync) Run(ctx context.Context) {
	every := s.Every
	if every == 0 {
		every = time.Minute
	}
	logf := s.Logf
	if logf == nil {
		logf = log.Printf
	}
	lastErr := ""
	for ctx.Err() == nil {
		err := s.SyncOnce(ctx)
		if msg := fmt.Sprint(err); err != nil && msg != lastErr && ctx.Err() == nil {
			logf("credential leases: %v", err)
			lastErr = msg
		} else if err == nil {
			lastErr = ""
		}
		sleep(ctx, every)
	}
}

// FetchLeases asks the server for this host's leases (POST /api/broker/leases/sync) with its key.
func FetchLeases(client *http.Client, server string, keys *Keys) func(context.Context) ([]devboxsecrets.Lease, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return func(ctx context.Context) ([]devboxsecrets.Lease, error) {
		key, err := keys.Key(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/broker/leases/sync", bytes.NewReader([]byte("{}")))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("lease sync: %s", res.Status)
		}
		var out struct {
			Leases *[]devboxsecrets.Lease `json:"leases"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.Leases == nil {
			return nil, fmt.Errorf("lease sync: unreadable answer")
		}
		return *out.Leases, nil
	}
}

// SwitchWithLeases is switch_login for a host that may hold leases: a Claude login it holds a
// lease of is switched in its RAM directory; any other (the host's own cswap login, on a host
// with both) goes to fallback (cswap), which fails where there is none.
func SwitchWithLeases(dir devboxsecrets.Dir, fallback func(ctx context.Context, provider, login string) (int, error)) func(ctx context.Context, provider, login string) (int, error) {
	return func(ctx context.Context, provider, login string) (int, error) {
		if provider == "claude" {
			if st, ok, err := dir.State(); err == nil && ok {
				for _, l := range st.Leases {
					if l.Provider == "claude" && strings.EqualFold(l.Login, login) {
						return dir.SwitchClaude(l.Login)
					}
				}
			}
		}
		return fallback(ctx, provider, login)
	}
}

// LoginEnv is the env (Paseo's agent.create.request env, kept as the agent's launchEnv and
// replayed on resume) that starts provider's agent on login: pointers only, never a token.
//
//   - no login: nothing; the agent runs on the host's own login, as before.
//   - a login dir holds no lease of (or no lease directory): INTELLIGENCE_LOGIN only; it is the
//     host's own sign-in (a cswap slot, ~/.codex's, agy's), as before.
//   - a leased login: its own RAM directory, which must hold its lease now, else the spawn is
//     refused (never another account): Claude's CLAUDE_SECURESTORAGE_CONFIG_DIR (only the
//     credential store moves; ~/.claude stays shared), Codex's CODEX_HOME (the rest of ~/.codex
//     linked in), agy's HOME (the rest of ~ linked in; agy has no config-dir variable), and
//     INTELLIGENCE_CREDENTIALS_DIR (the file's directory) for the sandbox wrapper.
func LoginEnv(dir *devboxsecrets.Dir, provider, login string) (map[string]string, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	if login == "" {
		return map[string]string{}, nil
	}
	env := map[string]string{"INTELLIGENCE_LOGIN": provider + ":" + login}
	if dir == nil || devboxsecrets.ProviderDir(provider) == "" {
		return env, nil
	}
	path, err := dir.LoginDir(provider, login)
	if errors.Is(err, devboxsecrets.ErrNotLeased) {
		return env, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot start a %s agent on %s: %w", provider, login, err)
	}
	creds, err := dir.CredentialDir(provider, login)
	if err != nil {
		return nil, err
	}
	switch provider {
	case "claude":
		env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] = path
	case "codex":
		env["CODEX_HOME"] = path
	case "antigravity":
		home, err := dir.HomeDir(provider, login)
		if err != nil {
			return nil, err
		}
		env["HOME"] = home
	}
	env["INTELLIGENCE_CREDENTIALS_DIR"] = creds
	return env, nil
}
