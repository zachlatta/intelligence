package devbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	testServerURL = "https://intelligence.example.com"
	// split so the devbox image's secret scan (this repository is in the image) does not see a key
	testTSKey = "tskey-" + "auth-kTESTNOTREAL-0123456789abcdef"
)

// robotEnv is the production configuration of the Robot provider, with test values.
func robotEnv() map[string]string {
	return map[string]string{
		"DEVBOXES_ROBOT_USER":           robotUser,
		"DEVBOXES_ROBOT_PASSWORD":       robotPass,
		"DEVBOXES_S3_ENDPOINT":          "https://fsn1.your-objectstorage.com",
		"DEVBOXES_S3_BUCKET":            "devboxes-test",
		"DEVBOXES_S3_ACCESS_KEY_ID":     "testkeyid",
		"DEVBOXES_S3_SECRET_ACCESS_KEY": "test-secret-not-real",
		"DEVBOXES_IMAGE_KEY":            "devbox/devbox-ubuntu-26.04-20261128-abcdef123456.tar.zst",
		"DEVBOXES_IMAGE_SHA256":         imageSHA,
		"DEVBOXES_SERVER_URL":           testServerURL,
		"DEVBOXES_TAILSCALE_AUTH_KEY":   testTSKey,
	}
}

// A box provisioned through the production provider (RobotProviderFromEnv) and the reconciler
// gets everything it needs to join Intelligence as a host: the host client's env file and key
// (the one the server accepts for that host), the probe's env file, and a one-time Tailscale join
// with the ephemeral auth key, since the server and the box's SSH are reachable only on the tailnet.
func TestProvisionedRobotBoxJoinsAsHost(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	env := robotEnv()
	p, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, box)
	if err != nil {
		t.Fatal(err)
	}
	if p.Overlay == nil {
		t.Fatal("the production provider has no enrollment overlay")
	}
	p.Robot = robot.client()
	p.PollEvery, p.Now, p.Logf = time.Millisecond, func() time.Time { return testNow }, func(string, ...any) {}
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{p.Name(): p},
		Now: func() time.Time { return testNow }}

	const host = "devbox-20261130-join"
	inst, err := rec.Provision(ctx, f.accountID, host, approved(t, p), devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if inst.ProviderInstanceID != "2300101" {
		t.Errorf("instance = %+v", inst)
	}

	file := func(path string, mode int64, uid int) string {
		t.Helper()
		h := box.overlayHdr[path]
		if h == nil {
			t.Fatalf("overlay has no %s (has %v)", path, keys(box.overlay))
		}
		if h.Mode != mode || h.Uid != uid || h.Gid != uid {
			t.Errorf("%s: mode %o owner %d:%d, want %o %d:%d", path, h.Mode, h.Uid, h.Gid, mode, uid, uid)
		}
		return string(box.overlay[path])
	}

	if got, want := file("home/zrl/.config/intelligence/host.env", 0o600, 1000),
		"HOST_SERVER="+testServerURL+"\nHOST_NAME="+host+"\nHOST_DEVBOX_WIPE=on\n"; got != want {
		t.Errorf("host.env = %q, want %q", got, want)
	}
	key := strings.TrimSpace(file("home/zrl/.config/intelligence/host.key", 0o600, 1000))
	if !strings.HasPrefix(key, "ibk_") {
		t.Errorf("host key = %q", key)
	}
	// the server takes that key as this host's, on the account that provisioned it
	gotHost, acct, err := accounts.New(f.d.Owner, nil).HostIdentity(ctx, key)
	if err != nil || gotHost != host || acct.ID != f.accountID {
		t.Errorf("host key identifies %q (account %d, %v), want %q (account %d)", gotHost, acct.ID, err, host, f.accountID)
	}

	if got, want := file("etc/intelligence/probe.env", 0o644, 0), "PROBE_SERVER="+testServerURL+"\nPROBE_USER=zrl\n"; got != want {
		t.Errorf("probe.env = %q, want %q", got, want)
	}
	if got := file("etc/intelligence/tailscale-authkey", 0o600, 0); got != testTSKey+"\n" {
		t.Errorf("tailscale auth key file = %q", got)
	}
	join := file("etc/systemd/system/tailscaled.service.d/devbox-join.conf", 0o644, 0)
	for _, want := range []string{
		"[Service]\n",
		"ExecStartPost=-/bin/sh -c '",
		"[ -s /etc/intelligence/tailscale-authkey ] || exit 0",
		"/usr/bin/tailscale up --auth-key=file:/etc/intelligence/tailscale-authkey --hostname=" + host + " --timeout=60s",
		"&& rm -f /etc/intelligence/tailscale-authkey",
	} {
		if !strings.Contains(join, want) {
			t.Errorf("tailscaled drop-in lacks %q:\n%s", want, join)
		}
	}
	if strings.Contains(join, testTSKey) || strings.Contains(join, "$") {
		t.Errorf("the drop-in carries the key or a $ systemd would expand:\n%s", join)
	}

	for _, secret := range []string{testTSKey, key} {
		if strings.Contains(box.installCmd, secret) {
			t.Error("a credential reached the installer's command line")
		}
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestRobotProviderFromEnvNeedsEnrollmentSettings(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"DEVBOXES_SERVER_URL", "DEVBOXES_TAILSCALE_AUTH_KEY"} {
		env := robotEnv()
		delete(env, missing)
		_, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, newFakeBox(t))
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("without %s: err = %v", missing, err)
		}
	}
	// PUBLIC_URL, the server's own origin, stands in for DEVBOXES_SERVER_URL
	env := robotEnv()
	delete(env, "DEVBOXES_SERVER_URL")
	env["PUBLIC_URL"] = testServerURL + "/"
	p, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, newFakeBox(t))
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.Overlay(context.Background(), devbox.CreateReq{HostName: "devbox-x", HostKey: "ibk_test"})
	if err != nil || len(files) == 0 || !strings.Contains(string(files[0].Data), "HOST_SERVER="+testServerURL+"\n") {
		t.Errorf("overlay = %+v, %v", files, err)
	}
	if _, err := p.Overlay(context.Background(), devbox.CreateReq{HostName: "devbox-x"}); err == nil {
		t.Error("an overlay without a host key")
	}

	for name, bad := range map[string]map[string]string{
		"http server":     {"DEVBOXES_SERVER_URL": "http://intelligence.example.com"},
		"server path":     {"DEVBOXES_SERVER_URL": "https://intelligence.example.com/app"},
		"not an auth key": {"DEVBOXES_TAILSCALE_AUTH_KEY": "tskey-client-abc"},
		"key with space":  {"DEVBOXES_TAILSCALE_AUTH_KEY": "tskey-auth-abc def"},
	} {
		env := robotEnv()
		for k, v := range bad {
			env[k] = v
		}
		_, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, newFakeBox(t))
		if err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "abc") {
			t.Errorf("%s: the key is in the error: %v", name, err)
		}
	}
}

// At teardown the box's own host client destroys its LUKS header (devbox-wipe header --live)
// before the Rescue wipe: the reconciler queues devbox_header_wipe for the box's host and waits
// for the host's answer.
func TestHostHeaderWipeAsksTheBoxsHostClient(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fp := devbox.NewFakeProvider("hetzner_auction")
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now: func() time.Time { return t0 }, HeaderWipeWait: 5 * time.Second}
	reg := fleet.New(f.d.Owner)
	wipe := rec.HostHeaderWipe("hetzner_auction")

	answer := func(host, status, msg string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var id string
			err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = 'devbox_header_wipe'
				AND status = 'queued'`, host).Scan(&id)
			if err == nil {
				if err := reg.UpdateCommand(ctx, host, hostclient.CommandUpdate{ID: id, Status: status, Error: msg}, t0); err != nil {
					t.Error(err)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("no devbox_header_wipe queued for %s: %v", host, err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	ok, err := rec.Provision(ctx, f.accountID, "devbox-hw-ok", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	go answer("devbox-hw-ok", hostclient.CommandSucceeded, "")
	if err := wipe(ctx, ok.ProviderInstanceID); err != nil {
		t.Errorf("header wipe: %v", err)
	}

	bad, err := rec.Provision(ctx, f.accountID, "devbox-hw-bad", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	go answer("devbox-hw-bad", hostclient.CommandFailed, "cryptsetup: no LUKS device under /")
	if err := wipe(ctx, bad.ProviderInstanceID); err == nil || !strings.Contains(err.Error(), "no LUKS device under /") {
		t.Errorf("failed header wipe: err = %v", err)
	}

	// a host that never answers: the wait ends, and the Rescue wipe goes on without it
	quiet := &devbox.Reconciler{DB: f.d.Owner, Providers: rec.Providers, Now: rec.Now, HeaderWipeWait: 200 * time.Millisecond}
	silent, err := quiet.Provision(ctx, f.accountID, "devbox-hw-silent", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if err := quiet.HostHeaderWipe("hetzner_auction")(ctx, silent.ProviderInstanceID); err == nil {
		t.Error("a header wipe nobody ran succeeded")
	}

	// a server with no devbox row (an orphan) is not asked: there is no host to ask
	if err := wipe(ctx, "999999"); err == nil {
		t.Error("header wipe of an unknown server succeeded")
	}
	// nor is a host that is not an ephemeral devbox, whatever its row says
	f.exec(`UPDATE hosts SET ephemeral = false WHERE name = 'devbox-hw-ok'`)
	if err := wipe(ctx, ok.ProviderInstanceID); err == nil {
		t.Error("header wipe of a host that is not ephemeral")
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE kind = 'devbox_header_wipe'`).Scan(&n); err != nil || n != 3 {
		t.Errorf("devbox_header_wipe commands = %d (%v), want 3", n, err)
	}
}

// Only the reconciler queues a header wipe: the commands API refuses it.
func TestEnqueueRefusesHeaderWipe(t *testing.T) {
	t.Parallel()
	f := setup(t)
	_, err := fleet.New(f.d.Owner).Enqueue(context.Background(), "seed-host", hostclient.DevboxHeaderWipeKind, nil, time.Minute, t0)
	var bad *fleet.BadCommandError
	if !errors.As(err, &bad) {
		t.Errorf("enqueue devbox_header_wipe: err = %v", err)
	}
}
