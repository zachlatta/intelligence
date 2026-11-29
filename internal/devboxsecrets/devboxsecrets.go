// Package devboxsecrets keeps a devbox's leased subscription credentials (internal/subbroker) in
// a RAM-only directory, /run/devbox-secrets: one file per provider, which the devbox's golden
// image symlinks into place (~/.claude/.credentials.json, ~/.codex/auth.json,
// ~/.gemini/antigravity-cli/antigravity-oauth-token). Each file holds an access token and an
// empty refresh token, and is replaced atomically (written beside it, then renamed). A file no
// longer leased is zeroed, then unlinked. Claude's logins are each kept too, so switching the
// active one (switch_login) is a local rename, with no cswap.
package devboxsecrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"
)

// DefaultDir is where a devbox mounts its tmpfs for leased credentials.
const DefaultDir = "/run/devbox-secrets"

// File names in the directory.
const (
	ClaudeFile      = "claude-credentials.json" // the active Claude login's
	CodexFile       = "codex-auth.json"
	AntigravityFile = "agy-oauth-token"
	StateFile       = "leases.json" // which logins are leased and which Claude login is active; no token
)

// Lease is one leased login as the server sends it (subbroker.Lease's JSON).
type Lease struct {
	ID              string    `json:"id,omitempty"`
	Provider        string    `json:"provider"`
	Login           string    `json:"login"`
	Plan            string    `json:"plan,omitempty"`
	Slot            int       `json:"slot,omitempty"`
	Active          bool      `json:"active,omitempty"`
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
	File            string    `json:"file"`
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
	isRAM      func(path string) (bool, error) // tests; default isRAMFS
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

// Apply makes the directory hold exactly leases: each lease's file, the active Claude login's in
// ClaudeFile (the one already active if it is still leased, else the server's pick, else the
// lowest slot), and the state. Files no longer leased are wiped; no leases at all (revoked or
// expired) wipes the directory. It reports whether anything changed.
func (d Dir) Apply(leases []Lease, now time.Time) (bool, error) {
	if err := d.check(); err != nil {
		return false, err
	}
	if len(leases) == 0 {
		return d.wipeAll()
	}
	prev, _, _ := d.State()
	want := map[string][]byte{}
	state := State{UpdatedAt: now.UTC()}
	var claude []Lease
	for _, l := range leases {
		name, err := fileFor(l)
		if err != nil {
			return false, err
		}
		if _, dup := want[name]; dup {
			return false, fmt.Errorf("two leases for %s", name)
		}
		want[name] = l.File
		state.Leases = append(state.Leases, LeaseInfo{Provider: l.Provider, Login: l.Login, Plan: l.Plan, Slot: l.Slot, File: name,
			AccessExpiresAt: l.AccessExpiresAt, LoginExpiresAt: l.LoginExpiresAt})
		if l.Provider == "claude" {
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
		if _, keep := want[e.Name()]; keep || e.Name() == StateFile {
			continue
		}
		if err := wipe(filepath.Join(d.Path, e.Name())); err != nil {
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
	for _, e := range es {
		errs = append(errs, wipe(filepath.Join(d.Path, e.Name())))
	}
	return len(es) > 0, errors.Join(errs...)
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
