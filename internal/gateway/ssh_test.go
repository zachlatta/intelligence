package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/sshaccess"
	"github.com/zachlatta/intelligence/internal/sshaccess/sshlab"
)

const sshTestRun = "00000000-0000-4000-8000-0000000000a1"

// labSource is the secret broker for a lab target: each session gets a certificate from the
// lab's CA, forcing the wrapped command, valid for life.
type labSource struct {
	l     *sshlab.Lab
	life  time.Duration
	err   error
	mu    sync.Mutex
	asked []secretbroker.SSHRequest
}

func (s *labSource) SSH(_ context.Context, req secretbroker.SSHRequest) (secretbroker.SSHSession, error) {
	s.mu.Lock()
	s.asked = append(s.asked, req)
	s.mu.Unlock()
	if s.err != nil {
		return secretbroker.SSHSession{}, s.err
	}
	now := time.Now()
	end := now.Add(s.life)
	cmd := sshaccess.Wrap(req.Command, s.life)
	key, err := sshaccess.Mint(s.l.CA, sshaccess.CertSpec{Login: s.l.Login, Principal: "intelligence-target-lab", RunID: sshTestRun,
		GrantID: "grant-1", Target: req.Target, Command: cmd, ValidAfter: now.Add(-time.Minute), ValidBefore: end})
	if err != nil {
		return secretbroker.SSHSession{}, err
	}
	return secretbroker.SSHSession{GrantID: "grant-1", TargetID: "target-1", RunID: sshTestRun, AccountID: 1, CredentialID: "cert-1",
		Addr: s.l.Addr, Login: s.l.Login, HostKeys: []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.l.HostKey)))},
		Command: cmd, ExpiresAt: end, Key: key}, nil
}

type fakeSSHGrants struct {
	mu   sync.Mutex
	dead bool
}

func (f *fakeSSHGrants) Live(context.Context, int64, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.dead, nil
}

type memSSHLog struct {
	mu   sync.Mutex
	recs []SSHSessionRecord
	ends map[string]string
}

func (m *memSSHLog) Start(_ context.Context, rec SSHSessionRecord) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, rec)
	return fmt.Sprint(len(m.recs)), nil
}

func (m *memSSHLog) End(_ context.Context, id, reason string, _ *int, _ string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ends == nil {
		m.ends = map[string]string{}
	}
	m.ends[id] = reason
	return nil
}

func (m *memSSHLog) end(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ends[id]
}

type sshRig struct {
	l      *sshlab.Lab
	src    *labSource
	grants *fakeSSHGrants
	log    *memSSHLog
	route  *SSHRoute
	url    string
}

const sshTestToken = "igt_ssh-test-token"

func newSSHRig(t *testing.T, life time.Duration, routes ...string) sshRig {
	t.Helper()
	l := sshlab.Start(t, "intelligence-target-lab")
	if routes == nil {
		routes = []string{"ssh"}
	}
	v := &fakeVerifier{grants: map[string]gatewayauth.Grant{sshTestToken: {CredentialID: "gw-1", AccountID: 1, RunID: sshTestRun,
		Host: "host-a", Routes: routes}}}
	rig := sshRig{l: l, src: &labSource{l: l, life: life}, grants: &fakeSSHGrants{}, log: &memSSHLog{}}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	rig.route = &SSHRoute{Verifier: v, WhoIs: &fakeWhoIs{host: "host-a"}, Source: rig.src, Grants: rig.grants, Log: rig.log,
		Next: next, Recheck: 100 * time.Millisecond, Logf: t.Logf}
	srv := httptest.NewServer(withToken(rig.route, sshTestToken))
	t.Cleanup(srv.Close)
	rig.url = srv.URL
	return rig
}

// withToken adds the run's gateway token, as the run's relay does.
func withToken(h http.Handler, tok string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		h.ServeHTTP(w, r)
	})
}

func TestSSHRouteRunsAGrantedCommandOnTheTarget(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Minute)
	var out, errb bytes.Buffer
	end, err := sshaccess.Exec(context.Background(), rig.url+"/ssh/lab", `tr a-z A-Z; echo done >&2; exit 2`, strings.NewReader("hello\n"), &out, &errb)
	if err != nil {
		t.Fatal(err)
	}
	if end.Ended != sshaccess.EndExit || end.ExitStatus != 2 || out.String() != "HELLO\n" || errb.String() != "done\n" {
		t.Fatalf("end %+v stdout %q stderr %q", end, out.String(), errb.String())
	}
	if len(rig.src.asked) != 1 || rig.src.asked[0].GatewayToken != sshTestToken || rig.src.asked[0].Host != "host-a" ||
		rig.src.asked[0].Target != "lab" {
		t.Fatalf("broker asked %+v", rig.src.asked)
	}
	eventually(t, "the session's end recorded", func() bool { return rig.log.end("1") == sshaccess.EndExit })
	if r := rig.log.recs[0]; r.CommandMatch != "unpinned" || r.CommandBytes != len(`tr a-z A-Z; echo done >&2; exit 2`) || r.RunID != sshTestRun ||
		r.CertSerial == "" || r.Host != "host-a" {
		t.Fatalf("record %+v", r)
	}
	// Other paths go on.
	resp, err := http.Get(rig.url + "/anthropic/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("other path: %d", resp.StatusCode)
	}
}

func TestSSHRouteRefusals(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Minute)
	// Not an upgrade.
	resp, err := http.Post(rig.url+"/ssh/lab", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("plain POST: %d", resp.StatusCode)
	}
	// The broker refuses: the reason reaches the agent.
	rig.src.err = &secretbroker.DeniedError{Reason: "the run holds no live SSH grant for lab that allows this command"}
	_, err = sshaccess.Exec(context.Background(), rig.url+"/ssh/lab", "uptime", nil, nil, nil)
	var e *sshaccess.Error
	if !errors.As(err, &e) || e.Status != http.StatusForbidden || !strings.Contains(e.Message, "no live SSH grant") {
		t.Fatalf("denied: %v", err)
	}
	rig.src.err = secretbroker.ErrEngine
	if _, err := sshaccess.Exec(context.Background(), rig.url+"/ssh/lab", "uptime", nil, nil, nil); !errors.As(err, &e) || e.Status != http.StatusServiceUnavailable {
		t.Fatalf("no CA: %v", err)
	}
	// A broker released before SSH has no /v1/ssh (404): SSH is not set up yet, said so.
	rig.src.err = secretbroker.ErrNotFound
	if _, err := sshaccess.Exec(context.Background(), rig.url+"/ssh/lab", "uptime", nil, nil, nil); !errors.As(err, &e) ||
		e.Status != http.StatusServiceUnavailable || !strings.Contains(e.Message, "secret broker") || !strings.Contains(e.Message, "SSH") {
		t.Fatalf("old broker: %v", err)
	}
	// A token without the ssh route never reaches the broker.
	noRoute := newSSHRig(t, time.Minute, "pdw")
	if _, err := sshaccess.Exec(context.Background(), noRoute.url+"/ssh/lab", "uptime", nil, nil, nil); !errors.As(err, &e) || e.Status != http.StatusForbidden {
		t.Fatalf("no route: %v", err)
	}
	if len(noRoute.src.asked) != 0 {
		t.Fatal("the broker was asked for a token without the route")
	}
}

// startLong starts a long command through the route and waits until it runs on the target. It
// returns the command's pid there and a channel with the session's end.
func startLong(t *testing.T, rig sshRig, ctx context.Context) (int, chan sshaccess.End) {
	t.Helper()
	pidFile := filepath.Join(rig.l.StateDir, fmt.Sprintf("long-%d.pid", time.Now().UnixNano()))
	ends := make(chan sshaccess.End, 1)
	go func() {
		end, err := sshaccess.Exec(ctx, rig.url+"/ssh/lab", fmt.Sprintf(`echo $$ > %s; sleep 300 & wait`, pidFile), nil, nil, nil)
		if err != nil {
			end.Message = err.Error()
		}
		ends <- end
	}()
	return sshlab.ReadPid(t, pidFile, 10*time.Second), ends
}

func waitEnd(t *testing.T, ends chan sshaccess.End, want string) {
	t.Helper()
	select {
	case end := <-ends:
		if end.Ended != want || end.ExitStatus != 255 {
			t.Fatalf("end %+v, want %s", end, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the session did not end (%s)", want)
	}
}

func TestSSHRouteRevocationEndsTheSessionAndTheRemoteCommand(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Hour)
	rig.route.Recheck = time.Hour // only the notice
	pid, ends := startLong(t, rig, context.Background())
	if n := rig.route.Revoke("grant-1"); n != 1 {
		t.Fatalf("revoked %d sessions", n)
	}
	waitEnd(t, ends, sshaccess.EndRevoked)
	sshlab.WaitDead(t, pid, 10*time.Second)
	eventually(t, "the end recorded", func() bool { return rig.log.end("1") == sshaccess.EndRevoked })
}

func TestSSHRouteExpiryEndsTheSession(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, 3*time.Second)
	rig.route.Recheck = time.Hour
	start := time.Now()
	pid, ends := startLong(t, rig, context.Background())
	waitEnd(t, ends, sshaccess.EndExpired)
	if took := time.Since(start); took < 2*time.Second {
		t.Fatalf("ended after %v, before the grant's end", took)
	}
	sshlab.WaitDead(t, pid, 10*time.Second)
}

func TestSSHRouteRecheckEndsASessionWhoseGrantIsGone(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Hour)
	pid, ends := startLong(t, rig, context.Background())
	rig.grants.mu.Lock()
	rig.grants.dead = true
	rig.grants.mu.Unlock()
	waitEnd(t, ends, sshaccess.EndRevoked)
	sshlab.WaitDead(t, pid, 10*time.Second)
}

func TestSSHRouteHardRevokeOfTheTokenEndsTheSession(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Hour)
	rig.route.Recheck = time.Hour
	pid, ends := startLong(t, rig, context.Background())
	if n := rig.route.Cut("gw-1"); n != 1 {
		t.Fatalf("cut %d", n)
	}
	waitEnd(t, ends, sshaccess.EndRevoked)
	sshlab.WaitDead(t, pid, 10*time.Second)
}

func TestSSHRouteEndsTheRemoteCommandWhenTheAgentGoes(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	pid, ends := startLong(t, rig, ctx)
	cancel()
	<-ends
	sshlab.WaitDead(t, pid, 10*time.Second)
	eventually(t, "the end recorded", func() bool { return rig.log.end("1") == sshaccess.EndClientGone })
}

func TestSSHRouteDrainEndsWhatIsLeft(t *testing.T) {
	t.Parallel()
	rig := newSSHRig(t, time.Hour)
	rig.route.Recheck = time.Hour
	pid, ends := startLong(t, rig, context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := rig.route.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain: %v", err)
	}
	waitEnd(t, ends, sshaccess.EndDrained)
	sshlab.WaitDead(t, pid, 10*time.Second)
	// Nothing open: a drain returns at once.
	if err := rig.route.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}
