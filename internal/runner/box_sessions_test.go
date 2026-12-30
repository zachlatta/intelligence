package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	boxA       = "aaaaaaaa-0000-4000-8000-000000000001"
	boxSession = "bbbbbbbb-0000-4000-8000-000000000002"
	boxRollout = "rollout-2026-12-01T10-00-00-cccccccc-0000-4000-8000-000000000003.jsonl"
)

func TestBoxSessionPath(t *testing.T) {
	for _, tc := range []struct{ kind, name, want string }{
		{"claude", "-home-user-app/s1.jsonl", ".claude/projects/intelligence-run-" + boxA + "/-home-user-app/s1.jsonl"},
		{"claude", "home-user-app/s1.jsonl", ".claude/projects/intelligence-run-" + boxA + "/home-user-app/s1.jsonl"},
		{"claude", "app/s1/subagents/agent-1.jsonl", ".claude/projects/intelligence-run-" + boxA + "/app/s1/subagents/agent-1.jsonl"},
		{"codex", boxRollout, ".codex/sessions/intelligence-run-" + boxA + "/2026/12/01/" + boxRollout},
		{"pi", "app/2026_x.jsonl", ".pi/agent/sessions/intelligence-run-" + boxA + "/app/2026_x.jsonl"},
		{"antigravity", boxSession, ".intelligence/antigravity-sessions/intelligence-run-" + boxA + "-" + boxSession + "/.system_generated/logs/transcript_full.jsonl"},
	} {
		if got, err := BoxSessionPath(boxA, tc.kind, tc.name); err != nil || got != tc.want {
			t.Errorf("%s %s goes to %q (%v), want %q", tc.kind, tc.name, got, err, tc.want)
		}
	}
	long := strings.Repeat("a", 256)
	for _, tc := range [][2]string{
		{"claude", "../s.jsonl"}, {"claude", "a/../../s.jsonl"}, {"claude", "/etc/s.jsonl"}, {"claude", "a//s.jsonl"}, {"claude", "./s.jsonl"},
		{"claude", ""}, {"claude", "."}, {"claude", "a/s.txt"}, {"claude", "a/journal.jsonl"}, {"claude", "a/tool-results/s.jsonl"},
		{"claude", `a\..\s.jsonl`}, {"claude", "a/\x00.jsonl"}, {"claude", "a/\n.jsonl"}, {"claude", "a/\xff.jsonl"}, {"claude", long + "/s.jsonl"},
		{"claude", strings.Repeat("a/", 600) + "s.jsonl"},
		{"codex", "2026/12/01/" + boxRollout}, {"codex", "../" + boxRollout}, {"codex", "s.jsonl"}, {"codex", boxRollout + ".zst"},
		{"pi", "../s.jsonl"}, {"antigravity", "../" + boxSession}, {"antigravity", strings.ToUpper(boxSession)}, {"antigravity", ""},
		{"other", "a/s.jsonl"}, {"", "a/s.jsonl"},
	} {
		if got, err := BoxSessionPath(boxA, tc[0], tc[1]); err == nil {
			t.Errorf("%s %q was given the place %s", tc[0], tc[1], got)
		}
	}
	for _, id := range []string{"", "../x", strings.ToUpper(boxA)} {
		if _, err := BoxSessionPath(id, "claude", "a/s.jsonl"); err == nil {
			t.Errorf("box id %q was taken", id)
		}
	}
}

func saveBox(t *testing.T, dest, name, said, sent string) (read bool, err error) {
	t.Helper()
	sum := sha256.Sum256([]byte(said))
	err = SaveBoxSession(dest, boxA, "claude", name, int64(len(said)), hex.EncodeToString(sum[:]), func() (io.ReadCloser, error) {
		read = true
		return io.NopCloser(bytes.NewReader([]byte(sent))), nil
	})
	return read, err
}

func TestSaveBoxSessionKeepsTheLongerFile(t *testing.T) {
	dest := t.TempDir()
	at := filepath.Join(dest, ".claude/projects/intelligence-run-"+boxA+"/app/s.jsonl")
	has := func(want string) {
		t.Helper()
		if b, err := os.ReadFile(at); err != nil || string(b) != want {
			t.Fatalf("the file is %q (%v), want %q", b, err, want)
		}
		if es, _ := os.ReadDir(filepath.Dir(at)); len(es) != 1 {
			t.Fatalf("%d files are beside it", len(es)-1)
		}
	}
	for _, step := range []struct {
		send, want string
		reads      bool
	}{{"one\n", "one\n", true}, {"one\ntwo\n", "one\ntwo\n", true}, {"one\ntwo\n", "one\ntwo\n", false}, {"one\n", "one\ntwo\n", false}, {"ONE\nTWO\n", "ONE\nTWO\n", true}} {
		if read, err := saveBox(t, dest, "app/s.jsonl", step.send, step.send); err != nil || read != step.reads {
			t.Fatalf("%q: %v, read %v", step.send, err, read)
		}
		has(step.want)
	}
	for _, sent := range []string{"ONE\nTWO\nthre", "ONE\nTWO\nTHREE\n", ""} { // cut short, damaged, nothing
		if _, err := saveBox(t, dest, "app/s.jsonl", "ONE\nTWO\nthree\n", sent); err == nil {
			t.Fatalf("%q was taken", sent)
		}
		has("ONE\nTWO\n")
	}
	for p := filepath.Dir(at); p != filepath.Join(dest, ".claude/projects"); p = filepath.Dir(p) {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", p, st.Mode(), err)
		}
	}
	if st, _ := os.Stat(at); st.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode is %v", st.Mode())
	}
}

func TestSaveBoxSessionLeavesNoWayOut(t *testing.T) {
	dest, outside := t.TempDir(), t.TempDir()
	box := filepath.Join(dest, ".claude/projects/intelligence-run-"+boxA)
	if err := os.MkdirAll(box, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "s.jsonl")
	if err := errors.Join(os.WriteFile(victim, []byte("x"), 0o600), os.Symlink(outside, filepath.Join(box, "dir")), os.Symlink(victim, filepath.Join(box, "file.jsonl")),
		os.Mkdir(filepath.Join(box, "taken.jsonl"), 0o700)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dir/s.jsonl", "file.jsonl", "taken.jsonl", "../s.jsonl"} {
		if _, err := saveBox(t, dest, name, "longer than x\n", "longer than x\n"); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	if b, _ := os.ReadFile(victim); string(b) != "x" {
		t.Errorf("a file outside is now %q", b)
	}
	if _, err := saveBox(t, filepath.Join(dest, "missing"), "a/s.jsonl", "x\n", "x\n"); err == nil {
		t.Error("a missing transcript directory was no error")
	}
	if err := SaveBoxSession(dest, boxA, "claude", "a/s.jsonl", MaxBoxSessionFile+1, "", nil); err == nil {
		t.Error("a file over the limit was taken")
	}
}

// A link inside the transcript directory leads nowhere either: a box's files are only ever below real
// directories, its own.
func TestSaveBoxSessionFollowsNoLinkInsideTheDirectory(t *testing.T) {
	own := "intelligence-run-" + boxA
	for name, tc := range map[string]struct{ kind, file, link, target string }{
		"below the box's directory":      {"claude", "app/s.jsonl", ".claude/projects/" + own + "/app", "../../../other"},
		"the box's directory":            {"claude", "app/s.jsonl", ".claude/projects/" + own, "../../other"},
		"a kind's directory":             {"pi", "app/s.jsonl", ".pi/agent/sessions", "../../other"},
		"the first directory":            {"codex", boxRollout, ".codex", "other"},
		"an Antigravity session's":       {"antigravity", boxSession, ".intelligence/antigravity-sessions/" + own + "-" + boxSession, "../../other"},
		"another box's, from this one's": {"claude", "app/s.jsonl", ".claude/projects/" + own, "intelligence-run-" + boxSession},
	} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			link := filepath.Join(dest, tc.link)
			if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o700), os.Symlink(tc.target, link),
				os.MkdirAll(filepath.Join(filepath.Dir(link), tc.target), 0o700)); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte("words\n"))
			save := func() error {
				return SaveBoxSession(dest, boxA, tc.kind, tc.file, 6, hex.EncodeToString(sum[:]), func() (io.ReadCloser, error) {
					return io.NopCloser(strings.NewReader("words\n")), nil
				})
			}
			if err := save(); err == nil {
				t.Error("it was written through a link")
			}
			if err := filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					t.Errorf("%s was written", p)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := save(); err != nil {
				t.Errorf("without the link: %v", err)
			}
		})
	}
}

// Two saves of one session that overlap leave the longer one, whichever ends last.
func TestConcurrentSavesKeepTheLonger(t *testing.T) {
	const short, long = "one\n", "one\ntwo\n"
	for name, order := range map[string][2]string{"the shorter ends last": {short, long}, "the longer ends last": {long, short}} {
		t.Run(name, func(t *testing.T) {
			dest := t.TempDir()
			sum := sha256.Sum256([]byte(order[0]))
			if err := SaveBoxSession(dest, boxA, "claude", "app/s.jsonl", int64(len(order[0])), hex.EncodeToString(sum[:]), func() (io.ReadCloser, error) {
				_, err := saveBox(t, dest, "app/s.jsonl", order[1], order[1]) // meanwhile
				return io.NopCloser(strings.NewReader(order[0])), err
			}); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(dest, ".claude/projects/intelligence-run-"+boxA+"/app/s.jsonl")); err != nil || string(b) != long {
				t.Errorf("the file is %q (%v), want %q", b, err, long)
			}
		})
	}
	t.Run("many at once", func(t *testing.T) {
		dest := t.TempDir()
		var wg sync.WaitGroup
		for n := range 40 {
			said := strings.Repeat("a line\n", (n*17)%40+1)
			wg.Go(func() {
				if _, err := saveBox(t, dest, "app/s.jsonl", said, said); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		dir := filepath.Join(dest, ".claude/projects/intelligence-run-"+boxA+"/app")
		if b, _ := os.ReadFile(filepath.Join(dir, "s.jsonl")); len(b) != 40*len("a line\n") {
			t.Errorf("%d bytes are left of the longest", len(b))
		}
		if es, _ := os.ReadDir(dir); len(es) != 1 {
			t.Errorf("%d files are beside it", len(es)-1)
		}
	})
}

func TestSaveBoxSessionHostWritesDeviceMarker(t *testing.T) {
	dest := t.TempDir()
	const host = "devbox-20261230-abc123"
	body := "line\n"
	sum := sha256.Sum256([]byte(body))
	hexSum := hex.EncodeToString(sum[:])

	for _, tc := range []struct {
		kind, name, marker string
	}{
		{"claude", "app/s1.jsonl", ".claude/projects/intelligence-run-" + boxA + "/" + BoxDeviceFile},
		{"codex", boxRollout, ".codex/sessions/intelligence-run-" + boxA + "/" + BoxDeviceFile},
		{"pi", "app/p1.jsonl", ".pi/agent/sessions/intelligence-run-" + boxA + "/" + BoxDeviceFile},
		{"antigravity", boxSession, ".intelligence/antigravity-sessions/intelligence-run-" + boxA + "-" + boxSession + "/" + BoxDeviceFile},
	} {
		err := SaveBoxSessionHost(dest, boxA, host, tc.kind, tc.name, int64(len(body)), hexSum, func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(body)), nil
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.kind, err)
		}
		p := filepath.Join(dest, tc.marker)
		got, err := os.ReadFile(p)
		if err != nil || string(got) != host+"\n" {
			t.Errorf("%s marker %s = %q (%v), want %q", tc.kind, tc.marker, got, err, host+"\n")
		}
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s marker mode = %v (%v), want 0600", tc.kind, st.Mode(), err)
		}
	}

	// Invalid host names are refused.
	for _, bad := range []string{"../evil", "UPPER", "has space", "-leading"} {
		err := SaveBoxSessionHost(dest, boxA, bad, "claude", "app/s2.jsonl", int64(len(body)), hexSum, func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(body)), nil
		})
		if err == nil {
			t.Errorf("host %q was accepted", bad)
		}
	}

	// Symlink at .intelligence-device is refused.
	symDest := t.TempDir()
	boxDir := filepath.Join(symDest, ".claude/projects/intelligence-run-"+boxA)
	if err := os.MkdirAll(boxDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "victim")
	if err := errors.Join(os.WriteFile(outside, []byte("keep"), 0o600), os.Symlink(outside, filepath.Join(boxDir, BoxDeviceFile))); err != nil {
		t.Fatal(err)
	}
	if err := SaveBoxSessionHost(symDest, boxA, host, "claude", "app/s1.jsonl", int64(len(body)), hexSum, func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(body)), nil
	}); err == nil {
		t.Error("symlinked device marker was accepted")
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("outside file changed to %q", b)
	}
}
