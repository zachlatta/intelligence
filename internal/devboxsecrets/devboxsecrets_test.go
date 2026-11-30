package devboxsecrets

import (
	"encoding/json"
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
	if got := names(t, d.Path); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("files %v, want %v", got, want)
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
