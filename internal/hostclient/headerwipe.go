package hostclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// HeaderWipeArgs are devbox_header_wipe's arguments: none. The host wipes only its own root.
type HeaderWipeArgs struct{}

// DevboxWipePath is where the devbox image installs devbox-wipe (deploy/devbox).
const DevboxWipePath = "/usr/local/sbin/devbox-wipe"

func (w *Watcher) headerWipe(ctx context.Context) error {
	if w.HeaderWipe == nil {
		return errors.New("this host is not a devbox: it does not wipe its disk on command (HOST_DEVBOX_WIPE is not on)")
	}
	return w.HeaderWipe(ctx)
}

// LiveHeaderWipe destroys the LUKS2 header and keyslots of the device under / on a running devbox
// (`devbox-wipe header --live`, as root through passwordless sudo). The box keeps running on the
// volume key in RAM; after power-off nothing can unlock its disk.
func LiveHeaderWipe(ctx context.Context) error {
	return liveHeaderWipe(ctx, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	})
}

func liveHeaderWipe(ctx context.Context, run func(ctx context.Context, name string, args ...string) ([]byte, error)) error {
	out, err := run(ctx, "sudo", "-n", DevboxWipePath, "header", "--live")
	if err != nil {
		msg := strings.TrimSpace(string(bytes.ToValidUTF8(out, nil)))
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return fmt.Errorf("devbox-wipe header --live: %w: %s", err, msg)
	}
	return nil
}
