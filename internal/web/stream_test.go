package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
	"github.com/zachlatta/intelligence/internal/usage"
)

// rawHost is a host's end of the stream, driven frame by frame.
type rawHost struct {
	local    *app
	streamID string
	commands []hostclient.Command
	t        *testing.T
	conn     *websocket.Conn
	hello    hostclient.Hello
	next     uint64
}

// streamWait bounds each wait on a host stream: the hello, an ack, a command. It only ends a
// wait that would fail anyway, so it is generous: under -race, with every package's tests
// sharing the machine and Postgres, the hello's three queries can take more than a few seconds.
const streamWait = 30 * time.Second

func wsURL(srv *httptest.Server, host string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + hostclient.StreamPath(host)
}

// dialStream opens host's stream to h with token; the response is the refusal when err is set.
func dialStream(t *testing.T, srv *httptest.Server, host, token string) (*rawHost, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), streamWait)
	defer cancel()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	conn, resp, err := websocket.Dial(ctx, wsURL(srv, host), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, resp, err
	}
	conn.SetReadLimit(hostclient.MaxFrame)
	t.Cleanup(func() { conn.CloseNow() })
	f, err := hostclient.ReadFrame(ctx, conn)
	if err != nil || f.Type != hostclient.HelloFrame {
		t.Fatalf("hello = %+v, %v", f, err)
	}
	return &rawHost{t: t, conn: conn, hello: *f.Hello}, resp, nil
}

func serve(t *testing.T, h http.Handler) *httptest.Server {
	ensureChanges(h)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func openStream(t *testing.T, h http.Handler, host string) *rawHost {
	t.Helper()
	ensureChanges(h)
	b, _, err := dialStream(t, serve(t, h), host, keyOf(t, h, host))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// call sends f and returns its ack, retaining commands that arrive before it.
func (b *rawHost) call(f hostclient.Frame) hostclient.Frame {
	b.t.Helper()
	if b.local != nil {
		return receive(b.t.Context(), b.local, "host-1", b.streamID, f)
	}
	b.next++
	f.ID = b.next
	ctx, cancel := context.WithTimeout(context.Background(), streamWait)
	defer cancel()
	if err := hostclient.WriteFrame(ctx, b.conn, f); err != nil {
		b.t.Fatal(err)
	}
	for {
		got, err := hostclient.ReadFrame(ctx, b.conn)
		if err != nil {
			b.t.Fatalf("waiting for the ack of %s: %v", f.Type, err)
		}
		if got.Type == hostclient.AckFrame {
			if got.ID != f.ID {
				b.t.Fatalf("ack %d, want %d", got.ID, f.ID)
			}
			return got
		}
		if got.Type == hostclient.CommandFrame {
			b.commands = append(b.commands, *got.Command)
		}
	}
}

// command reads frames until a command arrives.
func (b *rawHost) command() hostclient.Command {
	b.t.Helper()
	if b.local != nil && len(b.commands) == 0 {
		cmds, err := b.local.reg.Claim(b.t.Context(), "host-1", fleet.ClaimOptions{StreamID: b.streamID, RetryReady: true}, b.local.cfg.Now())
		if err != nil {
			b.t.Fatal(err)
		}
		for _, c := range cmds {
			b.commands = append(b.commands, c.Wire())
		}
		if len(b.commands) == 0 {
			b.t.Fatal("expected a queued command after synchronous reconciliation")
		}
	}
	if len(b.commands) > 0 {
		c := b.commands[0]
		b.commands = b.commands[1:]
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), streamWait)
	defer cancel()
	for {
		f, err := hostclient.ReadFrame(ctx, b.conn)
		if err != nil {
			b.t.Fatalf("waiting for a command: %v", err)
		}
		if f.Type == hostclient.CommandFrame {
			return *f.Command
		}
	}
}

func TestReplacementStreamWaitsForRetryKeySupport(t *testing.T) {
	t.Parallel()
	h, db := dbServer(t)
	rep := wfReport()
	old := sendReport(t, h, rep)
	old.conn.CloseNow()
	for _, status := range []string{"queued", "sent"} {
		_, err := db.Owner.Exec(t.Context(), `INSERT INTO commands (host, kind, args, status, created_at, expires_at, idempotency_key)
			VALUES ('host-1', 'create_agent', '{"provider":"claude","cwd":"~"}', $1, now() - interval '1 minute', now() + interval '1 hour', $1)`, status)
		if err != nil {
			t.Fatal(err)
		}
	}
	// An ordinary command is a delivery barrier. Any retry selected by the
	// initial claim would be sent ahead of this newer command.
	_, err := db.Owner.Exec(t.Context(), `INSERT INTO commands (host, kind, args, created_at, expires_at)
		VALUES ('host-1', 'archive_agent', '{"agentId":"barrier"}', now(), now() + interval '1 hour')`)
	if err != nil {
		t.Fatal(err)
	}
	b := openStream(t, h, "host-1")
	if c := b.command(); c.Kind != hostclient.ArchiveAgentKind {
		t.Fatalf("replacement received a retry before reporting support: %+v", c)
	}
	rep.StartRetryKeys = false
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep.StartRetryKeys = true
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	got := map[string]bool{b.command().IdempotencyKey: true, b.command().IdempotencyKey: true}
	if !got["queued"] || !got["sent"] {
		t.Fatalf("replacement did not receive both retries: %v", got)
	}
}

// sendReport sends rep on its host's stream, which stays open (so the host is online), and fails
// the test unless it is stored.
func sendReport(t *testing.T, h http.Handler, rep hostclient.Report) *rawHost {
	t.Helper()
	b := openStream(t, h, rep.Name)
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatalf("report refused: %s", ack.Error)
	}
	return b
}

// sendBatch sends a transcript batch on its host's stream and returns the ack.
func sendBatch(t *testing.T, h http.Handler, b hostclient.TranscriptBatch) hostclient.Frame {
	t.Helper()
	s := openStream(t, h, b.Host)
	defer s.conn.Close(websocket.StatusNormalClosure, "")
	return s.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &b})
}

func TestStreamNeedsTheHostsOwnKey(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	srv := serve(t, h)
	for _, key := range []string{"", "wrong", keyOf(t, h, "host-2")} { // another host's key is no good
		_, resp, err := dialStream(t, srv, "host-1", key)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("key %q: %v, want 401", key, err)
		}
		if resp != nil && resp.Header.Get(hostclient.VersionHeader) != "v" {
			t.Errorf("a refused stream must still name the server's version, for the host to update")
		}
	}
	if len(hosts(t, d)) != 0 {
		t.Fatalf("an unauthorized host was recorded")
	}
}

func TestStreamRefusesABadName(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	if _, resp, err := dialStream(t, serve(t, h), "Bad_Name", keyOf(t, h, "host-1")); err == nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("%v, want 400", err)
	}
}

func TestStreamStoresReportsOnlyForItsOwnHost(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := openStream(t, h, "host-1")
	other := sampleReport
	other.Name = "host-2"
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &other}); !strings.Contains(ack.Error, "host-2") {
		t.Errorf("another host's report: ack %+v", ack)
	}
	if ack := b.call(hostclient.Frame{Type: "nonsense"}); ack.Error == "" {
		t.Errorf("unknown frame: ack %+v", ack)
	}
	rep := sampleReport
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if bs := hosts(t, d); len(bs) != 1 || bs[0].Report.Name != "host-1" || len(bs[0].Workspaces) != 3 {
		t.Fatalf("hosts = %+v", bs)
	}
}

func TestStreamStoresTranscriptsAndHellosWithCursors(t *testing.T) {
	t.Parallel()
	h := reported(t)
	b := openStream(t, h, "host-1")
	first := batch(true, "ep1", tentry(1, `{"type":"user_message","text":"fix the <b>login</b>"}`),
		tentry(2, `{"type":"assistant_message","text":"on it"}`))
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &first}); ack.Error != "" || ack.Code != "" {
		t.Fatalf("ack %+v", ack)
	}
	other := batch(false, "ep9", tentry(3, `{"type":"reasoning","text":"x"}`))
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &other}); ack.Code != hostclient.AckResend {
		t.Errorf("append from another epoch: ack %+v, want resend", ack)
	}
	ghost := batch(true, "ep1", tentry(1, `{"type":"user_message","text":"x"}`))
	ghost.AgentID = "ghost"
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &ghost}); ack.Code != hostclient.AckNotYet {
		t.Errorf("unknown agent: ack %+v, want not_yet", ack)
	}
	stray := first
	stray.Host = "host-2"
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &stray}); ack.Error == "" {
		t.Errorf("another host's transcript: ack %+v", ack)
	}
	again := openStream(t, h, "host-1")
	if c := again.hello.Cursors[agentA1]; c.Epoch != "ep1" || c.LastSeqStart != 2 {
		t.Errorf("hello = %+v", again.hello)
	}
}

func TestStreamStoresUsage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := openStream(t, h, "host-1") // before the host's first report: usage does not wait for it
	at := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	rep := usage.Report{CollectedAt: at, Sources: []usage.Source{{Provider: usage.Claude, Accounts: []usage.Account{
		{ID: "ada@example.com", Label: "ada@example.com", Slot: 1, Active: true, ObservedAt: at,
			Windows: []usage.Window{{ID: "7d", Seconds: usage.Week, UsedPct: 17, ResetsAt: at.Add(72 * time.Hour)}}}}}}}
	if ack := b.call(hostclient.Frame{Type: hostclient.UsageFrame, Usage: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	var used float64
	var host string
	if err := d.Owner.QueryRow(context.Background(), `SELECT r.used_pct, a.host FROM usage_readings r
		JOIN usage_active a USING (provider, account) WHERE r.account = 'ada@example.com'`).Scan(&used, &host); err != nil || used != 17 || host != "host-1" {
		t.Errorf("stored %v on %q: %v", used, host, err)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.UsageFrame}); ack.Error == "" {
		t.Errorf("an empty usage frame was accepted")
	}
}

func TestAHostIsOnlineWhileItsStreamIsOpen(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := openStream(t, h, "host-1")
	rep := sampleReport
	b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep})
	if bs := hosts(t, d); len(bs) != 1 || !bs[0].Online {
		t.Fatalf("with its stream open: %+v", bs)
	}
	b.conn.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for hosts(t, d)[0].Online {
		if time.Now().After(deadline) {
			t.Fatal("still online after its stream closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestANewStreamEndsTheOldOneOnAnyInstance: a host that dials again, even to another server
// instance, takes over; the old stream ends without taking the host offline.
func TestANewStreamEndsTheOldOneOnAnyInstance(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	one := newServer(t, d, d.Owner, "v")
	two := newServer(t, d, dbtest.Pool(t, d), "v")
	old := openStream(t, one, "host-1")
	openStream(t, two, "host-1")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, err := hostclient.ReadFrame(ctx, old.conn); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the old stream never ended")
			}
			break
		}
	}
	time.Sleep(15 * time.Millisecond)
	if bs := hosts(t, d); len(bs) != 1 || !bs[0].Online {
		t.Fatalf("after the old stream ended: %+v", bs)
	}
}

func TestStreamStoresHostMinutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := openStream(t, h, "host-1")
	m := time.Now().UTC().Truncate(time.Minute)
	rep := resources.Report{Minutes: []resources.Minute{{Minute: m, Samples: 12, MemTotal: 100, MemAvailableMin: 40}},
		Agents: []resources.AgentMinute{{AgentID: "a1", Minute: m, MemMax: 5}}, Probe: &resources.ProbeStatus{Running: true}}
	if ack := b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	var n int
	if err := d.Owner.QueryRow(context.Background(), "SELECT count(*) FROM host_minutes WHERE host = 'host-1'").Scan(&n); err != nil || n != 1 {
		t.Errorf("host minutes = %d, %v", n, err)
	}
}

// TestASlowFrameDoesNotStarveTheStreamsPings: the server reads a pong only while it reads the
// stream, so a frame that takes longer to store than a ping may wait must not stop the reading,
// or the server drops the stream before it acks, and the host sends the same frames again forever.
func TestASlowFrameDoesNotStarveTheStreamsPings(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.StreamPing, c.StreamPingTimeout = 50*time.Millisecond, 250*time.Millisecond
	})
	b := openStream(t, h, "host-1")
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// the host's minute waits on this lock for several ping timeouts, well inside lock_timeout
	if _, err := tx.Exec(t.Context(), "LOCK TABLE host_minutes IN ACCESS EXCLUSIVE MODE"); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(1500 * time.Millisecond)
		_ = tx.Rollback(context.Background())
	}()
	defer func() { <-released }()
	m := time.Now().UTC().Truncate(time.Minute)
	rep := resources.Report{Minutes: []resources.Minute{{Minute: m, Samples: 12, MemTotal: 100, MemAvailableMin: 40}}}
	if ack := b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	// the stream is still up: the next frame is acked on it too
	if ack := b.call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}
