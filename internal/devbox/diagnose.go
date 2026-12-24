package devbox

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	deploydevbox "github.com/zachlatta/intelligence/deploy/devbox"
)

// A box that is unlocked and then never joins the tailnet can say why only on its own disk, which
// the wipe destroys. So, for such a box alone, the provider keeps the LUKS passphrase in memory past
// Create, until the box joins, its wipe has begun or heldKeyLife is over, whichever is first; and
// the wipe first reads the box's last log lines in Rescue with it (deploy/devbox/diagnose). What it
// reads is scrubbed and bounded (scrubDiagnostics) before anything else sees it. Nothing here can stop
// the wipe: it has one try, a short timeout and no error to return.

const (
	// heldKeyLife outlasts the provisioning timeout a stuck box is wiped at.
	heldKeyLife = AuctionProvisionTimeout + 15*time.Minute
	// diagnoseTimeout bounds the whole look, a little over devbox-diagnose's own 60 s limit.
	diagnoseTimeout = 90 * time.Second
	diagnoseCommand = "timeout -k 5 60 unshare -m --propagation private /root/devbox-diagnose"
)

// KeyForgetter is a Provider that keeps a box's disk key until the box has joined. The reconciler
// calls ForgetKey when it has.
type KeyForgetter interface {
	ForgetKey(providerID string)
}

var _ KeyForgetter = (*RobotProvider)(nil)

type heldKey struct {
	pass  []byte
	timer *time.Timer
}

// holdKey keeps a copy of a just unlocked box's passphrase, if anyone would get its diagnostics.
func (p *RobotProvider) holdKey(providerID string, pass []byte) {
	if p.Diagnostics == nil {
		return
	}
	p.ForgetKey(providerID)
	k := &heldKey{pass: bytes.Clone(pass)}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held == nil {
		p.held = map[string]*heldKey{}
	}
	p.held[providerID] = k
	k.timer = time.AfterFunc(heldKeyLife, func() { p.ForgetKey(providerID) })
}

// takeKey is the held passphrase, no longer held: the caller zeroes it. Nil: none.
func (p *RobotProvider) takeKey(providerID string) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.held[providerID]
	if k == nil {
		return nil
	}
	k.timer.Stop()
	delete(p.held, providerID)
	return k.pass
}

// ForgetKey zeroes the box's passphrase, if it is still held.
func (p *RobotProvider) ForgetKey(providerID string) { clear(p.takeKey(providerID)) }

// diagnose reports, through Diagnostics, why the box in Rescue at t never joined, if its key is
// still held. The key is gone after it, whatever happens.
func (p *RobotProvider) diagnose(ctx context.Context, providerID string, t SSHTarget) {
	pass := p.takeKey(providerID)
	if pass == nil {
		return
	}
	defer clear(pass)
	limit := diagnoseTimeout
	if dl, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(dl)/4) // the wipe comes first when time is short
	}
	dctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	text, err := p.readDiagnostics(dctx, t, pass)
	if err != nil {
		text = "Not read: " + scrubDiagnostics([]byte(err.Error()), pass)
	}
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer rcancel()
	if err := p.Diagnostics(rctx, providerID, text); err != nil {
		p.logf("devbox: server %s: keeping its diagnostics: %v", providerID, err)
	}
}

func (p *RobotProvider) readDiagnostics(ctx context.Context, t SSHTarget, pass []byte) (string, error) {
	x := p.ssh()
	if _, err := x.Run(ctx, t, "umask 077 && cat > /root/devbox-diagnose && chmod 700 /root/devbox-diagnose", deploydevbox.DiagnoseScript); err != nil {
		return "", fmt.Errorf("copying devbox-diagnose: %w", err)
	}
	out, err := x.Run(ctx, t, diagnoseCommand, pass)
	if err != nil {
		return "", err
	}
	return scrubDiagnostics(out, pass), nil
}

// RecordDiagnostics is a RobotProvider.Diagnostics for provider's boxes: it adds the summary to the
// box's history (devbox_instance_events.detail).
func (r *Reconciler) RecordDiagnostics(provider string) func(ctx context.Context, providerID, summary string) error {
	return func(ctx context.Context, providerID, summary string) error {
		tag, err := r.DB.Exec(ctx, `INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail)
			SELECT id, account_id, $3, state, $4 FROM devbox_instances
			WHERE provider = $1 AND provider_instance_id = $2 ORDER BY created_at DESC LIMIT 1`,
			provider, providerID, r.now(), diagnosticsTitle+strings.TrimSpace(summary))
		if err == nil && tag.RowsAffected() != 1 {
			err = fmt.Errorf("server %s has no devbox row", providerID)
		}
		return err
	}
}

const diagnosticsTitle = "Why it never joined, from its disk before the wipe:\n"
