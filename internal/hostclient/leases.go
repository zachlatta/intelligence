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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// LeaseBundle is the full credential payload returned by POST /api/broker/leases/sync: subscription
// leases plus optional RAM-only Git HTTPS credentials for active ephemeral devboxes.
type LeaseBundle struct {
	Leases []devboxsecrets.Lease         `json:"leases"`
	Git    *devboxsecrets.GitCredentials `json:"git,omitempty"`
	PDW    *devboxsecrets.PDWCredentials `json:"pdw,omitempty"`
	// PDWIngest is a burst devbox's upload-only PDW key, for its agent-sessions uploader.
	PDWIngest *devboxsecrets.PDWIngest `json:"pdwIngest,omitempty"`
}

// LeaseSync keeps a devbox's leased subscription credentials (internal/subbroker) current in its
// RAM-only directory: every interval it asks the server what it may hold and writes exactly that,
// so a refreshed token arrives within a minute and a revoked lease is wiped. It never refreshes.
type LeaseSync struct {
	Dir   devboxsecrets.Dir
	Fetch func(context.Context) ([]devboxsecrets.Lease, error)
	// FetchBundle, when set, is used instead of Fetch and may also carry RAM-only Git credentials.
	FetchBundle func(context.Context) (LeaseBundle, error)
	// GitHome, when set, configures ~/.gitconfig's credential helper and user.name/email whenever
	// Git credentials arrive.
	GitHome string
	// PDWHome, when set, links PDWHome/.config/pdw/config.json to the RAM-only PDW config
	// whenever a read-only PDW key arrives, unless the host has its own pdw login there.
	PDWHome string
	// Changed runs after the files change (a new token, a lease added or ended), to send a fresh
	// usage read and refresh Paseo's provider catalog.
	Changed func(context.Context)
	// OnAntigravityRotated runs when an existing Antigravity lease token file on disk is replaced
	// with new bytes (a broker refresh), so hostclient can record the rotation, reload bots' warm
	// agents ahead of their next turn (earlyreload.go) and any other Antigravity agent lazily, right
	// before its next turn delivery, instead of waking every idle agent.
	OnAntigravityRotated func(context.Context)
	Every                time.Duration // default 1m
	Logf                 func(format string, args ...any)

	syncing sync.Mutex // one sync at a time: two would write the same files
}

// SyncOnce fetches the leases and applies them. A failed fetch changes nothing: the files the
// devbox holds stay good until their tokens end.
func (s *LeaseSync) SyncOnce(ctx context.Context) error {
	s.syncing.Lock()
	defer s.syncing.Unlock()
	var bundle LeaseBundle
	var err error
	if s.FetchBundle != nil {
		bundle, err = s.FetchBundle(ctx)
	} else if s.Fetch != nil {
		bundle.Leases, err = s.Fetch(ctx)
	}
	if err != nil {
		return err
	}
	prevAgy := readAntigravityLeaseFiles(s.Dir.Path)
	changed, err := s.Dir.ApplyBundle(bundle.Leases, bundle.Git, bundle.PDW, bundle.PDWIngest, time.Now())
	if err != nil {
		return err
	}
	agyRotated := false
	if len(prevAgy) > 0 {
		nextAgy := readAntigravityLeaseFiles(s.Dir.Path)
		for name, prev := range prevAgy {
			if next, ok := nextAgy[name]; ok && !bytes.Equal(prev, next) {
				agyRotated = true
				break
			}
		}
	}
	if bundle.PDW != nil && strings.TrimSpace(bundle.PDW.Token) != "" && s.PDWHome != "" {
		if perr := LinkDevboxPDW(s.PDWHome, s.Dir.PDWConfigPath()); perr != nil {
			logf := s.Logf
			if logf == nil {
				logf = log.Printf
			}
			logf("devbox pdw config: %v", perr)
		}
	}
	if bundle.Git != nil && strings.TrimSpace(bundle.Git.Token) != "" && s.GitHome != "" {
		if gerr := ConfigureDevboxGit(ctx, s.GitHome, s.Dir.GitCredentialsPath(), bundle.Git.UserName, bundle.Git.UserEmail); gerr != nil {
			logf := s.Logf
			if logf == nil {
				logf = log.Printf
			}
			logf("devbox git config: %v", gerr)
		}
	}
	if changed && s.Changed != nil {
		s.Changed(ctx)
	}
	if agyRotated && s.OnAntigravityRotated != nil {
		s.OnAntigravityRotated(ctx)
	}
	return nil
}

// readAntigravityLeaseFiles snapshots the bytes of every Antigravity OAuth lease file currently in
// dir (both the legacy top-level file and each per-login directory's file).
func readAntigravityLeaseFiles(dir string) map[string][]byte {
	files := map[string][]byte{}
	if b, err := os.ReadFile(filepath.Join(dir, devboxsecrets.AntigravityFile)); err == nil {
		files[devboxsecrets.AntigravityFile] = b
	}
	agyDir := devboxsecrets.ProviderDir("antigravity")
	entries, err := os.ReadDir(filepath.Join(dir, agyDir))
	if err != nil {
		return files
	}
	credFile := devboxsecrets.CredentialFile("antigravity")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rel := filepath.Join(agyDir, e.Name(), "home", ".gemini", "antigravity-cli", credFile)
		if b, err := os.ReadFile(filepath.Join(dir, rel)); err == nil {
			files[rel] = b
		}
	}
	return files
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
	fetch := FetchLeaseBundle(client, server, keys, nil, nil)
	return func(ctx context.Context) ([]devboxsecrets.Lease, error) {
		b, err := fetch(ctx)
		return b.Leases, err
	}
}

// FetchLeaseBundle asks the server for this host's leases and a devbox's optional Git and PDW
// credentials. uploader and sessionFiles, if set, say how a devbox's session uploader is doing and
// how many session files the box has, sent along.
func FetchLeaseBundle(client *http.Client, server string, keys *Keys, uploader func(context.Context) *SessionUploaderStatus, sessionFiles func() *int) func(context.Context) (LeaseBundle, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return func(ctx context.Context) (LeaseBundle, error) {
		key, err := keys.Key(ctx)
		if err != nil {
			return LeaseBundle{}, err
		}
		var ask struct {
			SessionUploader *SessionUploaderStatus `json:"sessionUploader,omitempty"`
			SessionFiles    *int                   `json:"sessionFiles,omitempty"`
		}
		if sessionFiles != nil {
			ask.SessionFiles = sessionFiles()
		}
		if uploader != nil {
			ask.SessionUploader = uploader(ctx)
		}
		askBody, err := json.Marshal(ask)
		if err != nil {
			return LeaseBundle{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/broker/leases/sync", bytes.NewReader(askBody))
		if err != nil {
			return LeaseBundle{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := client.Do(req)
		if err != nil {
			return LeaseBundle{}, err
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		if res.StatusCode != http.StatusOK {
			return LeaseBundle{}, fmt.Errorf("lease sync: %s", res.Status)
		}
		var out struct {
			Leases *[]devboxsecrets.Lease        `json:"leases"`
			Git    *devboxsecrets.GitCredentials `json:"git,omitempty"`
			PDW    *devboxsecrets.PDWCredentials `json:"pdw,omitempty"`
			Ingest *devboxsecrets.PDWIngest      `json:"pdwIngest,omitempty"`
		}
		if err := json.Unmarshal(body, &out); err != nil || out.Leases == nil {
			return LeaseBundle{}, fmt.Errorf("lease sync: unreadable answer")
		}
		if out.PDW != nil && out.PDW.BasePath != "" {
			out.PDW.BaseURL = strings.TrimRight(server, "/") + out.PDW.BasePath
		}
		return LeaseBundle{Leases: *out.Leases, Git: out.Git, PDW: out.PDW, PDWIngest: out.Ingest}, nil
	}
}

// LinkDevboxPDW points home's ~/.config/pdw/config.json (where `pdw login` writes and the pdw
// CLI reads) at ramConfig, the RAM-only config holding the host's read-only PDW key, so every
// agent's pdw is signed in with no token on disk. A config that is already there and is not a
// link into ramConfig's directory is the host's own login, and stays.
func LinkDevboxPDW(home, ramConfig string) error {
	dir := filepath.Join(home, ".config", "pdw")
	link := filepath.Join(dir, "config.json")
	st, err := os.Lstat(link)
	switch {
	case err == nil && st.Mode()&os.ModeSymlink != 0:
		target, rerr := os.Readlink(link)
		if rerr != nil {
			return rerr
		}
		if target == ramConfig {
			return nil
		}
		if filepath.Dir(target) != filepath.Dir(ramConfig) {
			return nil // someone else's link
		}
		if err := os.Remove(link); err != nil {
			return err
		}
	case err == nil:
		return nil // the host's own pdw login
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Symlink(ramConfig, link)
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
//     INTELLIGENCE_CREDENTIALS_DIR (the file's directory) for the provider wrapper (`intelligence sandbox exec`).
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
