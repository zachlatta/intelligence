package devbox_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	deploydevbox "github.com/zachlatta/intelligence/deploy/devbox"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// stuckBox is a box Create unlocked that has not joined, and what Diagnostics got about it.
func stuckBox(t *testing.T) (p *devbox.RobotProvider, robot *fakeRobot, box *fakeBox, id string, got *[]string) {
	t.Helper()
	box = newFakeBox(t)
	robot = newFakeRobot(t, box, nvme(900001, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000))
	p = newRobotProvider(t, robot, box)
	got = &[]string{}
	p.Diagnostics = func(_ context.Context, providerID, summary string) error {
		*got = append(*got, providerID+": "+summary)
		return nil
	}
	ref, err := p.Create(context.Background(), devbox.CreateReq{HostName: "example-devbox-1", Spec: approved(t, p), HardExpiresAt: testNow.Add(8 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return p, robot, box, ref.ProviderInstanceID, got
}

// wipedAfter wipes the box and checks that it was wiped in full.
func wipedAfter(t *testing.T, p *devbox.RobotProvider, box *fakeBox, id string) {
	t.Helper()
	if res, err := p.Wipe(context.Background(), id); err != nil || res.Method != devbox.WipeNVMeUser {
		t.Fatalf("Wipe = %+v, %v", res, err)
	}
	if !strings.HasPrefix(box.wipeCmd, "/root/devbox-wipe ") {
		t.Fatalf("wipe command = %q", box.wipeCmd)
	}
	if !box.secretBuffersZeroed() {
		t.Error("the LUKS passphrase is still in a buffer the provider owns")
	}
}

// A box that unlocked and never joined has its log read in Rescue with the passphrase of its own
// install, on stdin, before the wipe; what is kept is scrubbed. A second wipe has no key to look with.
func TestRobotWipeReadsWhyAStuckBoxNeverJoined(t *testing.T) {
	t.Parallel()
	p, _, box, id, got := stuckBox(t)
	key := "tskey-" + "auth-kExampleCNTRL-NotARealKeyJustATest"
	box.diagnosis = "== tailscaled\ntailscaled[812]: lookup example.com: no such host\nsh[820]: retrying with " + key +
		"\nAuthorization: Bearer correct-horse\nunlocked with " + string(box.passphrase) + "\n"
	wipedAfter(t, p, box, id)
	if !bytes.Equal(box.files["devbox-diagnose"], deploydevbox.DiagnoseScript) || !bytes.Equal(box.diagnoseStdin, box.passphrase) {
		t.Error("Rescue did not get the repository's devbox-diagnose with the box's passphrase")
	}
	if len(*got) != 1 || !strings.HasPrefix((*got)[0], id+": ") || !strings.Contains((*got)[0], "lookup example.com: no such host") {
		t.Fatalf("diagnostics = %q", *got)
	}
	for _, secret := range []string{key, "correct-horse", string(box.passphrase)} {
		if strings.Contains((*got)[0], secret) {
			t.Errorf("diagnostics hold %q", secret)
		}
	}
	diagnosed := slices.IndexFunc(box.commands, func(c string) bool {
		return strings.Contains(c, "/root/devbox-diagnose") && strings.HasPrefix(c, "timeout ")
	})
	wiped := slices.IndexFunc(box.commands, func(c string) bool { return strings.HasPrefix(c, "/root/devbox-wipe ") })
	if diagnosed < 0 || diagnosed > wiped {
		t.Errorf("commands = %q: want the look before the wipe", box.commands)
	}
	for _, c := range box.commands {
		if strings.Contains(c, string(box.passphrase)) {
			t.Error("the passphrase is in a command line")
		}
	}
	wipedAfter(t, p, box, id)
	if len(*got) != 1 {
		t.Errorf("%d looks, want one", len(*got))
	}
}

// Whatever goes wrong with the look, the wipe runs in full.
func TestRobotWipeNeverWaitsOnDiagnostics(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		breakIt func(p *devbox.RobotProvider, box *fakeBox)
		want    string
	}{
		"the volume does not open": {func(_ *devbox.RobotProvider, box *fakeBox) {
			box.diagnoseErr = &devbox.ExitError{Status: 1, Stderr: "devbox-diagnose: the encrypted volume did not open"}
		}, "Not read: exit status 1: devbox-diagnose: the encrypted volume did not open"},
		"it cannot be copied": {func(_ *devbox.RobotProvider, box *fakeBox) { box.diagnoseCopyErr = errors.New("no space left") }, "Not read: copying devbox-diagnose: no space left"},
		"it hangs": {func(p *devbox.RobotProvider, box *fakeBox) {
			p.WipeTimeout = 2 * time.Second // the look gets a quarter of it
			box.diagnoseHangs = true
		}, "Not read: context deadline exceeded"},
		"keeping it fails": {func(p *devbox.RobotProvider, _ *fakeBox) {
			p.Diagnostics = func(context.Context, string, string) error { return errors.New("database away") }
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, _, box, id, got := stuckBox(t)
			tc.breakIt(p, box)
			wipedAfter(t, p, box, id)
			if tc.want != "" && !slices.Equal(*got, []string{id + ": " + tc.want}) {
				t.Errorf("diagnostics = %q, want %q", *got, tc.want)
			}
		})
	}
}

// The key is kept for a box that never joins and for nothing else: not once it has joined, been
// deleted or had its key's time, and never when no one takes diagnostics.
func TestRobotForgetsTheKeyOnceItIsNotNeeded(t *testing.T) {
	t.Parallel()
	looked := func(box *fakeBox) bool {
		return slices.ContainsFunc(box.commands, func(c string) bool { return strings.Contains(c, "devbox-diagnose") })
	}
	p, _, box, id, got := stuckBox(t)
	p.ForgetKey(id)
	p.ForgetKey(id) // again is fine
	wipedAfter(t, p, box, id)
	if looked(box) || len(*got) != 0 {
		t.Errorf("looked into a box that had joined: %q", *got)
	}

	p, _, _, id, _ = stuckBox(t)
	if !p.HoldsKey(id) {
		t.Fatal("no key held for a box that has not joined")
	}
	if err := p.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if p.HoldsKey(id) {
		t.Error("the key outlives the server")
	}

	p, _, box, id = provisioned(t) // no Diagnostics
	if p.HoldsKey(id) {
		t.Error("a key is held though no one takes diagnostics")
	}
	wipedAfter(t, p, box, id)
	if looked(box) {
		t.Error("looked though no one takes diagnostics")
	}
}

// forgetful is a provider that says which keys it was told to forget.
type forgetful struct {
	*devbox.FakeProvider
	forgot []string
}

func (p *forgetful) ForgetKey(id string) { p.forgot = append(p.forgot, id) }

// The reconciler has the provider forget the key as the box joins, and keeps a stuck box's
// diagnostics in its history, where the read-only role reads them.
func TestReconcilerForgetsKeysAndKeepsDiagnostics(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := &forgetful{FakeProvider: devbox.NewFakeProvider("hetzner_auction")}
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, Now: func() time.Time { return now }}
	ctx := context.Background()
	inst, err := rec.Provision(ctx, f.accountID, "example-devbox-1", fake.DefaultSpec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Reconcile(ctx); err != nil || len(fake.forgot) != 0 {
		t.Fatalf("before it joined: forgot %v, %v", fake.forgot, err)
	}
	keep := rec.RecordDiagnostics(fake.Name())
	if err := keep(ctx, inst.ProviderInstanceID, "== tailscaled\nno such host"); err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT detail FROM devbox_instance_events WHERE instance_id = $1 AND account_id = $2 AND at = $3 AND detail LIKE 'Why it never joined%'`,
		inst.ID, f.accountID, now).Scan(&detail); err != nil || !strings.HasSuffix(detail, "== tailscaled\nno such host") {
		t.Errorf("history = %q, %v", detail, err)
	}
	if err := keep(ctx, "no-such-server", "x"); err == nil {
		t.Error("diagnostics of an unknown server were kept")
	}
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true WHERE name = $1`, inst.HostName, now)
	if err := rec.Reconcile(ctx); err != nil || !slices.Equal(fake.forgot, []string{inst.ProviderInstanceID}) {
		t.Errorf("as it joined: forgot %v, %v", fake.forgot, err)
	}
}
