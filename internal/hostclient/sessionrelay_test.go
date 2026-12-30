package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// relayServer takes what a box sends and says that a permanent host has it, but for the refused paths.
type relayServer struct {
	mu     sync.Mutex
	got    map[string]string
	refuse map[string]bool
	off    bool
}

func (s *relayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodPut {
		f, _ := ParseSessionFile(r.Header.Get(SessionFileHeader))
		b, _ := io.ReadAll(r.Body)
		s.got[f.Kind+" "+f.Path] = string(b)
		_, _ = w.Write([]byte("{}"))
		return
	}
	var ask struct{ Files []SessionFile }
	_ = json.NewDecoder(r.Body).Decode(&ask)
	o := SessionOffer{On: !s.off, States: []string{}}
	for _, f := range ask.Files {
		b, ok := s.got[f.Kind+" "+f.Path]
		switch {
		case s.refuse[f.Path]:
			o.States = append(o.States, SessionRefused)
		case ok && int64(len(b)) >= f.Bytes:
			o.States = append(o.States, SessionSaved)
		default:
			o.States = append(o.States, SessionWanted)
		}
	}
	_ = json.NewEncoder(w).Encode(o)
}

func boxRelay(t *testing.T) (*SessionRelay, *relayServer) {
	t.Helper()
	s := &relayServer{got: map[string]string{}, refuse: map[string]bool{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &SessionRelay{Home: t.TempDir(), Poll: time.Millisecond,
		Link: &HandoverLink{Server: srv.URL, Key: func(context.Context) (string, error) { return "k", nil }}}, s
}

const (
	relayUUID    = "bbbbbbbb-0000-4000-8000-000000000002"
	relayRollout = "rollout-2026-12-01T10-00-00-cccccccc-0000-4000-8000-000000000003.jsonl"
)

// A box sends its session files and nothing else: no link, whatever it leads to, and no other file.
func TestARelaySendsOnlySessionFiles(t *testing.T) {
	t.Parallel()
	r, s := boxRelay(t)
	for _, name := range []string{".claude/projects/app/s.jsonl", ".claude/projects/app/journal.jsonl", ".claude/projects/app/tool-results/t.jsonl", ".claude/projects/app/s.txt",
		".codex/archived_sessions/" + relayRollout, ".codex/sessions/2026/12/01/notes.jsonl", ".pi/agent/sessions/app/p.jsonl",
		".gemini/antigravity-cli/brain/" + relayUUID + "/.system_generated/logs/transcript_full.jsonl",
		".gemini/antigravity-cli/brain/" + relayUUID + "/.system_generated/logs/transcript.jsonl",
		".intelligence/antigravity-sessions/intelligence-run-" + relayUUID + "-aaaaaaaa-0000-4000-8000-000000000001/.system_generated/logs/transcript_full.jsonl",
		".codex/auth.json"} {
		sessionFile(t, r.Home, name)
	}
	secret := sessionFile(t, t.TempDir(), "secret.jsonl")
	app := filepath.Join(r.Home, ".claude/projects/app")
	if err := errors.Join(os.Symlink(secret, filepath.Join(app, "out.jsonl")), os.Symlink(filepath.Join(r.Home, ".codex/auth.json"), filepath.Join(app, "in.jsonl")),
		os.Symlink(filepath.Dir(secret), filepath.Join(r.Home, ".claude/projects/dir"))); err != nil {
		t.Fatal(err)
	}
	res, on := r.Final(t.Context())
	var got []string
	for k := range s.got {
		got = append(got, k)
	}
	slices.Sort(got)
	want := []string{"antigravity aaaaaaaa-0000-4000-8000-000000000001", "antigravity " + relayUUID, "claude app/s.jsonl", "codex " + relayRollout, "pi app/p.jsonl"}
	if !slices.Equal(got, want) || !on || res.Outcome != SessionsSent || res.Detail != "5 session files saved on a permanent host" {
		t.Errorf("sent %q, want %q; %+v", got, want, res)
	}
}

func TestARelaysLastWord(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(t *testing.T, r *SessionRelay, s *relayServer)
		want SessionUploadResult
		off  bool
	}{
		"no files": {func(*testing.T, *SessionRelay, *relayServer) {}, SessionUploadResult{Outcome: SessionsFailed, Detail: "no session files were found on the box", NoSessionFiles: true}, false},
		"an empty file": {func(t *testing.T, r *SessionRelay, _ *relayServer) {
			if err := os.Truncate(sessionFile(t, r.Home, ".pi/agent/sessions/a/s.jsonl"), 0); err != nil {
				t.Fatal(err)
			}
		}, SessionUploadResult{Outcome: SessionsSent, Detail: "the box's session files are empty"}, false},
		"one refused, one too large": {func(t *testing.T, r *SessionRelay, s *relayServer) {
			sessionFile(t, r.Home, ".pi/agent/sessions/a/s.jsonl")
			sessionFile(t, r.Home, ".pi/agent/sessions/a/refused.jsonl")
			s.refuse["a/refused.jsonl"] = true
			if err := os.Truncate(sessionFile(t, r.Home, ".pi/agent/sessions/a/large.jsonl"), runner.MaxBoxSessionFile+1); err != nil { // sparse
				t.Fatal(err)
			}
		}, SessionUploadResult{Outcome: SessionsFailed, Detail: "some session files are over a limit, behind a link or not named as one", LeftOut: 2}, false},
		"off": {func(t *testing.T, r *SessionRelay, s *relayServer) { s.off = true }, SessionUploadResult{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, s := boxRelay(t)
			tc.set(t, r, s)
			if res, on := r.Final(t.Context()); res != tc.want || on == tc.off {
				t.Errorf("%+v %v, want %+v", res, on, tc.want)
			}
		})
	}
}

// A rollout that Codex compressed is sent as Codex wrote it, under the name it had, so it takes the place
// of the shorter copy from before; a live one is what Codex still writes, so it wins.
func TestARelayUnpacksCompressedRollouts(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("zstd"); err != nil {
		t.Skip("no zstd")
	}
	r, s := boxRelay(t)
	p := sessionFile(t, r.Home, ".codex/sessions/2026/12/01/"+relayRollout)
	if err := os.WriteFile(p, []byte("one\ntwo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("zstd", "-q", "--rm", p).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for range 2 {
		if err := r.Pass(t.Context()); err != nil || s.got["codex "+relayRollout] != "one\ntwo\n" {
			t.Fatalf("%v, sent %q", err, s.got)
		}
	}
	if err := os.WriteFile(p, []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Pass(t.Context()); err != nil || s.got["codex "+relayRollout] != "one\ntwo\nthree\n" || len(s.got) != 1 {
		t.Fatalf("%v, sent %q", err, s.got)
	}
	// one that Codex has not written whole yet
	other := strings.Replace(relayRollout, "cccc", "dddd", 1)
	at := filepath.Join(filepath.Dir(p), other)
	if err := os.WriteFile(at+".zst", []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, _ := r.Final(t.Context()); res.Outcome != SessionsFailed || res.LeftOut != 0 {
		t.Errorf("one that does not unpack: %+v", res)
	}
	if err := errors.Join(os.Remove(at+".zst"), os.WriteFile(at, []byte("whole\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("zstd", "-q", "--rm", at).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if res, _ := r.Final(t.Context()); res.Outcome != SessionsSent || s.got["codex "+other] != "whole\n" {
		t.Errorf("once it is whole: %+v, sent %q", res, s.got)
	}
}

// A session directory that is a link, or below one, is not looked into, even within the home: what is
// there may be anything. It is said, as no try can save it. A real directory beside it is sent.
func TestARelayFollowsNoLinkedDirectory(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ link, below string }{
		"claude":                {".claude/projects", "app/s.jsonl"},
		"claude's parent":       {".claude", "projects/app/s.jsonl"},
		"codex":                 {".codex/sessions", "2026/12/01/" + relayRollout},
		"codex's archive":       {".codex/archived_sessions", relayRollout},
		"pi":                    {".pi/agent/sessions", "app/s.jsonl"},
		"antigravity":           {".gemini/antigravity-cli/brain", relayUUID + "/.system_generated/logs/transcript_full.jsonl"},
		"antigravity's exports": {runner.AntigravityTranscriptRoot, "intelligence-run-" + relayUUID + "-" + relayUUID + "/.system_generated/logs/transcript_full.jsonl"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, s := boxRelay(t)
			sessionFile(t, r.Home, filepath.Join("private", tc.below))
			beside := ".pi/agent/sessions/app/real.jsonl"
			if name == "pi" {
				beside = ".claude/projects/app/real.jsonl"
			}
			sessionFile(t, r.Home, beside)
			link := filepath.Join(r.Home, tc.link)
			up, err := filepath.Rel(filepath.Dir(link), filepath.Join(r.Home, "private"))
			if err := errors.Join(err, os.MkdirAll(filepath.Dir(link), 0o700), os.Symlink(up, link)); err != nil {
				t.Fatal(err)
			}
			res, _ := r.Final(t.Context())
			if len(s.got) != 1 {
				t.Errorf("sent %q, want only the real one", s.got)
			}
			if res.Outcome != SessionsFailed || res.LeftOut == 0 {
				t.Errorf("%+v", res)
			}
		})
	}
}

// What cannot be read now may be the next time: the box says that it failed, not that the file never can
// be saved, and a later try sends it. A file over the limit beside it does not change that.
func TestARelayTriesAgainWhatItCouldNotRead(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for name, dir := range map[string]bool{"a file": false, "a directory": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, s := boxRelay(t)
			sessionFile(t, r.Home, ".pi/agent/sessions/a/good.jsonl")
			p := sessionFile(t, r.Home, ".pi/agent/sessions/b/s.jsonl")
			mode := os.FileMode(0o600)
			if dir {
				p, mode = filepath.Dir(p), 0o700
			}
			large := sessionFile(t, r.Home, ".pi/agent/sessions/a/large.jsonl")
			if err := errors.Join(os.Truncate(large, runner.MaxBoxSessionFile+1), os.Chmod(p, 0)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(p, mode) })
			if err := r.Pass(t.Context()); err == nil || strings.Contains(err.Error(), "s.jsonl") {
				t.Errorf("a pass that could not read one says %v", err)
			}
			if res, _ := r.Final(t.Context()); res.Outcome != SessionsFailed || res.LeftOut != 0 || len(s.got) != 1 {
				t.Fatalf("%+v, sent %d", res, len(s.got))
			}
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
			if res, _ := r.Final(t.Context()); res.LeftOut != 1 || len(s.got) != 2 { // only the large one is left
				t.Fatalf("once it can be read: %+v, sent %d", res, len(s.got))
			}
			if err := os.Remove(large); err != nil {
				t.Fatal(err)
			}
			if res, _ := r.Final(t.Context()); res.Outcome != SessionsSent {
				t.Errorf("at last: %+v", res)
			}
		})
	}
}
