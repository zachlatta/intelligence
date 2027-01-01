package runner

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

// Display connects only the current guest's pinned terminal socket. Neither
// a peer-selected path nor a generic TCP destination crosses this boundary.
func (h *PersonalHost) Display(ctx context.Context, c boxwire.Control) {
	p := h.instance(c.ID)
	if p == nil || p.r.st.personal != c.Session || p.r.st.Generation != c.Generation {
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
	path, release, err := guestSocket(filepath.Join(p.r.dir, "io", "display.sock"))
	if err != nil {
		return
	}
	defer release()
	dialer := net.Dialer{Timeout: 5 * time.Second}
	local, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return
	}
	defer local.Close()
	data, err := json.Marshal(c.Terminal)
	if err != nil {
		return
	}
	_ = local.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if boxwire.Write(local, boxwire.Frame(boxwire.Open, data)) != nil {
		return
	}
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
