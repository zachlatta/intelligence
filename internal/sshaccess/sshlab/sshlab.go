// Package sshlab is an isolated OpenSSH target for tests: sshd run as the test's own user on a
// free loopback port, with a host key and a user CA made fresh in a temporary directory. It trusts
// only the lab CA's certificates, for the principals the login's AuthorizedPrincipalsFile lists.
// Nothing on the host changes: no system sshd, no authorized_keys, no known_hosts, no agent. A host
// without sshd or ssh-keygen (the image build's Alpine stage) skips the test.
package sshlab

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// lab is a loopback OpenSSH server run as the test's own user, on a free port, with its own host
// key and user CA in a temporary directory: an isolated target. It trusts only the lab CA's
// certificates, for the principals each login's file lists. Nothing on the host changes.
type Lab struct {
	Dir      string
	Addr     string        // 127.0.0.1:<port>
	Login    string        // the test's own user, the only one a non-root sshd logs in
	CA       ssh.Signer    // the lab's user CA, which sshd trusts
	CAKeyPEM []byte        // its private key, OpenSSH PEM, as a broker would seal it
	HostKey  ssh.PublicKey // the lab's host key, to pin
	StateDir string        // where lab commands may leave pid files
	cmd      *exec.Cmd
	logs     *bytes.Buffer
}

// Start starts sshd, or skips when this host has no OpenSSH server (the image build's Alpine
// stage, for one). principals are what the login's AuthorizedPrincipalsFile lists.
func Start(t testing.TB, principals ...string) *Lab {
	t.Helper()
	return start(t, freeLoopback, principals...)
}

// freeLoopback is a loopback port free a moment ago: listened on, noted and closed. Anything may
// take it before sshd binds it.
func freeLoopback() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	return addr, ln.Close()
}

func start(t testing.TB, pick func() (string, error), principals ...string) *Lab {
	t.Helper()
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		for _, p := range []string{"/usr/sbin/sshd", "/usr/local/sbin/sshd"} {
			if _, serr := os.Stat(p); serr == nil {
				sshd, err = p, nil
				break
			}
		}
	}
	if err != nil {
		t.Skip("no OpenSSH server (sshd) on this host: the lab needs one")
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen on this host")
	}
	u, err := user.Current()
	if err != nil {
		t.Skip("no current user: ", err)
	}
	dir := t.TempDir()
	l := &Lab{Dir: dir, Login: u.Username, logs: &bytes.Buffer{}, StateDir: filepath.Join(dir, "state")}
	if err := os.Mkdir(l.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The lab's user CA and host key, made fresh.
	_, caPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if l.CA, err = ssh.NewSignerFromKey(caPriv); err != nil {
		t.Fatal(err)
	}
	caBlock, err := ssh.MarshalPrivateKey(caPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	l.CAKeyPEM = pem.EncodeToMemory(caBlock)
	writeFile(t, filepath.Join(dir, "ca.pub"), string(ssh.MarshalAuthorizedKey(l.CA.PublicKey())), 0o644)
	hostKeyPath := filepath.Join(dir, "host_ed25519")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "lab", "-f", hostKeyPath).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(hostKeyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if l.HostKey, _, _, _, err = ssh.ParseAuthorizedKey(pub); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "principals"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "principals", l.Login), strings.Join(principals, "\n")+"\n", 0o644)

	// A free loopback port, handed to sshd; retried on another if it was taken in between.
	for attempt := 0; attempt < 10; attempt++ {
		if l.Addr, err = pick(); err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(l.Addr)
		conf := strings.Join([]string{
			"Port " + port,
			"ListenAddress 127.0.0.1",
			"HostKey " + hostKeyPath,
			"PidFile " + filepath.Join(dir, "sshd.pid"),
			"AuthorizedKeysFile none",
			"TrustedUserCAKeys " + filepath.Join(dir, "ca.pub"),
			"AuthorizedPrincipalsFile " + filepath.Join(dir, "principals", "%u"),
			"PubkeyAuthentication yes",
			"PasswordAuthentication no",
			"KbdInteractiveAuthentication no",
			"StrictModes no",
			"UsePAM no",
			"AllowAgentForwarding yes", // the certificate, not the server, must refuse it
			"AllowTcpForwarding yes",
			"PermitUserRC no",
			"LogLevel VERBOSE",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(dir, "sshd_config"), conf, 0o644)
		l.logs.Reset()
		cmd := exec.Command(sshd, "-D", "-e", "-f", filepath.Join(dir, "sshd_config"))
		cmd.Stdout, cmd.Stderr = l.logs, l.logs
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Skipf("sshd would not start: %v", err)
		}
		l.cmd = cmd
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		if l.waitListening(exited, 5*time.Second) {
			t.Cleanup(func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
				<-exited
				if t.Failed() {
					t.Logf("sshd log:\n%s", l.logs.String())
				}
			})
			return l
		}
		// Taken (sshd could not bind it and exited, or something else answers there), or slow:
		// stop this sshd and try another port.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
	}
	t.Skipf("sshd did not start listening on loopback: %s", l.logs.String())
	return nil
}

// waitListening says whether this lab's sshd is serving at l.Addr: it has not exited, and the
// server there proves it holds the lab's host key. A server that answers with another key holds
// the port instead of sshd, which then cannot bind it.
func (l *Lab) waitListening(exited <-chan struct{}, d time.Duration) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		select {
		case <-exited:
			return false
		default:
		}
		ours, err := l.answers()
		if ours {
			return true
		}
		var refused *net.OpError
		if err != nil && !errors.As(err, &refused) {
			return false // something else answers there
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// answers says whether the server at l.Addr proves it holds the lab's host key in an SSH key
// exchange: that is this lab's sshd, not whatever else may listen there.
func (l *Lab) answers() (bool, error) {
	var ours bool
	conf := &ssh.ClientConfig{User: l.Login,
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
			ours = bytes.Equal(k.Marshal(), l.HostKey.Marshal())
			if !ours {
				return errors.New("not the lab's host key")
			}
			return nil
		}}
	nc, err := net.DialTimeout("tcp", l.Addr, time.Second)
	if err != nil {
		return false, err
	}
	defer func() { _ = nc.Close() }()
	// A listener that accepts and never speaks is not the lab either.
	if err := nc.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return false, err
	}
	c, chans, reqs, err := ssh.NewClientConn(nc, l.Addr, conf) // no auth method: the exchange is all it needs
	if err == nil {
		_ = ssh.NewClient(c, chans, reqs).Close()
	}
	return ours, err
}

func writeFile(t testing.TB, path, s string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
}

// Alive says whether a process with that pid is still running.
func Alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ReadPid waits for a pid file to hold a pid.
func ReadPid(t testing.TB, path string, within time.Duration) int {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// WaitDead fails the test unless pid is gone within the time.
func WaitDead(t testing.TB, pid int, within time.Duration) {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		if !Alive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process %d is still running %v after the session ended", pid, within)
}
