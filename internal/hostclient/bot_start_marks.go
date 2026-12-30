package hostclient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// BotStartMarks keeps, across restarts of the host client, which bot_turn_start commands may have given
// their turn to an agent. A command that a restart cut off is delivered again, and when that delivery
// fails before any agent, only the mark says whether an earlier one got further (NeverGiven).
//
// A mark is an empty file on disk before each request that can give an agent the turn. The delivery that
// made it takes it back only with proof that no agent has the turn. Deliveries of one command never run
// together: Runner sees to that. Whatever cannot be read or written claims nothing.
type BotStartMarks struct {
	Dir string // on disk that outlives the host client
}

const (
	botStartMarkSuffix = ".given"
	// botStartsSince is a file as old as the store. A command from before it may have been delivered to a
	// host client that made no marks, or its mark may have been lost with the directory.
	botStartsSince = "since"
	// botStartsMargin is by how much a command must be newer than the store: longer than one takes to get here.
	botStartsMargin = time.Minute
	// botStartMarkKept is far longer than a command is delivered for (the server's startTTL, minutes).
	botStartMarkKept = 7 * 24 * time.Hour
)

// Open makes the store if there is none, and drops its old marks. The host client calls it as it starts, so
// that the store is older than the commands it is asked about.
func (m *BotStartMarks) Open() error {
	if m.Dir == "" {
		return errors.New("no directory for the marks of bot starts")
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return err
	}
	if _, err := createMark(filepath.Join(m.Dir, botStartsSince)); err != nil {
		return err
	}
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), botStartMarkSuffix) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > botStartMarkKept {
			_ = os.Remove(filepath.Join(m.Dir, e.Name()))
		}
	}
	return nil
}

// mark is the file of command id: a checksum, so that no id leads out of the directory.
func (m *BotStartMarks) mark(id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(m.Dir, hex.EncodeToString(sum[:])+botStartMarkSuffix)
}

// NeverGiven is whether certainly no delivery of cmd, this one included, gave an agent the turn.
func (m *BotStartMarks) NeverGiven(cmd Command) bool {
	if m == nil || m.Dir == "" || cmd.ID == "" {
		return false
	}
	if _, err := os.Lstat(m.mark(cmd.ID)); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			log.Printf("bot start %s: whether an earlier delivery gave an agent the turn is unknown: %v", cmd.ID, err)
		}
		return false
	}
	since, err := os.Stat(filepath.Join(m.Dir, botStartsSince))
	if err != nil {
		log.Printf("bot start %s: whether an earlier delivery gave an agent the turn is unknown: %v", cmd.ID, err)
		return false
	}
	if cmd.Attempt == 1 {
		return true
	}
	if cmd.CreatedAt.IsZero() {
		return false
	}
	created := cmd.CreatedAt // on this host's clock, as in stopRunAgents
	if !cmd.ServerTime.IsZero() {
		created = cmd.received.Add(-cmd.ServerTime.Sub(cmd.CreatedAt))
	}
	return created.After(since.ModTime().Add(botStartsMargin))
}

// command is this delivery's hold on the mark of command id. A nil one, of a host that keeps no marks,
// does nothing.
func (m *BotStartMarks) command(id string) *botStartMark {
	if m == nil {
		return nil
	}
	return &botStartMark{store: m, id: id}
}

type botStartMark struct {
	store  *BotStartMarks
	id     string
	own    bool // this delivery made the mark, and nothing it was made for is in doubt
	failed bool // it could not be made
}

// set makes the mark, just before a request that can give an agent the turn. When it fails, that request
// must not be made: a later delivery would not know of it.
func (b *botStartMark) set() error {
	if b == nil {
		return nil
	}
	b.own = false
	err := errors.New("the command has no id")
	if b.id != "" {
		if err = b.store.Open(); err == nil {
			b.own, err = createMark(b.store.mark(b.id))
		}
	}
	if err != nil {
		b.failed = true
		return &markError{err}
	}
	return nil
}

// takeBack removes the mark, once no agent can have the turn from the request it was made for. One that was
// there before stays: an earlier delivery, or an earlier request of this one, may have given it.
func (b *botStartMark) takeBack() {
	if b == nil || !b.own {
		return
	}
	b.own = false
	if err := os.Remove(b.store.mark(b.id)); err != nil {
		log.Printf("bot start %s gave no agent the turn, but its mark stays: %v", b.id, err)
	}
}

// markError is why a start's mark could not be made, so that no agent was asked for.
type markError struct{ error }

func (e *markError) Error() string {
	return "noting on disk that the turn is given to an agent: " + e.error.Error()
}
func (e *markError) Unwrap() error { return e.error }

// createMark makes the empty file name durably, and reports whether it was not there before.
func createMark(name string) (bool, error) {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := errors.Join(f.Sync(), f.Close(), syncDir(filepath.Dir(name))); err != nil {
		_ = os.Remove(name)
		return false, err
	}
	return true, nil
}

// syncDir makes the names in dir durable, where the file system can.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		err = nil
	}
	return errors.Join(err, d.Close())
}
