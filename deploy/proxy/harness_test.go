package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestMain(m *testing.M) {
	code := dbtest.RunWithTemplate(m)
	if builtIn != "" {
		_ = os.RemoveAll(builtIn)
	}
	os.Exit(code)
}

// builtIn is the directory of the server binary the tests build.
var builtIn string

const alias = "intelligence.test"

// names answers DNS queries for alias with the servers' addresses, as Docker's DNS server does for a
// network alias that more than one container has.
type names struct {
	addr string
	mu   sync.Mutex
	ips  []netip.Addr
}

func newNames(t *testing.T) *names {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	n := &names{addr: conn.LocalAddr().String()}
	go func() {
		buf := make([]byte, 4096)
		for {
			size, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if answer, err := n.answer(buf[:size]); err == nil {
				_, _ = conn.WriteTo(answer, from)
			}
		}
	}()
	return n
}

func (n *names) set(ips ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ips = nil
	for _, ip := range ips {
		n.ips = append(n.ips, netip.MustParseAddr(ip))
	}
}

func (n *names) answer(query []byte) ([]byte, error) {
	var q dnsmessage.Message
	if err := q.Unpack(query); err != nil {
		return nil, err
	}
	a := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true, RecursionDesired: q.RecursionDesired, RecursionAvailable: true}, Questions: q.Questions}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, question := range q.Questions {
		if strings.TrimSuffix(question.Name.String(), ".") != alias || len(n.ips) == 0 {
			a.RCode = dnsmessage.RCodeNameError
			continue
		}
		if question.Type == dnsmessage.TypeA {
			for _, ip := range n.ips {
				a.Answers = append(a.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 1},
					Body: &dnsmessage.AResource{A: ip.As4()}})
			}
		}
	}
	return a.Pack()
}

// output is a process's log.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(b)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// startProxy runs HAProxy with the haproxy.cfg that ships, and returns its base URL. The servers it
// finds are those of names, on port.
func startProxy(t *testing.T, n *names, port int) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the servers share a port on 127.0.0.2 and up, which only Linux has")
	}
	bin := os.Getenv("HAPROXY_BIN")
	if bin == "" {
		found, err := exec.LookPath("haproxy")
		if err != nil {
			t.Skip("no haproxy: install version 3.2, or set HAPROXY_BIN")
		}
		bin = found
	}
	addr := "127.0.0.1:" + strconv.Itoa(freePort(t))
	var log output
	cmd := exec.Command(bin, "-db", "-f", "haproxy.cfg")
	cmd.Env = append(os.Environ(), "INTELLIGENCE_ALIAS="+alias, "INTELLIGENCE_PORT="+strconv.Itoa(port), "LISTEN="+addr, "RESOLVER="+n.addr)
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("haproxy:\n%s", log.String())
		}
	})
	eventually(t, "haproxy listens", func() bool {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err == nil
	})
	return "http://" + addr
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

// lastPort is the port freePort gave last. It starts anywhere, for another run beside this one.
var lastPort atomic.Int32

func init() { lastPort.Store(10000 + rand.Int32N(20000)) }

// freePort is a port free on every loopback address, and given once. It is below the ones Linux gives
// to outgoing connections (32768 and up): one of those could be taken again before the test listens.
func freePort(t *testing.T) int {
	t.Helper()
	// a process another test starts meanwhile would hold a copy of the listener, open after it is closed here
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	for range 1000 {
		port := 10000 + int(lastPort.Add(1)-10000)%22000
		ln, err := net.Listen("tcp4", "0.0.0.0:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		return port
	}
	t.Fatal("no free port")
	return 0
}

// status is GET url's status and body; 0 when it failed.
func status(url string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err.Error()
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err.Error()
	}
	return resp.StatusCode, string(b)
}

var build = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "intelligence-proxy-test")
	if err != nil {
		return "", err
	}
	builtIn = dir
	bin := filepath.Join(dir, "intelligence")
	out, err := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", bin, "../../cmd/intelligence").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go build: %w\n%s", err, out)
	}
	return bin, nil
})

// server is an `intelligence server` process.
type server struct {
	base   string
	cmd    *exec.Cmd
	log    output
	exited chan struct{}
}

// startServer runs a server of version on ip and port. Its host binary, for each platform, is the
// version's name.
func startServer(t *testing.T, d dbtest.DB, version, ip string, port int, env ...string) *server {
	t.Helper()
	bin, err := build()
	if err != nil {
		t.Fatal(err)
	}
	return startBinary(t, bin, d, version, ip, port, env...)
}

func startBinary(t *testing.T, bin string, d dbtest.DB, version, ip string, port int, env ...string) *server {
	t.Helper()
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "intelligence-linux-amd64"), []byte(version), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &server{base: "http://" + net.JoinHostPort(ip, strconv.Itoa(port)), exited: make(chan struct{})}
	s.cmd = exec.Command(bin, "server")
	s.cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "DATABASE_URL=" + d.OwnerURL, "READONLY_DATABASE_URL=" + d.ReadonlyURL,
		"LISTEN_HOST=" + ip, "PORT=" + strconv.Itoa(port), "SOURCE_COMMIT=" + version, "HOST_BINARIES=" + host}, env...)
	s.cmd.Stdout, s.cmd.Stderr = &s.log, &s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.cmd.Wait(); close(s.exited) }()
	t.Cleanup(func() {
		_ = s.cmd.Process.Kill()
		<-s.exited
		if t.Failed() {
			t.Logf("server %s:\n%s", version, s.log.String())
		}
	})
	return s
}

// answers waits for path to answer 200.
func (s *server) answers(t *testing.T, path string) {
	t.Helper()
	eventually(t, s.base+path+" answers 200", func() bool {
		select {
		case <-s.exited:
			t.Fatalf("the server ended:\n%s", s.log.String())
		default:
		}
		code, _ := status(s.base + path)
		return code == http.StatusOK
	})
}

// stop is `docker stop`: SIGTERM, and the time until the process ended.
func (s *server) stop(t *testing.T) time.Duration {
	t.Helper()
	begin := time.Now()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
	select {
	case <-s.exited:
	case <-time.After(60 * time.Second):
		t.Fatal("the server did not stop within its grace period")
	}
	return time.Since(begin)
}
