package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// terminal is a pseudo-terminal: what a person types in and sees, and the side a program has.
func terminal(t *testing.T) (person, program *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	person = os.NewFile(uintptr(fd), "ptmx") // non-blocking, so a close ends a read
	program, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = person.Close(), program.Close() })
	return person, program
}

// `intelligence shell` on real Docker: the runtime image with this checkout's intelligence binary, on a
// fenced network, against the test server, the real gateway routes and broker, and a stand-in PDW: once
// as a script, once on a terminal, and once cut off. Afterwards nothing of any of them is left.
func TestShellOnDocker(t *testing.T) {
	t.Parallel()
	image, fence := requireGateDocker(t)
	bin, nft := botDockerTools(t, fence)
	var asked atomic.Bool // a shell has called PDW
	g, ch := newPDWRigWith(t, func(c *runner.HostConfig) {
		to, err := url.Parse(c.GatewayURL)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(to)
		at, _ := publishGateway(t, image, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
			if strings.HasPrefix(r.URL.Path, "/pdw/") {
				asked.Store(true)
			}
		}))
		c.GatewayURL = "http://" + at.String()
		c.Policy = netfw.Policy{Gateway: []netfw.Endpoint{{Prefix: netip.PrefixFrom(at.Addr(), at.Addr().BitLen()), Ports: []uint16{at.Port()}}}}
		c.Engine, c.Network, c.Binary, c.ShellPoll = runner.Docker{}, fence, bin, 200*time.Millisecond
	}, nil)
	acct := g.h.acct.ID
	_, digest, _ := strings.Cut(image, "@")
	// The newest image is the one that a session runs.
	if _, err := g.d.Owner.Exec(t.Context(), `DELETE FROM images`); err != nil {
		t.Fatal(err)
	}
	publishTestImage(t, g.d, digest)
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE images SET ref = $1 WHERE kind = 'runtime'`, image); err != nil {
		t.Fatal(err)
	}
	issuer := func() {
		t.Helper()
		if err := ch.broker.PutRoot(t.Context(), acct, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ch.admin.CreateCatalog(t.Context(), acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw"}); err != nil {
		t.Fatal(err)
	}
	owner := func(first func()) { // says yes to PDW in the next shell once it has been refused there
		asked.Store(false)
		for t.Context().Err() == nil {
			var id string
			if asked.Load() && g.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM shell_approval_status WHERE actionable`).Scan(&id) == nil {
				first()
				_ = ch.admin.DecideApproval(t.Context(), acct, "owner", id, true)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	gone := func(t *testing.T, wantReason string, wantCode int) {
		t.Helper()
		var id, reason string
		var code, live int
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT id::text, end_reason, coalesce(exit_code, -1),
			(SELECT count(*) FROM run_credentials WHERE shell_id = s.id AND revoked_at IS NULL)
			FROM shell_sessions s ORDER BY created_at DESC LIMIT 1`).Scan(&id, &reason, &code, &live); err != nil || reason != wantReason || code != wantCode || live != 0 {
			t.Errorf("session ended %q %d with %d live credentials (%v), want %q %d", reason, code, live, err, wantReason, wantCode)
		}
		names, err := netfw.NamesFor(id)
		if err != nil {
			t.Fatal(err)
		}
		for what, args := range map[string][]string{
			"container": {"ps", "-aq", "--filter", "label=" + runner.LabelRun + "=" + id},
			"network":   {"network", "ls", "-q", "--filter", "label=" + netfw.LabelRun + "=" + id},
		} {
			if out, err := docker(t.Context(), args...); err != nil || out != "" {
				t.Errorf("left a %s: %q (%v)", what, out, err)
			}
		}
		if rules, err := nft("list", "table", "inet", netfw.Table); err != nil || strings.Contains(rules, names.Short) {
			t.Errorf("left network rules (%v)", err)
		}
		if _, err := os.Lstat(filepath.Join(g.state, names.Short)); !os.IsNotExist(err) {
			t.Errorf("left its directory (%v)", err)
		}
	}

	// PDW in the catalog with no issuer behind it, from the start and from the owner's yes on: the shell
	// works, and no agent is told to use PDW.
	const callPDW = `pdw() { curl -s -H "Authorization: Bearer $INTELLIGENCE_RUN_TOKEN" "$INTELLIGENCE_GATEWAY_URL/pdw/api/tools"; }
`
	const noneTold = `
sleep 3; find ~ -name CLAUDE.md -o -name AGENTS.md -o -name GEMINI.md; echo usable`
	unconfigured := func(what, script, want, says string, approvals int) {
		t.Helper()
		var out, errb bytes.Buffer
		code, err := g.m.Shell(t.Context(), runner.ShellSpec{Stdout: &out, Stderr: &errb, Stdin: strings.NewReader(callPDW + script + noneTold)})
		var asked int
		if qerr := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM shell_approval_status`).Scan(&asked); qerr != nil {
			t.Fatal(qerr)
		}
		if err != nil || code != 0 || out.String() != want || !strings.Contains(errb.String(), says) || asked != approvals {
			t.Errorf("%s = %d %v, asked %d times\n%s\n%s", what, code, err, asked, out.String(), errb.String())
		}
		gone(t, runner.ShellExit, 0)
	}
	unconfigured("with no issuer", `pdw | grep -o intelligence_not_configured`, "intelligence_not_configured\nusable\n", "read-only PDW: not available", 0)
	issuer()
	go owner(func() {
		if _, err := g.d.Owner.Exec(t.Context(), `DELETE FROM secret_broker_roots`); err != nil {
			t.Error(err)
		}
	})
	unconfigured("with the issuer gone at the yes", `for i in $(seq 100); do pdw | grep -q intelligence_not_configured && echo unconfigured && break; sleep 0.2; done`,
		"unconfigured\nusable\n", " alone: read-only PDW", 1)
	issuer()
	go owner(func() {})

	var out, errb bytes.Buffer
	code, err := g.m.Shell(t.Context(), runner.ShellSpec{Stdout: &out, Stderr: &errb, Stdin: strings.NewReader(`pwd
for c in claude codex agy paseo git gh; do command -v $c >/dev/null || echo "no $c"; done
echo "base $ANTHROPIC_BASE_URL"; grep -c intelligence ~/.codex/config.toml
test -e ~/.claude/CLAUDE.md && echo "told too early"
pdw() { curl -s "$@" -H "Authorization: Bearer $PDW_CLIENT_NAME:$PDW_SECRET_TOKEN" -H 'Content-Type: application/json' -d '{"name":"start-here","format":"markdown"}' "$PDW_API_URL/api/tools/skills__skill_read"; }
pdw | grep -o "waits for approval\|Shells page (/shells)"
for i in $(seq 100); do pdw -f -o /dev/null && break; sleep 0.2; done; pdw; echo
for i in $(seq 100); do test -s ~/.gemini/GEMINI.md && break; sleep 0.2; done; head -1 ~/.claude/CLAUDE.md
curl -s -o /dev/null --max-time 5 --noproxy '*' http://192.0.2.1/ || echo "fenced"
env | grep -E 'i[rg]t_' | grep -v igt_run-gateway-relay
exit 7
`)})
	got := out.String()
	if err != nil || code != 7 || !strings.HasPrefix(got, "/work/home\nbase http://127.0.0.1:") || !strings.Contains(got, "3\nwaits for approval\nShells page (/shells)\n") || !strings.Contains(got, "End of start-here.") ||
		!strings.Contains(got, "\n# Startup") || !strings.Contains(errb.String(), " alone: read-only PDW") || !strings.HasSuffix(got, "fenced\n") {
		t.Errorf("as a script = %d %v\n%s\n%s", code, err, got, errb.String())
	}
	gone(t, runner.ShellExit, 7)

	// On a terminal: it has one of its own, of the person's size, with job control.
	person, program := terminal(t)
	if err := unix.IoctlSetWinsize(int(program.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 33, Col: 101}); err != nil {
		t.Fatal(err)
	}
	seen := make(chan byte, 1<<20)
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := person.Read(b)
			for _, c := range b[:n] {
				seen <- c
			}
			if err != nil {
				return
			}
		}
	}()
	var screen strings.Builder
	await := func(want string) bool {
		t.Helper()
		from := screen.Len()
		for limit := time.After(time.Minute); !strings.Contains(screen.String()[from:], want); {
			select {
			case c := <-seen:
				screen.WriteByte(c)
			case <-limit:
				t.Errorf("never saw %q:\n%s", want, screen.String())
				return false
			}
		}
		return true
	}
	typed := func(s string) {
		t.Helper()
		if _, err := io.WriteString(person, s); err != nil {
			t.Fatal(err)
		}
	}
	type end struct {
		code int
		err  error
	}
	open := func(ctx context.Context) chan end {
		for { // what the shell before this one left on the screen
			select {
			case <-seen:
				continue
			case <-time.After(300 * time.Millisecond):
			}
			break
		}
		done := make(chan end, 1)
		go func() {
			code, err := g.m.Shell(ctx, runner.ShellSpec{TTY: true, Env: []string{"TERM=xterm-unheard-of"}, Stdin: program, Stdout: program, Stderr: program})
			done <- end{code, err}
		}()
		return done
	}
	done := open(t.Context())
	if await("$ ") {
		typed("echo size $(stty size) $TERM\r")
		await("size 33 101 xterm-256color")
		typed("sleep 60\r")
		await("sleep 60")
		time.Sleep(500 * time.Millisecond)
		typed("\x03") // an interrupt ends what runs in it, not the shell
		typed("echo after $?\r")
		await("after 130")
		typed("exit 5\r")
	}
	if e := <-done; e.err != nil || e.code != 5 {
		t.Errorf("on a terminal = %+v", e)
	}
	gone(t, runner.ShellExit, 5)

	// Its terminal goes away in the middle of something.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done = open(ctx)
	if await("$ ") {
		typed("sleep 300\r")
		await("sleep 300")
	}
	cancel()
	if e := <-done; e.err == nil || !strings.Contains(e.err.Error(), "context canceled") {
		t.Errorf("cut off = %+v", e)
	}
	gone(t, runner.ShellExit, -1)
}
