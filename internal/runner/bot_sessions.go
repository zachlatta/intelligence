package runner

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Bot sessions (docs/bots.md, V2 container turns). Each turn of a container bot has a container of its own, which goes
// with the turn. What lets the next turn go on where it ended is its provider's session: the file (for Antigravity
// a database and its log) in which the provider's CLI keeps the conversation. The host keeps the one of a lane's last
// turn, if the server asks for it as the container goes, and puts it in the container of the lane's next turn.
//
// They are kept in botSessionsDirName of the state directory, which no container has: <bot>/<lane>/, for the host's user
// alone, with meta.json saying whose it is. The agent wrote the files, so nothing in them is believed: they are found
// by names that the host makes of ids it has checked, taken out and put in without following a link, only a regular
// file with one link, and within a size. Nothing else of the container's home is looked at. One is given out once, to
// the turn the server names it for, and is gone then, or when a newer one comes, or after BotSessionTTL.
const (
	botSessionsDirName = "bot-sessions"
	botSessionMeta     = "meta.json"
	maxBotSession      = 64 << 20 // all the files of one
	botSessionSweep    = 10 * time.Minute
)

// BotSessionTTL is how long a host keeps a session that no turn goes on with. The server reckons with it too.
const BotSessionTTL = 24 * time.Hour

// BotSession names a kept session: whose it is, and what may go on with it.
type BotSession struct {
	BotID     string `json:"botId"`
	LaneID    string `json:"laneId"`
	TurnID    string `json:"turnId"` // the turn that ended with it
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	SessionID string `json:"sessionId"` // the provider's own id
}

// Validate refuses a name that is not made of ids: a path is made of it.
func (s BotSession) Validate() error {
	for _, id := range []string{s.BotID, s.LaneID, s.TurnID, s.SessionID} {
		if !runIDRE.MatchString(id) {
			return errors.New("a bot's session needs the lower-case UUIDs of its bot, lane, turn and session")
		}
	}
	if !slices.Contains([]string{"claude", "codex", "antigravity"}, s.Provider) {
		return fmt.Errorf("no session of provider %.40q is kept", s.Provider)
	}
	return nil
}

var (
	// ErrNoBotSession: the host does not have the session, or no longer.
	ErrNoBotSession = errors.New("the host has no such session")
	errSessionSize  = fmt.Errorf("the session is over %d MiB", maxBotSession>>20)
	errSessionFile  = errors.New("the session's file is missing, or is not a regular file of its own")
)

type keptSession struct {
	BotSession
	KeptAt time.Time         `json:"keptAt"`
	Files  []keptSessionFile `json:"files"`
}

type keptSessionFile struct {
	Path   string `json:"path"` // under HOME; its copy is named for its place in Files
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

var (
	claudeBotProject   = []string{".claude", "projects", strings.ReplaceAll(BotWorkDir, "/", "-")}
	codexSessionsDir   = []string{".codex", "sessions"}
	antigravitySession = []string{".gemini", "antigravity-cli", "conversations"}
	fourDigits         = regexp.MustCompile(`^\d{4}$`)
	twoDigits          = regexp.MustCompile(`^\d{2}$`)
)

// sessionPlace is the directory, from HOME, of a session's file named name, or false for a name that is not one's.
func sessionPlace(provider, id, name string) ([]string, bool) {
	switch provider {
	case "claude":
		return claudeBotProject, name == id+".jsonl"
	case "codex":
		day := codexRolloutDay(name)
		return append(slices.Clone(codexSessionsDir), strings.Split(day, "/")...), day != "" && strings.HasSuffix(name, "-"+id+".jsonl")
	case "antigravity":
		return antigravitySession, name == id+".db" || name == id+".db-wal"
	}
	return nil, false
}

// sessionNames are the names of session id's files under home, the first of which it cannot be without.
func sessionNames(home, provider, id string) ([]string, error) {
	switch provider {
	case "claude":
		return []string{id + ".jsonl"}, nil
	case "antigravity":
		return []string{id + ".db", id + ".db-wal"}, nil
	}
	// Codex names a rollout for when it began, which nothing else tells.
	var found []string
	years, err := namesIn(home, codexSessionsDir, fourDigits)
	for _, y := range years {
		months, merr := namesIn(home, append(slices.Clone(codexSessionsDir), y), twoDigits)
		err = errors.Join(err, merr)
		for _, m := range months {
			days, derr := namesIn(home, append(slices.Clone(codexSessionsDir), y, m), twoDigits)
			err = errors.Join(err, derr)
			for _, d := range days {
				names, nerr := namesIn(home, append(slices.Clone(codexSessionsDir), y, m, d), codexRolloutName)
				err = errors.Join(err, nerr)
				for _, n := range names {
					if strings.HasSuffix(n, "-"+id+".jsonl") && codexRolloutDay(n) == path.Join(y, m, d) {
						found = append(found, n)
					}
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if len(found) != 1 {
		return nil, errSessionFile
	}
	return found, nil
}

// maxSessionNames bounds how much of a directory of the agent's is read.
const maxSessionNames = 10_000

// namesIn are the names matching re in the directory way leads to under home, none when it is missing.
func namesIn(home string, way []string, re *regexp.Regexp) ([]string, error) {
	fd, err := openHomeDir(home, way)
	if err != nil || fd < 0 {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), way[len(way)-1])
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(maxSessionNames)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) == maxSessionNames {
		return nil, errors.New("too many session files")
	}
	return slices.DeleteFunc(names, func(n string) bool { return !re.MatchString(n) }), nil
}

type botSessions struct {
	dir  string
	now  func() time.Time
	logf func(string, ...any)
	mu   sync.Mutex
}

func (k *botSessions) lane(s BotSession) string { return filepath.Join(k.dir, s.BotID, s.LaneID) }

// scratch makes a new directory in k's, for what is not yet, or no longer, a lane's.
func (k *botSessions) scratch() (string, error) {
	if err := os.MkdirAll(k.dir, 0o700); err != nil {
		return "", err
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	dir := filepath.Join(k.dir, ".tmp-"+hex.EncodeToString(b[:]))
	return dir, os.Mkdir(dir, 0o700)
}

// keep takes session s out of home, in the place of the one its lane had. When it cannot, an older one of the lane goes
// all the same, but s kept before (its container's removal is run again) stays.
func (k *botSessions) keep(home string, s BotSession) (err error) {
	if err := s.Validate(); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	defer func() {
		if err != nil {
			if old, rerr := k.read(s); rerr != nil || old.BotSession != s {
				err = errors.Join(err, os.RemoveAll(k.lane(s)))
			} else {
				err = nil
			}
		}
	}()
	names, err := sessionNames(home, s.Provider, s.SessionID)
	if err != nil {
		return err
	}
	tmp, err := k.scratch()
	defer func() { _ = os.RemoveAll(tmp) }()
	if err != nil {
		return err
	}
	out := keptSession{BotSession: s, KeptAt: k.now().UTC()}
	room := int64(maxBotSession)
	for i, name := range names {
		way, ok := sessionPlace(s.Provider, s.SessionID, name)
		if !ok {
			return errSessionFile
		}
		f, err := takeSessionFile(home, way, name, filepath.Join(tmp, fmt.Sprint(len(out.Files))), room)
		if err != nil {
			return err
		}
		if i == 0 && (f == nil || f.Bytes == 0) {
			return errSessionFile
		}
		if f == nil {
			continue
		}
		room -= f.Bytes
		out.Files = append(out.Files, *f)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, botSessionMeta), b, 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(k.lane(s)), 0o700); err != nil {
		return err
	}
	if err := os.RemoveAll(k.lane(s)); err != nil {
		return err
	}
	return os.Rename(tmp, k.lane(s))
}

// takeSessionFile copies name in the directory way leads to under home to the new file to. It answers nil when there is none.
func takeSessionFile(home string, way []string, name, to string, room int64) (*keptSessionFile, error) {
	fd, err := openHomeDir(home, way)
	if err != nil || fd < 0 {
		return nil, err
	}
	in, size, err := openRegularAt(fd, name)
	_ = unix.Close(fd)
	if err != nil {
		return nil, err
	}
	if in == nil {
		if err := lstatHome(home, way, name); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, errSessionFile // a link, or no file
	}
	defer func() { _ = in.Close() }()
	if size > room {
		return nil, errSessionSize
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	n, sum, err := copySum(out, in, size)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("read %d of the session's %d bytes", n, size)
	}
	if err != nil {
		return nil, err
	}
	return &keptSessionFile{Path: path.Join(append(slices.Clone(way), name)...), Bytes: n, SHA256: sum}, nil
}

func lstatHome(home string, way []string, name string) error {
	_, err := os.Lstat(filepath.Join(append(append([]string{home}, way...), name)...))
	return err
}

func copySum(out io.Writer, in io.Reader, size int64) (int64, string, error) {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, size))
	return n, hex.EncodeToString(h.Sum(nil)), err
}

func (k *botSessions) read(s BotSession) (keptSession, error) { return readKept(k.lane(s)) }

func readKept(dir string) (keptSession, error) {
	var out keptSession
	b, err := os.ReadFile(filepath.Join(dir, botSessionMeta))
	if errors.Is(err, fs.ErrNotExist) {
		return out, ErrNoBotSession
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, fmt.Errorf("the kept session's %s: %w", botSessionMeta, err)
	}
	return out, nil
}

func (k *botSessions) has(s BotSession) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	old, err := k.read(s)
	return s.Validate() == nil && err == nil && old.BotSession == s
}

// put moves s into home, a container's in which no agent has run, and keeps it no more, whether or not it got there
// whole. It answers ErrNoBotSession when what the lane has is not s in every way, or is too old.
func (k *botSessions) put(home string, s BotSession) (err error) {
	if err := s.Validate(); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	kept, err := k.read(s)
	if err != nil {
		return err
	}
	if kept.BotSession != s || k.old(kept) || len(kept.Files) == 0 {
		return ErrNoBotSession
	}
	// Out of its lane first: whatever happens from here on, no other turn gets it.
	tmp, err := k.scratch()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	from := filepath.Join(tmp, "s")
	if err := os.Rename(k.lane(s), from); err != nil {
		return err
	}
	for i, f := range kept.Files {
		way, ok := sessionPlace(s.Provider, s.SessionID, path.Base(f.Path))
		if !ok || path.Join(append(slices.Clone(way), path.Base(f.Path))...) != f.Path {
			return errSessionFile
		}
		if err := giveSessionFile(filepath.Join(from, fmt.Sprint(i)), home, way, f); err != nil {
			return err
		}
	}
	return nil
}

// giveSessionFile writes the copy at from as the new file f of home, making its directories, following no link.
func giveSessionFile(from, home string, way []string, f keptSessionFile) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	fd, err := openHomeDir(home, nil)
	if err != nil {
		return err
	}
	if fd < 0 {
		return errors.New("the container has no home")
	}
	for _, name := range way {
		if err := unix.Mkdirat(fd, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			_ = unix.Close(fd)
			return err
		}
		next, err := openDirAt(fd, name)
		_ = unix.Close(fd)
		if err != nil {
			return err
		}
		fd = next
	}
	defer func() { _ = unix.Close(fd) }()
	name := path.Base(f.Path)
	file, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	out := os.NewFile(uintptr(file), name)
	n, sum, err := copySum(out, in, f.Bytes+1)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && (n != f.Bytes || sum != f.SHA256) {
		err = errors.New("the kept session is not as it was kept")
	}
	if err != nil {
		_ = unix.Unlinkat(fd, name, 0)
	}
	return err
}

// drop deletes what bot's lane has, but with a turn only if it is that turn's.
func (k *botSessions) drop(bot, lane, turn string) error {
	if !runIDRE.MatchString(bot) || !runIDRE.MatchString(lane) {
		return errors.New("dropping a session needs its bot and lane")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s := BotSession{BotID: bot, LaneID: lane}
	if turn != "" {
		if old, err := k.read(s); err == nil && old.TurnID != turn {
			return nil
		}
	}
	return os.RemoveAll(k.lane(s))
}

func (k *botSessions) old(s keptSession) bool {
	age := k.now().Sub(s.KeptAt)
	return age >= BotSessionTTL || age < -time.Hour // a clock set back a long way says nothing
}

// sweep deletes what is too old, cannot be read, or was left by a host client that ended in between.
func (k *botSessions) sweep() {
	k.mu.Lock()
	defer k.mu.Unlock()
	bots, err := os.ReadDir(k.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			k.logf("runner: the bots' kept sessions: %v", err)
		}
		return
	}
	for _, b := range bots {
		dir := filepath.Join(k.dir, b.Name())
		lanes, err := os.ReadDir(dir)
		if err != nil || !runIDRE.MatchString(b.Name()) {
			err = os.RemoveAll(dir)
		}
		left := len(lanes)
		for _, l := range lanes {
			if s, rerr := readKept(filepath.Join(dir, l.Name())); rerr != nil || k.old(s) {
				err = errors.Join(err, os.RemoveAll(filepath.Join(dir, l.Name())))
				left--
			}
		}
		if left == 0 {
			_ = os.Remove(dir)
		}
		if err != nil {
			k.logf("runner: deleting old kept sessions: %v", err)
		}
	}
}

// sweepBotSessions sweeps now and then until Close, apart from the background work that ends by itself (bgDone).
func (m *Manager) sweepBotSessions() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bg.Err() != nil {
		return
	}
	m.sweeping.Go(func() {
		t := time.NewTicker(botSessionSweep)
		defer t.Stop()
		for {
			m.sessions.sweep()
			select {
			case <-m.bg.Done():
				return
			case <-t.C:
			}
		}
	})
}

// KeepBotSession has the removal of s's turn's container keep s, once the container has stopped.
func (m *Manager) KeepBotSession(s BotSession) error {
	if err := s.Validate(); err != nil {
		return err
	}
	r := m.get(s.TurnID)
	if r == nil || r.st.BotID != s.BotID {
		return ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.KeepSession = &s
	return m.save(r)
}

// BotSessionKept says whether the host has s, and if it lately failed to keep it, why.
func (m *Manager) BotSessionKept(s BotSession) (bool, string) {
	m.mu.Lock()
	why := m.sessionsLost[s.TurnID]
	delete(m.sessionsLost, s.TurnID)
	m.mu.Unlock()
	return m.sessions.has(s), why
}

// PutBotSession moves the kept session s into the container of turn, which no agent has run in yet.
func (m *Manager) PutBotSession(turn string, s BotSession) error {
	r := m.get(turn)
	if r == nil || r.st.BotID != s.BotID {
		return ErrNoRun
	}
	return m.sessions.put(filepath.Join(r.dir, "work", "home"), s)
}

// DropBotSession deletes what the host keeps for bot's lane: with a turn, only if it is that turn's.
func (m *Manager) DropBotSession(bot, lane, turn string) error {
	return m.sessions.drop(bot, lane, turn)
}

// keepBotSession is teardown's part: r's container has stopped, and its home is still there. The caller holds r.mu. A
// failure is noted for the server (BotSessionKept): the removal goes on, and the next turn starts anew.
func (m *Manager) keepBotSession(r *run) {
	if r.st.KeepSession == nil {
		return
	}
	err := m.sessions.keep(filepath.Join(r.dir, "work", "home"), *r.st.KeepSession)
	if err == nil {
		return
	}
	m.cfg.Logf("runner: bot turn %s: its session is not kept: %v", r.st.RunID, err)
	why := "not_kept"
	switch {
	case errors.Is(err, errSessionSize):
		why = "too_large"
	case errors.Is(err, errSessionFile):
		why = "file_missing"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionsLost == nil || len(m.sessionsLost) > 1000 {
		m.sessionsLost = map[string]string{}
	}
	m.sessionsLost[r.st.RunID] = why
}
