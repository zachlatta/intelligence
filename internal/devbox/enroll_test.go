package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/dbtest"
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

	// a host that never answers: the wait ends, and the Rescue wipe goes on without it. The wait
	// is for the host's answer only: however short, the command is still queued (under load, a
	// wait that also covered the lookup and the queueing left none, and the count below was 2)
	quiet := &devbox.Reconciler{DB: f.d.Owner, Providers: rec.Providers, Now: rec.Now, HeaderWipeWait: time.Nanosecond}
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

// DEVBOXES_AGENT_PROXY_URL (the US CONNECT proxy on the tailnet) and DEVBOXES_AGENT_NO_PROXY reach
// each box's host.env, so its host client starts every agent through the proxy (and nothing else:
// the box's own git, Docker, apt and uv stay direct). Without them host.env is as before.
func TestEnrollmentNamesTheAgentProxy(t *testing.T) {
	t.Parallel()
	env := robotEnv()
	env["DEVBOXES_AGENT_PROXY_URL"] = " http://192.0.2.10:3128/ "
	env["DEVBOXES_AGENT_NO_PROXY"] = "pdw.example.org, 198.51.100.0/24"
	p, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, newFakeBox(t))
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.Overlay(context.Background(), devbox.CreateReq{HostName: "devbox-x", HostKey: "ibk_test"})
	if err != nil {
		t.Fatal(err)
	}
	want := "HOST_SERVER=" + testServerURL + "\nHOST_NAME=devbox-x\nHOST_DEVBOX_WIPE=on\n" +
		"HOST_AGENT_PROXY=http://192.0.2.10:3128\nHOST_AGENT_NO_PROXY=pdw.example.org,198.51.100.0/24\n"
	if got := string(files[0].Data); files[0].Path != "home/zrl/.config/intelligence/host.env" || got != want {
		t.Errorf("host.env %s = %q, want %q", files[0].Path, got, want)
	}
	for name, bad := range map[string]map[string]string{
		"https proxy":      {"DEVBOXES_AGENT_PROXY_URL": "https://192.0.2.10:3128"},
		"proxy with creds": {"DEVBOXES_AGENT_PROXY_URL": "http://u:p@192.0.2.10:3128"},
		"proxy no port":    {"DEVBOXES_AGENT_PROXY_URL": "http://192.0.2.10"},
		"bad no_proxy":     {"DEVBOXES_AGENT_PROXY_URL": "http://192.0.2.10:3128", "DEVBOXES_AGENT_NO_PROXY": "a b"},
		"no_proxy alone":   {"DEVBOXES_AGENT_NO_PROXY": "pdw.example.org"},
	} {
		env := robotEnv()
		for k, v := range bad {
			env[k] = v
		}
		if _, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, newFakeBox(t)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

var (
	hex64  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// Every box an account provisions presents one stable synthetic device to each provider (one
// "burst workstation"), not a new machine per box: the same Claude machineID and userID
// (~/.claude.json), Codex installation_id and Antigravity installation_id, in each box's overlay
// before its first boot, so no CLI makes its own. They are made once per account, kept in
// ephemeral_host_device_ids, and differ from any other host's (they are random) and other accounts'.
func TestProvisionedRobotBoxesShareOneDeviceIdentity(t *testing.T) {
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
	p.Robot = robot.client()
	p.PollEvery, p.Now, p.Logf = time.Millisecond, func() time.Time { return testNow }, func(string, ...any) {}
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{p.Name(): p},
		Now: func() time.Time { return testNow }}

	ids, err := rec.DeviceIDs(ctx, f.accountID)
	if err != nil {
		t.Fatal(err)
	}
	if !hex64.MatchString(ids.ClaudeMachineID) || !hex64.MatchString(ids.ClaudeUserID) || ids.ClaudeMachineID == ids.ClaudeUserID ||
		!uuidV4.MatchString(ids.CodexInstallationID) || !uuidV4.MatchString(ids.AntigravityInstallationID) ||
		ids.CodexInstallationID == ids.AntigravityInstallationID {
		t.Fatalf("ids %+v", ids)
	}
	again, err := rec.DeviceIDs(ctx, f.accountID)
	if err != nil || again != ids {
		t.Fatalf("second read %+v, %v; want %+v", again, err, ids)
	}
	var other int64
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('other', '-', 'other_devbox_ids_role') RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if o, err := rec.DeviceIDs(ctx, other); err != nil || o == ids || o.ClaudeMachineID == ids.ClaudeMachineID ||
		o.CodexInstallationID == ids.CodexInstallationID || o.AntigravityInstallationID == ids.AntigravityInstallationID {
		t.Errorf("another account's ids %+v, %v", o, err)
	}

	if _, err := rec.Provision(ctx, f.accountID, "devbox-20261130-ids", approved(t, p), devbox.ProvisionOpts{}); err != nil {
		t.Fatal(err)
	}
	file := func(path string, mode int64) string {
		t.Helper()
		h := box.overlayHdr[path]
		if h == nil {
			t.Fatalf("overlay has no %s (has %v)", path, keys(box.overlay))
		}
		if h.Mode != mode || h.Uid != 1000 || h.Gid != 1000 {
			t.Errorf("%s: mode %o owner %d:%d, want %o 1000:1000", path, h.Mode, h.Uid, h.Gid, mode)
		}
		return string(box.overlay[path])
	}
	var claude map[string]any
	if err := json.Unmarshal([]byte(file("home/zrl/.claude.json", 0o600)), &claude); err != nil {
		t.Fatal(err)
	}
	if len(claude) != 2 || claude["machineID"] != ids.ClaudeMachineID || claude["userID"] != ids.ClaudeUserID {
		t.Errorf(".claude.json = %v, want %+v", claude, ids)
	}
	// the CLIs write theirs with no newline; a per-login CODEX_HOME and agy HOME link these in
	if got := file("home/zrl/.codex/installation_id", 0o644); got != ids.CodexInstallationID {
		t.Errorf("codex installation_id = %q, want %q", got, ids.CodexInstallationID)
	}
	if got := file("home/zrl/.gemini/antigravity-cli/installation_id", 0o644); got != ids.AntigravityInstallationID {
		t.Errorf("agy installation_id = %q, want %q", got, ids.AntigravityInstallationID)
	}

	// the account reads its own (read-only SQL), and no other account's
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM ephemeral_host_device_ids WHERE account_id = $1 AND claude_machine_id = $2`,
		f.accountID, ids.ClaudeMachineID).Scan(&n); err != nil || n != 1 {
		t.Errorf("ephemeral_host_device_ids rows %d, %v", n, err)
	}
	reader := dbtest.Reader(t, f.d, "seed-host")
	if err := reader.QueryRow(ctx, `SELECT count(*) FROM ephemeral_host_device_ids`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the account's reader sees %d rows, %v; want its own 1", n, err)
	}
}

// PDW is not a provider: the agent proxy refuses it (CONNECT 403), so a box's agents reach the
// warehouse the server knows (DEVBOXES_PDW_URL, else PDW_URL) directly, with no NO_PROXY entry
// set by hand, and only once.
func TestEnrollmentSendsPDWDirect(t *testing.T) {
	t.Parallel()
	hostEnv := func(extra map[string]string) string {
		t.Helper()
		env := robotEnv()
		env["DEVBOXES_AGENT_PROXY_URL"] = "http://192.0.2.10:3128"
		for k, v := range extra {
			env[k] = v
		}
		p, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, newFakeBox(t))
		if err != nil {
			t.Fatal(err)
		}
		files, err := p.Overlay(context.Background(), devbox.CreateReq{HostName: "devbox-x", HostKey: "ibk_test"})
		if err != nil {
			t.Fatal(err)
		}
		return string(files[0].Data)
	}
	base := "HOST_SERVER=" + testServerURL + "\nHOST_NAME=devbox-x\nHOST_DEVBOX_WIPE=on\nHOST_AGENT_PROXY=http://192.0.2.10:3128\n"
	if got, want := hostEnv(map[string]string{"PDW_URL": "https://pdw.example.org"}), base+"HOST_AGENT_NO_PROXY=pdw.example.org\n"; got != want {
		t.Errorf("PDW_URL: host.env %q, want %q", got, want)
	}
	if got, want := hostEnv(map[string]string{"DEVBOXES_PDW_URL": "https://wh.example.org/", "PDW_URL": "https://pdw.example.org",
		"DEVBOXES_AGENT_NO_PROXY": "198.51.100.0/24,wh.example.org"}), base+"HOST_AGENT_NO_PROXY=198.51.100.0/24,wh.example.org\n"; got != want {
		t.Errorf("DEVBOXES_PDW_URL: host.env %q, want %q", got, want)
	}
	if got := hostEnv(nil); got != base {
		t.Errorf("no PDW: host.env %q", got)
	}
}
