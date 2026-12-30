package hostclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

const peerCallEnv = "INTELLIGENCE_TEST_PEER_CALL"

// TestPeerCaller is the process the tests below start as an agent's: it calls the URL it is given.
func TestPeerCaller(t *testing.T) {
	url := os.Getenv(peerCallEnv)
	if url == "" {
		t.Skip("run by the tests below")
	}
	res, err := (&http.Client{Transport: &http.Transport{}, Timeout: 20 * time.Second}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
}

// The kernel says which agent called: the one every process up to the Paseo daemon (here the test)
// names. A process that says it is another agent, or that left the daemon's tree, is nobody's.
func TestPeerAgentAsksTheKernel(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping /proc process-tree test in -short mode")
	}
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		agent, why string
		err        error
	}
	got := make(chan answer, 1)
	daemon := os.Getpid()
	peers := &PeerAgent{Daemon: func() (int, error) { return daemon, nil }}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		a, why, err := peers.Agent(r)
		got <- answer{a, why, err}
	}))
	t.Cleanup(srv.Close)
	call := func(t *testing.T, script string, env ...string) answer {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CALL=" + exe, peerCallEnv + "=" + srv.URL}, env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		select {
		case a := <-got:
			return a
		case <-ctx.Done():
			t.Fatal("no call came")
			return answer{}
		}
	}
	const run = `"$CALL" -test.run='^TestPeerCaller$'`
	for _, c := range []struct{ name, script, env, want, why string }{
		{"an agent's command", run + "; true", "PASEO_AGENT_ID=agent-a", "agent-a", ""},
		{"another agent's", run + "; true", "PASEO_AGENT_ID=agent-b", "agent-b", ""},
		{"a command that says it is another agent", "PASEO_AGENT_ID=agent-a " + run + "; true", "PASEO_AGENT_ID=agent-b", "", "two agents"},
		{"a command that drops its agent", "env -u PASEO_AGENT_ID " + run + "; true", "PASEO_AGENT_ID=agent-b", "agent-b", ""},
		{"no agent's", run + "; true", "X=1", "", "no agent"},
	} {
		a := call(t, c.script, c.env)
		if a.err != nil || a.agent != c.want || !strings.Contains(a.why, c.why) {
			t.Errorf("%s: %+v, want %q (%s)", c.name, a, c.want, c.why)
		}
	}
	// A process whose parents ended has left the tree: it could name any agent.
	a := call(t, `(sleep 0.3; PASEO_AGENT_ID=agent-a `+run+`) >/dev/null 2>&1 &`, "PASEO_AGENT_ID=agent-a")
	if a.err != nil || a.agent != "" || !strings.Contains(a.why, "outside") {
		t.Errorf("a detached process: %+v", a)
	}
}

func TestPeerAgentRefusesAConnectionItCannotSee(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping /proc process-tree test in -short mode")
	}
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	peers := &PeerAgent{Daemon: func() (int, error) { return os.Getpid(), nil }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "127.0.0.1:1" // nobody's
		if _, _, err := peers.Agent(r); !errors.Is(err, ErrForeignPeer) {
			http.Error(w, "accepted", http.StatusTeapot)
		}
	}))
	defer srv.Close()
	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if b, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
}
