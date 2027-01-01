package runner

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

// Display connects only the current guest's pinned terminal socket. Neither
// a peer-selected path nor a generic TCP destination crosses this boundary.
func (h *BoxHost) Display(ctx context.Context, c boxwire.Control) {
	p := h.instance(c.ID)
	if p == nil || c.Session == "" || !p.matches(c.Assignment) {
		return
	}
	key, err := h.m.cfg.Key()
	if err != nil {
		return
	}
	ws, err := boxwire.Dial(ctx, h.m.cfg.Server, key, c.Token, h.m.cfg.Client)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	local, err := p.openDisplay(ctx, c.Terminal)
	if err != nil {
		return
	}
	defer local.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer local.Close()
		for {
			frame, err := boxwire.Receive(ctx, ws, false)
			if err != nil {
				return
			}
			_ = local.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if boxwire.Write(local, frame) != nil {
				return
			}
		}
	}()
	for {
		frame, err := boxwire.Read(local)
		if err != nil || boxwire.Send(ctx, ws, frame) != nil || frame[1] == boxwire.Exit {
			return
		}
	}
}

func (p *boxInstance) openDisplay(ctx context.Context, req boxwire.Request) (net.Conn, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path, release, err := guestSocket(filepath.Join(p.r.dir, "io", "display.sock"))
	if err != nil {
		return nil, err
	}
	defer release()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	local, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	_ = local.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := boxwire.Write(local, boxwire.Frame(boxwire.Open, data)); err != nil {
		_ = local.Close()
		return nil, err
	}
	return local, nil
}

// Exec is for trusted workflow commands only. Both command and personal
// displays use the same guest session, framing and process supervision.
func (h *BoxHost) Exec(ctx context.Context, a boxwire.Assignment, term string, args []string, stdout, stderr io.Writer) (int, error) {
	if a.RunID == "" || a.Session != "" || a.Phase != "running" || term == "" || len(args) == 0 {
		return -1, ErrNoRun
	}
	p := h.instance(a.ID)
	if p == nil || !p.matches(a) {
		return -1, ErrNoRun
	}
	local, err := p.openDisplay(ctx, boxwire.Request{ID: term, Args: args})
	if err != nil {
		return -1, err
	}
	defer local.Close()
	stop := context.AfterFunc(ctx, func() { _ = local.Close() })
	defer stop()
	if err := boxwire.Write(local, boxwire.Frame(boxwire.EOF, nil)); err != nil {
		return -1, err
	}
	for {
		f, err := boxwire.Read(local)
		if err != nil {
			return -1, err
		}
		switch f[1] {
		case boxwire.Exit:
			return boxwire.Code(f), nil
		case boxwire.Output:
			_, err = stdout.Write(f[2:])
		case boxwire.Stderr:
			_, err = stderr.Write(f[2:])
		default:
			return -1, boxwire.ErrFrame
		}
		if err != nil {
			return -1, err
		}
	}
}
