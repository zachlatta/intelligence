package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/clientgw"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestVersionPrefersTheStampedCommit(t *testing.T) {
	old := buildCommit
	t.Cleanup(func() { buildCommit = old })
	buildCommit = "stamped"
	if got := version(env(map[string]string{"SOURCE_COMMIT": "deadbeef"})); got != "stamped" {
		t.Fatalf("version = %q, want the commit stamped at build", got)
	}
}

func TestVersionPrefersSourceCommit(t *testing.T) {
	if got := version(env(map[string]string{"SOURCE_COMMIT": "deadbeef"})); got != "deadbeef" {
		t.Fatalf("version = %q, want deadbeef", got)
	}
}

func TestVersionFallsBackWithoutSourceCommit(t *testing.T) {
	if got := version(env(nil)); got == "" {
		t.Fatal("version is empty without SOURCE_COMMIT")
	}
}

func TestAddrDefaultsToPort8080(t *testing.T) {
	if got := addr(env(nil)); got != ":8080" {
		t.Fatalf("addr = %q, want :8080", got)
	}
	if got := addr(env(map[string]string{"PORT": "9000"})); got != ":9000" {
		t.Fatalf("addr = %q, want :9000", got)
	}
	if got := addr(env(map[string]string{"PORT": "9000", "LISTEN_HOST": "127.0.0.2"})); got != "127.0.0.2:9000" {
		t.Fatalf("addr = %q, want 127.0.0.2:9000", got)
	}
}

func TestHostConfigNeedsOnlyTheServer(t *testing.T) {
	hostname := func() (string, error) { return "host-1", nil }
	if _, err := hostConfig(env(map[string]string{}), hostname); err == nil || !strings.Contains(err.Error(), "HOST_SERVER") {
		t.Errorf("err = %v, want HOST_SERVER missing", err)
	}
	// a host installed before accounts still has DEVBOX_TOKEN in its env file: it starts, and joins
	if _, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "DEVBOX_TOKEN": "old"}), hostname); err != nil {
		t.Errorf("an old env file: %v", err)
	}
}

func TestHostConfigDefaults(t *testing.T) {
	c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOME": "/home/someone"}), func() (string, error) { return "Host-1", nil })
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "host-1" || c.Interval != 15*time.Second || c.Server != "https://x" || c.KeyFile != "/home/someone/.config/intelligence/host.key" {
		t.Errorf("config = %+v", c)
	}
	c, _ = hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_KEY_FILE": "/etc/host.key"}), func() (string, error) { return "h", nil })
	if c.KeyFile != "/etc/host.key" {
		t.Errorf("HOST_KEY_FILE: %q", c.KeyFile)
	}
}

// HOST_DEVBOX_WIPE=on, which only devbox provisioning writes, lets the server's devbox_header_wipe
// destroy the host's LUKS header at teardown; any other host refuses it.
func TestHostConfigDevboxWipe(t *testing.T) {
	c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x"}), func() (string, error) { return "h", nil })
	if err != nil || c.DevboxWipe {
		t.Errorf("default: wipe = %v, %v", c.DevboxWipe, err)
	}
	c, err = hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_DEVBOX_WIPE": "on"}), func() (string, error) { return "h", nil })
	if err != nil || !c.DevboxWipe {
		t.Errorf("on: wipe = %v, %v", c.DevboxWipe, err)
	}
	if _, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_DEVBOX_WIPE": "yes"}), func() (string, error) { return "h", nil }); err == nil {
		t.Error("HOST_DEVBOX_WIPE=yes accepted")
	}
}

func TestHostConfigOverrides(t *testing.T) {
	c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "DEVBOX_TOKEN": "t",
		"HOST_NAME": "host-2", "HOST_INTERVAL": "1m"}), func() (string, error) { return "h", nil })
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "host-2" || c.Interval != time.Minute {
		t.Errorf("config = %+v", c)
	}
	if _, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "DEVBOX_TOKEN": "t", "HOST_NAME": "bad name"}),
		func() (string, error) { return "h", nil }); err == nil {
		t.Errorf("an invalid HOST_NAME should be refused")
	}
}

// HOST_POOL, HOST_LABELS and HOST_RUN_SLOTS go into the host's capacity frame; a bad one stops the
// host at start, not at its first frame.
func TestHostConfigCapacity(t *testing.T) {
	hostname := func() (string, error) { return "h", nil }
	c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x"}), hostname)
	if err != nil || c.Capacity.Pool != "default" || c.Capacity.Slots != 0 || len(c.Capacity.Labels) != 0 {
		t.Errorf("default: %+v, %v", c.Capacity, err)
	}
	c, err = hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_POOL": "gpu", "HOST_LABELS": "gpu=rtx4090",
		"HOST_RUN_SLOTS": "2"}), hostname)
	if err != nil || c.Capacity.Pool != "gpu" || c.Capacity.Slots != 2 || c.Capacity.Labels["gpu"] != "rtx4090" {
		t.Errorf("set: %+v, %v", c.Capacity, err)
	}
	if _, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_RUN_SLOTS": "lots"}), hostname); err == nil ||
		!strings.Contains(err.Error(), "HOST_RUN_SLOTS") {
		t.Errorf("bad HOST_RUN_SLOTS: %v", err)
	}
}

func TestServerConfigNeedsBothDatabaseURLs(t *testing.T) {
	if _, err := serverConfig(env(map[string]string{"READONLY_DATABASE_URL": "postgres://ro:p@db/app"})); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Errorf("err = %v, want DATABASE_URL missing", err)
	}
	if _, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://app:p@db/app"})); err == nil || !strings.Contains(err.Error(), "READONLY_DATABASE_URL") {
		t.Errorf("err = %v, want READONLY_DATABASE_URL missing", err)
	}
	if _, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://db/app"})); err == nil {
		t.Errorf("a read-only URL without a user and password should be refused")
	}
}

func TestServerConfigReadsTheReadonlyRoleFromItsURL(t *testing.T) {
	c, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://intelligence_ro:s3cr%40t@db/app?sslmode=disable"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ReadonlyRole != "intelligence_ro" || c.ReadonlyPassword != "s3cr@t" || c.BinDir != "/usr/local/share/intelligence/host" {
		t.Errorf("config = %+v", c)
	}
	if c.VAPID != nil {
		t.Errorf("VAPID should be nil when unset")
	}
	if len(c.HostMonitoringOrder) != 0 {
		t.Errorf("HostMonitoringOrder = %v, want empty when unset", c.HostMonitoringOrder)
	}
}

func TestServerConfigReadsTheSecretBrokerRoleFromItsURL(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	c, err := serverConfig(env(base))
	if err != nil || c.SecretBrokerRole != "" {
		t.Fatalf("unset: %+v %v", c.SecretBrokerRole, err)
	}
	with := func(u string) map[string]string {
		m := map[string]string{"SECRET_BROKER_DATABASE_URL": u}
		for k, v := range base {
			m[k] = v
		}
		return m
	}
	c, err = serverConfig(env(with("postgres://intelligence_broker:b%40p@db/app")))
	if err != nil || c.SecretBrokerRole != "intelligence_broker" || c.SecretBrokerPassword != "b@p" {
		t.Fatalf("set: %q %v", c.SecretBrokerRole, err)
	}
	for _, u := range []string{"postgres://db/app", "postgres://ro:p@db/app", "postgres://app:p@db/app"} {
		if _, err := serverConfig(env(with(u))); err == nil {
			t.Errorf("SECRET_BROKER_DATABASE_URL %s accepted", u)
		}
	}
}

func TestServerConfigReadsTheBotReplyLengthCheck(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]int{"": 60, "on": 60, " off ": 0, "maybe": -1} {
		c, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://owner@db/app", "READONLY_DATABASE_URL": "postgres://reader:pw@db/app", "BOT_REPLY_LENGTH_CHECK": v}))
		if (err != nil) != (want < 0) || err == nil && c.BotReplyWords != want {
			t.Errorf("%q: %d words (%v), want %d", v, c.BotReplyWords, err, want)
		}
	}
}

func TestServerConfigReadsTheBotAskCheck(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]bool{"": true, "on": true, " off ": false, "maybe": false} {
		c, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://owner@db/app", "READONLY_DATABASE_URL": "postgres://reader:pw@db/app", "BOT_ASK_CHECK": v}))
		if (err != nil) != (v == "maybe") || err == nil && c.BotAskChecks != want {
			t.Errorf("%q: %v (%v), want %v", v, c.BotAskChecks, err, want)
		}
	}
}

func TestServerConfigParsesHostMonitoringOrder(t *testing.T) {
	base := func(order string) map[string]string {
		m := map[string]string{
			"DATABASE_URL":          "postgres://app:p@db/app",
			"READONLY_DATABASE_URL": "postgres://ro:p@db/app",
		}
		if order != "" {
			m["HOST_MONITORING_ORDER"] = order
		}
		return m
	}
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"unset", "", nil},
		{"whitespace and empty entries", " ,  , ", nil},
		{"trimmed and deduplicated", " host-a , , host-b , host-a , host-c , host-b ", []string{"host-a", "host-b", "host-c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := serverConfig(env(base(tc.raw)))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(c.HostMonitoringOrder, tc.want) {
				t.Errorf("HostMonitoringOrder = %v, want %v", c.HostMonitoringOrder, tc.want)
			}
		})
	}
}

func TestServerConfigParsesVAPID(t *testing.T) {
	pub, priv, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		"DATABASE_URL":          "postgres://app:p@db/app",
		"READONLY_DATABASE_URL": "postgres://ro:p@db/app",
		"VAPID_PUBLIC_KEY":      pub,
		"VAPID_PRIVATE_KEY":     priv,
		"VAPID_SUBJECT":         "mailto:alerts@example.com",
	}
	c, err := serverConfig(env(base))
	if err != nil {
		t.Fatalf("serverConfig with VAPID: %v", err)
	}
	if c.VAPID == nil || c.VAPID.PublicKey != pub {
		t.Fatalf("VAPID = %+v, want pub %q", c.VAPID, pub)
	}
	delete(base, "VAPID_SUBJECT")
	if _, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "VAPID") {
		t.Errorf("partial VAPID should fail, got %v", err)
	}
}

func TestRunVAPIDKeysPrintsValidEnvVars(t *testing.T) {
	var buf bytes.Buffer
	if err := runVAPIDKeys([]string{"-subject", "mailto:ops@example.com"}, &buf); err != nil {
		t.Fatalf("runVAPIDKeys: %v", err)
	}
	vals := map[string]string{
		"DATABASE_URL":          "postgres://app:p@db/app",
		"READONLY_DATABASE_URL": "postgres://ro:p@db/app",
	}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("bad env line %q", line)
		}
		vals[k] = v
	}
	if vals["VAPID_SUBJECT"] != "mailto:ops@example.com" || vals["VAPID_PUBLIC_KEY"] == "" || vals["VAPID_PRIVATE_KEY"] == "" {
		t.Fatalf("unexpected output:\n%s", buf.String())
	}
	c, err := serverConfig(env(vals))
	if err != nil {
		t.Fatalf("serverConfig refused generated keys: %v", err)
	}
	if c.VAPID == nil || c.VAPID.PublicKey != vals["VAPID_PUBLIC_KEY"] {
		t.Fatalf("parsed VAPID mismatch: %+v", c.VAPID)
	}

	buf.Reset()
	if err := runVAPIDKeys([]string{"-subject", "http://bad.example.com"}, &buf); err == nil {
		t.Errorf("invalid subject should fail")
	}
}

func TestHostAutoUpdateCanBeTurnedOff(t *testing.T) {
	base := map[string]string{"HOST_SERVER": "https://x", "DEVBOX_TOKEN": "t"}
	c, _ := hostConfig(env(base), func() (string, error) { return "h", nil })
	if !c.AutoUpdate {
		t.Errorf("auto-update should default on")
	}
	base["HOST_AUTOUPDATE"] = "off"
	c, _ = hostConfig(env(base), func() (string, error) { return "h", nil })
	if c.AutoUpdate {
		t.Errorf("HOST_AUTOUPDATE=off should turn it off")
	}
}

func TestHostKeepsTheMarksOfBotStartsInItsStateDirectory(t *testing.T) {
	home := t.TempDir()
	m := botStartMarks(home)
	if m == nil || m.Dir != filepath.Join(home, ".local", "state", "intelligence-host", "bot-starts") {
		t.Fatalf("marks = %+v", m)
	}
	cmd := hostclient.Command{ID: "start", Kind: hostclient.BotTurnStartKind, Attempt: 1}
	if !m.NeverGiven(cmd) {
		t.Error("the store was not opened")
	}
	if botStartMarks("") != nil {
		t.Error("a store with no home directory")
	}
}

func TestHostPaseoHome(t *testing.T) {
	base := map[string]string{"HOST_SERVER": "https://x", "DEVBOX_TOKEN": "t", "HOME": "/home/someone"}
	c, err := hostConfig(env(base), func() (string, error) { return "h", nil })
	if err != nil || c.PaseoHome != "/home/someone/.paseo" {
		t.Errorf("PaseoHome = %q (err %v), want ~/.paseo", c.PaseoHome, err)
	}
	base["HOST_PASEO_HOME"] = "/srv/paseo"
	if c, _ := hostConfig(env(base), func() (string, error) { return "h", nil }); c.PaseoHome != "/srv/paseo" {
		t.Errorf("PaseoHome = %q, want the override", c.PaseoHome)
	}
}

func TestProbeConfig(t *testing.T) {
	c := probeConfig(env(map[string]string{"PROBE_SERVER": "https://x", "PROBE_USER": "dev"}))
	if c.Server != "https://x" || c.User != "dev" || c.Socket != "/run/intelligence/probe.sock" || !c.AutoUpdate {
		t.Errorf("config = %+v", c)
	}
	if c := probeConfig(env(map[string]string{"PROBE_AUTOUPDATE": "off", "PROBE_SOCKET": "/s"})); c.AutoUpdate || c.Socket != "/s" {
		t.Errorf("config = %+v", c)
	}
}

func TestHostProbeSocketDefault(t *testing.T) {
	c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "DEVBOX_TOKEN": "t"}), func() (string, error) { return "b", nil })
	if err != nil || c.ProbeSocket != "/run/intelligence/probe.sock" {
		t.Errorf("probe socket = %q, %v", c.ProbeSocket, err)
	}
}

// A host installed before dev boxes were called hosts runs the new binary (self-update) from its
// old unit: `intelligence devbox`, with DEVBOX_* variables and its key in devbox.key. It keeps working.
func TestHostConfigReadsTheDevboxNamesFromBeforeTheRename(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "devbox.key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := map[string]string{"HOME": home, "DEVBOX_SERVER": "https://x", "DEVBOX_NAME": "old-1", "DEVBOX_INTERVAL": "1m",
		"DEVBOX_AUTOUPDATE": "off", "DEVBOX_PASEO_HOME": "/p", "DEVBOX_PROBE_SOCKET": "off"}
	hostname := func() (string, error) { return "h", nil }
	c, err := hostConfig(env(old), hostname)
	if err != nil {
		t.Fatal(err)
	}
	if c.Server != "https://x" || c.Name != "old-1" || c.Interval != time.Minute || c.AutoUpdate || c.PaseoHome != "/p" ||
		c.ProbeSocket != "" || c.KeyFile != filepath.Join(dir, "devbox.key") {
		t.Errorf("config = %+v", c)
	}
	old["HOST_NAME"] = "new-1"
	if c, _ := hostConfig(env(old), hostname); c.Name != "new-1" {
		t.Errorf("HOST_NAME should win over DEVBOX_NAME: %q", c.Name)
	}
	if err := os.WriteFile(filepath.Join(dir, "host.key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, _ := hostConfig(env(old), hostname); c.KeyFile != filepath.Join(dir, "host.key") {
		t.Errorf("host.key should win over devbox.key: %q", c.KeyFile)
	}
}

func TestDevboxIsTheHostCommand(t *testing.T) {
	if got := command([]string{"intelligence", "devbox"}); got != "host" {
		t.Errorf("command(devbox) = %q, want host", got)
	}
	if got := command([]string{"intelligence"}); got != "server" {
		t.Errorf("command() = %q, want server", got)
	}
}

func TestServerConfigReadsDevboxBinariesFromBeforeTheRename(t *testing.T) {
	c, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://app:p@db/app",
		"READONLY_DATABASE_URL": "postgres://ro:p@db/app", "DEVBOX_BINARIES": "/old"}))
	if err != nil || c.BinDir != "/old" {
		t.Errorf("BinDir = %q, %v; want /old", c.BinDir, err)
	}
}

func TestServerConfigReadsTheWorkflowQueueLimits(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	c, err := serverConfig(env(base))
	if err != nil || c.QueueLimits != workflow.DefaultLimits() {
		t.Fatalf("default limits = %+v, %v", c.QueueLimits, err)
	}
	set := map[string]string{"WORKFLOW_QUEUE_CPU_PCT": "70", "WORKFLOW_QUEUE_MEM_PCT": "off", "WORKFLOW_QUEUE_LOAD_PER_CPU": "2.5",
		"WORKFLOW_QUEUE_MEM_PEAK_PCT": "90", "WORKFLOW_QUEUE_MEM_PEAKS": "2", "WORKFLOW_QUEUE_MIN_DISK_FREE": "15GiB", "WORKFLOW_QUEUE_REPLACE_AFTER": "45m",
		"WORKFLOW_QUEUE_HEAVY_START_CHECKS": "on"}
	for k, v := range base {
		set[k] = v
	}
	c, err = serverConfig(env(set))
	if err != nil {
		t.Fatal(err)
	}
	if l := c.QueueLimits; l.CPUPct != 70 || l.MemPct != 0 || l.LoadPerCPU != 2.5 || l.MemPeakPct != 90 || l.MemPeaks != 2 || l.MinDiskFreeBytes != 15<<30 || l.ReplaceAfter != 45*time.Minute || !l.HeavyStartChecks {
		t.Errorf("limits = %+v", l)
	}
	if l := workflow.DefaultLimits(); l.MinDiskFreeBytes != 10<<30 {
		t.Errorf("default min disk free = %d, want 10 GiB", l.MinDiskFreeBytes)
	}
	if l := workflow.DefaultLimits(); l.MemPct != 80 || l.MemPeakPct != 95 || l.MemPeaks != 1 {
		t.Errorf("default memory limits = %+v, want 80%% now, 95%% should a new run's peak meet the largest to come", l)
	}
	if l := workflow.DefaultLimits(); l.ReplaceAfter != 30*time.Minute {
		t.Errorf("default re-place wait = %s, want 30m", l.ReplaceAfter)
	}
	if workflow.DefaultLimits().HeavyStartChecks {
		t.Error("the checks of heavy starts are on by default, want them off")
	}
	off := map[string]string{"WORKFLOW_QUEUE_REPLACE_AFTER": "off", "WORKFLOW_QUEUE_MIN_DISK_FREE": "off"}
	for k, v := range base {
		off[k] = v
	}
	if c, err := serverConfig(env(off)); err != nil || c.QueueLimits.ReplaceAfter != 0 || c.QueueLimits.MinDiskFreeBytes != 0 {
		t.Errorf("off limits: replace=%s disk=%d, %v; want 0", c.QueueLimits.ReplaceAfter, c.QueueLimits.MinDiskFreeBytes, err)
	}
	for v, want := range map[string]bool{"": false, "0": false, "off": false, "1": true, "on": true} {
		one := map[string]string{"WORKFLOW_QUEUE_HEAVY_START_CHECKS": v}
		for k, v := range base {
			one[k] = v
		}
		wantLimits := workflow.DefaultLimits()
		wantLimits.HeavyStartChecks = want
		if c, err := serverConfig(env(one)); err != nil || c.QueueLimits != wantLimits {
			t.Errorf("heavy start checks %q: limits = %+v, %v; want only the checks set, to %v", v, c.QueueLimits, err, want)
		}
	}
	if workflow.DefaultLimits().RepositoryLimit {
		t.Error("the limit on a repository's open runs is on by default, want it only recorded")
	}
	for v, want := range map[string]bool{"": false, "0": false, "off": false, "1": true, "on": true} {
		one := map[string]string{"WORKFLOW_QUEUE_REPOSITORY_LIMIT": v}
		for k, v := range base {
			one[k] = v
		}
		wantLimits := workflow.DefaultLimits()
		wantLimits.RepositoryLimit = want
		if c, err := serverConfig(env(one)); err != nil || c.QueueLimits != wantLimits {
			t.Errorf("repository limit %q: limits = %+v, %v; want only it set, to %v", v, c.QueueLimits, err, want)
		}
	}
	if workflow.DefaultLimits().DynamicAdmission {
		t.Error("the dynamic check decides by default, want it only recorded")
	}
	for v, want := range map[string]bool{"": false, "0": false, "off": false, "1": true, "on": true} {
		one := map[string]string{"WORKFLOW_QUEUE_DYNAMIC_ADMISSION": v}
		for k, v := range base {
			one[k] = v
		}
		wantLimits := workflow.DefaultLimits()
		wantLimits.DynamicAdmission = want
		if c, err := serverConfig(env(one)); err != nil || c.QueueLimits != wantLimits {
			t.Errorf("dynamic admission %q: limits = %+v, %v; want only it set, to %v", v, c.QueueLimits, err, want)
		}
	}
	for k, v := range map[string]string{"WORKFLOW_QUEUE_DYNAMIC_ADMISSION": "maybe", "WORKFLOW_QUEUE_REPOSITORY_LIMIT": "maybe", "WORKFLOW_QUEUE_CPU_PCT": "lots", "WORKFLOW_QUEUE_MEM_PEAKS": "1.5", "WORKFLOW_QUEUE_MEM_PEAK_PCT": "-1",
		"WORKFLOW_QUEUE_MIN_DISK_FREE": "10", "WORKFLOW_QUEUE_REPLACE_AFTER": "soon", "WORKFLOW_QUEUE_HEAVY_START_CHECKS": "maybe"} {
		bad := map[string]string{k: v}
		for k, v := range base {
			bad[k] = v
		}
		if _, err := serverConfig(env(bad)); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("a bad %s should be refused: %v", k, err)
		}
	}
}

func TestServerConfigReadsTheAssemblyAIKey(t *testing.T) {
	c, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://app:p@db/app",
		"READONLY_DATABASE_URL": "postgres://ro:p@db/app", "ASSEMBLYAI_API_KEY": "k",
		"DICTATION_KEYTERMS": " Paseo , CustomTerm , , "}))
	if err != nil || c.AssemblyAIKey != "k" {
		t.Errorf("AssemblyAIKey = %q, %v; want k", c.AssemblyAIKey, err)
	}
	if len(c.DictationKeyterms) != 2 || c.DictationKeyterms[0] != "Paseo" || c.DictationKeyterms[1] != "CustomTerm" {
		t.Errorf("DictationKeyterms = %q, want [Paseo CustomTerm]", c.DictationKeyterms)
	}
}

// PDW_REVIEW_ORIGIN is PDW's exact https origin, never Intelligence's own, and needs the account that reviews
// there. Unset, PDW's review app is off.
func TestPDWReviewOriginSetting(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app", "PUBLIC_URL": "https://intelligence.example.com",
		"PDW_URL": "https://pdw.example.com", "PDW_API_KEY": "test-key", "PDW_INTELLIGENCE_ACCOUNT": "owner"}
	for raw, want := range map[string]string{"": "", " ": "", "https://pdw.example.com": "https://pdw.example.com", "https://PDW.example.com:443/": "https://pdw.example.com", "https://pdw.example.com:8443": "https://pdw.example.com:8443"} {
		base["PDW_REVIEW_ORIGIN"] = raw
		if c, err := serverConfig(env(base)); err != nil || c.PDWReviewOrigin != want {
			t.Errorf("PDW_REVIEW_ORIGIN=%q: %q, %v; want %q", raw, c.PDWReviewOrigin, err, want)
		}
	}
	for _, bad := range []string{"http://pdw.example.com", "http://localhost:8080", "https://pdw.example.com/mcp", "https://someone@example.com", "https://*.example.com", "pdw.example.com", "https://intelligence.example.com", "https://a.example.com https://b.example.com", "https://pdw.example.com;script-src *"} {
		base["PDW_REVIEW_ORIGIN"] = bad
		if c, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "PDW_REVIEW_ORIGIN") {
			t.Errorf("PDW_REVIEW_ORIGIN=%q accepted as %q: %v", bad, c.PDWReviewOrigin, err)
		}
	}
	base["PDW_REVIEW_ORIGIN"] = "https://pdw.example.com"
	delete(base, "PDW_URL")
	delete(base, "PDW_API_KEY")
	delete(base, "PDW_INTELLIGENCE_ACCOUNT")
	if _, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "PDW_INTELLIGENCE_ACCOUNT") {
		t.Errorf("without the account that reviews: %v", err)
	}
}

// OUTLINER_URL is one exact origin, written as a browser writes it, and never Intelligence's own: the
// page frames it with allow-same-origin.
func TestServerConfigReadsTheOutlinersAddress(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app", "PUBLIC_URL": "https://intelligence.example.com:8443"}
	for raw, want := range map[string]string{
		"":                                  "",
		"https://outliner.example.com:8443": "https://outliner.example.com:8443",
		" https://Outliner.example.com/ ":   "https://outliner.example.com",
		"https://outliner.example.com:443":  "https://outliner.example.com",
		"http://localhost:8765":             "http://localhost:8765",
		"http://127.0.0.1:80":               "http://127.0.0.1",
	} {
		base["OUTLINER_URL"] = raw
		if c, err := serverConfig(env(base)); err != nil || c.OutlinerURL != want {
			t.Errorf("OUTLINER_URL=%q: %q, %v; want %q", raw, c.OutlinerURL, err, want)
		}
	}
	for _, bad := range []string{"outliner.example.com", "http://outliner.example.com", "https://outliner.example.com/proposals", "https://outliner.example.com?x=1", "https://outliner.example.com#x",
		"https://someone@example.com", "https://*.example.com", "https://a.example.com,https://b.example.com", "https://a.example.com https://b.example.com", "https://a.example.com:0", "https://a.example.com:99999",
		"https://a.example.com:", "javascript:alert(1)", "https://intelligence.example.com:8443", "https://INTELLIGENCE.example.com:8443/"} {
		base["OUTLINER_URL"] = bad
		if c, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "OUTLINER_URL") {
			t.Errorf("OUTLINER_URL=%q accepted as %q: %v", bad, c.OutlinerURL, err)
		}
	}
}

func TestServerConfigReadsTheEmbedSigningKey(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	if c, err := serverConfig(env(base)); err != nil || c.EmbedSigningKey != "" {
		t.Errorf("unset: %q, %v; want none and no error", c.EmbedSigningKey, err)
	}
	base["EMBED_SIGNING_KEY"] = strings.Repeat("k", 32)
	if c, err := serverConfig(env(base)); err != nil || c.EmbedSigningKey != strings.Repeat("k", 32) {
		t.Errorf("set: %q, %v", c.EmbedSigningKey, err)
	}
	base["EMBED_SIGNING_KEY"] = "short"
	if _, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "EMBED_SIGNING_KEY") {
		t.Errorf("too short: %v", err)
	}
}

func TestServerConfigTurnsEmailTriggersOnWithBothGoogleSettings(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	if c, err := serverConfig(env(base)); err != nil || c.Google != nil || c.EmailKey != nil {
		t.Errorf("without settings: %+v, %v; want email off", c, err)
	}
	base["GOOGLE_OAUTH_CLIENT_JSON"] = `{"installed":{"client_id":"id","client_secret":"s"}}`
	if _, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "CONNECTIONS_KEY") {
		t.Errorf("a client without a key: %v", err)
	}
	base["CONNECTIONS_KEY"] = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	base["PUBLIC_URL"] = "https://intelligence.example.com"
	c, err := serverConfig(env(base))
	if err != nil || c.Google == nil || !c.Google.Installed || c.EmailKey == nil || c.PublicURL != "https://intelligence.example.com" {
		t.Errorf("with both: %+v, %v", c, err)
	}
	base["CONNECTIONS_KEY"] = "short"
	if _, err := serverConfig(env(base)); err == nil {
		t.Error("a bad key: no error")
	}
}

func TestVoiceMemoConfigRequiresAnOriginKeyAndAccount(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	base["PDW_URL"] = "https://pdw.example.com"
	if _, err := serverConfig(env(base)); err == nil {
		t.Fatal("unbound PDW connection accepted")
	}
	base["PDW_API_KEY"] = "test-key"
	base["PDW_INTELLIGENCE_ACCOUNT"] = "owner"
	if _, err := serverConfig(env(base)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://pdw.example.com", "https://pdw.example.com/api", "https://pdw.example.com?token=secret"} {
		base["PDW_URL"] = bad
		if _, err := serverConfig(env(base)); err == nil {
			t.Errorf("invalid origin accepted: %s", bad)
		}
	}
}

func TestHostAlertsNeedPDWAndANotifyKey(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	c, err := serverConfig(env(base))
	if err != nil || c.PDWNotifyKey != "" {
		t.Fatalf("off by default: %+v %v", c.PDWNotifyKey, err)
	}
	if c.NotifyLocation == nil || c.NotifyLocation.String() != "America/New_York" {
		t.Fatalf("default zone: %v", c.NotifyLocation)
	}
	base["PDW_NOTIFY_KEY"] = "notify-key"
	if _, err := serverConfig(env(base)); err == nil {
		t.Fatal("a notify key without PDW_URL and PDW_INTELLIGENCE_ACCOUNT accepted")
	}
	base["PDW_URL"], base["PDW_API_KEY"], base["PDW_INTELLIGENCE_ACCOUNT"] = "https://pdw.example.com", "test-key", "owner"
	base["NOTIFY_TIME_ZONE"] = "Europe/Berlin"
	c, err = serverConfig(env(base))
	if err != nil || c.PDWNotifyKey != "notify-key" || c.NotifyLocation.String() != "Europe/Berlin" {
		t.Fatalf("%q %v %v", c.PDWNotifyKey, c.NotifyLocation, err)
	}
	base["NOTIFY_TIME_ZONE"] = "Mars/Olympus"
	if _, err := serverConfig(env(base)); err == nil {
		t.Fatal("a bad zone accepted")
	}
}

func TestVoiceMemoPollInterval(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	for _, tt := range []struct {
		value string
		want  time.Duration
		bad   bool
	}{
		{"", time.Second, false}, {"5s", 5 * time.Second, false}, {"500ms", 0, true}, {"0", 0, true}, {"bad", 0, true},
	} {
		base["VOICE_MEMO_POLL_INTERVAL"] = tt.value
		c, err := serverConfig(env(base))
		if (err != nil) != tt.bad || (!tt.bad && c.VoiceMemoInterval != tt.want) {
			t.Fatalf("%q: interval=%v, error=%v", tt.value, c.VoiceMemoInterval, err)
		}
	}
}

func TestEmailPollInterval(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	for _, tt := range []struct {
		value string
		want  time.Duration
		bad   bool
	}{
		{"", time.Second, false}, {"2s", 2 * time.Second, false}, {"100ms", 0, true}, {"0", 0, true}, {"bad", 0, true},
	} {
		base["EMAIL_POLL_INTERVAL"] = tt.value
		c, err := serverConfig(env(base))
		if (err != nil) != tt.bad || (!tt.bad && c.EmailInterval != tt.want) {
			t.Fatalf("%q: interval=%v, error=%v", tt.value, c.EmailInterval, err)
		}
	}
}

func TestSecretsKeyConfig(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	c, err := serverConfig(env(base))
	if err != nil || c.SecretBox != nil {
		t.Fatalf("off by default: %v %v", c.SecretBox, err)
	}
	base["INTELLIGENCE_SECRETS_KEY"] = "c2hvcnQ="
	if _, err := serverConfig(env(base)); err == nil {
		t.Fatal("a short INTELLIGENCE_SECRETS_KEY was accepted")
	}
	base["INTELLIGENCE_SECRETS_KEY"] = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	if c, err = serverConfig(env(base)); err != nil || c.SecretBox == nil {
		t.Fatalf("a 32-byte key: %v %v", c.SecretBox, err)
	}
}

// A devbox's leased credentials live in /run/devbox-secrets unless HOST_BROKER_SECRETS_DIR says
// otherwise ("off": none). runHost syncs leases only when the directory exists.
func TestHostConfigBrokerDir(t *testing.T) {
	h := func() (string, error) { return "h", nil }
	c, _ := hostConfig(env(map[string]string{"HOST_SERVER": "https://x"}), h)
	if c.BrokerDir != "/run/devbox-secrets" {
		t.Errorf("default %q", c.BrokerDir)
	}
	c, _ = hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_BROKER_SECRETS_DIR": "off"}), h)
	if c.BrokerDir != "" {
		t.Errorf("off: %q", c.BrokerDir)
	}
	if _, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x", "HOST_BROKER_SECRETS_DIR": "relative"}), h); err == nil {
		t.Error("a relative HOST_BROKER_SECRETS_DIR was taken")
	}
}

// A devbox's host.env names the US agent proxy (HOST_AGENT_PROXY, with HOST_AGENT_NO_PROXY's extra
// direct hosts): every agent the host starts gets the proxy env, with the server's host direct.
// Any other host has none, and its agents run as before.
func TestHostConfigAgentProxy(t *testing.T) {
	h := func() (string, error) { return "h", nil }
	c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://x.example.com"}), h)
	if err != nil || c.AgentEnv != nil {
		t.Errorf("default: %v, %v", c.AgentEnv, err)
	}
	c, err = hostConfig(env(map[string]string{"HOST_SERVER": "https://intelligence.example.com",
		"HOST_AGENT_PROXY": "http://192.0.2.10:3128", "HOST_AGENT_NO_PROXY": "pdw.example.org,198.51.100.0/24"}), h)
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentEnv["HTTPS_PROXY"] != "http://192.0.2.10:3128" || c.AgentEnv["NODE_USE_ENV_PROXY"] != "1" {
		t.Errorf("env %v", c.AgentEnv)
	}
	for _, want := range []string{",intelligence.example.com,", ",pdw.example.org,", ",198.51.100.0/24"} {
		if !strings.Contains(c.AgentEnv["NO_PROXY"]+",", want) {
			t.Errorf("NO_PROXY %q lacks %q", c.AgentEnv["NO_PROXY"], want)
		}
	}
	for _, bad := range []map[string]string{
		{"HOST_AGENT_PROXY": "https://192.0.2.10:3128"},
		{"HOST_AGENT_PROXY": "http://user:pw@192.0.2.10:3128"},
		{"HOST_AGENT_PROXY": "http://192.0.2.10:3128", "HOST_AGENT_NO_PROXY": "bad host"},
	} {
		bad["HOST_SERVER"] = "https://x"
		if _, err := hostConfig(env(bad), h); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestServerConfigDevboxAutoscaling(t *testing.T) {
	base := map[string]string{
		"DATABASE_URL":          "postgres://app:p@db/app",
		"READONLY_DATABASE_URL": "postgres://ro:p@db/app",
	}
	c, err := serverConfig(env(base))
	if err != nil {
		t.Fatalf("unconfigured serverConfig: %v", err)
	}
	if c.DevboxReconciler != nil || c.DevboxDetector != nil {
		t.Fatalf("expected devbox autoscaling off by default, got rec=%v det=%v", c.DevboxReconciler, c.DevboxDetector)
	}

	// Partial config (missing S3/image env) fails clearly.
	partial := map[string]string{
		"DATABASE_URL":          base["DATABASE_URL"],
		"READONLY_DATABASE_URL": base["READONLY_DATABASE_URL"],
		"DEVBOXES_ROBOT_USER":   "robot-user",
	}
	if _, err := serverConfig(env(partial)); err == nil {
		t.Fatal("partial DEVBOXES_ROBOT_USER without password/S3 should fail")
	}

	// Full synthetic Robot config builds Reconciler + Detector with defaults.
	full := map[string]string{
		"DATABASE_URL":                  base["DATABASE_URL"],
		"READONLY_DATABASE_URL":         base["READONLY_DATABASE_URL"],
		"DEVBOXES_ROBOT_USER":           "robot-user",
		"DEVBOXES_ROBOT_PASSWORD":       "robot-pass",
		"DEVBOXES_S3_ENDPOINT":          "https://s3.example.com",
		"DEVBOXES_S3_BUCKET":            "devbox-images",
		"DEVBOXES_S3_ACCESS_KEY_ID":     "ak-test",
		"DEVBOXES_S3_SECRET_ACCESS_KEY": "sk-test",
		"DEVBOXES_IMAGE_KEY":            "devbox-ubuntu.tar.zst",
		"DEVBOXES_IMAGE_SHA256":         strings.Repeat("a", 64),
		"DEVBOXES_SERVER_URL":           "https://intelligence.example.com",
		"DEVBOXES_TAILSCALE_AUTH_KEY":   "tskey-" + "auth-test-not-real", // split: the devbox image's secret scan reads this file
	}
	c, err = serverConfig(env(full))
	if err != nil {
		t.Fatalf("full devbox serverConfig: %v", err)
	}
	// a box joins as a host (enrollment overlay) and destroys its own LUKS header at teardown
	robot, ok := c.DevboxReconciler.Providers["hetzner_auction"].(*devbox.RobotProvider)
	if !ok || robot.Overlay == nil || robot.LiveHeaderWipe == nil {
		t.Fatalf("robot provider not wired: %+v", c.DevboxReconciler.Providers)
	}
	if c.DevboxReconciler == nil || c.DevboxDetector == nil {
		t.Fatalf("expected Reconciler and Detector, got rec=%v det=%v", c.DevboxReconciler, c.DevboxDetector)
	}
	if c.DevboxReconciler.SessionUploads {
		t.Fatal("last session uploads are on with no upload key")
	}
	ingest := maps.Clone(full)
	maps.Copy(ingest, map[string]string{"DEVBOXES_PDW_URL": "https://pdw.example.com", "DEVBOXES_PDW_INGEST_ACCOUNT": "person@example.com",
		"DEVBOXES_PDW_INGEST_SECRET": "test-ingest-key-aaaaaaaaaaaaaaaaaaaaa"})
	if c, err := serverConfig(env(ingest)); err != nil || !c.DevboxReconciler.SessionUploads {
		t.Fatalf("last session uploads are off with an upload key: %v", err)
	}
	// the image catalog: the provider installs its active image; nobody may publish by default
	if robot.ActiveImage == nil || c.DevboxReconciler.Images == nil || c.DevboxReconciler.Images.MayPublish("host-1") {
		t.Fatalf("image catalog not wired: ActiveImage %v, Images %+v", robot.ActiveImage != nil, c.DevboxReconciler.Images)
	}
	if c.DevboxReconciler.Images.Store.Bucket != "devbox-images" || c.DevboxReconciler.Images.Keep != devbox.DefaultImageKeep {
		t.Errorf("image catalog store/keep = %+v", c.DevboxReconciler.Images)
	}
	if l := c.DevboxDetector.QueueLimits; l == nil || *l != c.QueueLimits {
		t.Errorf("Detector.QueueLimits = %+v, want the workflow queue's", l)
	}
	if c.DevboxDetector.Reconciler != c.DevboxReconciler {
		t.Error("Detector.Reconciler does not point to Reconciler")
	}
	if _, ok := c.DevboxReconciler.Providers["hetzner_auction"]; !ok {
		t.Fatalf("missing hetzner_auction provider: %+v", c.DevboxReconciler.Providers)
	}
	if c.DevboxReconciler.MaxActiveBoxes != 1 || c.DevboxDetector.QueueMinRuns != 2 ||
		c.DevboxDetector.QueueShortWait != 5*time.Minute || c.DevboxDetector.QueueLongWait != 10*time.Minute ||
		c.DevboxDetector.DenyCooldown != 30*time.Minute {
		t.Errorf("unexpected detector defaults: %+v", c.DevboxDetector)
	}
	if c.DevboxDetector.HostNamePrefix != "devbox" {
		t.Errorf("default detector HostNamePrefix = %q, want devbox", c.DevboxDetector.HostNamePrefix)
	}

	// Custom env overrides apply cleanly.
	full["DEVBOXES_MAX_ACTIVE_BOXES"] = "2"
	full["DEVBOXES_QUEUE_MIN_RUNS"] = "3"
	full["DEVBOXES_QUEUE_SHORT_WAIT"] = "4m"
	full["DEVBOXES_QUEUE_LONG_WAIT"] = "12m"
	full["DEVBOXES_DENY_COOLDOWN"] = "45m"
	full["DEVBOXES_IDLE_TIMEOUT"] = "90m"
	full["DEVBOXES_HARD_LIFETIME"] = "6h"
	full["DEVBOXES_BOX_SPEND_CAP_USD"] = "3.00"
	full["DEVBOXES_MONTHLY_BUDGET_USD"] = "75.00"
	full["DEVBOXES_PRIMARY_HOSTS"] = "host-1, host-2"
	full["DEVBOXES_NAME_PREFIX"] = "zrl-devbox"
	full["DEVBOXES_IMAGE_PUBLISHERS"] = "builder-1, builder-2"
	full["DEVBOXES_IMAGE_KEEP"] = "4"
	c, err = serverConfig(env(full))
	if err != nil {
		t.Fatalf("override devbox serverConfig: %v", err)
	}
	if c.DevboxReconciler.MaxActiveBoxes != 2 || c.DevboxDetector.QueueMinRuns != 3 ||
		c.DevboxDetector.QueueShortWait != 4*time.Minute || c.DevboxDetector.QueueLongWait != 12*time.Minute ||
		c.DevboxDetector.DenyCooldown != 45*time.Minute || len(c.DevboxDetector.PrimaryHosts) != 2 {
		t.Errorf("detector overrides not applied: %+v", c.DevboxDetector)
	}
	if c.DevboxReconciler.IdleTimeout != 90*time.Minute || c.DevboxReconciler.HardLifetime != 6*time.Hour ||
		c.DevboxReconciler.BoxSpendCapUSD != 3.00 || c.DevboxReconciler.MonthlyBudgetUSD != 75.00 {
		t.Errorf("reconciler overrides not applied: %+v", c.DevboxReconciler)
	}
	if imgs := c.DevboxReconciler.Images; !imgs.MayPublish("builder-2") || imgs.MayPublish("host-1") || imgs.Keep != 4 {
		t.Errorf("DEVBOXES_IMAGE_PUBLISHERS/KEEP not applied: %+v", imgs)
	}
	// One prefix names the boxes and scopes the shared-account sweep.
	prov, ok := c.DevboxReconciler.Providers["hetzner_auction"].(*devbox.RobotProvider)
	if c.DevboxDetector.HostNamePrefix != "zrl-devbox" || !ok || prov.HostNamePrefix != "zrl-devbox" {
		t.Errorf("DEVBOXES_NAME_PREFIX not applied: detector %q, provider %+v", c.DevboxDetector.HostNamePrefix, prov)
	}
	full["DEVBOXES_NAME_PREFIX"] = "Zrl_Devbox"
	if _, err := serverConfig(env(full)); err == nil || !strings.Contains(err.Error(), "DEVBOXES_NAME_PREFIX") {
		t.Fatalf("invalid DEVBOXES_NAME_PREFIX: err = %v", err)
	}
	full["DEVBOXES_NAME_PREFIX"] = "zrl-devbox"

	// Bad threshold value fails cleanly.
	full["DEVBOXES_MAX_ACTIVE_BOXES"] = "0"
	if _, err := serverConfig(env(full)); err == nil {
		t.Fatal("DEVBOXES_MAX_ACTIVE_BOXES=0 should fail")
	}
}

// Every Linux host syncs its broker leases into RAM: a devbox into /run/devbox-secrets, any other
// into $XDG_RUNTIME_DIR/intelligence-creds (a tmpfs, made 0700). macOS keeps its one login per
// provider (Keychain) and syncs nothing unless HOST_BROKER_SECRETS_DIR names a directory.
func TestLeaseDirPerPlatform(t *testing.T) {
	h := func() (string, error) { return "h", nil }
	run := t.TempDir()
	devbox := filepath.Join(t.TempDir(), "devbox-secrets")
	cfg := func(extra map[string]string) hostSettings {
		m := map[string]string{"HOST_SERVER": "https://x", "XDG_RUNTIME_DIR": run}
		for k, v := range extra {
			m[k] = v
		}
		c, err := hostConfig(env(m), h)
		if err != nil {
			t.Fatal(err)
		}
		if extra["HOST_BROKER_SECRETS_DIR"] == "" {
			c.BrokerDir = devbox // the devbox default, absent on this host
		}
		return c
	}
	getenv := func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": run}[k] }
	dir, err := leaseDir(cfg(nil), "linux", getenv)
	if err != nil || dir != filepath.Join(run, "intelligence-creds") {
		t.Fatalf("linux host: %q %v", dir, err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("made %v %v", st, err)
	}
	if dir, _ := leaseDir(cfg(nil), "darwin", getenv); dir != "" {
		t.Fatalf("macOS: %q", dir)
	}
	_ = os.Mkdir(devbox, 0o700)
	if dir, _ := leaseDir(cfg(nil), "linux", getenv); dir != devbox {
		t.Fatalf("devbox: %q", dir)
	}
	if dir, _ := leaseDir(cfg(map[string]string{"HOST_BROKER_SECRETS_DIR": "off"}), "linux", getenv); dir != "" {
		t.Fatalf("off: %q", dir)
	}
	named := filepath.Join(t.TempDir(), "creds")
	if dir, err := leaseDir(cfg(map[string]string{"HOST_BROKER_SECRETS_DIR": named}), "darwin", getenv); err != nil || dir != named {
		t.Fatalf("named: %q %v", dir, err)
	}
	if dir, _ := leaseDir(cfg(nil), "linux", func(string) string { return "" }); dir != devbox {
		t.Fatalf("no XDG_RUNTIME_DIR, devbox dir present: %q", dir)
	}
}

func TestServerConfigReadsDevboxPDW(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	c, err := serverConfig(env(base))
	if err != nil || c.DevboxPDW != nil {
		t.Fatalf("unset: %+v %v", c.DevboxPDW, err)
	}
	base["DEVBOXES_PDW_ISSUER_TOKEN"] = "pdw_issuer01_made-up"
	base["DEVBOXES_PDW_URL"] = "https://pdw.example.com"
	if _, err := serverConfig(env(base)); err == nil || !strings.Contains(err.Error(), "INTELLIGENCE_SECRETS_KEY") || strings.Contains(err.Error(), "pdw_issuer01_made-up") {
		t.Fatalf("without a secrets key: %v", err)
	}
	base["INTELLIGENCE_SECRETS_KEY"] = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	c, err = serverConfig(env(base))
	if err != nil || c.DevboxPDW == nil || c.DevboxPDW.BaseURL != "https://pdw.example.com" {
		t.Fatalf("set: %+v %v", c.DevboxPDW, err)
	}
}

func TestServerConfigReadsTheGatewayDefaultCap(t *testing.T) {
	with := func(v string) map[string]string {
		return map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app",
			"INTELLIGENCE_GATEWAY_DEFAULT_CAP_TOKENS": v}
	}
	c, err := serverConfig(env(with("")))
	if err != nil || c.GatewayDefaultCapTokens != 0 {
		t.Fatalf("unset: %d %v", c.GatewayDefaultCapTokens, err)
	}
	c, err = serverConfig(env(with("25000000")))
	if err != nil || c.GatewayDefaultCapTokens != 25_000_000 {
		t.Fatalf("set: %d %v", c.GatewayDefaultCapTokens, err)
	}
	for _, bad := range []string{"0", "-5", "lots"} {
		if _, err := serverConfig(env(with(bad))); err == nil || !strings.Contains(err.Error(), "INTELLIGENCE_GATEWAY_DEFAULT_CAP_TOKENS") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// The provider wrapper's note routes a run's agents to the relay only in gateway mode with new
// agents pointed at it; otherwise (no gateway, or HOST_GATEWAY_AGENTS=off) it lists the run
// workspaces but routes nothing, so a devbox's HOST_AGENT_PROXY is never mistaken for the relay.
func TestRunAgentsSyncFollowsGatewayMode(t *testing.T) {
	h := func() (string, error) { return "h", nil }
	ws := func() []string { return []string{"wks_run"} }
	base := map[string]string{"HOST_SERVER": "https://intelligence.example.com", "HOST_AGENT_PROXY": "http://192.0.2.10:3128"}
	c, err := hostConfig(env(base), h)
	if err != nil {
		t.Fatal(err)
	}
	if s := runAgentsSync(c, "/home/someone", ws, nil); len(s.Env) != 0 || s.Relay != "" || s.Path != "/home/someone/.config/intelligence/run-agents.json" {
		t.Fatalf("no gateway: %+v", s)
	}
	base["HOST_GATEWAY_URL"] = "https://gw.example.com:8443"
	base["HOST_GATEWAY_PROVIDERS"] = "claude,codex"
	if c, err = hostConfig(env(base), h); err != nil {
		t.Fatal(err)
	}
	s := runAgentsSync(c, "/home/someone", ws, nil)
	if s.Env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:13128/anthropic" || s.Relay != "127.0.0.1:13128" || strings.Join(s.Providers, ",") != "claude,codex" ||
		strings.Join(s.BotProviders, ",") != "claude,codex,antigravity" || strings.Join(c.Gateway.Spec.Providers, ",") != "claude,codex" {
		t.Fatalf("gateway mode: %+v", s)
	}
	base["HOST_GATEWAY_AGENTS"] = "off"
	if c, err = hostConfig(env(base), h); err != nil {
		t.Fatal(err)
	}
	if s := runAgentsSync(c, "/home/someone", ws, nil); len(s.Env) != 0 || s.Relay != "" || len(s.BotProviders) != 0 {
		t.Fatalf("agents off: %+v", s)
	}
}

// Gateway mode (the V2 canary on a V1 host): HOST_GATEWAY_URL turns on the loopback relay, and
// every new agent is pointed at it (its proxy, and Claude Code's base URL with a placeholder
// credential) instead of HOST_AGENT_PROXY; HOST_GATEWAY_AGENTS=off keeps the relay for the agents
// already pointed at it but starts new ones as before. Without HOST_GATEWAY_URL nothing changes.
func TestHostConfigGateway(t *testing.T) {
	h := func() (string, error) { return "h", nil }
	base := map[string]string{"HOST_SERVER": "https://intelligence.example.com",
		"HOST_AGENT_PROXY": "http://192.0.2.10:3128", "HOST_AGENT_NO_PROXY": "pdw.example.org"}
	c, err := hostConfig(env(base), h)
	if err != nil || c.Gateway != nil || c.AgentEnv["ANTHROPIC_BASE_URL"] != "" {
		t.Fatalf("no gateway: %+v %v %v", c.Gateway, c.AgentEnv, err)
	}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err = hostConfig(env(with("HOST_GATEWAY_URL", "https://gw.example.com:8443")), h)
	if err != nil {
		t.Fatal(err)
	}
	g := c.Gateway
	if g == nil || g.URL.String() != "https://gw.example.com:8443" || g.Proxy != "gw.example.com:3128" || g.Relay != "127.0.0.1:13128" || !g.Agents {
		t.Fatalf("defaults: %+v", g)
	}
	if len(g.Spec.Providers) != 1 || g.Spec.Providers[0] != "claude" || g.Spec.BudgetUSD != nil || g.Spec.CapTokens != 0 {
		t.Fatalf("default spec: %+v", g.Spec)
	}
	if c.AgentEnv["HTTPS_PROXY"] != "http://127.0.0.1:13128" || c.AgentEnv["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:13128/anthropic" ||
		c.AgentEnv["ANTHROPIC_AUTH_TOKEN"] != hostclient.GatewayRelayPlaceholder {
		t.Errorf("agent env %v", c.AgentEnv)
	}
	if !strings.Contains(c.AgentEnv["NO_PROXY"], "pdw.example.org") {
		t.Errorf("NO_PROXY %q lacks HOST_AGENT_NO_PROXY's", c.AgentEnv["NO_PROXY"])
	}
	if _, ok := c.MeterEnv["ANTHROPIC_AUTH_TOKEN"]; ok || c.MeterEnv["HTTPS_PROXY"] != "http://127.0.0.1:13128" {
		t.Errorf("meter env %v: want the proxy only", c.MeterEnv)
	}

	c, err = hostConfig(env(with("HOST_GATEWAY_URL", "https://gw.example.com:8443", "HOST_GATEWAY_PROXY", "gw2.example.com:4128",
		"HOST_GATEWAY_RELAY", "127.0.0.1:14000", "HOST_GATEWAY_PROVIDERS", "claude, codex", "HOST_GATEWAY_BUDGET_USD", "40",
		"HOST_GATEWAY_CAP_TOKENS", "20000000")), h)
	if err != nil {
		t.Fatal(err)
	}
	g = c.Gateway
	if g.Proxy != "gw2.example.com:4128" || g.Relay != "127.0.0.1:14000" || strings.Join(g.Spec.Providers, ",") != "claude,codex" ||
		g.BotPDW("11111111-2222-4333-8444-555555555555") || g.Spec.BudgetUSD == nil || *g.Spec.BudgetUSD != 40 || g.Spec.CapTokens != 20_000_000 {
		t.Fatalf("overrides: %+v %+v", g, g.Spec)
	}
	if c.AgentEnv["HTTPS_PROXY"] != "http://127.0.0.1:14000" {
		t.Errorf("overrides: %v", c.AgentEnv["HTTPS_PROXY"])
	}

	if c, err = hostConfig(env(with("HOST_GATEWAY_URL", "https://gw.example.com:8443", "HOST_GATEWAY_BOT_PDW", "")), h); err != nil || c.Gateway.BotPDW == nil {
		t.Fatalf("bot PDW off: %v", err)
	}

	// soft rollback: the relay stays, new agents start as before
	c, err = hostConfig(env(with("HOST_GATEWAY_URL", "https://gw.example.com:8443", "HOST_GATEWAY_AGENTS", "off")), h)
	if err != nil {
		t.Fatal(err)
	}
	if c.Gateway == nil || c.Gateway.Agents || c.AgentEnv["HTTPS_PROXY"] != "http://192.0.2.10:3128" || c.AgentEnv["ANTHROPIC_BASE_URL"] != "" {
		t.Errorf("agents off: %+v %v", c.Gateway, c.AgentEnv)
	}

	for _, bad := range [][]string{
		{"HOST_GATEWAY_URL", "gw.example.com:8443"},
		{"HOST_GATEWAY_URL", "https://someone@example.com:8443"},
		{"HOST_GATEWAY_URL", "https://gw.example.com:8443/anthropic"},
		{"HOST_GATEWAY_URL", "ftp://gw.example.com"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_RELAY", "0.0.0.0:13128"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_PROXY", "gw.example.com"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_PROVIDERS", "claude,nope"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_BUDGET_USD", "-1"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_CAP_TOKENS", "lots"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_AGENTS", "maybe"},
		{"HOST_GATEWAY_URL", "https://gw.example.com", "HOST_GATEWAY_BOT_PDW", "alpha-bot"},
		{"HOST_GATEWAY_BOT_PDW", "on"},
		{"HOST_GATEWAY_PROXY", "gw.example.com:3128"}, // a gateway setting with no gateway
	} {
		if _, err := hostConfig(env(with(bad...)), h); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// hostGatewayProviders merges the host's client gateway setup (client-gateway.json) and its active
// host gateway relay (HOST_GATEWAY_PROVIDERS when HOST_GATEWAY_AGENTS=on), so usage_sources.gateway
// marks every provider routed through the gateway even when client-gateway.json covers only a
// subset (e.g. antigravity in client-gateway.json, claude+codex in gateway.env).
func TestHostGatewayProvidersIncludesRelayAndClient(t *testing.T) {
	home := t.TempDir()
	if got := hostGatewayProviders(home, nil); len(got) != 0 {
		t.Fatalf("neither configured: got %v, want empty", got)
	}

	relayOn := &hostGateway{
		Agents: true,
		Spec:   hostclient.GatewayTokenSpec{Providers: []string{"claude", "codex"}},
	}
	if got := hostGatewayProviders(home, relayOn); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Fatalf("relay only: got %v, want [claude codex]", got)
	}

	relayOff := &hostGateway{
		Agents: false,
		Spec:   hostclient.GatewayTokenSpec{Providers: []string{"claude", "codex"}},
	}
	if got := hostGatewayProviders(home, relayOff); len(got) != 0 {
		t.Fatalf("relay off: got %v, want empty", got)
	}

	// Add an antigravity-only client-gateway.json + token + CA (like a host that splits
	// antigravity into client-gateway.json and claude,codex into gateway.env).
	tok := "igt_" + strings.Repeat("A", 43)
	if err := os.MkdirAll(filepath.Dir(clientgw.ConfigPath(home)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clientgw.TokenPath(home), []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := clientgw.WriteConfig(clientgw.ConfigPath(home), clientgw.Config{
		GatewayURL: "https://gw.example.com:8443",
		Providers:  []string{"antigravity"},
		GatewayCA:  clientgw.CAPath(home),
	}); err != nil {
		t.Fatal(err)
	}

	if got := hostGatewayProviders(home, nil); !slices.Equal(got, []string{"antigravity"}) {
		t.Fatalf("client only: got %v, want [antigravity]", got)
	}
	if got := hostGatewayProviders(home, relayOn); !slices.Equal(got, []string{"antigravity", "claude", "codex"}) {
		t.Fatalf("client + relay on: got %v, want [antigravity claude codex]", got)
	}
	if got := hostGatewayProviders(home, relayOff); !slices.Equal(got, []string{"antigravity"}) {
		t.Fatalf("client + relay off: got %v, want [antigravity]", got)
	}

	// Overlapping providers are deduplicated and sorted.
	relayOverlap := &hostGateway{
		Agents: true,
		Spec:   hostclient.GatewayTokenSpec{Providers: []string{"codex", "antigravity", "claude"}},
	}
	if got := hostGatewayProviders(home, relayOverlap); !slices.Equal(got, []string{"antigravity", "claude", "codex"}) {
		t.Fatalf("overlap: got %v, want [antigravity claude codex]", got)
	}
}

func TestServerConfigParsesRuntimeImagePublishers(t *testing.T) {
	c, err := serverConfig(env(map[string]string{
		"DATABASE_URL":             "postgres://app:p@db/app",
		"READONLY_DATABASE_URL":    "postgres://ro:p@db/app",
		"RUNTIME_IMAGE_PUBLISHERS": " builder-1 , , builder-2 ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.RuntimeImagePublishers, []string{"builder-1", "builder-2"}) {
		t.Errorf("RuntimeImagePublishers = %v", c.RuntimeImagePublishers)
	}
}

// The upload-only PDW key is off by default, turns on the reconciler's last upload with it, and a
// server refuses to start on one that is too short or is another PDW token it holds.
func TestServerConfigReadsDevboxPDWIngest(t *testing.T) {
	const key = "test-ingest-key-aaaaaaaaaaaaaaaaaaaaa"
	base := map[string]string{"DATABASE_URL": "postgres://app:p@db/app", "READONLY_DATABASE_URL": "postgres://ro:p@db/app"}
	c, err := serverConfig(env(base))
	if err != nil || c.DevboxPDWIngest != nil {
		t.Fatalf("unset: %v %v", c.DevboxPDWIngest, err)
	}
	base["DEVBOXES_PDW_URL"] = "https://pdw.example.com"
	base["DEVBOXES_PDW_INGEST_ACCOUNT"] = "person@example.com"
	base["DEVBOXES_PDW_INGEST_SECRET"] = key
	if c, err = serverConfig(env(base)); err != nil || c.DevboxPDWIngest == nil || c.DevboxPDWIngest.Secret != key {
		t.Fatalf("set: %v %v", c.DevboxPDWIngest, err)
	}
	for name, set := range map[string][2]string{
		"short":            {"DEVBOXES_PDW_INGEST_SECRET", "short"},
		"the issuer token": {"DEVBOXES_PDW_ISSUER_TOKEN", key},
	} {
		m := maps.Clone(base)
		m[set[0]] = set[1]
		m["INTELLIGENCE_SECRETS_KEY"] = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
		if _, err := serverConfig(env(m)); err == nil || strings.Contains(err.Error(), key) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFixedActionsSwitch(t *testing.T) {
	t.Parallel()
	for v, off := range map[string]bool{"": false, "on": false, "off": true} {
		c, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://owner@db/app", "READONLY_DATABASE_URL": "postgres://reader:pw@db/app", "WORKFLOW_FIXED_ACTIONS": v}))
		if err != nil || c.FixedActionsOff != off {
			t.Errorf("WORKFLOW_FIXED_ACTIONS=%q: off %v, %v", v, c.FixedActionsOff, err)
		}
	}
	if _, err := serverConfig(env(map[string]string{"DATABASE_URL": "postgres://owner@db/app", "READONLY_DATABASE_URL": "postgres://reader:pw@db/app", "WORKFLOW_FIXED_ACTIONS": "maybe"})); err == nil {
		t.Error("WORKFLOW_FIXED_ACTIONS=maybe was taken")
	}
}

func TestHostProductionToolsIsADirectoryOfItsOwn(t *testing.T) {
	t.Parallel()
	name := func() (string, error) { return "host-1", nil }
	for dir, ok := range map[string]bool{"": true, "/srv/example/tools": true, "tools": false} {
		c, err := hostConfig(env(map[string]string{"HOST_SERVER": "https://example.com", "HOST_KEY_FILE": "/srv/example/host.key", "HOST_PRODUCTION_TOOLS": dir}), name)
		if (err == nil) != ok || ok && c.ProductionTools != dir {
			t.Errorf("HOST_PRODUCTION_TOOLS=%q: %q, %v", dir, c.ProductionTools, err)
		}
	}
}
