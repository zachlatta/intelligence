package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	// OutlineReadsPerHost is how many Git outline reads a host is sent at once. Each read fetches
	// origin in the repository first, and fetches of one repository wait on each other: with 16
	// map-mode runs moving at once, a host was sent its reads four at a time and finished each
	// about 21 seconds after it was sent.
	OutlineReadsPerHost = 2
	// outlineReadWait is how long a read waits for its host by default: the read's own limit on the
	// host (hostclient.ReadGitFile) and its command's time to live, so the server does not give up
	// on a read the host is still doing.
	outlineReadWait = 30 * time.Second
)

// outlineKey is one Git outline read: the same file at the same commit in the same repository on
// the same host reads the same.
type outlineKey struct{ host, dir, commit, path string }

// outlineCall is a read in flight; done closes once content or err is set.
type outlineCall struct {
	done    chan struct{}
	content string
	err     error
}

// outlineReads shares a Git outline read among the callers that need it at the same time, and
// limits how many reads each host is sent at once. It holds only reads in flight, no state.
type outlineReads struct {
	mu    sync.Mutex
	calls map[outlineKey]*outlineCall
	slots map[string]chan struct{} // per host, OutlineReadsPerHost wide
}

// hostReadNotDone is a Git outline read the host did not finish (it timed out, expired, or the
// host could not reach origin): a host state that fixes itself, worth trying again.
type hostReadNotDone struct{ msg string }

func (e *hostReadNotDone) Error() string { return e.msg }

// outlineReadRetryable says whether err, from fetchGitFileFromHost, is worth trying again later.
func outlineReadRetryable(err error) bool {
	var notDone *hostReadNotDone
	return errors.As(err, &notDone)
}

// fetchGitFileFromHost reads filePath at commit in dir on host, with a read_git_file command. A
// caller that needs a read already in flight waits for that one; a new read waits its turn for
// one of the host's OutlineReadsPerHost slots. Either way the wait is bounded by OutlineReadWait
// and ctx.
func (e *Engine) fetchGitFileFromHost(ctx context.Context, host, dir, commit, filePath string) (string, error) {
	wait := e.OutlineReadWait
	if wait <= 0 {
		wait = outlineReadWait
	}
	k := outlineKey{host, dir, commit, filePath}
	o := &e.outlines
	o.mu.Lock()
	if o.calls == nil {
		o.calls, o.slots = map[outlineKey]*outlineCall{}, map[string]chan struct{}{}
	}
	c, shared := o.calls[k]
	if !shared {
		c = &outlineCall{done: make(chan struct{})}
		o.calls[k] = c
		slot := o.slots[host]
		if slot == nil {
			slot = make(chan struct{}, OutlineReadsPerHost)
			o.slots[host] = slot
		}
		// The read runs on its own, so a caller that gives up does not end it for the others.
		readCtx := context.WithoutCancel(ctx)
		go func() {
			content, err := e.readOutline(readCtx, slot, wait, k)
			o.mu.Lock()
			delete(o.calls, k)
			o.mu.Unlock()
			c.content, c.err = content, err
			close(c.done)
		}()
	}
	o.mu.Unlock()
	select {
	case <-c.done:
		return c.content, c.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// readOutline takes one of the host's slots (waiting up to wait for it) and reads k, waiting up to
// wait for the host's answer.
func (e *Engine) readOutline(ctx context.Context, slot chan struct{}, wait time.Duration, k outlineKey) (string, error) {
	timedOut := &hostReadNotDone{fmt.Sprintf("timed out waiting for host %s to read Git outline", k.host)}
	turn := time.NewTimer(wait)
	select {
	case slot <- struct{}{}:
		turn.Stop()
	case <-turn.C:
		return "", timedOut
	}
	defer func() { <-slot }()
	args, err := json.Marshal(hostclient.ReadGitFileArgs{Directory: k.dir, Commit: k.commit, Path: k.path})
	if err != nil {
		return "", err
	}
	var cmd fleet.Command
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { // the engine's own read, not a command someone sent
		var err error
		cmd, err = fleet.EnqueueTx(ctx, tx, k.host, hostclient.ReadGitFileKind, args, outlineReadWait, e.Now())
		return err
	})
	if err != nil {
		if errors.Is(err, fleet.ErrUnknownHost) {
			return "", &hostReadNotDone{fmt.Sprintf("host %s has not reported yet", k.host)}
		}
		return "", err
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	var changed <-chan struct{}
	if e.Changes != nil {
		var stop func()
		changed, stop = e.Changes.Subscribe(fleet.CommandTopic(cmd.ID))
		defer stop()
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		cur, err := e.reg.Command(ctx, cmd.ID)
		if err != nil {
			return "", err
		}
		if cur.Finished() {
			if cur.Status != hostclient.CommandSucceeded {
				msg := strings.TrimSpace(cur.Error)
				if msg == "" {
					msg = cur.Status
				}
				// An expired read never reached the host, and a failed fetch of origin is the
				// network's: neither says anything about the outline.
				if cur.Status == hostclient.CommandExpired || strings.Contains(msg, "could not resolve or fetch origin default branch") {
					return "", &hostReadNotDone{msg}
				}
				return "", errors.New(msg)
			}
			var res hostclient.CommandResult
			if err := json.Unmarshal(cur.Result, &res); err != nil {
				return "", fmt.Errorf("invalid host result: %w", err)
			}
			return res.Content, nil
		}
		select {
		case <-waitCtx.Done():
			return "", timedOut
		case <-changed:
		case <-ticker.C:
		}
	}
}
