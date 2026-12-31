package hostsweb

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const testIngestKey = "test-ingest-key-aaaaaaaaaaaaaaaaaaaaa"

func testIngest(base string) *devboxsecrets.PDWIngest {
	return &devboxsecrets.PDWIngest{BaseURL: base, Secret: testIngestKey, Account: "person@example.com"}
}

// The upload-only PDW key goes to a live burst devbox and to nothing else, and stops when its wipe
// starts. Its sync's word on the uploader is kept on its row, and only there.
func TestBrokerSyncDeliversIngestKeyToBurstDevboxesOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.DevboxPDWIngest = testIngest("https://pdw.example.com")
	})
	keys := map[string]string{}
	for _, host := range []string{"burst-1", "long-lived", "ephemeral-only", "row-only"} {
		keys[host] = keyOf(t, h, host)
	}
	for _, sql := range []string{
		`INSERT INTO hosts (name, last_seen, ephemeral) SELECT host, now(), host IN ('burst-1', 'ephemeral-only') FROM host_keys
		 ON CONFLICT (name) DO UPDATE SET ephemeral = EXCLUDED.ephemeral`,
		`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state)
		 SELECT account_id, host, 'hetzner_auction', 0.25, 30, now() + interval '4 hours', 5, 'ready' FROM host_keys WHERE host IN ('burst-1', 'row-only')`,
		`INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
		 SELECT account_id, host, 'host', '{}', 24, true, true, now(), now() FROM host_keys WHERE host = 'long-lived'`,
	} {
		if _, err := d.Owner.Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	sync := func(host, body string) *devboxsecrets.PDWIngest {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", body, map[string]string{"Authorization": "Bearer " + keys[host]})
		if rec.Code != http.StatusOK {
			t.Fatalf("sync %s: %d %s", host, rec.Code, rec.Body)
		}
		if n := strings.Count(rec.Body.String(), testIngestKey); n > 1 || (n == 1 && host != "burst-1") {
			t.Fatalf("%s: the key is in the answer %d times", host, n)
		}
		var b hostclient.LeaseBundle
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		return b.PDWIngest
	}
	last := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	report := `{"sessionUploader":{"running":true,"lastPassAt":"` + last.Format(time.RFC3339) + `"}}`
	for host := range keys {
		got := sync(host, report)
		if want := host == "burst-1"; (got != nil) != want {
			t.Errorf("%s got the key: %v, want %v", host, got != nil, want)
		} else if want && *got != *testIngest("https://pdw.example.com") {
			t.Errorf("%s got a different bundle", host)
		}
	}
	row := func() (running *bool, at *time.Time) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT pdw_upload_running, pdw_upload_last_pass_at FROM devbox_instances WHERE host_name = 'burst-1'`).Scan(&running, &at); err != nil {
			t.Fatal(err)
		}
		return
	}
	if running, at := row(); running == nil || !*running || at == nil || !at.Equal(last) {
		t.Fatalf("row says running=%v last=%v, want true and %v", running, at, last)
	}
	// a later report with no pass of its own keeps the last one, and a clock ahead of ours is cut
	sync("burst-1", `{"sessionUploader":{"running":false}}`)
	if running, at := row(); running == nil || *running || at == nil || !at.Equal(last) {
		t.Fatalf("stopped: running=%v last=%v", running, at)
	}
	sync("burst-1", `{"sessionUploader":{"running":true,"lastPassAt":"2099-01-01T00:00:00Z"}}`)
	if _, at := row(); at == nil || at.After(time.Now().Add(time.Minute)) {
		t.Fatalf("a time in the future was kept: %v", at)
	}
	if got := sync("burst-1", `not json`); got == nil {
		t.Fatal("an unreadable report cost the box its key")
	}
	for state, want := range map[string]bool{"verifying": true, "draining": true, "wiping": false, "deleted": false} {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE devbox_instances SET state = $1 WHERE host_name = 'burst-1'`, state); err != nil {
			t.Fatal(err)
		}
		if got := sync("burst-1", `{}`); (got != nil) != want {
			t.Errorf("%s: got the key = %v, want %v", state, got != nil, want)
		}
	}
}

// With no upload key set, what a box says in its lease sync decides whether its wipe is news: session
// files that no server record explains (an agent run by hand over SSH) are, none are not, and a box
// that has not said lately may have some.
func TestSessionFilesReportedBySyncReachTheOwner(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.SecretBox = testSecretBox(t) })
	now := time.Now().UTC()
	for host, body := range map[string]string{"box-files": `{"sessionFiles":2}`, "box-empty": `{"sessionFiles":0}`, "box-silent": `{}`} {
		key := keyOf(t, h, host)
		for _, sql := range []string{
			`INSERT INTO hosts (name, last_seen, ephemeral) VALUES ($1, now(), true) ON CONFLICT (name) DO UPDATE SET ephemeral = true`,
			`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, idle_timeout_min, created_at, ready_at, hard_expires_at, spend_cap_usd, state)
			 SELECT account_id, host, 'hetzner_auction', 0.1, 60, now(), now(), now() + interval '10 seconds', 5, 'ready' FROM host_keys WHERE host = $1`,
		} {
			if _, err := d.Owner.Exec(t.Context(), sql, host); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		if rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", body, map[string]string{"Authorization": "Bearer " + key}); rec.Code != http.StatusOK {
			t.Fatalf("sync %s: %d %s", host, rec.Code, rec.Body)
		}
	}
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")}, Now: func() time.Time { return now }}
	if err := rec.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec.WaitJobs()
	var told, gone string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce((SELECT string_agg(title, ' | ' ORDER BY title) FROM notification_events), ''),
		(SELECT string_agg(state, ' ') FROM devbox_instances)`).Scan(&told, &gone); err != nil {
		t.Fatal(err)
	}
	if want := "box-files: wiped with agent sessions not in PDW | box-silent: wiped with agent sessions not in PDW"; told != want || gone != "deleted deleted deleted" {
		t.Fatalf("told %q, boxes %q; want told %q and all deleted", told, gone, want)
	}
}

type fakePDWIngest struct {
	mu    sync.Mutex
	lines []string // each transcript line of each batch
	paths []string
	onPut func()
}

func (f *fakePDWIngest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	if strings.Contains(r.URL.String()+string(body), testIngestKey) || r.Header.Get("Authorization") != "" {
		f.lines = append(f.lines, "THE KEY WAS SENT")
	}
	if r.URL.Path == "/ingest/agent-sessions/batch" && r.URL.Query().Get("sig") != "" {
		if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
			b, _ := io.ReadAll(zr)
			f.lines = append(f.lines, strings.Split(strings.TrimSpace(string(b)), "\n")...)
			if f.onPut != nil {
				f.onPut()
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func (f *fakePDWIngest) got(text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.lines {
		n += strings.Count(l, text)
	}
	return n
}

// A burst devbox's sessions from its first lease sync to its wipe, on the real server route, lease
// sync, reconciler and host command, with the real pdw binary uploading to a fake PDW: a line
// written just before the teardown arrives, before the leases end and the disk is wiped; the key
// is in no log, history row or command. Only systemctl is a stand-in, so the test never touches a
// unit of the host it runs on. INTELLIGENCE_TEST_PDW_CLI names the binary; else pdw on PATH.
//
// Not parallel: it reads the process-wide log.
func TestDevboxLastSessionLineReachesPDWEndToEnd(t *testing.T) {
	pdwBin := pdwCLI()
	if pdwBin == "" {
		t.Skip("no pdw CLI (INTELLIGENCE_TEST_PDW_CLI or PATH)")
	}
	var logged bytes.Buffer
	before := log.Writer() // captureServerLog's, which later tests read
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(before) })

	d := dbtest.New(t)
	pdw := &fakePDWIngest{}
	pdwSrv := httptest.NewServer(pdw)
	t.Cleanup(pdwSrv.Close)
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = clock
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, Now: clock, SessionUploads: true}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.DevboxPDWIngest = testIngest(pdwSrv.URL)
	})
	inst, err := rec.Provision(t.Context(), h.Account.ID, "burst-e2e", devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", HourlyUSD: 0.18, MonthlyUSD: 111}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(keyOf(t, h, "burst-e2e")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	set(`UPDATE hosts SET ephemeral = true, connected = true, stream_id = gen_random_uuid(), last_seen = $1 WHERE name = 'burst-e2e'`, now)
	set(`UPDATE devbox_instances SET state = 'ready', ready_at = $2 WHERE id = $1`, inst.ID, now)
	set(`INSERT INTO workspaces (host, id) VALUES ('burst-e2e', 'ws-1')`)
	set(`INSERT INTO agents (host, id, workspace_id, status) VALUES ('burst-e2e', 'agent-1', 'ws-1', 'idle')`)

	// the box: a home with a session, its RAM directory, and the host client's lease sync
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pdwBin, filepath.Join(home, ".local", "bin", "pdw")); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(home, ".claude", "projects", "demo")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	say := func(text string) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(sessions, "s1.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		line, _ := json.Marshal(map[string]any{"type": "user", "sessionId": "s1", "uuid": text, "timestamp": now.Format(time.RFC3339),
			"message": map[string]string{"role": "user", "content": text}})
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	ram := devboxsecrets.Dir{Path: t.TempDir()}
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	var stopped []string
	box := &hostclient.SessionUploader{Home: home, EnvFile: ram.PDWIngestPath(),
		Run: func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
			if name == "systemctl" || name == "journalctl" {
				stopped = append(stopped, name+" "+strings.Join(args, " "))
				return nil, nil
			}
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = env
			return cmd.CombinedOutput()
		}}
	sync := &hostclient.LeaseSync{Dir: ram, Logf: log.Printf, FetchBundle: hostclient.FetchLeaseBundle(srv.Client(), srv.URL,
		&hostclient.Keys{File: keyFile, Server: srv.URL, Host: "burst-e2e"}, nil, box.SessionFiles)}
	if err := sync.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	say("synthetic-line-while-alive")

	tick := func() {
		t.Helper()
		if err := rec.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec.WaitJobs()
	}
	state := func() (s string) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT state FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	tick() // idle from here
	now = now.Add(time.Hour)
	set(`UPDATE hosts SET last_seen = $1 WHERE name = 'burst-e2e'`, now)
	say("synthetic-line-just-before-teardown")
	tick()
	var atUpload string
	pdw.onPut = func() { atUpload = state() }
	var keyHash []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT key_hash FROM host_keys WHERE host = 'burst-e2e'`).Scan(&keyHash); err != nil {
		t.Fatal(err)
	}
	cmd := hostclient.Command{}
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text, kind, args FROM commands WHERE host = 'burst-e2e' AND kind = $1 AND status = 'queued'`,
		hostclient.DevboxUploadSessionsKind).Scan(&cmd.ID, &cmd.Kind, &cmd.Args); err != nil {
		t.Fatalf("no upload was asked for: %v", err)
	}
	res, err := (&hostclient.Watcher{SessionUploader: box}).Execute(t.Context(), cmd)
	if err != nil || res.SessionUpload == nil || res.SessionUpload.Outcome != hostclient.SessionsSent {
		t.Fatalf("the last upload: %+v %v", res.SessionUpload, err)
	}
	for _, line := range []string{"synthetic-line-while-alive", "synthetic-line-just-before-teardown"} {
		if pdw.got(line) == 0 {
			t.Errorf("%s did not reach PDW: %v", line, pdw.paths)
		}
	}
	if pdw.got("THE KEY WAS SENT") != 0 {
		t.Error("the key itself was sent to PDW")
	}
	if atUpload != "draining" {
		t.Errorf("the box was %q when its last line arrived, want draining: not yet wiping", atUpload)
	}
	raw, _ := json.Marshal(res)
	set(`UPDATE commands SET status = 'succeeded', sent_at = $2, finished_at = $2, result = $3 WHERE id = $1`, cmd.ID, now, raw)
	now = now.Add(30 * time.Second)
	set(`UPDATE hosts SET report_received_at = $1 WHERE name = 'burst-e2e'`, now)
	tick()
	if s := state(); s != "deleted" {
		t.Fatalf("after the upload the box is %q", s)
	}
	var history string
	if err := d.Owner.QueryRow(t.Context(), `SELECT string_agg(state || ' ' || detail, ' | ' ORDER BY id) FROM devbox_instance_events WHERE instance_id = $1`, inst.ID).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(history, "draining last session upload: sent (2 new lines, 1 session file) | wiping idle") {
		t.Errorf("history: %s", history)
	}
	for _, sql := range []string{`SELECT coalesce(string_agg(c::text, ' '), '') FROM commands c`, `SELECT string_agg(e::text, ' ') FROM devbox_instance_events e`,
		`SELECT string_agg(i::text, ' ') FROM devbox_instances i`, `SELECT string_agg(x::text, ' ') FROM hosts x`} {
		var all string
		if err := d.Owner.QueryRow(t.Context(), sql).Scan(&all); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(all, testIngestKey) || strings.Contains(all, "synthetic-line") {
			t.Errorf("the key or a transcript is readable with %s", sql)
		}
	}
	if strings.Contains(logged.String(), testIngestKey) {
		t.Error("the key is in the log")
	}
	// the teardown ended the box's host key too; were it still syncing, it would lose the upload key
	set(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('burst-e2e', $1, $2, now())`, h.Account.ID, keyHash)
	if err := sync.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(ram.PDWIngestPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the key is still on the box after its teardown: %v", err)
	}
	t.Logf("pdw: %s", pdwBin)
	t.Logf("fake PDW got: %v", pdw.paths)
	t.Logf("on the box: %q", stopped)
	t.Logf("history: %s", history)
}
