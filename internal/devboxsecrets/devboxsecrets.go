// Package devboxsecrets keeps a host's leased subscription credentials (internal/subbroker) in a
// RAM-only directory: /run/devbox-secrets on a devbox, $XDG_RUNTIME_DIR/intelligence-creds on any
// other Linux host. Every leased login has its own directory, holding the file its CLI reads
// there, so any number of logins per provider are usable at once, each agent on its own:
//
//	claude/<login>/.credentials.json      CLAUDE_SECURESTORAGE_CONFIG_DIR
//	codex/<login>/auth.json               CODEX_HOME (the rest of ~/.codex linked in)
//	agy/<login>/home                       HOME: .gemini/antigravity-cli/antigravity-oauth-token, the rest of ~ linked in
//
// One file per provider is kept at the top as well, for a devbox's golden image, which symlinks
// it into place (~/.claude/.credentials.json, ~/.codex/auth.json,
// ~/.gemini/antigravity-cli/antigravity-oauth-token): the active Claude login's (switch_login is
// a local rename, with no cswap) and the first Codex and Antigravity login's. Each file holds an
// access token and an empty refresh token, and is replaced atomically (written beside it, then
// renamed) only when its bytes change, so a CLI that reloads on a new mtime reloads only for a new
// token. A file no longer leased is zeroed, then unlinked.
package devboxsecrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DefaultDir is where a devbox mounts its tmpfs for leased credentials.
const DefaultDir = "/run/devbox-secrets"

// File names in the directory.
const (
	ClaudeFile         = "claude-credentials.json" // the active Claude login's
	CodexFile          = "codex-auth.json"
	AntigravityFile    = "agy-oauth-token"
	GitCredentialsFile = "git-credentials" // RAM-only git-credential-store file
	PDWConfigFile      = "pdw-config.json" // the pdw CLI's config.json, for a host's read-only PDW key
	PDWIngestFile      = "pdw-ingest.env"  // the PDW uploader's env file, which starts its unit when it appears
	StateFile          = "leases.json"     // which logins are leased and which Claude login is active; no token
)

// GitCredentials is the short-lived or scoped Git HTTPS credential synced into RAM for a devbox.
type GitCredentials struct {
	Token     string `json:"token,omitempty"`
	Host      string `json:"host,omitempty"`
	Username  string `json:"username,omitempty"`
	UserName  string `json:"userName,omitempty"`
	UserEmail string `json:"userEmail,omitempty"`
}

// PDWCredentials is a host's PDW access as the server sends it (pdwtokens.Delivery): a key to the
// server's read-only PDW route at BasePath, replaced often and ended at teardown. BaseURL is that
// route's whole address, which the host client fills in (hostclient.FetchLeaseBundle).
type PDWCredentials struct {
	BasePath   string    `json:"basePath,omitempty"`
	BaseURL    string    `json:"baseUrl,omitempty"`
	ClientName string    `json:"clientName"`
	Token      string    `json:"token"`
	TokenID    string    `json:"tokenId,omitempty"`
	ExpiresAt  time.Time `json:"expiresAt,omitzero"`
}

// PDWIngest is what a burst devbox's agent-sessions uploader signs its uploads with, as the server
// sends it: a key that only uploads (never one that reads PDW), and the account its uploads are
// filed under, without which `pdw ingest agent-sessions` refuses to run.
type PDWIngest struct {
	BaseURL string `json:"baseUrl"`
	Secret  string `json:"secret"`
	Account string `json:"account"`
}

// String keeps the key out of anything that prints one.
func (PDWIngest) String() string { return "PDW ingest key (hidden)" }

// env is the uploader's env file, or nil when a value is missing or would add a line of its own.
func (p *PDWIngest) env() []byte {
	if p == nil {
		return nil
	}
	for _, v := range []string{p.BaseURL, p.Secret, p.Account} {
		if v == "" || strings.ContainsAny(v, "\r\n") {
			return nil
		}
	}
	return []byte("PDW_API_URL=" + p.BaseURL + "\nPDW_INGEST_SECRET=" + p.Secret + "\nAGENT_SESSIONS_ACCOUNT=" + p.Account + "\n")
}

// Lease is one leased login as the server sends it (subbroker.Lease's JSON).
type Lease struct {
	ID              string    `json:"id,omitempty"`
	Provider        string    `json:"provider"`
	Login           string    `json:"login"`
	Plan            string    `json:"plan,omitempty"`
	Slot            int       `json:"slot,omitempty"`
	Active          bool      `json:"active,omitempty"`
	NoDefault       bool      `json:"noDefault,omitempty"` // keep the per-login file for metering and other pools
	ExpiresAt       time.Time `json:"expiresAt,omitzero"`
	AccessExpiresAt time.Time `json:"accessExpiresAt,omitzero"`
	LoginExpiresAt  time.Time `json:"loginExpiresAt,omitzero"`
	File            []byte    `json:"file,omitempty"`
}

// State is the directory's leases.json: the leases without their files, and the active Claude login.
type State struct {
	UpdatedAt    time.Time   `json:"updatedAt"`
	ActiveClaude string      `json:"activeClaude,omitempty"`
	Leases       []LeaseInfo `json:"leases"`
}

// LeaseInfo is a lease as State keeps it: which file holds it, never the file itself.
type LeaseInfo struct {
	Provider        string    `json:"provider"`
	Login           string    `json:"login"`
	Plan            string    `json:"plan,omitempty"`
	Slot            int       `json:"slot,omitempty"`
	File            string    `json:"file,omitempty"` // the legacy top-level file, if this lease has one
	LoginDir        string    `json:"loginDir"`       // its own directory, relative to the Dir
	AccessExpiresAt time.Time `json:"accessExpiresAt,omitzero"`
	LoginExpiresAt  time.Time `json:"loginExpiresAt,omitzero"`
}

// Dir is the leased-credentials directory. Every write is atomic and refuses a symlinked
// directory; nothing in it is ever written through a symlink.
type Dir struct {
	Path string
	// RequireRAM refuses to write unless Path is RAM-backed (tmpfs or ramfs), so a token never
	// reaches a disk.
	RequireRAM bool
	// CodexHome is the user's ~/.codex: each Codex login's directory links in everything there but
	// auth.json, so a per-login CODEX_HOME shares config, sessions and history. "": Home's .codex.
	CodexHome string
	// Home is the user's home. Each Antigravity login's directory holds a HOME for agy (which has
	// no config-dir variable): its lease, with everything else of Home, ~/.gemini and
	// ~/.gemini/antigravity-cli linked in. "": no links.
	Home  string
	isRAM func(path string) (bool, error) // tests; default isRAMFS
}

// providerDirs are the per-login directories' parents, and credFiles the file each holds.
var (
	providerDirs = map[string]string{"claude": "claude", "codex": "codex", "antigravity": "agy"}
	credFiles    = map[string]string{"claude": ".credentials.json", "codex": "auth.json", "antigravity": "antigravity-oauth-token"}
	// credSubdirs is where, within a login's directory, its credential file is: agy's is under the
	// HOME the directory holds for it
	credSubdirs = map[string]string{"antigravity": filepath.Join("home", ".gemini", "antigravity-cli")}
)

// ErrNotLeased: the directory holds no lease of that login (it is the host's own, if anything's).
var ErrNotLeased = errors.New("not leased to this host")

// ProviderDir is the directory, under a Dir, that holds provider's per-login directories.
func ProviderDir(provider string) string { return providerDirs[provider] }

// CredentialFile is the file a login's directory holds for provider.
func CredentialFile(provider string) string { return credFiles[provider] }

// LoginDirName is login as a directory name: lowercased, with anything but letters, digits and
// . _ @ + - made "_", never hidden and never empty.
func LoginDirName(login string) string {
	b := []byte(strings.ToLower(strings.TrimSpace(login)))
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("._@+-", c) >= 0) {
			b[i] = '_'
		}
	}
	n := string(b)
	if n == "" || n[0] == '.' {
		n = "_" + n
	}
	return n
}

// LoginDir is login's own directory for provider; its credential file must be there now. Every
// agent on that login reads it: one atomic rewrite updates them all. A login the directory holds
// no lease of is ErrNotLeased.
func (d Dir) LoginDir(provider, login string) (string, error) {
	s, ok, err := d.State()
	if err != nil {
		return "", err
	}
	if ok {
		for _, l := range s.Leases {
			if l.Provider != provider || !strings.EqualFold(l.Login, login) || l.LoginDir == "" {
				continue
			}
			dir := filepath.Join(d.Path, l.LoginDir)
			if st, err := os.Lstat(filepath.Join(dir, credSubdirs[provider], credFiles[provider])); err != nil || !st.Mode().IsRegular() {
				return "", fmt.Errorf("%s login %s is leased to this host but its file is missing", provider, login)
			}
			return dir, nil
		}
	}
	return "", fmt.Errorf("%s login %s: %w", provider, login, ErrNotLeased)
}

// CredentialDir is the directory holding login's leased credential file itself.
func (d Dir) CredentialDir(provider, login string) (string, error) {
	dir, err := d.LoginDir(provider, login)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, credSubdirs[provider]), nil
}

// HomeDir is the HOME an agy agent on login runs with (Antigravity only).
func (d Dir) HomeDir(provider, login string) (string, error) {
	if provider != "antigravity" {
		return "", fmt.Errorf("%s logins have no home of their own", provider)
	}
	dir, err := d.LoginDir(provider, login)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "home"), nil
}

// Leased is how many of provider's logins the directory holds.
func (d Dir) Leased(provider string) (int, error) {
	s, _, err := d.State()
	n := 0
	for _, l := range s.Leases {
		if l.Provider == provider {
			n++
		}
	}
	return n, err
}

func claudeSlotFile(slot int) string { return "claude-" + strconv.Itoa(slot) + ".json" }

func fileFor(l Lease) (string, error) {
	switch l.Provider {
	case "claude":
		if l.Slot <= 0 {
			return "", fmt.Errorf("claude lease of %s has no slot", l.Login)
		}
		return claudeSlotFile(l.Slot), nil
	case "codex":
		return CodexFile, nil
	case "antigravity":
		return AntigravityFile, nil
	}
	return "", fmt.Errorf("unknown provider %q", l.Provider)
}

// check refuses a directory that is missing, a symlink, or (with RequireRAM) on a disk.
func (d Dir) check() error {
	st, err := os.Lstat(d.Path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", d.Path)
	}
	if d.RequireRAM {
		is := d.isRAM
		if is == nil {
			is = isRAMFS
		}
		ok, err := is(d.Path)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s is not RAM-backed (tmpfs): not writing credentials to it", d.Path)
		}
	}
	return nil
}

// State reads leases.json; ok is false when there is none.
func (d Dir) State() (State, bool, error) {
	b, err := os.ReadFile(filepath.Join(d.Path, StateFile))
	if errors.Is(err, os.ErrNotExist) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return State{}, false, fmt.Errorf("%s: %w", StateFile, err)
	}
	return s, true, nil
}

// GitCredentialsPath returns the absolute path of the RAM-backed git-credentials file.
func (d Dir) GitCredentialsPath() string {
	return filepath.Join(d.Path, GitCredentialsFile)
}

// PDWConfigPath returns the absolute path of the RAM-backed pdw config.json.
func (d Dir) PDWConfigPath() string {
	return filepath.Join(d.Path, PDWConfigFile)
}

// PDWIngestPath returns the absolute path of the RAM-backed env file of the PDW uploader.
func (d Dir) PDWIngestPath() string {
	return filepath.Join(d.Path, PDWIngestFile)
}

// Apply makes the directory hold exactly leases: each lease's file, the active Claude login's in
// ClaudeFile (the one already active if it is still leased, else the server's pick, else the
// lowest slot), and the state. Files no longer leased are wiped; no leases at all (revoked or
// expired) wipes the directory. It reports whether anything changed.
func (d Dir) Apply(leases []Lease, now time.Time) (bool, error) {
	return d.ApplyBundle(leases, nil, nil, nil, now)
}

// ApplyBundle is Apply plus an optional RAM-only git-credentials file for git fetch and push,
// an optional read-only PDW key, kept as the pdw CLI's config.json (PDWConfigFile) for
// ~/.config/pdw/config.json to link to, and an optional upload-only PDW key, kept as the
// agent-sessions uploader's env file (PDWIngestFile). When one of them is nil or has an empty
// token, any existing file for it is wiped.
func (d Dir) ApplyBundle(leases []Lease, git *GitCredentials, pdw *PDWCredentials, ingest *PDWIngest, now time.Time) (bool, error) {
	if err := d.check(); err != nil {
		return false, err
	}
	hasGit := git != nil && strings.TrimSpace(git.Token) != ""
	hasPDW := pdw != nil && strings.TrimSpace(pdw.Token) != "" && strings.TrimSpace(pdw.BaseURL) != ""
	ingestEnv := ingest.env()
	if len(leases) == 0 && !hasGit && !hasPDW && ingestEnv == nil {
		return d.wipeAll()
	}
	prev, _, _ := d.State()
	want := map[string][]byte{}
	logins := map[string][]byte{} // per-login directory (relative) -> its credential file
	state := State{UpdatedAt: now.UTC()}
	if hasGit {
		host := strings.TrimSpace(git.Host)
		if host == "" {
			host = "github.com"
		}
		user := strings.TrimSpace(git.Username)
		if user == "" {
			user = "x-access-token"
		}
		u := url.URL{Scheme: "https", User: url.UserPassword(user, strings.TrimSpace(git.Token)), Host: host}
		want[GitCredentialsFile] = []byte(u.String() + "\n")
	}
	if hasPDW {
		cfg := struct {
			BaseURL        string `json:"base_url"`
			Token          string `json:"token"`
			ClientName     string `json:"client_name,omitempty"`
			TokenExpiresAt string `json:"token_expires_at,omitempty"`
		}{BaseURL: strings.TrimSpace(pdw.BaseURL), Token: strings.TrimSpace(pdw.Token), ClientName: strings.TrimSpace(pdw.ClientName)}
		if !pdw.ExpiresAt.IsZero() {
			cfg.TokenExpiresAt = pdw.ExpiresAt.UTC().Format(time.RFC3339)
		}
		b, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return false, err
		}
		want[PDWConfigFile] = append(b, '\n')
	}
	if ingestEnv != nil {
		want[PDWIngestFile] = ingestEnv
	}
	var claude []Lease
	for _, l := range leases {
		name, err := fileFor(l)
		if err != nil {
			return false, err
		}
		loginDir := filepath.Join(providerDirs[l.Provider], LoginDirName(l.Login))
		if _, dup := logins[loginDir]; dup {
			return false, fmt.Errorf("two leases for %s", loginDir)
		}
		logins[loginDir] = l.File
		info := LeaseInfo{Provider: l.Provider, Login: l.Login, Plan: l.Plan, Slot: l.Slot, LoginDir: loginDir,
			AccessExpiresAt: l.AccessExpiresAt, LoginExpiresAt: l.LoginExpiresAt}
		// the legacy top-level file: every Claude slot's, and the first Codex and Antigravity login's
		if _, dup := want[name]; !dup && (!l.NoDefault || l.Provider == "claude") {
			want[name] = l.File
			info.File = name
		} else if l.Provider == "claude" {
			return false, fmt.Errorf("two leases for %s", name)
		}
		state.Leases = append(state.Leases, info)
		if l.Provider == "claude" && !l.NoDefault {
			claude = append(claude, l)
		}
	}
	if len(claude) > 0 {
		sort.Slice(claude, func(i, j int) bool { return claude[i].Slot < claude[j].Slot })
		active := claude[0]
		for _, l := range claude {
			if l.Active {
				active = l
			}
		}
		for _, l := range claude {
			if l.Login == prev.ActiveClaude {
				active = l
			}
		}
		state.ActiveClaude = active.Login
		want[ClaudeFile] = active.File
	}
	changed := false
	for name, b := range want {
		c, err := d.put(name, b)
		if err != nil {
			return changed, err
		}
		changed = changed || c
	}
	c, err := d.applyLogins(logins)
	changed = changed || c
	if err != nil {
		return changed, err
	}
	// the state's time moves each sync; it counts as a change only when what it says moved
	prevCopy, stateCopy := prev, state
	prevCopy.UpdatedAt, stateCopy.UpdatedAt = time.Time{}, time.Time{}
	pb, _ := json.Marshal(prevCopy)
	sb, _ := json.Marshal(stateCopy)
	changed = changed || !bytes.Equal(pb, sb)
	sj, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return changed, err
	}
	if _, err := d.put(StateFile, sj); err != nil {
		return changed, err
	}
	es, err := os.ReadDir(d.Path)
	if err != nil {
		return changed, err
	}
	for _, e := range es {
		if _, keep := want[e.Name()]; keep || e.Name() == StateFile || isProviderDir(e.Name()) {
			continue
		}
		if e.Name() == agyLiveDir {
			c, err := d.pruneAgyDirs(logins)
			changed = changed || c
			if err != nil {
				return changed, err
			}
			continue
		}
		gone := wipe
		if e.IsDir() {
			gone = wipeTree // such as the login mirrors the retired Docker sandboxes kept
		}
		if err := gone(filepath.Join(d.Path, e.Name())); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// SwitchClaude makes login the active Claude login and returns its slot.
func (d Dir) SwitchClaude(login string) (int, error) {
	if err := d.check(); err != nil {
		return 0, err
	}
	s, ok, err := d.State()
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errors.New("no leased logins on this devbox")
	}
	for _, l := range s.Leases {
		if l.Provider != "claude" || l.Login != login {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d.Path, l.File))
		if err != nil {
			return l.Slot, err
		}
		if _, err := d.put(ClaudeFile, b); err != nil {
			return l.Slot, err
		}
		s.ActiveClaude = login
		sj, _ := json.MarshalIndent(s, "", "  ")
		if _, err := d.put(StateFile, sj); err != nil {
			return l.Slot, err
		}
		return l.Slot, nil
	}
	return 0, fmt.Errorf("this devbox has no lease of Claude login %s", login)
}

// Wipe zeroes and unlinks every file in the directory (teardown). The directory stays, for its
// unmount.
func (d Dir) Wipe() error {
	if err := d.check(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	_, err := d.wipeAll()
	return err
}

func (d Dir) wipeAll() (bool, error) {
	es, err := os.ReadDir(d.Path)
	if err != nil {
		return false, err
	}
	var errs []error
	changed := false
	for _, e := range es {
		changed = true
		errs = append(errs, wipeTree(filepath.Join(d.Path, e.Name())))
	}
	return changed, errors.Join(errs...)
}

func isProviderDir(name string) bool {
	for _, p := range providerDirs {
		if p == name {
			return true
		}
	}
	return false
}

// applyLogins makes each provider directory hold exactly the per-login directories in logins
// (relative path -> credential file), each with its credential file and, for Codex, links to the
// rest of CodexHome. A directory no longer leased is wiped whole.
func (d Dir) applyLogins(logins map[string][]byte) (bool, error) {
	changed := false
	for provider, pdir := range providerDirs {
		root := filepath.Join(d.Path, pdir)
		has := false
		for rel := range logins {
			if filepath.Dir(rel) == pdir {
				has = true
			}
		}
		if !has {
			if _, err := os.Lstat(root); err == nil {
				if err := wipeTree(root); err != nil {
					return changed, err
				}
				changed = true
			}
			continue
		}
		if err := mkdirPrivate(root); err != nil {
			return changed, err
		}
		for rel, file := range logins {
			if filepath.Dir(rel) != pdir {
				continue
			}
			dir := filepath.Join(d.Path, rel)
			if err := mkdirPrivate(dir); err != nil {
				return changed, err
			}
			credDir := dir
			if sub := credSubdirs[provider]; sub != "" {
				for _, p := range strings.Split(sub, string(filepath.Separator)) {
					credDir = filepath.Join(credDir, p)
					if err := mkdirPrivate(credDir); err != nil {
						return changed, err
					}
				}
			}
			c, err := (Dir{Path: credDir}).put(credFiles[provider], file)
			if err != nil {
				return changed, err
			}
			changed = changed || c
			if err := d.linkLoginDir(provider, dir); err != nil {
				return changed, err
			}
		}
		es, err := os.ReadDir(root)
		if err != nil {
			return changed, err
		}
		for _, e := range es {
			if _, keep := logins[filepath.Join(pdir, e.Name())]; keep {
				continue
			}
			if err := wipeTree(filepath.Join(root, e.Name())); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
}

// linkLoginDir links the user's shared files into a login's directory: the rest of ~/.codex into
// a Codex login's (its CODEX_HOME), and the rest of the home, ~/.gemini and
// ~/.gemini/antigravity-cli into an Antigravity login's HOME.
func (d Dir) linkLoginDir(provider, dir string) error {
	switch provider {
	case "codex":
		shared := d.CodexHome
		if shared == "" && d.Home != "" {
			shared = filepath.Join(d.Home, ".codex")
		}
		if shared != "" {
			if err := mkdirIn(shared, "sessions", "archived_sessions"); err != nil {
				return err
			}
			return linkShared(dir, shared, credFiles[provider], d.Path)
		}
	case "antigravity":
		if d.Home == "" {
			return nil
		}
		if err := mkdirIn(filepath.Join(d.Home, ".gemini", "antigravity-cli"), "brain"); err != nil {
			return err
		}
		home := filepath.Join(dir, "home")
		for _, step := range []struct{ in, shared, except string }{
			{home, d.Home, ".gemini"},
			{filepath.Join(home, ".gemini"), filepath.Join(d.Home, ".gemini"), "antigravity-cli"},
			{filepath.Join(home, ".gemini", "antigravity-cli"), filepath.Join(d.Home, ".gemini", "antigravity-cli"), credFiles[provider]},
		} {
			if err := linkShared(step.in, step.shared, step.except, d.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// agyLiveDir holds, per leased Antigravity login, the .gemini that kept agents run on (AgyDir).
const agyLiveDir = "agy-live"

// AgyPlaceholder is the refresh token in an AgyDir: worth nothing at Google, and known only to the
// relay that answers agy's refresh with the leased token (internal/agylease).
const AgyPlaceholder = "intelligence-leased-login"

// agyState is what agy makes in its app data directory. A name linked from there before agy first
// runs keeps its state in the home, on disk; what agy made itself in the RAM directory would fill
// that (16 MB on a devbox, and nothing in it can be executed) and be lost with the lease.
var agyState = []string{"annotations", "bin", "brain", "builtin", "cache", "conversations", "crashes", "implicit", "log", "mcp", "media_cas", "updater"}

// AgyDir makes the .gemini directory that agy runs on for a leased login when its token is renewed
// for it (internal/agylease): gemini, the user's own, linked in entry by entry, but for the token
// file, which holds no token until agy asks for one. It has to be here, in RAM: agy saves each
// renewed token beside the old one and renames it into place, which would turn a link to RAM into a
// token on the disk. Every agent on the login shares it, and it is wiped with the lease.
func (d Dir) AgyDir(login, gemini string) (string, error) {
	if err := d.check(); err != nil {
		return "", err
	}
	creds, err := d.CredentialDir("antigravity", login)
	if err != nil {
		return "", err
	}
	leased, err := os.ReadFile(filepath.Join(creds, credFiles["antigravity"]))
	if err != nil {
		return "", err
	}
	const app = "antigravity-cli"
	for _, n := range agyState {
		if err := os.MkdirAll(filepath.Join(gemini, app, n), 0o700); err != nil {
			return "", err
		}
	}
	dir := d.Path
	for _, n := range []string{agyLiveDir, LoginDirName(login), "gemini", app} {
		dir = filepath.Join(dir, n)
		if err := mkdirPrivate(dir); err != nil {
			return "", err
		}
	}
	out := filepath.Dir(dir)
	if err := linkShared(out, gemini, app, d.Path); err != nil {
		return "", err
	}
	if err := linkShared(dir, filepath.Join(gemini, app), credFiles["antigravity"], d.Path); err != nil {
		return "", err
	}
	// SQLite follows a link to a database that is not there yet
	const db = "conversation_summaries.db"
	if err := os.Symlink(filepath.Join(gemini, app, db), filepath.Join(dir, db)); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	var meta struct {
		AuthMethod string `json:"auth_method,omitempty"`
		Email      string `json:"id_token_email,omitempty"`
		Token      any    `json:"token"`
	}
	if err := json.Unmarshal(leased, &meta); err != nil {
		return "", errors.New("the leased credential file is unreadable")
	}
	if meta.AuthMethod == "" {
		meta.AuthMethod = "consumer"
	}
	meta.Token = map[string]string{"access_token": AgyPlaceholder, "refresh_token": AgyPlaceholder, "token_type": "Bearer", "expiry": "2020-01-01T00:00:00Z"}
	b, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	// not put: agents start side by side, and its temporary file has one name
	f, err := os.CreateTemp(dir, ".token-*.tmp")
	if err != nil {
		return "", err
	}
	_, werr := f.Write(b)
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return out, os.Rename(f.Name(), filepath.Join(dir, credFiles["antigravity"]))
}

// pruneAgyDirs wipes the AgyDirs of logins no longer leased (logins as applyLogins takes them).
func (d Dir) pruneAgyDirs(logins map[string][]byte) (changed bool, err error) {
	root := filepath.Join(d.Path, agyLiveDir)
	es, err := os.ReadDir(root)
	if err != nil {
		return false, err
	}
	for _, e := range es {
		if _, leased := logins[filepath.Join(providerDirs["antigravity"], e.Name())]; leased {
			continue
		}
		changed = true
		if err := wipeTree(filepath.Join(root, e.Name())); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// mkdirIn makes the transcript directories names in shared, when shared itself exists, so a login's
// directory links to them. Without them a CLI that has never run here (a fresh devbox) makes its own
// in the lease's RAM directory, where the PDW uploader does not look and which goes with the lease.
func mkdirIn(shared string, names ...string) error {
	if _, err := os.Stat(shared); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for _, n := range names {
		if err := os.Mkdir(filepath.Join(shared, n), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// mkdirPrivate makes dir (0700) if it is missing, and refuses one that is a symlink or not a
// directory.
func mkdirPrivate(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

// linkShared links every entry of shared into dir but except (and anything dir already has, and
// whatever holds the lease directory itself), so a per-login home shares the rest of the user's.
func linkShared(dir, shared, except, leaseDir string) error {
	es, err := os.ReadDir(shared)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range es {
		n := e.Name()
		if n == except || n == except+".lock" || strings.HasPrefix(n, ".") && strings.HasSuffix(n, ".tmp") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
			continue
		}
		if p := filepath.Join(shared, n); leaseDir == p || strings.HasPrefix(leaseDir, p+string(filepath.Separator)) {
			continue
		}
		if err := os.Symlink(filepath.Join(shared, n), filepath.Join(dir, n)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// wipeTree wipes path: a regular file is zeroed and unlinked, a symlink unlinked (never
// followed), a directory emptied the same way and removed.
func wipeTree(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return wipe(path)
	}
	es, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range es {
		errs = append(errs, wipeTree(filepath.Join(path, e.Name())))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return os.Remove(path)
}

// put replaces name with b atomically, unless it already holds b. It never writes through a
// symlink: the rename replaces the link itself.
func (d Dir) put(name string, b []byte) (bool, error) {
	path := filepath.Join(d.Path, name)
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() {
		if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, b) {
			return false, nil
		}
	}
	tmp := filepath.Join(d.Path, "."+name+".tmp")
	if err := wipe(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.Write(b)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = wipe(tmp)
		return false, werr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = wipe(tmp)
		return false, err
	}
	return true, nil
}

// wipe overwrites a regular file with zeros, then unlinks it; anything else is just unlinked.
func wipe(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode().IsRegular() && st.Size() > 0 {
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0); err == nil {
			_, werr := f.WriteAt(make([]byte, st.Size()), 0)
			if werr == nil {
				werr = f.Sync()
			}
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return werr
			}
		}
	}
	return os.Remove(path)
}
