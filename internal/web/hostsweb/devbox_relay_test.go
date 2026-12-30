package hostsweb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	relayBox  = "box-1"
	relayHome = "home-1"
)

// The session files a box may have, one of each kind, and where each lands on the permanent host, with
// BOX for the box's id.
var relayFiles = map[string]string{
	".claude/projects/-home-user-app/s1.jsonl":                                                        ".claude/projects/intelligence-run-BOX/-home-user-app/s1.jsonl",
	".codex/sessions/2026/12/01/" + relayRollout:                                                      ".codex/sessions/intelligence-run-BOX/2026/12/01/" + relayRollout,
	".pi/agent/sessions/app/2026-12-01_p1.jsonl":                                                      ".pi/agent/sessions/intelligence-run-BOX/app/2026-12-01_p1.jsonl",
	".gemini/antigravity-cli/brain/" + relaySession + "/.system_generated/logs/transcript_full.jsonl": ".intelligence/antigravity-sessions/intelligence-run-BOX-" + relaySession + "/.system_generated/logs/transcript_full.jsonl",
}

const (
	relaySession = "bbbbbbbb-0000-4000-8000-000000000002"
	relayRollout = "rollout-2026-12-01T10-00-00-cccccccc-0000-4000-8000-000000000003.jsonl"
	relayClaude  = ".claude/projects/-home-user-app/s1.jsonl"
)

// relayRig is a real server, reconciler, box and permanent host, with a clock for the server.
type relayRig struct {
	*moveRig
	boxDir, homeDir string
	id              string // the box's
	up              *hostclient.SessionUploader
	relay           *hostclient.SessionRelay
	collector       *hostclient.SessionCollector
	down            atomic.Bool // the server answers nothing
	puts            atomic.Int64
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	r := &relayRig{moveRig: &moveRig{t: t, d: dbtest.New(t)}, boxDir: t.TempDir(), homeDir: t.TempDir()}
	r.serve()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.down.Load() {
			http.Error(w, "away", http.StatusBadGateway)
			return
		}
		if req.Method == http.MethodPut {
			r.puts.Add(1)
		}
		r.h.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.url = srv.URL
	now := r.now()
	keyOf(t, r.h, relayHome)
	r.exec(`INSERT INTO hosts (name, last_seen) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING`, relayHome, now)
	inst, err := r.rec.Provision(t.Context(), r.h.Account.ID, relayBox, devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", HourlyUSD: 0.18, MonthlyUSD: 111}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	r.id = inst.ID
	r.exec(`UPDATE hosts SET ephemeral = true, connected = true, stream_id = gen_random_uuid(), last_seen = $2 WHERE name = $1`, relayBox, now)
	r.exec(`UPDATE devbox_instances SET state = 'ready', ready_at = $2 WHERE id = $1`, r.id, now)
	r.exec(`INSERT INTO workspaces (host, id) VALUES ($1, 'ws-1')`, relayBox)
	r.exec(`INSERT INTO agents (host, id, workspace_id, status) VALUES ($1, 'agent-1', 'ws-1', 'idle')`, relayBox)
	r.relay = &hostclient.SessionRelay{Home: r.boxDir, Link: r.link(relayBox), Poll: 10 * time.Millisecond}
	r.up = &hostclient.SessionUploader{Home: r.boxDir, EnvFile: filepath.Join(t.TempDir(), "none"), Limit: 20 * time.Second, Relay: r.relay}
	r.collector = &hostclient.SessionCollector{Dir: r.homeDir, Link: r.link(relayHome)}
	return r
}

func (r *relayRig) now() time.Time { return time.Now().Add(time.Duration(r.offset.Load())).UTC() }

// serve starts the server and the reconciler afresh: what they know is in the database.
func (r *relayRig) serve() {
	r.rec = &devbox.Reconciler{DB: r.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")}, Now: r.now, WipeTimeout: 20 * time.Minute}
	r.h = newServer(r.t, r.d, r.d.Owner, "v", func(c *Config) { c.SecretBox, c.Now, c.DevboxReconciler = testSecretBox(r.t), r.now, r.rec })
	r.rec.Runs = nil
}

func (r *relayRig) link(host string) *hostclient.HandoverLink {
	key := keyOf(r.t, r.h, host)
	return &hostclient.HandoverLink{Server: r.url, Key: func(context.Context) (string, error) { return key, nil }}
}

func (r *relayRig) say(name, text string) {
	r.t.Helper()
	p := filepath.Join(r.boxDir, name)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			r.t.Fatal(err)
		}
		f, err = os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	_, err = f.WriteString(`{"text":"` + text + "\"}\n")
	if err := errors.Join(err, f.Close()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *relayRig) pass() {
	r.t.Helper()
	if err := r.relay.Pass(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *relayRig) collect(want int) {
	r.t.Helper()
	if n, err := r.collector.Once(r.t.Context()); err != nil || n != want {
		r.t.Fatalf("collected %d (%v), want %d", n, err, want)
	}
}

func (r *relayRig) tick(ahead time.Duration) {
	r.t.Helper()
	r.offset.Add(int64(ahead))
	r.exec(`UPDATE hosts SET last_seen = $1, report_received_at = $1`, r.now())
	if err := r.rec.Reconcile(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	r.rec.WaitJobs()
}

func (r *relayRig) state() string {
	return r.str(`SELECT state FROM devbox_instances WHERE id = $1`, r.id)
}

// end has the box idle out, which asks for its last sessions.
func (r *relayRig) end() {
	r.t.Helper()
	r.tick(0)
	r.tick(61 * time.Minute)
}

// answer has the box run the last upload it was asked for.
func (r *relayRig) answer() hostclient.SessionUploadResult {
	r.t.Helper()
	cmd := r.str(`SELECT id FROM commands WHERE host = $1 AND kind = $2 AND status = 'queued'`, relayBox, hostclient.DevboxUploadSessionsKind)
	if cmd == "" {
		r.t.Fatalf("no last upload is asked for; the box is %s: %s", r.state(), r.history())
	}
	res, err := (&hostclient.Watcher{SessionUploader: r.up}).Execute(r.t.Context(), hostclient.Command{ID: cmd, Kind: hostclient.DevboxUploadSessionsKind, Args: json.RawMessage(`{}`)})
	if err != nil {
		r.t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	r.exec(`UPDATE commands SET status = 'succeeded', sent_at = $2, finished_at = $2, result = $3 WHERE id = $1`, cmd, r.now(), raw)
	return *res.SessionUpload
}

// collecting runs the permanent host's collector until the returned stop.
func (r *relayRig) collecting() (stop func()) {
	c := *r.collector
	c.Every, c.Busy, c.Logf = 10*time.Millisecond, 10*time.Millisecond, func(string, ...any) {}
	ctx, cancel := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func (r *relayRig) history() string {
	return r.str(`SELECT string_agg(detail, ' | ' ORDER BY id) FROM devbox_instance_events WHERE instance_id = $1 AND detail LIKE 'last session upload:%'`, r.id)
}

func (r *relayRig) notices() string {
	return r.str(`SELECT string_agg(title || ' | ' || body, E'\n') FROM notification_events WHERE kind = 'devbox_sessions'`)
}

// same checks that the permanent host has exactly the box's session files, as they are on the box.
func (r *relayRig) same() {
	r.t.Helper()
	n := 0
	for from, to := range relayFiles {
		want, err := os.ReadFile(filepath.Join(r.boxDir, from))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		n++
		if got, err := os.ReadFile(filepath.Join(r.homeDir, strings.ReplaceAll(to, "BOX", r.id))); err != nil || !bytes.Equal(got, want) {
			r.t.Errorf("%s at home is %q (%v), want %q", from, got, err, want)
		}
	}
	if got := len(filesUnder(r.t, r.homeDir)); got != n {
		r.t.Errorf("the permanent host has %d files, want %d: %v", got, n, filesUnder(r.t, r.homeDir))
	}
}

func filesUnder(t *testing.T, dir string) (out []string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() != runner.BoxDeviceFile {
			out = append(out, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// left is what of the box's sessions is in the database: copies, those not collected, and sealed pieces.
func (r *relayRig) left() string {
	return r.str(`SELECT count(*) || ' copies, ' || count(*) FILTER (WHERE collected_at IS NULL) || ' waiting, ' || (SELECT count(*) FROM burst_session_chunks) || ' pieces' FROM burst_session_copies`)
}

// A box with sessions of every kind ends: each file is on the permanent host, last line included, before
// the wipe starts, and the server keeps none of it. Nothing of a session is readable on the way, in the
// database or a log.
//
// Not parallel: it reads the process-wide log.
func TestABoxEndsWithEverySessionOnAPermanentHost(t *testing.T) {
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(before) })
	r := newRelayRig(t)
	r.collect(0) // the host says that it collects
	for name := range relayFiles {
		r.say(name, "sentinel first")
	}
	r.pass()
	if got := r.left(); got != "4 copies, 4 waiting, 4 pieces" {
		t.Fatalf("after the first pass: %s", got)
	}
	if n := r.str(`SELECT count(*) FROM burst_session_chunks WHERE position('sentinel'::bytea IN sealed) > 0`); n != "0" {
		t.Error("a piece is not sealed")
	}
	r.collect(4)
	r.same()
	if got := r.left(); got != "4 copies, 0 waiting, 0 pieces" {
		t.Fatalf("after they were collected: %s", got)
	}
	r.pass() // nothing new: nothing sent
	r.collect(0)
	if n := r.puts.Load(); n != 4 {
		t.Errorf("%d files were sent, want 4", n)
	}
	r.say(relayClaude, "sentinel last")

	r.end()
	if s := r.state(); s != "draining" {
		t.Fatalf("the box is %s before its last upload", s)
	}
	stop := r.collecting()
	res := r.answer()
	stop()
	if res.Outcome != hostclient.SessionsSent {
		t.Fatalf("the last upload: %+v", res)
	}
	r.same()
	if s := r.state(); s != "draining" {
		t.Fatalf("the box is %s before the server knows that its sessions are saved", s)
	}
	r.tick(30 * time.Second)
	if s := r.state(); s != "deleted" {
		t.Fatalf("the box is %s: %s", s, r.history())
	}
	if h := r.history(); h != "last session upload: sent (4 of 4 session files saved on home-1)" {
		t.Errorf("its history says %q", h)
	}
	if n := r.notices(); n != "" {
		t.Errorf("its owner was told: %s", n)
	}
	if got := r.left(); got != "4 copies, 0 waiting, 0 pieces" || r.puts.Load() != 5 {
		t.Errorf("at the end: %s, %d sent", got, r.puts.Load())
	}
	seen := logged.String() + r.str(`SELECT string_agg(e::text, '') FROM devbox_instance_events e`) + r.str(`SELECT string_agg(c::text, '') FROM commands c`)
	for _, secret := range []string{"sentinel", "s1.jsonl", relaySession, relayRollout} {
		if strings.Contains(seen, secret) {
			t.Errorf("%q is in a log, an event or a command", secret)
		}
	}
}

// A shorter copy never takes a longer one's place, on the server or on the permanent host.
func TestAShorterSessionNeverReplacesALonger(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "one")
	r.say(relayClaude, "two")
	whole, _ := os.ReadFile(filepath.Join(r.boxDir, relayClaude))
	cut := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(r.boxDir, relayClaude), whole[:len(whole)/2], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.pass()
	cut()
	r.pass() // the longer one waits
	r.collect(1)
	r.pass() // the longer one is collected
	r.collect(0)
	at := filepath.Join(r.homeDir, strings.ReplaceAll(relayFiles[relayClaude], "BOX", r.id))
	if got, err := os.ReadFile(at); err != nil || !bytes.Equal(got, whole) {
		t.Fatalf("the permanent host has %q (%v), want %q", got, err, whole)
	}
	if n := r.puts.Load(); n != 1 {
		t.Errorf("%d copies were sent, want 1", n)
	}
	// sent all the same, by a client that did not ask
	sum := sha256.Sum256(whole[:9])
	if code, msg := r.put(relayBox, hostclient.SessionFile{Kind: "claude", Path: "-home-user-app/s1.jsonl", Bytes: 9, SHA256: hex.EncodeToString(sum[:])}, whole[:9]); code != 200 {
		t.Fatalf("a shorter copy: %d %s", code, msg)
	}
	r.collect(0)
	// grown again, it replaces the one before, which is not kept twice
	if err := os.WriteFile(filepath.Join(r.boxDir, relayClaude), append(whole, "three\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.collect(1)
	r.same()
	if got := r.left(); got != "1 copies, 0 waiting, 0 pieces" {
		t.Error(got)
	}
}

// The permanent host is away at the box's end, then the server is: the box is kept, asked again after the
// usual pauses, and wiped once its sessions are safe. A new server goes on where the old one was.
func TestABoxWaitsForAnAbsentHostAndServer(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	for name := range relayFiles {
		r.say(name, "words")
	}
	r.up.Limit = 2 * time.Second
	r.end()
	if res := r.answer(); res.Outcome != hostclient.SessionsFailed || res.Detail != "some session files did not reach a permanent host in time" {
		t.Fatalf("with the host away: %+v", res)
	}
	r.tick(30 * time.Second)
	if s, w := r.state(), r.left(); s != "draining" || w != "4 copies, 4 waiting, 4 pieces" {
		t.Fatalf("after a failed try the box is %s with %s", s, w)
	}

	r.serve() // the server restarts with the copies sealed and the box paused
	r.tick(time.Minute)
	r.down.Store(true)
	if res := r.answer(); res.Outcome != hostclient.SessionsFailed || !strings.HasSuffix(res.Detail, "the Intelligence server could not be reached") {
		t.Fatalf("with the server away: %+v", res)
	}
	r.tick(30 * time.Second)
	if n := r.notices(); strings.Count(n, "\n") != 0 || !strings.Contains(n, "agent sessions not saved yet") || !strings.Contains(n, "not confirmed on a permanent host") {
		t.Fatalf("after two failed tries its owner was told %q", n)
	}
	r.down.Store(false)
	r.collect(4)
	r.up.Limit = 20 * time.Second
	r.tick(2 * time.Minute)
	if res := r.answer(); res.Outcome != hostclient.SessionsSent {
		t.Fatalf("with both back: %+v", res)
	}
	r.tick(30 * time.Second)
	if s := r.state(); s != "deleted" {
		t.Fatalf("the box is %s: %s", s, r.history())
	}
	r.same()
	if n := r.puts.Load(); n != 4 {
		t.Errorf("%d files were sent, want each once", n)
	}
	if n := r.notices(); !strings.Contains(n, "are confirmed on a permanent host, and the box is being wiped") {
		t.Errorf("its owner was not told that it worked: %s", n)
	}
}

// The hard end comes first: the wipe starts on time, says how many files are saved, wait here and are
// lost, and those that wait are collected all the same.
func TestTheHardEndSaysWhatIsNotSaved(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set   string
		after time.Duration
	}{
		"hard end":  {`UPDATE devbox_instances SET hard_expires_at = $2 WHERE id = $1`, time.Hour},
		"spend cap": {`UPDATE devbox_instances SET spend_cap_usd = hourly_usd * 2, hard_expires_at = $2::timestamptz + interval '6 hours' WHERE id = $1`, 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			end := r.now().Add(tc.after)
			r.exec(tc.set, r.id, end)
			r.collect(0)
			r.say(relayClaude, "saved")
			r.pass()
			r.collect(1)
			r.say(".pi/agent/sessions/app/2026-12-01_p1.jsonl", "waits")
			r.pass()
			r.exec(`UPDATE devbox_instances SET session_files = 4, session_files_at = $2 WHERE id = $1`, r.id, r.now())
			by := end.Add(-20 * time.Minute) // one wipe budget before the end
			for r.tick(0); r.state() == "ready" || r.state() == "draining"; r.tick(30 * time.Second) {
				if r.now().After(by.Add(2 * time.Minute)) {
					t.Fatalf("the box is %s %s after its wipe had to start", r.state(), r.now().Sub(by))
				}
			}
			counts := "1 of 4 session files saved on home-1, 1 more kept sealed in Intelligence until a permanent host collects them, 2 never sent"
			if h := r.history(); !strings.HasSuffix(h, "; "+counts) {
				t.Errorf("its history says %q", h)
			}
			if n := r.notices(); !strings.Contains(n, "agent sessions not") {
				t.Errorf("its owner was told %q", n)
			}
			r.collect(1)
			r.same()
		})
	}
}

// Without a permanent host that collects, a box is wiped at once, as with uploads off.
func TestABoxDoesNotWaitWhereNoHostCollects(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.say(relayClaude, "words")
	r.pass()
	if n := r.puts.Load(); n != 0 {
		t.Errorf("%d files were sent to a server that nobody collects from", n)
	}
	r.end()
	if s := r.state(); s != "deleted" {
		t.Fatalf("the box is %s", s)
	}
}

func (r *relayRig) put(host string, f hostclient.SessionFile, body []byte) (int, string) {
	r.t.Helper()
	return r.do(http.MethodPut, "/api/devbox-sessions", host, body, map[string]string{hostclient.SessionFileHeader: f.Header()})
}

func (r *relayRig) do(method, path, host string, body []byte, header map[string]string) (int, string) {
	r.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if host != "" {
		req.Header.Set("Authorization", "Bearer "+keyOf(r.t, r.h, host))
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func sessionBytes(name string, body []byte) hostclient.SessionFile {
	sum := sha256.Sum256(body)
	return hostclient.SessionFile{Kind: "claude", Path: name, Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

// Only an active box sends, only names below its own directory, only whole files within the limits; and only
// the one permanent host that its sessions go to reads them.
func TestWhoMaySendAndCollectSessions(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	body := []byte("words\n")
	good := sessionBytes("app/s.jsonl", body)
	refused := func(what string, want int, f hostclient.SessionFile, host string, body []byte) {
		t.Helper()
		if code, msg := r.put(host, f, body); code != want {
			t.Errorf("%s: %d %s, want %d", what, code, msg, want)
		}
	}
	refused("no key", 401, good, "", body)
	refused("a permanent host's key", 403, good, relayHome, body)
	if n := r.str(`SELECT count(*) FROM audit_events WHERE actor_kind = 'host_key' AND actor_id = $1
		AND action = 'request.refused' AND object_id = 'PUT /api/devbox-sessions'`, relayHome); n != "1" {
		t.Errorf("the refused upload has %s audit records, want one", n)
	}
	for _, name := range []string{"../s.jsonl", "/etc/s.jsonl", "app/../../s.jsonl", "app/s.txt", "app//s.jsonl", ""} {
		refused("the name "+name, 400, sessionBytes(name, body), relayBox, body)
	}
	wrong := good
	wrong.Kind = "other"
	refused("an unknown kind", 400, wrong, relayBox, body)
	wrong = good
	wrong.SHA256 = strings.Repeat("0", 64)
	refused("a wrong checksum", 400, wrong, relayBox, body)
	refused("a file cut short", 400, good, relayBox, body[:3])
	refused("a file longer than announced", 400, good, relayBox, append(body, 'x'))
	wrong = good
	wrong.Bytes = 256<<20 + 1
	refused("a file over the limit", 413, wrong, relayBox, body)
	if got := r.left(); got != "0 copies, 0 waiting, 0 pieces" {
		t.Fatalf("what was refused left %s", got)
	}
	for name, sql := range map[string]string{
		"too many files": `INSERT INTO burst_session_copies (account_id, instance_id, kind, path, bytes, sha256, started_at, stored_at, collected_at)
			SELECT account_id, id, 'claude', 'app/' || n || '.jsonl', 1, '', now(), now(), now() FROM devbox_instances, generate_series(1, 4096) n WHERE id = $1`,
		"too much in all": `INSERT INTO burst_session_copies (account_id, instance_id, kind, path, bytes, sha256, started_at, stored_at, collected_at)
			SELECT account_id, id, 'claude', 'app/big.jsonl', (1 << 30) - 5, '', now(), now(), now() FROM devbox_instances WHERE id = $1`,
	} {
		r.exec(sql, r.id)
		refused(name, 413, good, relayBox, body)
		r.exec(`DELETE FROM burst_session_copies WHERE instance_id = $1`, r.id)
	}
	refused("within every limit", 200, good, relayBox, body)

	keyOf(t, r.h, elsewhere)
	r.exec(`INSERT INTO hosts (name, last_seen) VALUES ($1, now()) ON CONFLICT (name) DO NOTHING`, elsewhere)
	r.collect(1) // home-1 has the box from here
	r.put(relayBox, sessionBytes("app/t.jsonl", body), body)
	id := r.str(`SELECT id FROM burst_session_copies WHERE collected_at IS NULL`)
	have, _ := json.Marshal(map[string]any{"bytes": len(body), "sha256": good.SHA256})
	if code, msg := r.do(http.MethodPost, "/api/devbox-sessions/collect", elsewhere, []byte(`{}`), nil); code != 200 || strings.Contains(msg, id) {
		t.Errorf("another permanent host is offered the box's sessions: %d %s", code, msg)
	}
	if code, _ := r.do(http.MethodPost, "/api/devbox-sessions/collect", relayBox, []byte(`{}`), nil); code != 403 {
		t.Errorf("a box may collect: %d", code)
	}
	for _, host := range []string{elsewhere, relayBox} {
		if code, msg := r.do(http.MethodGet, "/api/devbox-sessions/"+id, host, nil, nil); code != 403 || strings.Contains(msg, "words") {
			t.Errorf("%s reads the copy: %d %s", host, code, msg)
		}
		if n := r.str(`SELECT count(*) FROM audit_events WHERE actor_kind = 'host_key' AND actor_id = $1
			AND action = 'request.refused' AND object_id = $2`, host, "GET /api/devbox-sessions/"+id); n != "1" {
			t.Errorf("the refused download by %s has %s audit records, want one", host, n)
		}
		if code, _ := r.do(http.MethodPost, "/api/devbox-sessions/"+id+"/collected", host, have, nil); code != 403 {
			t.Errorf("%s confirms the copy: %d", host, code)
		}
	}
	if code, _ := r.do(http.MethodPost, "/api/devbox-sessions/"+id+"/collected", relayHome, []byte(`{"bytes":1,"sha256":""}`), nil); code != 409 {
		t.Errorf("a wrong confirmation: %d", code)
	}
	if code, msg := r.do(http.MethodGet, "/api/devbox-sessions/"+id, relayHome, nil, nil); code != 200 || msg != "words\n" {
		t.Errorf("the box's host reads %d %q", code, msg)
	}
	for range 2 { // a host that stopped before it heard the answer says it again
		if code, _ := r.do(http.MethodPost, "/api/devbox-sessions/"+id+"/collected", relayHome, have, nil); code != 200 {
			t.Errorf("confirming: %d", code)
		}
	}
	for _, state := range []string{"wiping", "deleting", "deleted", "failed"} {
		r.exec(`UPDATE devbox_instances SET state = $2 WHERE id = $1`, r.id, state)
		refused("a box that is "+state, 403, sessionBytes("app/u.jsonl", body), relayBox, body)
		if code, _ := r.do(http.MethodPost, "/api/devbox-sessions/offer", relayBox, []byte(`{"files":[]}`), nil); code != 403 {
			t.Errorf("a box that is %s may offer: %d", state, code)
		}
	}
}

func TestSessionRelayRefusesCrossSiteWrites(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	body := []byte("words\n")
	headers := map[string]string{"Sec-Fetch-Site": "cross-site", hostclient.SessionFileHeader: sessionBytes("app/s.jsonl", body).Header()}
	if code, _ := r.do(http.MethodPut, "/api/devbox-sessions", relayBox, body, headers); code != 403 {
		t.Errorf("cross-site upload returned %d, want 403", code)
	}
	if code, _ := r.do(http.MethodPost, "/api/devbox-sessions/offer", relayBox, []byte(`{"files":[]}`), headers); code != 403 {
		t.Errorf("cross-site offer returned %d, want 403", code)
	}
}

// otherHost is a second permanent host that collects, and its transcript directory.
func (r *relayRig) otherHost() *hostclient.SessionCollector {
	r.t.Helper()
	r.exec(`INSERT INTO hosts (name, last_seen) VALUES ($1, now()) ON CONFLICT (name) DO NOTHING`, elsewhere)
	return &hostclient.SessionCollector{Dir: r.t.TempDir(), Link: r.link(elsewhere)}
}

func (r *relayRig) once(c *hostclient.SessionCollector, want int, when string) {
	r.t.Helper()
	if n, err := c.Once(r.t.Context()); err != nil || n != want {
		r.t.Fatalf("%s: collected %d (%v), want %d", when, n, err, want)
	}
}

// When the host that collects a box's sessions is gone, another takes the box over, and not before. A
// session that the first one has stays its own, so no two hosts ever upload the same lines: what it grew
// by waits, sealed, for that host.
func TestAnotherHostTakesOverABox(t *testing.T) {
	t.Parallel()
	const pi = ".pi/agent/sessions/app/2026-12-01_p1.jsonl"
	r := newRelayRig(t)
	other := r.otherHost()
	r.collect(0)
	r.say(relayClaude, "one")
	r.pass()
	r.collect(1)
	r.say(relayClaude, "two")
	r.say(pi, "never seen by the first")
	r.pass()
	r.once(other, 0, "while the first may come back")
	r.offset.Add(int64(6 * time.Minute))
	r.once(other, 1, "once the first is gone")
	if got := filesUnder(t, other.Dir); len(got) != 1 || !strings.Contains(got[0], ".pi/") {
		t.Errorf("the second host has %v", got)
	}
	for _, sql := range []string{`UPDATE hosts SET archived_at = now() WHERE name = $1`, `UPDATE hosts SET archived_at = NULL WHERE name = $1`} {
		r.exec(sql, relayHome)
		r.offset.Add(int64(6 * time.Minute))
		r.once(other, 0, sql)
	}
	r.say(pi, "more") // the second host's from now on, though the first is back
	r.pass()
	r.collect(1)
	r.once(other, 1, "its own session grown")
	if err := os.Remove(filepath.Join(r.boxDir, pi)); err != nil {
		t.Fatal(err)
	}
	r.same()
	r.say(pi, "x")
	if got := r.left(); got != "2 copies, 0 waiting, 0 pieces" {
		t.Error(got)
	}
}

// A host that fetched a session may have written it, so it stays that host's while it may come back. Once
// that host may collect no more, never having confirmed it, another has it: better twice than lost.
func TestAFetchedSessionStaysItsHosts(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	other := r.otherHost()
	r.collect(0)
	r.say(relayClaude, "one")
	r.pass()
	if code, msg := r.do(http.MethodPost, "/api/devbox-sessions/collect", relayHome, []byte(`{}`), nil); code != 200 {
		t.Fatal(code, msg)
	}
	id := r.str(`SELECT id FROM burst_session_copies`)
	if code, msg := r.do(http.MethodGet, "/api/devbox-sessions/"+id, relayHome, nil, nil); code != 200 {
		t.Fatal(code, msg)
	}
	r.offset.Add(int64(6 * time.Minute))
	r.once(other, 0, "fetched, not confirmed")
	r.say(relayClaude, "two") // a longer copy of it is that host's too
	r.pass()
	r.once(other, 0, "grown since")
	r.exec(`UPDATE hosts SET archived_at = now() WHERE name = $1`, relayHome)
	r.once(other, 1, "with the first archived")
}

// A host that fails to write what it fetched, or stops before it says so, loses nothing: the copy stays
// sealed on the server and is collected later, into the same place.
func TestACollectorThatFailsLosesNothing(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "secret words")
	r.pass()
	dir := r.collector.Dir
	r.collector.Dir = filepath.Join(dir, "missing")
	if n, err := r.collector.Once(t.Context()); err == nil || n != 0 || strings.Contains(err.Error(), "missing") {
		t.Fatalf("a missing directory: %d %v", n, err)
	}
	r.collector.Dir = dir
	if got := r.left(); got != "1 copies, 1 waiting, 1 pieces" {
		t.Fatal(got)
	}
	r.collect(1)
	r.exec(`UPDATE burst_session_copies SET collected_at = NULL`) // the confirmation was lost
	r.collect(1)
	r.same()
	// a piece damaged here is not written, nor confirmed
	r.say(relayClaude, "more")
	r.pass()
	r.exec(`UPDATE burst_session_chunks SET sealed = set_byte(sealed, 20, 255 - get_byte(sealed, 20))`)
	if n, err := r.collector.Once(t.Context()); err == nil || n != 0 {
		t.Fatalf("a damaged piece: %d %v", n, err)
	}
	if n := len(filesUnder(t, dir)); n != 1 {
		t.Errorf("%d files at home", n)
	}
}

// With PDW's upload key set, boxes send their sessions to PDW themselves, and nothing through the server.
func TestNoRelayWithAnUploadKey(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.h = newServer(t, r.d, r.d.Owner, "v", func(c *Config) {
		c.SecretBox, c.DevboxPDWIngest = testSecretBox(t), testIngest("https://pdw.example.com")
	})
	r.collect(0)
	r.say(relayClaude, "words")
	r.pass()
	if n := r.puts.Load(); n != 0 || r.left() != "0 copies, 0 waiting, 0 pieces" {
		t.Errorf("%d files sent, %s", n, r.left())
	}
}

// Copies that nobody collects go a week after their box is gone, however long before that they were
// stored, which its history says.
func TestUncollectedSessionsExpire(t *testing.T) {
	t.Parallel()
	for name, gone := range map[string]string{
		"deleted": `UPDATE devbox_instances SET state = 'deleted', deleted_at = $2 WHERE id = $1`,
		"failed":  `WITH f AS (UPDATE devbox_instances SET state = 'failed', provider_instance_id = '' WHERE id = $1) SELECT $2::timestamptz`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(relayClaude, "words")
			r.pass()
			r.offset.Add(int64(9 * 24 * time.Hour)) // the box lived on after its session ended
			r.exec(gone, r.id, r.now())
			r.exec(`UPDATE devbox_instance_events SET at = $2 WHERE instance_id = $1 AND state = 'failed'`, r.id, r.now())
			r.tick(7*24*time.Hour - time.Hour)
			if got := r.left(); got != "1 copies, 1 waiting, 1 pieces" {
				t.Fatalf("an hour before the week is over: %s", got)
			}
			r.tick(2 * time.Hour)
			if got := r.left(); got != "0 copies, 0 waiting, 0 pieces" {
				t.Fatalf("an hour after: %s, the box is %s", got, r.state())
			}
			if n := r.str(`SELECT count(*) FROM devbox_instance_events WHERE instance_id = $1 AND detail LIKE 'session files deleted%: 1'`, r.id); n != "1" {
				t.Errorf("its history does not say so")
			}
		})
	}
}

// A copy that waits here keeps the box from its wipe, whatever has become of the file on the box since:
// emptied, deleted or cut short. It is wiped once a host has the copy.
func TestACopyThatWaitsHoldsTheWipe(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(p string) error{
		"emptied":   func(p string) error { return os.Truncate(p, 0) },
		"deleted":   os.Remove,
		"cut short": func(p string) error { return os.Truncate(p, 5) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(".pi/agent/sessions/app/2026-12-01_p1.jsonl", "saved")
			r.pass()
			r.collect(1)
			r.say(relayClaude, "waits")
			r.pass()
			if err := change(filepath.Join(r.boxDir, relayClaude)); err != nil {
				t.Fatal(err)
			}
			r.up.Limit = 2 * time.Second
			r.end()
			if res := r.answer(); res.Outcome != hostclient.SessionsFailed {
				t.Errorf("the box says %+v", res)
			}
			r.tick(30 * time.Second)
			if s := r.state(); s != "draining" {
				t.Fatalf("the box is %s with %s: %s", s, r.left(), r.history())
			}
			r.collect(1)
			r.up.Limit = 20 * time.Second
			r.tick(2 * time.Minute)
			if res := r.answer(); res.Outcome != hostclient.SessionsSent {
				t.Fatalf("once it is collected: %+v", res)
			}
			r.tick(30 * time.Second)
			if s := r.state(); s != "deleted" {
				t.Errorf("the box is %s: %s", s, r.history())
			}
		})
	}
}

// says has the box answer its last upload with res, whatever is true.
func (r *relayRig) says(res hostclient.SessionUploadResult) {
	r.t.Helper()
	raw, _ := json.Marshal(hostclient.CommandResult{SessionUpload: &res})
	r.exec(`UPDATE commands SET status = 'succeeded', sent_at = $2, finished_at = $2, result = $3 WHERE host = $1 AND kind = $4 AND status = 'queued'`,
		relayBox, r.now(), raw, hostclient.DevboxUploadSessionsKind)
}

// The server does not take a box's word that its sessions are saved, or that it has none: it looks at what
// it has itself.
func TestABoxsWordAloneWipesNothing(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		res   hostclient.SessionUploadResult
		agent bool
	}{
		"all saved":          {hostclient.SessionUploadResult{Outcome: hostclient.SessionsSent}, true},
		"no files":           {hostclient.SessionUploadResult{Outcome: hostclient.SessionsFailed, NoSessionFiles: true}, false},
		"only hopeless ones": {hostclient.SessionUploadResult{Outcome: hostclient.SessionsFailed, LeftOut: 1}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(relayClaude, "waits")
			r.pass()
			if !tc.agent {
				r.exec(`DELETE FROM agents WHERE host = $1`, relayBox)
			}
			r.end()
			r.says(tc.res)
			r.tick(30 * time.Second)
			if s := r.state(); s != "draining" {
				t.Fatalf("the box is %s with %s: %s", s, r.left(), r.history())
			}
			r.collect(1)
			r.tick(time.Minute)
			if r.state() == "draining" { // one with no files needs no other try
				r.pass() // it lists what it has
				r.says(tc.res)
				r.tick(30 * time.Second)
			}
			if s := r.state(); s != "deleted" {
				t.Errorf("once it is collected the box is %s: %s", s, r.history())
			}
		})
	}
}

// What the box could not read for a moment is tried again after the usual pause, and saved.
func TestAFileReadOnlyLaterIsStillSaved(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "words")
	p := filepath.Join(r.boxDir, relayClaude)
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	r.end()
	r.answer()
	r.tick(30 * time.Second)
	if s := r.state(); s != "draining" {
		t.Fatalf("the box is %s: %s", s, r.history())
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	r.tick(time.Minute)
	stop := r.collecting()
	res := r.answer()
	stop()
	r.tick(30 * time.Second)
	if s := r.state(); s != "deleted" || res.Outcome != hostclient.SessionsSent {
		t.Errorf("the box is %s: %+v", s, res)
	}
	r.same()
}

// A session that grew past the limit is not counted as saved for its earlier version, nor as lost: one
// count, in the box's history and to its owner.
func TestAnEarlierVersionIsCountedAsOne(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "words")
	r.pass()
	r.collect(1)
	if err := os.Truncate(filepath.Join(r.boxDir, relayClaude), 256<<20+1); err != nil { // sparse
		t.Fatal(err)
	}
	r.exec(`UPDATE devbox_instances SET session_files = 1, session_files_at = $2 WHERE id = $1`, r.id, r.now())
	r.end()
	r.answer()
	r.tick(30 * time.Second)
	if s := r.state(); s != "deleted" {
		t.Fatalf("the box is %s: %s", s, r.history())
	}
	const want = "0 of 1 session files saved, 1 only in an earlier version"
	if h, n := r.history(), r.notices(); !strings.HasSuffix(h, "; "+want) || !strings.Contains(n, want) || strings.Contains(h+n, "1 of 1") || strings.Count(h, " of 1") != 1 || strings.Count(n, " of 1") != 1 {
		t.Errorf("its history says %q, its owner was told %q", h, n)
	}
}

// The end comes while the box pauses between two tries: its history has the counts all the same, and
// what waits here is not called lost.
func TestCountsWhenTheEndComesInAPause(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "waits")
	r.pass()
	r.up.Limit = 2 * time.Second
	r.end()
	r.answer()
	r.tick(30 * time.Second)
	r.tick(time.Minute)
	r.answer()
	r.tick(30 * time.Second)
	if s, p := r.state(), r.str(`SELECT final_upload_retry_at IS NOT NULL FROM devbox_instances WHERE id = $1`, r.id); s != "draining" || p != "true" {
		t.Fatalf("the box is %s, paused %s: %s", s, p, r.history())
	}
	const counts = "0 of 1 session files saved, 1 more kept sealed in Intelligence until a permanent host collects them"
	if n := r.notices(); !strings.Contains(n, counts) || strings.Contains(n, "is lost") {
		t.Errorf("its owner was told %q", n)
	}
	r.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE id = $1`, r.id, r.now().Add(10*time.Minute))
	r.tick(0)
	if s := r.state(); s != "deleted" {
		t.Fatalf("the box is %s at its end: %s", s, r.history())
	}
	if h := r.history(); !strings.HasSuffix(h, "; "+counts) {
		t.Errorf("its history says %q", h)
	}
	if n := r.notices(); strings.Contains(n, "is lost") || strings.Contains(n, "no longer be saved") {
		t.Errorf("its owner was told %q", n)
	}
	r.collect(1)
}

// What is collected during the pause, before the end comes, is not told as unsaved.
func TestCollectedInAPauseCountsAsSaved(t *testing.T) {
	t.Parallel()
	for name, later := range map[string]string{"nothing since": "", "an agent wrote since": `UPDATE agents SET updated_at = $2 WHERE host = $1`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(relayClaude, "waits")
			r.pass()
			r.up.Limit = 2 * time.Second
			r.end()
			r.answer()
			r.tick(30 * time.Second)
			r.collect(1)
			if later != "" {
				r.exec(later, relayBox, r.now())
			}
			r.exec(`UPDATE devbox_instances SET hard_expires_at = $2 WHERE id = $1`, r.id, r.now().Add(10*time.Minute))
			r.tick(2 * time.Minute)
			h, n, saved := r.history(), r.notices(), "1 of 1 session files saved on home-1"
			if s := r.state(); s != "deleted" {
				t.Fatalf("the box is %s: %s", s, h)
			}
			if later == "" && (!strings.HasSuffix(h, "sent ("+saved+")") || n != "") {
				t.Errorf("its history says %q, its owner was told %q", h, n)
			}
			if later != "" && (!strings.HasSuffix(h, "; "+saved) || !strings.Contains(n, "the last lines of its agent sessions not confirmed") || strings.Contains(n, "not all saved")) {
				t.Errorf("its history says %q, its owner was told %q", h, n)
			}
		})
	}
}

// counted has the box report how many session files it has, as it does every minute.
func (r *relayRig) counted() {
	r.t.Helper()
	r.exec(`UPDATE devbox_instances SET session_files = $2, session_files_at = $3 WHERE id = $1`, r.id, *r.up.SessionFiles(), r.now())
}

func (r *relayRig) want(state, when string) {
	r.t.Helper()
	if s := r.state(); s != state {
		r.t.Fatalf("%s the box is %s, want %s, with %s: %s", when, s, state, r.left(), r.history())
	}
}

// A box that never listed its files is not taken to have none, nor to have saved them; one that no agent ran
// on and that has none is wiped as before, also by a client that lists nothing.
func TestAKnownFileWithoutAListHoldsTheWipe(t *testing.T) {
	t.Parallel()
	const agents = `DELETE FROM agents WHERE host = $1`
	sent := hostclient.SessionUploadResult{Outcome: hostclient.SessionsSent}
	none := hostclient.SessionUploadResult{Outcome: hostclient.SessionsSkipped, NoSessionFiles: true}
	for name, tc := range map[string]struct {
		file, counted, agent bool
		res                  hostclient.SessionUploadResult
		want                 string
	}{
		"a file that it counted":      {true, true, true, sent, "draining"},
		"a file that it did not":      {true, false, true, sent, "draining"},
		"it counted one and has none": {true, true, false, none, "draining"},
		"no file and no agent":        {false, true, false, none, "deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			if !tc.agent {
				r.exec(agents, relayBox)
			}
			if tc.file {
				r.say(relayClaude, "words")
			}
			if tc.counted {
				r.counted()
			}
			r.end()
			r.says(tc.res)
			r.tick(30 * time.Second)
			r.want(tc.want, "on its word")
			if tc.want == "deleted" {
				return
			}
			r.tick(time.Minute)
			stop := r.collecting()
			r.answer()
			stop()
			r.tick(30 * time.Second)
			r.want("deleted", "once it is saved")
			r.same()
		})
	}
}

// A file that can never be saved does not end the tries for others: one that came after the last try, one
// that is listed and not here yet, or one that took the hopeless one's place in the count.
func TestAHopelessFileDoesNotGiveUpOthers(t *testing.T) {
	t.Parallel()
	const odd = ".codex/sessions/2026/12/01/rollout-oddly-named.jsonl"
	offer := func(r *relayRig, others int) {
		f := sessionBytes("app/wanted.jsonl", []byte("wanted\n"))
		body, _ := json.Marshal(map[string]any{"files": []hostclient.SessionFile{f}, "others": others, "never": others})
		if code, msg := r.do(http.MethodPost, "/api/devbox-sessions/offer", relayBox, body, nil); code != 200 {
			r.t.Fatal(code, msg)
		}
	}
	for name, then := range map[string]func(r *relayRig){
		"one that came since": func(r *relayRig) { r.say(relayClaude, "new"); r.counted() },
		"one listed":          func(r *relayRig) { r.say(relayClaude, "new"); offer(r, 1) },
		"one in its place":    func(r *relayRig) { r.say(relayClaude, "new"); offer(r, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(odd, "hopeless")
			r.end()
			if res := r.answer(); res.LeftOut != 1 {
				t.Fatalf("%+v", res)
			}
			then(r)
			r.tick(30 * time.Second)
			r.want("draining", "with a file that can be saved")
			r.tick(time.Minute)
			stop := r.collecting()
			r.answer()
			stop()
			r.tick(30 * time.Second)
			r.want("deleted", "once only the hopeless one is left")
			if h := r.history(); !strings.HasSuffix(h, "; 1 of 2 session files saved on home-1, 1 never sent") {
				t.Errorf("its history says %q", h)
			}
		})
	}
}

// A file that comes while the last upload waits for others is found and saved in the same try, also beside
// one that never can be.
func TestAFileThatComesDuringTheLastUploadIsSaved(t *testing.T) {
	t.Parallel()
	for name, hopeless := range map[string]bool{"all can be saved": false, "one never can": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(relayClaude, "first")
			left, want := 0, "sent (2 of 2 session files saved on home-1)"
			if hopeless {
				r.say(".codex/sessions/2026/12/01/rollout-oddly-named.jsonl", "hopeless")
				left, want = 1, "; 2 of 3 session files saved on home-1, 1 never sent"
			}
			r.end()
			done := make(chan hostclient.SessionUploadResult, 1)
			go func() { res, _ := r.relay.Final(t.Context()); done <- res }()
			r.waitFor("the first copy", func() bool { return r.left() == "1 copies, 1 waiting, 1 pieces" })
			r.say(".pi/agent/sessions/app/new.jsonl", "second")
			r.counted()
			stop := r.collecting()
			res := <-done
			stop()
			if res.LeftOut != left || (res.Outcome == hostclient.SessionsSent) == hopeless {
				t.Errorf("the box says %+v", res)
			}
			r.says(res)
			r.tick(30 * time.Second)
			r.want("deleted", "with every file saved that can be")
			if h := r.history(); !strings.HasSuffix(h, want) {
				t.Errorf("its history says %q, want %q", h, want)
			}
			if n := len(filesUnder(t, r.homeDir)); n != 2 {
				t.Errorf("%d files at home", n)
			}
		})
	}
}

// A list that a box repeats from an earlier look hides no file that it has counted since; nor does what the
// list has and that count does not: a directory that cannot be read, an exported session.
func TestAListHidesNoFileCountedSince(t *testing.T) {
	t.Parallel()
	const export = ".intelligence/antigravity-sessions/intelligence-run-" + relaySession + "-" + relaySession + "/.system_generated/logs/transcript_full.jsonl"
	linked := func(r *relayRig) {
		p := filepath.Join(r.boxDir, ".pi/agent/sessions")
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.Symlink(r.t.TempDir(), p)); err != nil {
			r.t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		before func(r *relayRig)
		repeat bool
	}{
		"repeated after one was sent": {func(r *relayRig) { r.say(".pi/agent/sessions/app/a.jsonl", "a") }, true},
		"repeated with one hopeless":  {func(r *relayRig) { r.say(".codex/sessions/2026/12/01/rollout-oddly-named.jsonl", "a") }, true},
		"a linked directory":          {linked, false},
		"an exported session":         {func(r *relayRig) { r.say(export, "a") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			tc.before(r)
			r.end()
			stop := r.collecting()
			r.answer()
			stop()
			if tc.repeat {
				r.offset.Add(int64(time.Second))
			}
			r.say(relayClaude, "new")
			r.counted()
			if tc.repeat {
				r.offset.Add(int64(time.Second))
				body := r.str(`SELECT to_jsonb(l) - 'listed_at' FROM burst_session_lists l`)
				if code, msg := r.do(http.MethodPost, "/api/devbox-sessions/offer", relayBox, []byte(body), nil); code != 200 {
					t.Fatal(code, msg)
				}
			}
			r.tick(30 * time.Second)
			r.want("draining", "with a new file")
			r.tick(time.Minute)
			stop = r.collecting()
			r.answer()
			stop()
			r.tick(30 * time.Second)
			r.want("deleted", "once it is saved")
		})
	}
}

// Files behind a linked directory, which the box counts and never sends, do not keep it waiting.
func TestFilesBehindALinkHoldNoBox(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say("elsewhere/projects/app/a.jsonl", "a")
	r.say("elsewhere/projects/app/b.jsonl", "b")
	if err := os.Symlink("elsewhere", filepath.Join(r.boxDir, ".claude")); err != nil {
		t.Fatal(err)
	}
	r.counted()
	r.end()
	if res := r.answer(); res.LeftOut != 1 {
		t.Fatalf("%+v", res)
	}
	r.counted()
	r.tick(30 * time.Second)
	r.want("deleted", "with nothing that can be saved")
}

// A file that the server refuses, as the box is at its limit, can never be saved either: no wait for it.
func TestAFileOverTheBoxsLimitHoldsNoBox(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.exec(`INSERT INTO burst_session_copies (account_id, instance_id, kind, path, bytes, sha256, started_at, stored_at, collected_at, host)
		SELECT account_id, id, 'claude', 'app/big.jsonl', 1 << 30, '', now(), now(), now(), 'home-1' FROM devbox_instances WHERE id = $1`, r.id)
	r.say(relayClaude, "one too many")
	r.end()
	if res := r.answer(); res.LeftOut != 1 {
		t.Fatalf("%+v", res)
	}
	r.tick(30 * time.Second)
	r.want("deleted", "over its limit")
	if h := r.history(); !strings.HasSuffix(h, "; 1 of 2 session files saved on home-1, 1 never sent") {
		t.Errorf("its history says %q", h)
	}
}

// The saved copy of a file that the box has no more does not stand for one that it has since.
func TestADeletedFilesCopyHidesNoNewOne(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "one")
	r.say(".pi/agent/sessions/app/2026-12-01_p1.jsonl", "two")
	r.pass()
	r.collect(2)
	if err := os.Remove(filepath.Join(r.boxDir, relayClaude)); err != nil {
		t.Fatal(err)
	}
	r.end()
	r.answer()
	r.say(".pi/agent/sessions/app/new.jsonl", "three")
	r.counted()
	r.tick(30 * time.Second)
	r.want("draining", "with a new file")
}

// The history of a box whose sessions are saved counts what the server knows to be saved, also files that
// the box has no more.
func TestASavedBoxsHistoryCountsEveryFile(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(p string) error{
		"emptied": func(p string) error { return os.Truncate(p, 0) }, "deleted": os.Remove, "kept": func(string) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRelayRig(t)
			r.collect(0)
			r.say(relayClaude, "one")
			r.say(".pi/agent/sessions/app/2026-12-01_p1.jsonl", "two")
			r.pass()
			if err := change(filepath.Join(r.boxDir, relayClaude)); err != nil {
				t.Fatal(err)
			}
			r.collect(2)
			r.end()
			r.answer()
			r.tick(30 * time.Second)
			r.want("deleted", "with all saved")
			if h := r.history(); h != "last session upload: sent (2 of 2 session files saved on home-1)" {
				t.Errorf("its history says %q", h)
			}
		})
	}
}

// midway is a body that calls then once it was read.
type midway struct {
	io.Reader
	then func()
}

func (m *midway) Read(p []byte) (int, error) {
	n, err := m.Reader.Read(p)
	if errors.Is(err, io.EOF) && m.then != nil {
		m.then()
		m.then = nil
	}
	return n, err
}

// Whoever may no longer send or collect when a transfer ends is refused then, though it began in time.
func TestWhoLosesTheRightMidwayIsRefused(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	relay := &devbox.SessionRelay{DB: r.d.Owner, Box: testSecretBox(t), Now: r.now}
	body := []byte("words\n")
	status := func(err error) int {
		var refused *devbox.RelayRefusal
		if errors.As(err, &refused) {
			return refused.Status
		} else if err != nil {
			t.Error(err)
		}
		return 200
	}
	for i, tc := range []struct {
		name, sql, undo string
		want            int
	}{
		{"wiped", `UPDATE devbox_instances SET state = 'wiping' WHERE host_name = $1`, `UPDATE devbox_instances SET state = 'ready' WHERE host_name = $1`, 403},
		{"deleted", `UPDATE devbox_instances SET state = 'deleted' WHERE host_name = $1`, `UPDATE devbox_instances SET state = 'ready' WHERE host_name = $1`, 403},
		{"archived", `UPDATE hosts SET archived_at = now() WHERE name = $1`, `UPDATE hosts SET archived_at = NULL WHERE name = $1`, 403},
		{"without its key", `UPDATE host_keys SET host = 'away' WHERE host = $1`, `UPDATE host_keys SET host = $1 WHERE host = 'away'`, 403},
		{"draining", `UPDATE devbox_instances SET state = 'draining' WHERE host_name = $1`, `UPDATE devbox_instances SET state = 'ready' WHERE host_name = $1`, 200},
	} {
		in := &midway{bytes.NewReader(body), func() { r.exec(tc.sql, relayBox) }}
		if got := status(relay.Store(t.Context(), r.h.Account.ID, relayBox, sessionBytes(fmt.Sprintf("app/%d.jsonl", i), body), in)); got != tc.want {
			t.Errorf("a box that is %s while it sends: %d, want %d", tc.name, got, tc.want)
		}
		r.exec(tc.undo, relayBox)
	}
	if got := r.left(); got != "1 copies, 1 waiting, 1 pieces" {
		t.Fatalf("what was refused left %s", got)
	}

	copies, err := relay.Collect(t.Context(), r.h.Account.ID, relayHome)
	if err != nil || len(copies) != 1 {
		t.Fatal(copies, err)
	}
	c := copies[0]
	confirm := func() int {
		return status(relay.Collected(t.Context(), r.h.Account.ID, relayHome, c.ID, c.Bytes, c.SHA256))
	}
	for _, tc := range [][2]string{
		{`UPDATE hosts SET archived_at = now() WHERE name = $1`, `UPDATE hosts SET archived_at = NULL WHERE name = $1`},
		{`UPDATE hosts SET intermittent = true WHERE name = $1`, `UPDATE hosts SET intermittent = false WHERE name = $1`},
		{`UPDATE hosts SET ephemeral = true WHERE name = $1`, `UPDATE hosts SET ephemeral = false WHERE name = $1`},
		{`UPDATE host_keys SET host = 'away' WHERE host = $1`, `UPDATE host_keys SET host = $1 WHERE host = 'away'`},
	} {
		r.exec(tc[0], relayHome)
		if _, err := relay.Copy(t.Context(), r.h.Account.ID, relayHome, c.ID); status(err) != 403 {
			t.Errorf("after %s it may still read", tc[0])
		}
		if got := confirm(); got != 403 {
			t.Errorf("after %s it may still confirm: %d", tc[0], got)
		}
		r.exec(tc[1], relayHome)
	}
	if got := r.left(); got != "1 copies, 1 waiting, 1 pieces" {
		t.Fatalf("a host that may not confirm changed what waits: %s", got)
	}
	if _, err := relay.Copy(t.Context(), r.h.Account.ID, relayHome, c.ID); err != nil || confirm() != 200 {
		t.Errorf("a host that may again is refused: %v", err)
	}
}

// A file that no try can save is said at once, with counts: waiting would only cost money.
func TestAFileThatCannotBeSavedHoldsNoBox(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	r.say(relayClaude, "words")
	r.say(".codex/sessions/2026/12/01/rollout-oddly-named.jsonl", "words")
	r.pass()
	r.collect(1)
	r.end()
	if res := r.answer(); res.LeftOut != 1 {
		t.Fatalf("%+v", res)
	}
	r.exec(`UPDATE devbox_instances SET session_files = 2 WHERE id = $1`, r.id)
	r.tick(30 * time.Second)
	if s := r.state(); s != "deleted" {
		t.Fatalf("the box is %s: %s", s, r.history())
	}
	if n := r.notices(); !strings.Contains(n, "wiped with agent sessions not all saved") || !strings.Contains(n, "1 of 2 session files saved on home-1, 1 never sent") {
		t.Errorf("its owner was told %q", n)
	}
}

// Two boxes with the same session names, sending while the host collects, each keep their own files; and a
// limit is met exactly.
func TestBoxesDoNotMix(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	const other = "box-2"
	keyOf(t, r.h, other)
	r.exec(`INSERT INTO hosts (name, last_seen, ephemeral) VALUES ($1, now(), true) ON CONFLICT (name) DO UPDATE SET ephemeral = true`, other)
	r.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		SELECT account_id, $2, provider, 'ready', hourly_usd, now(), now(), now() + interval '8 hours' FROM devbox_instances WHERE id = $1`, r.id, other)
	ids := map[string]string{relayBox: r.id, other: r.str(`SELECT id FROM devbox_instances WHERE host_name = $1`, other)}
	stop := r.collecting()
	var wg sync.WaitGroup
	body := func(host string, n int) []byte { return []byte(strings.Repeat(host+" words\n", n)) }
	for host := range ids {
		for file := range 3 {
			wg.Go(func() {
				for n := 1; n <= 8; n++ {
					if code, msg := r.put(host, sessionBytes("app/"+strconv.Itoa(file)+".jsonl", body(host, n)), body(host, n)); code != 200 {
						t.Errorf("%s: %d %s", host, code, msg)
					}
				}
			})
		}
	}
	wg.Wait()
	r.waitFor("everything to be collected", func() bool { return r.left() == "6 copies, 0 waiting, 0 pieces" })
	stop()
	for host, id := range ids {
		for file := range 3 {
			p := filepath.Join(r.homeDir, ".claude/projects/intelligence-run-"+id, "app", strconv.Itoa(file)+".jsonl")
			if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, body(host, 8)) {
				t.Errorf("%s's file %d: %d bytes (%v)", host, file, len(b), err)
			}
		}
	}
	r.exec(`DELETE FROM burst_session_copies`)
	r.exec(`INSERT INTO burst_session_copies (account_id, instance_id, kind, path, bytes, sha256, started_at, stored_at, collected_at)
		SELECT account_id, id, 'claude', 'app/big.jsonl', (1 << 30) - 6, '', now(), now(), now() FROM devbox_instances WHERE id = $1`, r.id)
	if code, msg := r.put(relayBox, sessionBytes("app/s.jsonl", []byte("words\n")), []byte("words\n")); code != 200 {
		t.Errorf("exactly at the limit: %d %s", code, msg)
	}
	if code, _ := r.put(relayBox, sessionBytes("app/t.jsonl", []byte("w")), []byte("w")); code != 413 {
		t.Errorf("one byte over the limit: %d", code)
	}
}

func (r *relayRig) waitFor(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s: %s", what, r.left())
		}
	}
}

// How long 40 sessions of common sizes take, 60 MB in all, one of them large.
func TestRelayOfManySessions(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	line := `{"type":"assistant","n":%d,"text":"%x"}` + "\n"
	total := 0
	for i := range 40 {
		size := 700 << 10
		if i == 0 {
			size = 32 << 20 // over many pieces
		}
		var b bytes.Buffer
		for n := 0; b.Len() < size; n++ {
			sum := sha256.Sum256([]byte{byte(i), byte(n), byte(n >> 8), byte(n >> 16)})
			fmt.Fprintf(&b, line, n, sum[:])
			b.WriteString(strings.Repeat("the same words again ", 6) + "\n")
		}
		p := filepath.Join(r.boxDir, ".claude/projects/app", strconv.Itoa(i)+".jsonl")
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, b.Bytes(), 0o600)); err != nil {
			t.Fatal(err)
		}
		total += b.Len()
	}
	start := time.Now()
	r.pass()
	sent := time.Since(start)
	sealed := r.str(`SELECT sum(length(sealed)) FROM burst_session_chunks`)
	start = time.Now()
	r.collect(40)
	collected := time.Since(start)
	start = time.Now()
	r.pass()
	t.Logf("40 files, %d bytes; sealed %s bytes; sent in %s, collected in %s, a pass with nothing new %s", total, sealed, sent, collected, time.Since(start))
	if n := len(filesUnder(t, r.homeDir)); n != 40 {
		t.Errorf("%d files at home", n)
	}
}

// Collected burst sessions preserve the originating devbox's hostname in .intelligence-device so
// PDW attributes burst devbox spend to the devbox instead of the collector host.
func TestSessionRelayPreservesBoxHostName(t *testing.T) {
	t.Parallel()
	r := newRelayRig(t)
	r.collect(0)
	for from := range relayFiles {
		r.say(from, "hello\n")
	}
	r.pass()
	r.collect(len(relayFiles))
	r.same()
	for _, marker := range []string{
		".claude/projects/intelligence-run-" + r.id + "/" + runner.BoxDeviceFile,
		".codex/sessions/intelligence-run-" + r.id + "/" + runner.BoxDeviceFile,
		".pi/agent/sessions/intelligence-run-" + r.id + "/" + runner.BoxDeviceFile,
		".intelligence/antigravity-sessions/intelligence-run-" + r.id + "-" + relaySession + "/" + runner.BoxDeviceFile,
	} {
		got, err := os.ReadFile(filepath.Join(r.homeDir, marker))
		if err != nil || string(got) != relayBox+"\n" {
			t.Errorf("%s = %q (%v), want %q", marker, got, err, relayBox+"\n")
		}
	}
}
