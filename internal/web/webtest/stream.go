package webtest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/resources"
)

// Host is a host's end of the stream. Drive it from one goroutine, reading
// through Call, Command or ReadFrame so only the background reader reads Conn.
type Host struct {
	Conn     *websocket.Conn
	Hello    hostclient.Hello
	Commands []hostclient.Command // that arrived before an ack Call waited for

	t    *testing.T
	next uint64

	mu      sync.Mutex
	frames  []hostclient.Frame
	readErr error
	ready   chan struct{}
}

// NewHost is a host's end of conn, its hello already read.
func NewHost(t *testing.T, conn *websocket.Conn, hello hostclient.Hello) *Host {
	b := &Host{t: t, Conn: conn, Hello: hello}
	if conn != nil { // a synchronous test can supply Commands without a stream
		b.ready = make(chan struct{}, 1)
		ctx := t.Context()
		var wg sync.WaitGroup
		wg.Go(func() { b.readFrames(ctx) })
		t.Cleanup(wg.Wait) // t.Context is canceled before cleanup, unblocking the read
	}
	return b
}

// The socket answers pings only during a read. Let the queue grow with the
// test's frames so even a burst of commands cannot block the reader between calls.
func (b *Host) readFrames(ctx context.Context) {
	for {
		f, err := hostclient.ReadFrame(ctx, b.Conn)
		b.mu.Lock()
		if err != nil {
			b.readErr = err
			b.mu.Unlock()
			close(b.ready)
			return
		}
		b.frames = append(b.frames, f)
		b.mu.Unlock()
		select {
		case b.ready <- struct{}{}:
		default:
		}
	}
}

// ReadFrame returns the next frame, or the stream error after all earlier frames.
func (b *Host) ReadFrame(ctx context.Context) (hostclient.Frame, error) {
	for {
		if err := ctx.Err(); err != nil {
			return hostclient.Frame{}, err
		}
		b.mu.Lock()
		if len(b.frames) > 0 {
			f := b.frames[0]
			b.frames[0] = hostclient.Frame{}
			b.frames = b.frames[1:]
			b.mu.Unlock()
			return f, nil
		}
		err := b.readErr
		b.mu.Unlock()
		if err != nil {
			return hostclient.Frame{}, err
		}
		select {
		case <-b.ready:
		case <-ctx.Done():
			return hostclient.Frame{}, ctx.Err()
		}
	}
}

// StreamWait bounds each wait for a hello, an ack or a command on a host stream.
// The hello's three queries can take several seconds when all packages share Postgres.
const StreamWait = 30 * time.Second

// StreamURL is the address of host's stream on srv.
func StreamURL(srv *httptest.Server, host string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + hostclient.StreamPath(host)
}

// DialStream opens host's stream to h with token; the response is the refusal when err is set.
func DialStream(t *testing.T, srv *httptest.Server, host, token string) (*Host, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), StreamWait)
	defer cancel()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	conn, resp, err := websocket.Dial(ctx, StreamURL(srv, host), &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, resp, err
	}
	conn.SetReadLimit(hostclient.MaxFrame)
	t.Cleanup(func() { conn.CloseNow() })
	f, err := hostclient.ReadFrame(ctx, conn)
	if err != nil || f.Type != hostclient.HelloFrame {
		t.Fatalf("hello = %+v, %v", f, err)
	}
	return NewHost(t, conn, *f.Hello), resp, nil
}

// OpenStream opens host's stream to h, with its key in h's account.
func OpenStream(t *testing.T, h http.Handler, host string) *Host {
	t.Helper()
	b, _, err := DialStream(t, Serve(t, h), host, KeyOf(t, h, host))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// SendReport sends rep on its host's stream, which stays open (so the host is online), and fails
// the test unless it is stored.
func SendReport(t *testing.T, h http.Handler, rep hostclient.Report) *Host {
	t.Helper()
	b := OpenStream(t, h, rep.Name)
	if ack := b.Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatalf("report refused: %s", ack.Error)
	}
	return b
}

// Serve is h on a loopback address until the test ends, its change listener running.
func Serve(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	if s, ok := h.(TestServer); ok {
		s.TestServer().StartChanges()
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// Call sends f and returns its ack, retaining commands that arrive before it.
func (b *Host) Call(f hostclient.Frame) hostclient.Frame {
	b.t.Helper()
	b.next++
	f.ID = b.next
	ctx, cancel := context.WithTimeout(context.Background(), StreamWait)
	defer cancel()
	if err := hostclient.WriteFrame(ctx, b.Conn, f); err != nil {
		b.t.Fatal(err)
	}
	for {
		got, err := b.ReadFrame(ctx)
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
			b.Commands = append(b.Commands, *got.Command)
		}
	}
}

// Command reads frames until a command arrives.
func (b *Host) Command() hostclient.Command {
	b.t.Helper()
	if len(b.Commands) > 0 {
		c := b.Commands[0]
		b.Commands = b.Commands[1:]
		return c
	}
	ctx, cancel := context.WithTimeout(context.Background(), StreamWait)
	defer cancel()
	for {
		f, err := b.ReadFrame(ctx)
		if err != nil {
			b.t.Fatalf("waiting for a command: %v", err)
		}
		if f.Type == hostclient.CommandFrame {
			return *f.Command
		}
	}
}

func HostReport(host, root string) hostclient.Report {
	rep := WorkflowReport()
	rep.Name = host
	rep.Paseo.Hostname = host
	rep.Paseo.Workspaces[0].ProjectRoot = root
	return rep
}

func HostMinutePct(t *testing.T, b *Host, minute time.Time, cpu, mem float64) {
	t.Helper()
	const total = 100 << 30
	rep := resources.Report{Minutes: []resources.Minute{{
		Minute: minute, Samples: 12, CPUs: 8, CPUAvgPct: &cpu, CPUMaxPct: &cpu, Load1: 1,
		MemTotal: total, MemAvailableMin: uint64(total * (1 - mem)),
	}}}
	if ack := b.Call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func HostMinute(t *testing.T, b *Host, minute time.Time, cpus int, cpu float64, memTotal, memAvail uint64) {
	t.Helper()
	rep := resources.Report{Minutes: []resources.Minute{{
		Minute:          minute,
		Samples:         12,
		CPUs:            cpus,
		CPUAvgPct:       &cpu,
		CPUMaxPct:       &cpu,
		Load1:           1,
		MemTotal:        memTotal,
		MemAvailableMin: memAvail,
	}}}
	if ack := b.Call(hostclient.Frame{Type: hostclient.HostFrame, Host: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func MemMinute(t *testing.T, b *Host, m time.Time, total, available int64) {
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

func SetArchived(t *testing.T, h http.Handler, host string, on bool) {
	t.Helper()
	body := `{"archived":false}`
	if on {
		body = `{"archived":true}`
	}
	if rec := Call(t, h, http.MethodPost, "/api/hosts/"+host+"/archived", body, SameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/hosts/%s/archived %s = %d %s", host, body, rec.Code, rec.Body)
	}
}

func HostRuns(t *testing.T, d dbtest.DB, wf, host, repo string, peaks ...int64) {
	t.Helper()
	for i, peak := range peaks {
		var id string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status,
			created_at, updated_at, finished_at, repo, project_selected)
			SELECT w.account_id, w.id, w.version, $2, 'past job', 'past job', 'succeeded', now()-interval '2 hours', now(),
				now()-interval '1 hour', $3, true
			FROM workflows w WHERE w.id = $1 RETURNING id::text`, wf, host, repo).Scan(&id); err != nil {
			t.Fatal(err)
		}
		agent := fmt.Sprintf("past-%s-%s-%s-%d", host, repo, wf, i)
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
			VALUES ($1, $2, $3, '{}', '{}', now())`, id, host, agent); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max)
			VALUES ($1, $2, date_trunc('minute',now()-interval '90 minutes'), $3)`, host, agent, peak); err != nil {
			t.Fatal(err)
		}
	}
}
