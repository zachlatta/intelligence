package hostclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// SessionCopy is a devbox's session file that waits on the server for a permanent host.
type SessionCopy struct {
	ID       string `json:"id"`
	BoxID    string `json:"boxId"`
	HostName string `json:"hostName,omitempty"`
	SessionFile
}

// SessionCollector brings the account's burst devboxes' session files to this permanent host, into the
// directories where its own session ingest reads those of its run containers (HOST_RUNNER_TRANSCRIPTS_DIR,
// runner.SaveBoxSession). Each is on disk before the server is told, and only then deleted there: a stop
// at any point leaves it to be collected again, into the same place.
type SessionCollector struct {
	Link  *HandoverLink
	Dir   string
	Every time.Duration // between two looks when none waited; default 15 seconds
	Busy  time.Duration // while some come: a box may be waiting to end; default 2 seconds
	Logf  func(format string, args ...any)
}

// Run collects until ctx ends.
func (c *SessionCollector) Run(ctx context.Context) {
	every, busy, logf := c.Every, c.Busy, c.Logf
	if every <= 0 {
		every = 15 * time.Second
	}
	if busy <= 0 {
		busy = 2 * time.Second
	}
	if logf == nil {
		logf = log.Printf
	}
	last := ""
	var got time.Time
	for {
		n, err := c.Once(ctx)
		if n > 0 {
			got = time.Now()
		}
		msg := ""
		if err != nil && ctx.Err() == nil {
			msg = err.Error()
		}
		if msg != "" && msg != last {
			logf("collecting devboxes' session files: %s", msg)
		}
		last = msg
		wait := every
		if err == nil && time.Since(got) < time.Minute {
			wait = busy
		}
		var refused *ServerRefusal
		if errors.As(err, &refused) && refused.Status == http.StatusForbidden {
			wait = 40 * every // it is no host that may collect: asked rarely, as each refusal is recorded
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Once collects every copy that waits for this host and answers how many it did. One that fails stays on
// the server and does not keep the others; the error names none.
func (c *SessionCollector) Once(ctx context.Context) (n int, _ error) {
	var ask struct {
		Copies []SessionCopy `json:"copies"`
	}
	if err := c.Link.postJSON(ctx, "/api/devbox-sessions/collect", struct{}{}, &ask); err != nil {
		return 0, err
	}
	failed := 0
	var first error
	for _, s := range ask.Copies {
		err := c.collect(ctx, s)
		var refused *ServerRefusal
		if errors.As(err, &refused) && (refused.Status == http.StatusNotFound || refused.Status == http.StatusConflict) {
			continue // a longer copy took its place: the next look has it
		}
		if err != nil {
			if ctx.Err() != nil {
				return n, ctx.Err()
			}
			if failed++; first == nil {
				first = err
			}
			continue
		}
		n++
	}
	if failed > 0 {
		return n, fmt.Errorf("%d of %d failed, the first: %w", failed, len(ask.Copies), first)
	}
	return n, nil
}

// plainFileError is err without the path in it: a session file's name is in no log.
func plainFileError(err error) error {
	var p *fs.PathError
	var l *os.LinkError
	switch {
	case errors.As(err, &p):
		return fmt.Errorf("%s: %w", p.Op, p.Err)
	case errors.As(err, &l):
		return fmt.Errorf("%s: %w", l.Op, l.Err)
	}
	return err
}

func (c *SessionCollector) collect(ctx context.Context, s SessionCopy) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	err := runner.SaveBoxSessionHost(c.Dir, s.BoxID, s.HostName, s.Kind, s.Path, s.Bytes, s.SHA256, func() (io.ReadCloser, error) {
		res, err := c.Link.call(ctx, http.MethodGet, "/api/devbox-sessions/"+s.ID, "", nil, nil, 0)
		if err != nil {
			return nil, err
		}
		return res.Body, nil
	})
	if err != nil {
		return plainFileError(err)
	}
	var ok struct{}
	return c.Link.postJSON(ctx, "/api/devbox-sessions/"+s.ID+"/collected", map[string]any{"bytes": s.Bytes, "sha256": s.SHA256}, &ok)
}
