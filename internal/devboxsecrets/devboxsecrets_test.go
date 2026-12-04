package devboxsecrets

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func claudeLease(login string, slot int, active bool, token string) Lease {
	return Lease{Provider: "claude", Login: login, Slot: slot, Active: active, Plan: "max",
		AccessExpiresAt: time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC), LoginExpiresAt: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
		File: []byte(`{"claudeAiOauth":{"accessToken":"` + token + `","refreshToken":"","expiresAt":1}}`)}
}

func leases(claudeToken string) []Lease {
	return []Lease{
		claudeLease("first@example.com", 1, false, claudeToken+"-tok1"),
		claudeLease("second@example.com", 2, true, claudeToken+"-tok2"),
		{Provider: "codex", Login: "first@example.com", File: []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"codex-access","refresh_token":""}}`)},
		{Provider: "antigravity", Login: "agy@example.com", File: []byte(`{"access_token":"agy-access","refresh_token":""}`)},
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestApplyWritesEachProvidersFile(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	changed, err := d.Apply(leases("claude"), time.Now())
	if err != nil || !changed {
		t.Fatalf("apply: %v %v", changed, err)
	}
	want := []string{ClaudeFile, "claude-1.json", "claude-2.json", CodexFile, AntigravityFile, StateFile}
	sort.Strings(want)
	withDirs := append([]string{"agy", "claude", "codex"}, want...)
	sort.Strings(withDirs)
	if got := names(t, d.Path); strings.Join(got, " ") != strings.Join(withDirs, " ") {
		t.Fatalf("files %v, want %v", got, withDirs)
	}
	for _, n := range want {
		st, err := os.Stat(filepath.Join(d.Path, n))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", n, st.Mode(), err)
		}
	}
	// the server's pick is the active login
	if s := read(t, filepath.Join(d.Path, ClaudeFile)); !strings.Contains(s, "claude-tok2") {
		t.Fatalf("active claude %s", s)
	}
	if !strings.Contains(read(t, filepath.Join(d.Path, CodexFile)), "codex-access") {
		t.Fatal("codex file")
	}
	// the state names each lease and the active login, and holds no token
	state := read(t, filepath.Join(d.Path, StateFile))
	if strings.Contains(state, "tok1") || strings.Contains(state, "tok2") || strings.Contains(state, "codex-access") || strings.Contains(state, "agy-access") {
		t.Fatalf("state has a token: %s", state)
	}
	st, ok, err := d.State()
	if err != nil || !ok || st.ActiveClaude != "second@example.com" || len(st.Leases) != 4 {
		t.Fatalf("state %+v %v %v", st, ok, err)
	}
	// the same leases again change nothing
	if changed, err := d.Apply(leases("claude"), time.Now()); err != nil || changed {
		t.Fatalf("again: %v %v", changed, err)
	}
	// a refreshed token replaces the file in place
	if changed, err := d.Apply(leases("fresh"), time.Now()); err != nil || !changed {
		t.Fatalf("refreshed: %v %v", changed, err)
	}
	if s := read(t, filepath.Join(d.Path, ClaudeFile)); !strings.Contains(s, "fresh-tok2") {
		t.Fatalf("active claude after refresh %s", s)
	}
}

// A Claude switch happens in RAM, and survives the next sync: the server's first pick is only
// where the devbox starts.
func TestSwitchClaude(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	slot, err := d.SwitchClaude("first@example.com")
	if err != nil || slot != 1 {
		t.Fatalf("switch: %d %v", slot, err)
	}
	if s := read(t, filepath.Join(d.Path, ClaudeFile)); !strings.Contains(s, "claude-tok1") {
		t.Fatalf("after switch %s", s)
	}
	if _, err := d.Apply(leases("fresh"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := read(t, filepath.Join(d.Path, ClaudeFile)); !strings.Contains(s, "fresh-tok1") {
		t.Fatalf("sync undid the switch: %s", s)
	}
	if _, err := d.SwitchClaude("nobody@example.com"); err == nil {
		t.Fatal("switched to a login not leased")
	}
}

// Revoked leases (an empty sync) and teardown wipe every file: zeroed, then unlinked.
func TestWipe(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	// a lease no longer synced is wiped alone
	fewer := leases("claude")[:3]
	if _, err := d.Apply(fewer, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.Path, AntigravityFile)); !os.IsNotExist(err) {
		t.Fatalf("antigravity file kept: %v", err)
	}
	// keep a handle to see the bytes zeroed before unlinking
	f, err := os.Open(filepath.Join(d.Path, ClaudeFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if changed, err := d.Apply(nil, time.Now()); err != nil || !changed {
		t.Fatalf("revoked: %v %v", changed, err)
	}
	if got := names(t, d.Path); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
	b := make([]byte, 64)
	n, _ := f.ReadAt(b, 0)
	if strings.Trim(string(b[:n]), "\x00") != "" {
		t.Fatalf("not zeroed before unlinking: %q", b[:n])
	}
	if _, ok, err := d.State(); ok || err != nil {
		t.Fatalf("state after wipe: %v %v", ok, err)
	}
}

func TestRefusesASymlinkedDir(t *testing.T) {
	t.Parallel()
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := (Dir{Path: link}).Apply(leases("claude"), time.Now()); err == nil {
		t.Fatal("wrote through a symlink")
	}
	// a stray symlink in the directory is never written through
	d := Dir{Path: t.TempDir()}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(target, filepath.Join(d.Path, CodexFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("wrote through the symlink: %v", err)
	}
}

func TestRequireRAM(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir(), RequireRAM: true, isRAM: func(string) (bool, error) { return false, nil }}
	if _, err := d.Apply(leases("claude"), time.Now()); err == nil || !strings.Contains(err.Error(), "RAM") {
		t.Fatalf("wrote to disk: %v", err)
	}
	if got := names(t, d.Path); len(got) != 0 {
		t.Fatalf("wrote %v", got)
	}
}

func TestLeaseJSON(t *testing.T) {
	t.Parallel()
	// the server sends File as base64 (Go's []byte), and LoginExpiresAt only when there is one
	var l Lease
	if err := json.Unmarshal([]byte(`{"provider":"codex","login":"x@example.com","file":"e30="}`), &l); err != nil || string(l.File) != "{}" {
		t.Fatalf("%+v %v", l, err)
	}
}

// Each leased login gets its own directory, named for the login, holding the file its CLI reads
// there: claude/<login>/.credentials.json (CLAUDE_SECURESTORAGE_CONFIG_DIR), codex/<login>/auth.json
// (CODEX_HOME), agy/<login>/antigravity-oauth-token. Any number of logins per provider, all at once.
func TestApplyWritesPerLoginDirs(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	ls := append(leases("claude"),
		Lease{Provider: "codex", Login: "Second@Example.com", File: []byte(`{"tokens":{"access_token":"codex-2"}}`)},
		Lease{Provider: "antigravity", Login: "agy2@example.com", File: []byte(`{"access_token":"agy-2"}`)})
	if _, err := d.Apply(ls, time.Now()); err != nil {
		t.Fatal(err)
	}
	for path, token := range map[string]string{
		"claude/first@example.com/.credentials.json":  "claude-tok1",
		"claude/second@example.com/.credentials.json": "claude-tok2",
		"codex/first@example.com/auth.json":           "codex-access",
		"codex/second@example.com/auth.json":          "codex-2",
		agyToken("agy@example.com"):                   "agy-access",
		agyToken("agy2@example.com"):                  "agy-2",
	} {
		full := filepath.Join(d.Path, path)
		if !strings.Contains(read(t, full), token) {
			t.Fatalf("%s lacks %s", path, token)
		}
		st, _ := os.Stat(full)
		dst, _ := os.Stat(filepath.Dir(full))
		if st.Mode().Perm() != 0o600 || dst.Mode().Perm() != 0o700 {
			t.Fatalf("%s modes %v %v", path, st.Mode(), dst.Mode())
		}
	}
	// the legacy single-slot files stay for a devbox image's symlinks: the first codex login's
	if !strings.Contains(read(t, filepath.Join(d.Path, CodexFile)), "codex-access") {
		t.Fatal("legacy codex file")
	}
	// the login's directory, as a spawn looks it up
	dir, err := d.LoginDir("codex", "second@example.com")
	if err != nil || dir != filepath.Join(d.Path, "codex", "second@example.com") {
		t.Fatalf("login dir %q %v", dir, err)
	}
	if _, err := d.LoginDir("claude", "nobody@example.com"); err == nil {
		t.Fatal("found a login not leased")
	}
	if n, err := d.Leased("codex"); err != nil || n != 2 {
		t.Fatalf("leased codex %d %v", n, err)
	}
	// a login no longer leased loses its directory; the others keep theirs, unchanged
	before, _ := os.Stat(filepath.Join(d.Path, "claude/second@example.com/.credentials.json"))
	if _, err := d.Apply(ls[1:], time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d.Path, "claude/first@example.com")); !os.IsNotExist(err) {
		t.Fatalf("revoked login dir kept: %v", err)
	}
	after, _ := os.Stat(filepath.Join(d.Path, "claude/second@example.com/.credentials.json"))
	if !os.SameFile(before, after) {
		t.Fatal("an unchanged lease was rewritten (a CLI reloads on every mtime change)")
	}
	// nothing leased: everything goes, directories too
	if _, err := d.Apply(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := names(t, d.Path); len(got) != 0 {
		t.Fatalf("left %v", got)
	}
}

// A login's directory name is the login made safe for a path: never a separator, never hidden,
// never empty.
func TestLoginDirName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Zach@Example.com":        "zach@example.com",
		"../../etc":               "_.._.._etc",
		".hidden":                 "_.hidden",
		"":                        "_",
		"a b/c":                   "a_b_c",
		"Someone+Tag@Example.com": "someone+tag@example.com",
	} {
		if got := LoginDirName(in); got != want {
			t.Errorf("LoginDirName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A per-login CODEX_HOME shares everything in ~/.codex but auth.json, by symlink, so sessions,
// config and history are the same for every login.
func TestCodexHomeOverlay(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	for _, n := range []string{"config.toml", "sessions", "auth.json", "AGENTS.md"} {
		if n == "sessions" {
			_ = os.Mkdir(filepath.Join(home, n), 0o700)
			continue
		}
		_ = os.WriteFile(filepath.Join(home, n), []byte(n), 0o600)
	}
	d := Dir{Path: t.TempDir(), CodexHome: home}
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	login := filepath.Join(d.Path, "codex", "first@example.com")
	for _, n := range []string{"config.toml", "sessions", "AGENTS.md"} {
		target, err := os.Readlink(filepath.Join(login, n))
		if err != nil || target != filepath.Join(home, n) {
			t.Fatalf("%s -> %q %v", n, target, err)
		}
	}
	if st, err := os.Lstat(filepath.Join(login, "auth.json")); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("auth.json is not the lease: %v %v", st, err)
	}
	if !strings.Contains(read(t, filepath.Join(login, "auth.json")), "codex-access") {
		t.Fatal("auth.json")
	}
	// syncing again leaves the links alone
	if changed, err := d.Apply(leases("claude"), time.Now()); err != nil || changed {
		t.Fatalf("again: %v %v", changed, err)
	}
	// the shared files are never wiped with the lease
	if _, err := d.Apply(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(home, "config.toml")) != "config.toml" {
		t.Fatal("wiping the lease touched ~/.codex")
	}
}

// Each Antigravity login's directory is a HOME for agy (it has no config-dir variable): its lease
// at home/.gemini/antigravity-cli/antigravity-oauth-token, and everything else of the user's
// home, ~/.gemini and ~/.gemini/antigravity-cli linked in, so an agent's git, ssh and tools keep
// working. Two logins, two homes; the user's own token is never linked, and wiping a lease never
// touches the real home.
func TestAntigravityHomeOverlay(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	for _, p := range []string{".gitconfig", ".ssh/config", ".gemini/settings.json", ".gemini/antigravity-cli/conversation_summaries.db",
		".gemini/antigravity-cli/antigravity-oauth-token"} {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(home, p)), 0o700)
		_ = os.WriteFile(filepath.Join(home, p), []byte(p), 0o600)
	}
	d := Dir{Path: t.TempDir(), Home: home}
	ls := []Lease{
		{Provider: "antigravity", Login: "first@example.com", File: []byte(`{"access_token":"agy-1"}`)},
		{Provider: "antigravity", Login: "second@example.com", File: []byte(`{"access_token":"agy-2"}`)},
	}
	if _, err := d.Apply(ls, time.Now()); err != nil {
		t.Fatal(err)
	}
	for i, login := range []string{"first@example.com", "second@example.com"} {
		h, err := d.HomeDir("antigravity", login)
		if err != nil || h != filepath.Join(d.Path, "agy", login, "home") {
			t.Fatalf("home %q %v", h, err)
		}
		tok := filepath.Join(h, ".gemini/antigravity-cli/antigravity-oauth-token")
		if st, err := os.Lstat(tok); err != nil || !st.Mode().IsRegular() || !strings.Contains(read(t, tok), "agy-"+string(rune('1'+i))) {
			t.Fatalf("%s token: %v %v", login, st, err)
		}
		for _, p := range []string{".gitconfig", ".ssh", ".gemini/settings.json", ".gemini/antigravity-cli/conversation_summaries.db"} {
			target, err := os.Readlink(filepath.Join(h, p))
			if err != nil || target != filepath.Join(home, p) {
				t.Fatalf("%s %s -> %q %v", login, p, target, err)
			}
		}
		if dir, err := d.CredentialDir("antigravity", login); err != nil || dir != filepath.Dir(tok) {
			t.Fatalf("credential dir %q %v", dir, err)
		}
	}
	if _, err := d.Apply(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(home, ".gemini/antigravity-cli/antigravity-oauth-token")) != ".gemini/antigravity-cli/antigravity-oauth-token" {
		t.Fatal("wiping the leases touched the user's own token")
	}
	if read(t, filepath.Join(home, ".ssh/config")) != ".ssh/config" {
		t.Fatal("wiping the leases touched the user's home")
	}
}

// A login the directory does not hold is ErrNotLeased: the host's own sign-in, not a lease gone
// missing.
func TestLoginDirNotLeased(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LoginDir("claude", "own@example.com"); !errors.Is(err, ErrNotLeased) {
		t.Fatalf("own login: %v", err)
	}
	_ = os.Remove(filepath.Join(d.Path, "claude", "first@example.com", ".credentials.json"))
	if _, err := d.LoginDir("claude", "first@example.com"); err == nil || errors.Is(err, ErrNotLeased) {
		t.Fatalf("leased, file gone: %v", err)
	}
}

// agyToken is where an Antigravity login's lease is, relative to the Dir: under the HOME its
// directory holds.
func agyToken(login string) string {
	return filepath.Join("agy", login, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")
}

// A devbox's enrollment seeds one installation_id for Codex and one for agy (the account's synthetic
// device); an agent on a leased login reads the same through its own CODEX_HOME or HOME, never a new
// one, even when the box's sync ran before the file was there.
func TestLoginDirsShareTheBoxsInstallationIDs(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	d := Dir{Path: t.TempDir(), Home: home}
	leases := []Lease{
		{Provider: "codex", Login: "a@example.com", File: []byte(`{"tokens":{"access_token":"c1"}}`)},
		{Provider: "antigravity", Login: "a@example.com", File: []byte(`{"token":{"access_token":"g1"}}`)},
	}
	if _, err := d.Apply(leases, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(home, ".codex"), filepath.Join(home, ".gemini", "antigravity-cli")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "installation_id"), []byte(filepath.Base(dir)+"-id"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Apply(leases, time.Now()); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(d.Path, "codex", "a@example.com", "installation_id"):                                     ".codex-id",
		filepath.Join(d.Path, "agy", "a@example.com", "home", ".gemini", "antigravity-cli", "installation_id"): "antigravity-cli-id",
	} {
		st, err := os.Lstat(path)
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is not a link to the box's own: %v", path, err)
			continue
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", path, b, err, want)
		}
	}
}

func TestApplyBundleWritesAndWipesGitCredentials(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	leases := []Lease{{Provider: "claude", Login: "a@example.com", Slot: 1, Active: true, File: []byte(`{"t":"1"}`)}}
	git := &GitCredentials{Token: "tok_example_value", Host: "example.com", Username: "x-access-token"}

	changed, err := d.ApplyBundle(leases, git, nil, time.Now())
	if err != nil || !changed {
		t.Fatalf("ApplyBundle = %v, %v; want true, nil", changed, err)
	}
	raw, err := os.ReadFile(d.GitCredentialsPath())
	if err != nil {
		t.Fatalf("read git-credentials: %v", err)
	}
	if got, want := string(raw), "https://x-access-token:tok_example_value@example.com\n"; got != want {
		t.Fatalf("git-credentials = %q, want %q", got, want)
	}
	// Re-applying identical state reports no change.
	changed, err = d.ApplyBundle(leases, git, nil, time.Now())
	if err != nil || changed {
		t.Fatalf("second ApplyBundle = %v, %v; want false, nil", changed, err)
	}
	// Dropping git credentials wipes the file while keeping provider leases.
	changed, err = d.ApplyBundle(leases, nil, nil, time.Now())
	if err != nil || !changed {
		t.Fatalf("ApplyBundle(nil) = %v, %v; want true, nil", changed, err)
	}
	if _, err := os.Lstat(d.GitCredentialsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("git-credentials still exists after nil: %v", err)
	}
}

// A sandbox's login mirror (HOST_SANDBOX_AGENT_SOCK) holds copies of only the logins its agents
// run on, in RAM beside the leases. Syncing follows the leases (a refreshed token, an ended
// lease); Apply leaves the mirrors alone, and wiping every lease empties them but keeps each
// mirror's directory, which a running container has mounted. Only provider/login paths copy.
func TestSandboxLoginMirror(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("cfg"), 0o600)
	d := Dir{Path: t.TempDir(), CodexHome: home}
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	m, err := d.MirrorDir("11111111-2222-3333-4444-555555555555")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(m) != filepath.Join(d.Path, SandboxesDir) {
		t.Fatalf("mirror %s", m)
	}
	for _, bad := range []string{"", "claude", "nope/first@example.com", "claude/../codex", "claude/first@example.com/x", "/claude/a"} {
		if err := d.MirrorLogin(m, bad); err == nil {
			t.Errorf("mirrored %q", bad)
		}
	}
	if err := d.MirrorLogin(m, "claude/nobody@example.com"); err == nil {
		t.Error("mirrored a login with no lease")
	}
	if err := d.MirrorLogin(m, "codex/first@example.com"); err != nil {
		t.Fatal(err)
	}
	login := filepath.Join(m, "codex", "first@example.com")
	if !strings.Contains(read(t, filepath.Join(login, "auth.json")), "codex-access") {
		t.Fatal("auth.json not mirrored")
	}
	if target, err := os.Readlink(filepath.Join(login, "config.toml")); err != nil || target != filepath.Join(home, "config.toml") {
		t.Fatalf("shared link: %q %v", target, err)
	}
	if _, err := os.Stat(filepath.Join(m, "claude")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unmirrored login's provider dir: %v", err)
	}
	// Apply keeps the mirror
	if _, err := d.Apply(leases("claude"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(login, "auth.json")); err != nil {
		t.Fatalf("Apply wiped the mirror: %v", err)
	}
	// a changed file follows on sync
	_ = os.WriteFile(filepath.Join(d.Path, "codex", "first@example.com", "auth.json"), []byte("new"), 0o600)
	if err := d.SyncMirror(m); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(login, "auth.json")) != "new" {
		t.Fatal("sync did not refresh")
	}
	// every lease ends: the mirror empties, its directory stays
	if _, err := d.Apply(nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if es, err := os.ReadDir(m); err != nil || len(es) != 0 {
		t.Fatalf("mirror after wipe: %v %v", es, err)
	}
	if err := d.SyncMirror(m); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveMirror(m); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed mirror: %v", err)
	}
	if err := d.RemoveMirror(filepath.Join(d.Path, "codex")); err == nil {
		t.Fatal("removed something that is not a mirror")
	}
}

// An ephemeral PDW token is kept as the pdw CLI's config.json in RAM: written with nothing else
// leased, kept as is when it does not change, and wiped when the server stops sending it.
func TestApplyBundleWritesAndWipesPDWConfig(t *testing.T) {
	t.Parallel()
	d := Dir{Path: t.TempDir()}
	exp := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	pdw := &PDWCredentials{BaseURL: "https://pdw.example.com", ClientName: "devbox-1", Token: "pdw_tok_secret", TokenID: "tok", ExpiresAt: exp}
	changed, err := d.ApplyBundle(nil, nil, pdw, time.Now())
	if err != nil || !changed {
		t.Fatalf("ApplyBundle = %v, %v", changed, err)
	}
	raw, err := os.ReadFile(d.PDWConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]string
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["base_url"] != "https://pdw.example.com" || cfg["token"] != "pdw_tok_secret" || cfg["client_name"] != "devbox-1" ||
		cfg["token_expires_at"] != "2026-12-05T01:00:00Z" {
		t.Fatalf("config.json = %s", raw)
	}
	if st, err := os.Stat(d.PDWConfigPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", st.Mode(), err)
	}
	if changed, err := d.ApplyBundle(nil, nil, pdw, time.Now()); err != nil || changed {
		t.Fatalf("same token again = %v, %v; want no change", changed, err)
	}
	if changed, err := d.ApplyBundle(nil, nil, nil, time.Now()); err != nil || !changed {
		t.Fatalf("no token = %v, %v", changed, err)
	}
	if _, err := os.Lstat(d.PDWConfigPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pdw config kept after the server stopped sending it: %v", err)
	}
}
