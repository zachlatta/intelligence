package browsertest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type demoClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *demoClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *demoClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// Captures a What's New screenshot from a local throwaway instance when WAITING_QUEUE_DEMO_SCRIPT is set.
func TestWaitingQueueDemoScreenshot(t *testing.T) {
	t.Parallel()
	script := os.Getenv("WAITING_QUEUE_DEMO_SCRIPT")
	out := os.Getenv("WAITING_QUEUE_DEMO_OUT")
	if script == "" || out == "" {
		t.Skip("WAITING_QUEUE_DEMO_SCRIPT / WAITING_QUEUE_DEMO_OUT not set")
	}
	const gib = int64(1 << 30)
	d := dbtest.New(t)
	clock := &demoClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, func(c *web.Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := webtest.SendReport(t, h, webtest.WorkflowReport())
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	rec := webtest.Call(t, h, http.MethodPost, "/api/workflows", webtest.WorkflowBody(t, "Factory Task", def), webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var wfOut struct{ ID string }
	webtest.Decode(t, rec.Body.Bytes(), &wfOut)
	wf := wfOut.ID

	sendMem := func(m time.Time, total, available int64) {
		t.Helper()
		cpu := 8.0
		rep := resources.Report{Minutes: []resources.Minute{{
			Minute: m, Samples: 12, CPUs: 8, CPUAvgPct: &cpu, Load1: 0.64,
			MemTotal: uint64(total), MemAvailableMin: uint64(available),
		}}}
		if ack := b.Call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	sendMem(clock.Now(), 16*gib, 12*gib)

	// Run 1: asks a question -> waiting (not holding the queue).
	runAsk := webtest.StartRun(t, h, wf, "Add CSV export to invoices")
	webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	if code, msg := webtest.MoveAny(t, h, webtest.KeyOf(t, h, "host-1"), runAsk, map[string]string{"move": "ask", "note": "Should the CSV include archived invoices by default?"}); code != http.StatusOK {
		t.Fatalf("ask 1: %d %s", code, msg)
	}
	webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-1","agentId":"orch-1","archivedAgents":1}`)

	// Run 2: asks a question, then gets answered while host is full -> answered, first in queue.
	runAnswered := webtest.StartRun(t, h, wf, "Update billing copy")
	webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-2","agentId":"orch-2"}`)
	if code, msg := webtest.MoveAny(t, h, webtest.KeyOf(t, h, "host-1"), runAnswered, map[string]string{"move": "ask", "note": "Keep annual discount note?"}); code != http.StatusOK {
		t.Fatalf("ask 2: %d %s", code, msg)
	}
	webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-2","agentId":"orch-2","archivedAgents":1}`)

	// Run 3: running on host-1, filling memory.
	webtest.StartRun(t, h, wf, "Fix webhook retry backoff")
	webtest.Succeed(t, b, b.Command(), `{"workspaceId":"w-3","agentId":"orch-3"}`)
	clock.Add(time.Minute)
	webtest.Exec(t, d, `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-3', $1, $2)`,
		clock.Now(), 4*gib)
	sendMem(clock.Now(), 16*gib, 4*gib)

	// Run 4: normal queued run behind Run 3.
	clock.Add(time.Second)
	webtest.StartRun(t, h, wf, "Refactor worker pool")

	// Answer Run 2 while host is full -> jumps to position 1 (answered — first in queue).
	clock.Add(time.Second)
	if rec := webtest.Call(t, h, http.MethodPost, "/api/workflow-runs/"+runAnswered+"/reply", `{"text":"Yes, keep the annual note."}`, webtest.SameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", rec.Code, rec.Body)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webtest.SignIn(h, r)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()
	cmd := exec.Command("uv", "run", "--with", "playwright", "python", script, ts.URL+"/workflows", out)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("screenshot failed: %v\n%s", err, output)
	}
}

func TestCaptureLowDiskQueueDemo(t *testing.T) {
	t.Parallel()
	out := os.Getenv("LOW_DISK_DEMO_OUT")
	chrome := os.Getenv("DEMO_CHROME")
	if out == "" || chrome == "" {
		t.Skip("LOW_DISK_DEMO_OUT or DEMO_CHROME not set")
	}
	h, _ := dbServer(t)
	b1 := webtest.SendReport(t, h, hostclient.Report{Name: "build-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}})
	b2 := webtest.SendReport(t, h, hostclient.Report{Name: "worker-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}})

	const g = uint64(1 << 30)
	now := time.Now().UTC().Truncate(time.Minute)
	cpu1, cpu2 := 18.0, 22.0
	rep1 := resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 8, CPUAvgPct: &cpu1, CPUMaxPct: &cpu1, Load1: 0.9,
		MemTotal: 32 * g, MemAvailableMin: 21 * g, DiskTotal: 200 * g, DiskAvailableMin: 18 * g / 10,
		Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/nvme0n1p1", Type: "ext4", Total: 200 * g, Available: 18 * g / 10}},
	}}}
	if ack := b1.Call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep1}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep2 := resources.Report{Minutes: []resources.Minute{{
		Minute: now, Samples: 12, CPUs: 16, CPUAvgPct: &cpu2, CPUMaxPct: &cpu2, Load1: 1.4,
		MemTotal: 64 * g, MemAvailableMin: 48 * g, DiskTotal: 500 * g, DiskAvailableMin: 310 * g,
		Filesystems: []resources.Filesystem{{Mount: "/", Device: "/dev/nvme0n1p1", Type: "ext4", Total: 500 * g, Available: 310 * g}},
	}}}
	if ack := b2.Call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep2}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(h.Cookie)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()

	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--hide-scrollbars",
		"--window-size=960,540", "--screenshot="+out, ts.URL+"/hosts")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chrome screenshot failed: %v\n%s", err, b)
	}
}

// Captures a What's New screenshot from a local throwaway instance when ADMISSION_OVERRIDES_DEMO_OUT is set.
func TestCaptureAdmissionOverridesDemo(t *testing.T) {
	t.Parallel()
	out := os.Getenv("ADMISSION_OVERRIDES_DEMO_OUT")
	if out == "" {
		t.Skip("ADMISSION_OVERRIDES_DEMO_OUT not set")
	}
	h, _ := dbServer(t)
	webtest.SendReport(t, h, hostclient.Report{Name: "build-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}})
	webtest.SendReport(t, h, hostclient.Report{Name: "overflow-box", Version: "v", Paseo: hostclient.PaseoStatus{Connected: true, Version: "1.0"}})
	b1 := webtest.OpenStream(t, h, "build-box")
	b2 := webtest.OpenStream(t, h, "overflow-box")
	const g = uint64(1 << 30)
	now := time.Now().UTC().Truncate(time.Minute)
	sendHostMinute := func(b *webtest.Host, cpus int, cpu float64, memTotal, memAvail uint64) {
		t.Helper()
		rep := resources.Report{Minutes: []resources.Minute{{
			Minute: now, Samples: 12, CPUs: cpus, CPUAvgPct: &cpu, CPUMaxPct: &cpu,
			Load1: 1, MemTotal: memTotal, MemAvailableMin: memAvail,
		}}}
		if ack := b.Call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
	}
	sendHostMinute(b1, 8, 34, 32*g, 18*g)
	sendHostMinute(b2, 8, 22, 16*g, 9*g)

	ovBody := `{"maxConcurrentRuns":2,"cpuPct":70,"memPct":75,"memPeakPct":90,"loadPerCpu":1.0,"reservedMemoryBytes":4294967296,"reservedCpus":2,"note":"Reserve headroom for browser automation"}`
	if rec := webtest.Call(t, h, http.MethodPut, "/api/hosts/overflow-box/admission", ovBody, webtest.SameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("PUT admission override = %d %s", rec.Code, rec.Body)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.AddCookie(h.Cookie)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()

	chrome := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	cmd := exec.Command(chrome, "--headless=new", "--disable-gpu", "--hide-scrollbars",
		"--window-size=920,520", "--screenshot="+out, ts.URL+"/hosts")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("chrome screenshot failed: %v\n%s", err, b)
	}
}

// TestCredentialsPageBrowser serves the Plans page with throwaway logins (two Claude, two
// Codex, one Antigravity, one of them failing to refresh), a long-lived host leased to on its own
// and a devbox, then runs CREDENTIALS_SCRIPT (a browser driver) against it, for the What's New
// demo: CREDENTIALS_SCRIPT=driver.py CREDENTIALS_OUT=dir go test -run TestCredentialsPageBrowser
// ./internal/web/browsertest. The script gets the URL, the cookie's name and value, and the output directory.
func TestCredentialsPageBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("CREDENTIALS_SCRIPT")
	if script == "" {
		t.Skip("CREDENTIALS_SCRIPT not set")
	}
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.Version = "test"
		c.SecretBox = webtest.SecretBox(t)
		c.BrokerEndpoints.GoogleClientID, c.BrokerEndpoints.GoogleClientSecret = "demo-gid", "demo-gsecret"
	})
	webtest.KeyOf(t, h, "workstation")
	webtest.KeyOf(t, h, "devbox-20261202-a1b2c3")
	webtest.KeyOf(t, h, "laptop")
	ctx := t.Context()
	jwt := func(claims map[string]any) string {
		b, _ := json.Marshal(claims)
		enc := base64.RawURLEncoding.EncodeToString
		return enc([]byte(`{"alg":"none"}`)) + "." + enc(b) + ".sig"
	}
	claudeCredFile := func(refresh string) string {
		exp := strconv.FormatInt(time.Now().Add(8*time.Hour).UnixMilli(), 10)
		return `{"claudeAiOauth":{"accessToken":"web-access-0","refreshToken":"` + refresh + `","expiresAt":` + exp + `,"subscriptionType":"max"}}`
	}
	codex := func(email, account, refresh string) string {
		return `{"auth_mode":"chatgpt","tokens":{"id_token":"` + jwt(map[string]any{"email": email,
			"https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "pro"}}) + `","access_token":"` +
			jwt(map[string]any{"exp": time.Now().Add(9 * 24 * time.Hour).Unix()}) + `","refresh_token":"` + refresh + `","account_id":"` + account + `"}}`
	}
	agy := `{"token":{"access_token":"demo-agy","refresh_token":"demo-agy-refresh","expiry":"` + time.Now().Add(50*time.Minute).Format(time.RFC3339) + `"}}`
	for _, f := range []struct{ provider, login, file string }{
		{"claude", "ada@example.com", claudeCredFile("demo-claude-a")},
		{"claude", "grace@example.com", claudeCredFile("demo-claude-b")},
		{"codex", "ada@example.com", codex("ada@example.com", "acct-a", "demo-codex-a")},
		{"codex", "linus@example.com", codex("linus@example.com", "acct-b", "demo-codex-b")},
		{"antigravity", "ada@example.com", agy},
	} {
		body, _ := json.Marshal(map[string]string{"provider": f.provider, "login": f.login, "file": f.file})
		if rec := webtest.Call(t, h, http.MethodPost, "/api/broker/enroll/file", string(body), webtest.SameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("enroll: %d %s", rec.Code, rec.Body)
		}
	}
	for _, q := range []string{
		`UPDATE broker_provider_logins SET last_refreshed_at = now() - interval '2 hours', plan = 'max' WHERE provider = 'claude'`,
		`UPDATE broker_provider_logins SET last_refreshed_at = now() - interval '1 day' WHERE provider = 'codex'`,
		`UPDATE broker_provider_logins SET status = 'refresh_failing', refresh_failures = 2, last_error = 'codex token endpoint: 503 Service Unavailable'
			WHERE provider = 'codex' AND login = 'linus@example.com'`,
		`UPDATE broker_provider_logins SET login_expires_at = now() + interval '3 days' WHERE provider = 'claude' AND login = 'grace@example.com'`,
		`INSERT INTO hosts (name, last_seen, stream_id, connected) VALUES ('workstation', now(), gen_random_uuid(), true),
			('devbox-20261202-a1b2c3', now(), gen_random_uuid(), true), ('laptop', now(), NULL, false)
			ON CONFLICT (name) DO UPDATE SET last_seen = now(), stream_id = EXCLUDED.stream_id, connected = EXCLUDED.connected`,
		`UPDATE hosts SET ephemeral = true WHERE name = 'devbox-20261202-a1b2c3'`,
	} {
		webtest.Exec(t, d, q)
	}
	if rec := webtest.Call(t, h, http.MethodPost, "/api/broker/hosts", `{"host":"workstation"}`, webtest.SameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("lease host: %d %s", rec.Code, rec.Body)
	}
	var acct int64
	_ = d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'workstation'`).Scan(&acct)
	webtest.Exec(t, d, `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, created_at, updated_at)
		VALUES ($1, 'devbox-20261202-a1b2c3', 'devbox', ARRAY['claude','codex','antigravity'], now(), now())`, acct)
	for _, host := range []string{"workstation", "devbox-20261202-a1b2c3"} {
		if rec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, map[string]string{"Authorization": "Bearer " + webtest.KeyOf(t, h, host)}); rec.Code != http.StatusOK {
			t.Fatalf("sync %s: %d %s", host, rec.Code, rec.Body)
		}
	}
	srv := webtest.Serve(t, h)
	out := os.Getenv("CREDENTIALS_OUT")
	if out == "" {
		out = t.TempDir()
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, "python3", script, srv.URL, h.Cookie.Name, h.Cookie.Value, out)
	got, err := cmd.CombinedOutput()
	fmt.Println(string(got))
	if err != nil {
		t.Fatal(err)
	}
}
