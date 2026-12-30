package runner

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

const (
	sessBot     = "0123abcd-0000-4000-8000-0000000b0801"
	sessBot2    = "0123abcd-0000-4000-8000-0000000b0802"
	sessLane    = "0123abcd-0000-4000-8000-0000000b0803"
	sessLane2   = "0123abcd-0000-4000-8000-0000000b0804"
	sessTurn    = "1123abcd-0000-4000-8000-0000000b0805"
	sessTurn2   = "2123abcd-0000-4000-8000-0000000b0806"
	sessID      = "0123abcd-0000-4000-8000-0000000b0807"
	sessID2     = "3123abcd-0000-4000-8000-0000000b0808"
	claudeFile  = ".claude/projects/-work-bot/" + sessID + ".jsonl"
	codexFile   = ".codex/sessions/2026/12/29/rollout-2026-12-29T10-00-00-" + sessID + ".jsonl"
	agyFile     = ".gemini/antigravity-cli/conversations/" + sessID + ".db"
	sessContent = `{"type":"user"}` + "\n"
)

type sessionFixture struct {
	t    *testing.T
	k    *botSessions
	time time.Time
}

func newSessionFixture(t *testing.T) *sessionFixture {
	f := &sessionFixture{t: t, time: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	f.k = &botSessions{dir: filepath.Join(t.TempDir(), botSessionsDirName), now: func() time.Time { return f.time }, logf: t.Logf}
	return f
}

func (f *sessionFixture) home(files ...string) string {
	f.t.Helper()
	home := filepath.Join(f.t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		f.t.Fatal(err)
	}
	for _, p := range files {
		writeSession(f.t, filepath.Join(home, p), sessContent)
	}
	return home
}

func writeSession(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func claudeSession() BotSession {
	return BotSession{BotID: sessBot, LaneID: sessLane, TurnID: sessTurn, Provider: "claude", Model: "m", SessionID: sessID}
}

// files are the paths of the regular files under dir.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, st os.FileInfo, err error) error {
		if err == nil && !st.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return out
}

// Only the session's own files go from one container's home to the next one's, once, and nobody but the host's user
// can read them in between.
func TestABotSessionGoesFromOneContainerToTheNext(t *testing.T) {
	t.Parallel()
	for provider, files := range map[string][]string{"claude": {claudeFile}, "codex": {codexFile}, "antigravity": {agyFile, agyFile + "-wal"}} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			f := newSessionFixture(t)
			s := claudeSession()
			s.Provider = provider
			from := f.home(append([]string{".claude/.credentials.json", ".claude/settings.json", ".codex/auth.json", ".gemini/oauth_creds.json", ".env",
				".claude/projects/-work-bot/" + sessID2 + ".jsonl", ".gemini/antigravity-cli/conversations/" + sessID2 + ".db", agyFile + "-shm"}, files...)...)
			if err := f.k.keep(from, s); err != nil {
				t.Fatal(err)
			}
			if !f.k.has(s) {
				t.Fatal("it is not kept")
			}
			err := filepath.Walk(f.k.dir, func(p string, st os.FileInfo, err error) error {
				if err == nil && st.Mode().Perm()&0o077 != 0 {
					t.Errorf("%s is open to others: %v", p, st.Mode())
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			to := f.home()
			if err := f.k.put(to, s); err != nil {
				t.Fatal(err)
			}
			if got := filesUnder(t, to); strings.Join(got, " ") != strings.Join(files, " ") {
				t.Errorf("the next home has %v, want %v", got, files)
			}
			if b, err := os.ReadFile(filepath.Join(to, files[0])); err != nil || string(b) != sessContent {
				t.Errorf("%q %v", b, err)
			}
			if got := filesUnder(t, f.k.dir); len(got) != 0 {
				t.Errorf("still kept: %v", got)
			}
			if err := f.k.put(f.home(), s); !errors.Is(err, ErrNoBotSession) {
				t.Errorf("given out twice: %v", err)
			}
		})
	}
}

// A session is given out only to the turn that names it in every way, whoever guesses at another's.
func TestABotSessionIsGivenOutOnlyByItsWholeName(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	s := claudeSession()
	if err := f.k.keep(f.home(claudeFile), s); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*BotSession){
		"another bot":      func(s *BotSession) { s.BotID = sessBot2 },
		"another lane":     func(s *BotSession) { s.LaneID = sessLane2 },
		"another turn":     func(s *BotSession) { s.TurnID = sessTurn2 },
		"another session":  func(s *BotSession) { s.SessionID = sessID2 },
		"another provider": func(s *BotSession) { s.Provider = "codex" },
		"another model":    func(s *BotSession) { s.Model = "n" },
		"a path as bot":    func(s *BotSession) { s.BotID = sessBot2 + "/../" + sessBot },
		"a path as lane":   func(s *BotSession) { s.LaneID = "../" + sessBot + "/" + sessLane },
	} {
		o := s
		change(&o)
		to := f.home()
		if err := f.k.put(to, o); err == nil || len(filesUnder(t, to)) != 0 {
			t.Errorf("%s: %v, %v", name, err, filesUnder(t, to))
		}
	}
	if !f.k.has(s) {
		t.Error("a guess took it away")
	}
}

// What the agent left in its session's place is taken only if it is a file of its own, and of a size.
func TestABotSessionThatIsNoFileOfItsOwnIsNotKept(t *testing.T) {
	t.Parallel()
	secret := filepath.Join(t.TempDir(), "secret")
	writeSession(t, secret, "a host's secret")
	for name, plant := range map[string]func(t *testing.T, home, at string){
		"missing": func(*testing.T, string, string) {},
		"empty":   func(t *testing.T, _, at string) { writeSession(t, at, "") },
		"symlink": func(t *testing.T, _, at string) {
			if err := os.Symlink(secret, at); err != nil {
				t.Fatal(err)
			}
		},
		"hard link": func(t *testing.T, home, at string) {
			writeSession(t, filepath.Join(home, "other"), "x")
			if err := os.Link(filepath.Join(home, "other"), at); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, _, at string) {
			if err := syscall.Mkfifo(at, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, _, at string) {
			if err := os.Mkdir(at, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"linked directory": func(t *testing.T, _, at string) {
			dir := filepath.Dir(at)
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			elsewhere := t.TempDir()
			writeSession(t, filepath.Join(elsewhere, filepath.Base(at)), "a host's secret")
			if err := os.Symlink(elsewhere, dir); err != nil {
				t.Fatal(err)
			}
		},
		"too large": func(t *testing.T, _, at string) {
			writeSession(t, at, "x")
			if err := os.Truncate(at, maxBotSession+1); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for provider, file := range map[string]string{"claude": claudeFile, "codex": codexFile, "antigravity": agyFile} {
			t.Run(name+" "+provider, func(t *testing.T) {
				t.Parallel()
				f := newSessionFixture(t)
				s := claudeSession()
				s.Provider = provider
				old := s
				old.TurnID = sessTurn2
				if err := f.k.keep(f.home(file), old); err != nil {
					t.Fatal(err)
				}
				home := f.home()
				at := filepath.Join(home, file)
				if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
					t.Fatal(err)
				}
				plant(t, home, at)
				if err := f.k.keep(home, s); err == nil || name == "too large" && !errors.Is(err, errSessionSize) {
					t.Errorf("kept: %v", err)
				}
				if got := filesUnder(t, f.k.dir); len(got) != 0 { // the lane's older one went with it
					t.Errorf("left %v", got)
				}
			})
		}
	}
	t.Run("a log that is a link", func(t *testing.T) {
		t.Parallel()
		f := newSessionFixture(t)
		s := claudeSession()
		s.Provider = "antigravity"
		home := f.home(agyFile)
		if err := os.Symlink(secret, filepath.Join(home, agyFile+"-wal")); err != nil {
			t.Fatal(err)
		}
		if err := f.k.keep(home, s); err == nil {
			t.Error("kept without its log")
		}
	})
}

// At exactly the limit a session is kept.
func TestABotSessionAtItsSizeLimitIsKept(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	home := f.home(claudeFile)
	if err := os.Truncate(filepath.Join(home, claudeFile), maxBotSession); err != nil {
		t.Fatal(err)
	}
	if err := f.k.keep(home, claudeSession()); err != nil {
		t.Error(err)
	}
}

// Nothing is written through a link in the next container's home, or over a file there.
func TestABotSessionIsPutInWithoutFollowingLinks(t *testing.T) {
	t.Parallel()
	for name, plant := range map[string]func(home, outside string) error{
		"a linked directory": func(home, outside string) error { return os.Symlink(outside, filepath.Join(home, ".claude")) },
		"a linked file": func(home, outside string) error {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(home, claudeFile)), 0o700); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(outside, "new"), filepath.Join(home, claudeFile))
		},
		"a file": func(home, _ string) error {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(home, claudeFile)), 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(home, claudeFile), []byte("mine"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSessionFixture(t)
			if err := f.k.keep(f.home(claudeFile), claudeSession()); err != nil {
				t.Fatal(err)
			}
			home, outside := f.home(), t.TempDir()
			if err := plant(home, outside); err != nil {
				t.Fatal(err)
			}
			if err := f.k.put(home, claudeSession()); err == nil {
				t.Error("put")
			}
			if got := filesUnder(t, outside); len(got) != 0 {
				t.Errorf("wrote outside: %v", got)
			}
			if b, err := os.ReadFile(filepath.Join(home, claudeFile)); err == nil && string(b) != "mine" {
				t.Errorf("wrote over %q", b)
			}
		})
	}
}

func TestABotSessionThatChangedOnTheHostIsNotGivenOut(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(dir string) error{
		"longer": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "0"), []byte(sessContent+"more"), 0o600)
		},
		"other": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "0"), []byte(strings.ToUpper(sessContent)), 0o600)
		},
		"gone":    func(dir string) error { return os.Remove(filepath.Join(dir, "0")) },
		"no note": func(dir string) error { return os.WriteFile(filepath.Join(dir, botSessionMeta), []byte("{"), 0o600) },
		"another place": func(dir string) error {
			b, err := os.ReadFile(filepath.Join(dir, botSessionMeta))
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, botSessionMeta), []byte(strings.Replace(string(b), ".claude/projects", ".claude/../.ssh", 1)), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSessionFixture(t)
			s := claudeSession()
			if err := f.k.keep(f.home(claudeFile), s); err != nil {
				t.Fatal(err)
			}
			if err := spoil(f.k.lane(s)); err != nil {
				t.Fatal(err)
			}
			to := f.home()
			if err := f.k.put(to, s); err == nil {
				t.Error("put")
			}
			if got := filesUnder(t, to); len(got) != 0 {
				t.Errorf("left %v", got)
			}
		})
	}
}

// A removal run again keeps what it kept, though the home may be gone by then.
func TestABotSessionStaysWhenItsRemovalRunsAgain(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	s := claudeSession()
	if err := f.k.keep(f.home(claudeFile), s); err != nil {
		t.Fatal(err)
	}
	if err := f.k.keep(filepath.Join(t.TempDir(), "gone"), s); err != nil || !f.k.has(s) {
		t.Errorf("the second time: %v", err)
	}
}

// Two Codex rollouts of one session, one of them planted, tell nothing: neither is taken.
func TestACodexSessionWithTwoRolloutsIsNotKept(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	s := claudeSession()
	s.Provider = "codex"
	home := f.home(codexFile, ".codex/sessions/2026/12/28/rollout-2026-12-28T10-00-00-"+sessID+".jsonl")
	if err := f.k.keep(home, s); !errors.Is(err, errSessionFile) {
		t.Error(err)
	}
}

func TestAnUnusedBotSessionIsDeletedAfterADay(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	s, other := claudeSession(), claudeSession()
	other.LaneID = sessLane2
	if err := f.k.keep(f.home(claudeFile), s); err != nil {
		t.Fatal(err)
	}
	f.time = f.time.Add(time.Hour)
	if err := f.k.keep(f.home(claudeFile), other); err != nil {
		t.Fatal(err)
	}
	writeSession(t, filepath.Join(f.k.dir, ".tmp-left", "0"), "by a host client that ended")
	f.time = f.time.Add(23*time.Hour - time.Second)
	f.k.sweep()
	if !f.k.has(s) || !f.k.has(other) || len(filesUnder(t, f.k.dir)) != 4 {
		t.Fatalf("a second early: %v", filesUnder(t, f.k.dir))
	}
	f.time = f.time.Add(time.Second)
	if err := f.k.put(f.home(), s); !errors.Is(err, ErrNoBotSession) { // before the sweep comes
		t.Errorf("given out after a day: %v", err)
	}
	f.k.sweep()
	if f.k.has(s) || !f.k.has(other) {
		t.Error("after a day")
	}
}

func TestDroppingABotSession(t *testing.T) {
	t.Parallel()
	f := newSessionFixture(t)
	s := claudeSession()
	if err := f.k.keep(f.home(claudeFile), s); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.k.drop(s.BotID, s.LaneID, sessTurn2), f.k.drop(sessBot2, s.LaneID, ""), f.k.drop(s.BotID, sessLane2, "")); err != nil {
		t.Fatal(err)
	}
	if !f.k.has(s) {
		t.Fatal("dropped for another turn, bot or lane")
	}
	if err := f.k.drop("..", s.LaneID, ""); err == nil {
		t.Error("a path was dropped")
	}
	if err := f.k.drop(s.BotID, s.LaneID, s.TurnID); err != nil || f.k.has(s) {
		t.Errorf("not dropped: %v", err)
	}
}

// The removal of a turn's container keeps its session, if it was asked to, once the container is stopped, and the next
// turn's container of the same bot gets it. By then the first container is gone and its credential revoked.
func TestARemovalKeepsItsTurnsSession(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var calls []string
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		calls = append(calls, r.URL.Path)
		mu.Unlock()
		out := map[string]any{}
		if strings.HasSuffix(r.URL.Path, "/credentials") {
			out = map[string]any{"token": "irt_" + in["container_id"].(string), "generation": 0, "hard_expires_at": time.Now().Add(24 * time.Hour)}
		} else if strings.HasSuffix(r.URL.Path, "/gateway-tokens") {
			out = map[string]any{"token": "igt_test", "expires_at": time.Now().Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(hs.Close)
	state, err := os.MkdirTemp("", "ib")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	eng := &startEngine{up: map[int]bool{0: true}, running: map[string]bool{}}
	m, err := NewManager(HostConfig{StateDir: state, Server: hs.URL, Key: func() (string, error) { return "hk_test", nil },
		Engine: eng, Network: &startNetwork{}, Policy: netfw.GatewayPolicy(netip.AddrFrom4([4]byte{203, 0, 113, 9})),
		Heartbeat: time.Hour, StopGrace: time.Second, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	start := func(turn, bot string) string {
		t.Helper()
		if _, err := m.Create(t.Context(), CreateSpec{RunID: turn, BotID: bot, Image: "ghcr.io/acme/intelligence-runtime@sha256:" + strings.Repeat("1", 64),
			Branch: "bot", NoPaseo: true}); err != nil {
			t.Fatal(err)
		}
		dir, err := m.BotDir(turn)
		if err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(filepath.Dir(dir), "home")
		if err := os.MkdirAll(home, 0o700); err != nil { // as the container does
			t.Fatal(err)
		}
		return home
	}
	remove := func(turn string) {
		t.Helper()
		if _, err := m.Remove(t.Context(), turn, false); err != nil {
			t.Fatal(err)
		}
	}
	s := claudeSession()
	home := start(sessTurn, sessBot)
	writeSession(t, filepath.Join(home, claudeFile), sessContent)
	writeSession(t, filepath.Join(home, ".claude/.credentials.json"), "a login")
	other := s
	other.BotID = sessBot2
	if err := m.KeepBotSession(other); !errors.Is(err, ErrNoRun) {
		t.Errorf("another bot's name on the turn: %v", err)
	}
	if kept, _ := m.BotSessionKept(s); kept {
		t.Error("kept before its container went")
	}
	if err := m.KeepBotSession(s); err != nil {
		t.Fatal(err)
	}
	remove(sessTurn)
	if kept, why := m.BotSessionKept(s); !kept {
		t.Fatalf("not kept: %s", why)
	}
	mu.Lock()
	if last := calls[len(calls)-1]; !strings.Contains(strings.Join(calls, " "), "revoke") {
		t.Errorf("its credential is not revoked: %v (last %s)", calls, last)
	}
	mu.Unlock()
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("its directory is still there: %v", err)
	}
	if err := m.Resume(t.Context()); err != nil { // the state directory has more than runs now
		t.Error(err)
	}

	stranger := start(sessTurn2, sessBot2)
	if err := m.PutBotSession(sessTurn2, s); !errors.Is(err, ErrNoRun) || len(filesUnder(t, filepath.Join(stranger, ".claude"))) != 0 {
		t.Errorf("another bot's turn got it: %v", err)
	}
	remove(sessTurn2) // asked to keep nothing
	next := start(sessID2, sessBot)
	if err := m.PutBotSession(sessID2, s); err != nil {
		t.Fatal(err)
	}
	if got := filesUnder(t, next); !slices.Contains(got, claudeFile) || slices.Contains(got, ".claude/.credentials.json") {
		t.Errorf("the next home has %v", got)
	}

	// One that cannot be kept says why, once, and the container goes all the same.
	lost := s
	lost.TurnID = sessID2
	if err := os.Remove(filepath.Join(next, claudeFile)); err != nil {
		t.Fatal(err)
	}
	if err := m.KeepBotSession(lost); err != nil {
		t.Fatal(err)
	}
	remove(sessID2)
	if kept, why := m.BotSessionKept(lost); kept || why != "file_missing" {
		t.Errorf("kept %v, %q", kept, why)
	}
}

// A server from before session refuses it as unknown: the turn still ends, with all else it knows.
func TestFinishBotTurnFallsBackForAServerWithoutSessions(t *testing.T) {
	t.Parallel()
	m, bodies, _ := finishServer(t, func(w http.ResponseWriter, body string) {
		if strings.Contains(body, `"session"`) {
			http.Error(w, `{"message":"unknown field session"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	f := placedFinish
	f.Session = &BotTurnSession{ID: sessID, ContextTokens: 1000, ContextWindow: 200000}
	if err := m.FinishBotTurn(t.Context(), botTurnRun, f); err != nil {
		t.Fatal(err)
	}
	if got := bodies(); len(got) != 2 || !strings.Contains(got[0], `"session":{"id":"`+sessID+`","contextTokens":1000,"contextWindow":200000}`) || got[1] != placedBody {
		t.Errorf("bodies = %v", got)
	}
}
