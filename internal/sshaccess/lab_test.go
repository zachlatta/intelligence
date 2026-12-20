package sshaccess

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/sshaccess/sshlab"
)

// cert mints a session certificate from the lab CA, as the broker does.
func labCert(l *sshlab.Lab, t *testing.T, principal, command string, validFor time.Duration) ssh.Signer {
	t.Helper()
	now := time.Now()
	m, err := Mint(l.CA, CertSpec{
		Login: l.Login, Principal: principal, RunID: "00000000-0000-4000-8000-000000000001", GrantID: "00000000-0000-4000-8000-000000000002",
		Target: "lab", Command: command, ValidAfter: now.Add(-time.Minute), ValidBefore: now.Add(validFor),
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := m.Signer()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func labTarget(l *sshlab.Lab) Target {
	return Target{Addr: l.Addr, Login: l.Login, HostKeys: []ssh.PublicKey{l.HostKey}}
}

func TestLabRunsTheCertifiedCommandAndReturnsItsOutputAndStatus(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	cmd := Wrap(`printf 'out:%s\n' "$(cat)"; echo err >&2; exit 7`, time.Minute)
	var out, errb bytes.Buffer
	res, err := Run(context.Background(), labTarget(l), labCert(l, t, "intelligence-target-lab", cmd, time.Minute), cmd,
		strings.NewReader("hello"), &out, &errb, Options{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitStatus != 7 || res.Ended != EndExit {
		t.Fatalf("result = %+v, want exit 7", res)
	}
	if out.String() != "out:hello\n" || errb.String() != "err\n" {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
}

func TestLabRefusesAnUnpinnedHostKey(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	otherKey, _ := ssh.NewPublicKey(other)
	tgt := labTarget(l)
	tgt.HostKeys = []ssh.PublicKey{otherKey}
	cmd := Wrap("true", time.Minute)
	_, err := Run(context.Background(), tgt, labCert(l, t, "intelligence-target-lab", cmd, time.Minute), cmd, nil, nil, nil, Options{})
	if !errors.Is(err, ErrHostKey) {
		t.Fatalf("err = %v, want ErrHostKey", err)
	}
}

func TestLabRefusesAPrincipalTheTargetDoesNotList(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	cmd := Wrap("true", time.Minute)
	_, err := Run(context.Background(), labTarget(l), labCert(l, t, "intelligence-target-other", cmd, time.Minute), cmd, nil, nil, nil, Options{})
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestLabRefusesAnExpiredCertificate(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	cmd := Wrap("true", time.Minute)
	now := time.Now()
	m, err := Mint(l.CA, CertSpec{Login: l.Login, Principal: "intelligence-target-lab", RunID: "r", GrantID: "g", Target: "lab",
		Command: cmd, ValidAfter: now.Add(-2 * time.Hour), ValidBefore: now.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := m.Signer()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), labTarget(l), s, cmd, nil, nil, nil, Options{}); !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestLabForcesTheCertifiedCommand(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	certified := Wrap("echo certified", time.Minute)
	// The session asks for another command; sshd runs the certificate's force-command instead.
	var out bytes.Buffer
	res, err := Run(context.Background(), labTarget(l), labCert(l, t, "intelligence-target-lab", certified, time.Minute),
		Wrap("echo other", time.Minute), nil, &out, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "certified\n" || res.ExitStatus != 0 {
		t.Fatalf("stdout %q, result %+v: want the certified command's", out.String(), res)
	}
}

func TestLabCertificateAllowsNoForwarding(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	cmd := Wrap("sleep 5", time.Minute)
	client, err := Dial(context.Background(), labTarget(l), labCert(l, t, "intelligence-target-lab", cmd, time.Minute), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	// A direct-tcpip channel (port forwarding) to the lab's own port is refused by the certificate.
	if c, err := client.Dial("tcp", l.Addr); err == nil {
		_ = c.Close()
		t.Fatal("port forwarding was allowed")
	}
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	if ok, _ := sess.SendRequest("auth-agent-req"+"@"+"openssh.com", true, nil); ok {
		t.Fatal("agent forwarding was allowed")
	}
}

// The heart of it: a grant that ends while a command runs ends the command on the target, its
// children included, not only the connection.
func TestLabEndingTheContextKillsTheRemoteCommandAndItsChildren(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	shellPid := filepath.Join(l.StateDir, "shell.pid")
	childPid := filepath.Join(l.StateDir, "child.pid")
	// A compound command with a background child that ignores nothing and writes nothing.
	cmd := Wrap(fmt.Sprintf(`echo $$ > %s; sleep 300 & echo $! > %s; wait`, shellPid, childPid), time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	errc := make(chan error, 1)
	go func() {
		res, err := Run(ctx, labTarget(l), labCert(l, t, "intelligence-target-lab", cmd, time.Hour), cmd, nil, nil, nil,
			Options{})
		done <- res
		errc <- err
	}()
	sp, cp := sshlab.ReadPid(t, shellPid, 10*time.Second), sshlab.ReadPid(t, childPid, 10*time.Second)
	if !sshlab.Alive(sp) || !sshlab.Alive(cp) {
		t.Fatal("the remote command is not running")
	}
	start := time.Now()
	cancel() // revoked
	var res Result
	select {
	case res = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	if err := <-errc; err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Ended != EndCanceled {
		t.Fatalf("result = %+v, want ended %q", res, EndCanceled)
	}
	sshlab.WaitDead(t, sp, 10*time.Second)
	sshlab.WaitDead(t, cp, 10*time.Second)
	t.Logf("remote command and child gone %v after the cancel", time.Since(start).Round(time.Millisecond))
}

// A command that ignores TERM, HUP and INT is killed (KILL) two seconds after the supervisor's TERM.
func TestLabKillsACommandThatIgnoresTerm(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	pidFile := filepath.Join(l.StateDir, "stubborn.pid")
	cmd := Wrap(fmt.Sprintf(`sh -c 'trap "" TERM HUP INT; echo $$ > %s; while :; do sleep 1; done'`, pidFile), time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run(ctx, labTarget(l), labCert(l, t, "intelligence-target-lab", cmd, time.Hour), cmd, nil, nil, nil, Options{})
	}()
	pid := sshlab.ReadPid(t, pidFile, 10*time.Second)
	cancel()
	<-done
	sshlab.WaitDead(t, pid, 10*time.Second)
}

// Even if the gateway vanishes without a word (no signal reaches the target), the wrapper's own
// deadline ends the command when its certificate's time is up.
func TestLabWrapperDeadlineEndsAnOrphanedCommand(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	pidFile := filepath.Join(l.StateDir, "orphan.pid")
	cmd := Wrap(fmt.Sprintf(`echo $$ > %s; sleep 300`, pidFile), 2*time.Second)
	client, err := Dial(context.Background(), labTarget(l), labCert(l, t, "intelligence-target-lab", cmd, time.Hour), Options{})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(cmd); err != nil {
		t.Fatal(err)
	}
	pid := sshlab.ReadPid(t, pidFile, 10*time.Second)
	_ = client.Close() // the connection drops, no signal sent
	sshlab.WaitDead(t, pid, 15*time.Second)
}

// A session still connected when its certificate's time is up ends then, on the target's side.
func TestLabWrapperDeadlineEndsAConnectedCommand(t *testing.T) {
	t.Parallel()
	l := sshlab.Start(t, "intelligence-target-lab")
	pidFile := filepath.Join(l.StateDir, "late.pid")
	cmd := Wrap(fmt.Sprintf(`echo $$ > %s; sleep 300`, pidFile), 2*time.Second)
	done := make(chan Result, 1)
	start := time.Now()
	go func() {
		res, _ := Run(context.Background(), labTarget(l), labCert(l, t, "intelligence-target-lab", cmd, time.Hour), cmd, nil, nil, nil, Options{})
		done <- res
	}()
	pid := sshlab.ReadPid(t, pidFile, 10*time.Second)
	select {
	case res := <-done:
		if res.Ended != EndExit || res.ExitStatus == 0 {
			t.Fatalf("result = %+v, want a killed command", res)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the session outlived its deadline")
	}
	if took := time.Since(start); took < 2*time.Second {
		t.Fatalf("ended after %v, before its deadline", took)
	}
	sshlab.WaitDead(t, pid, 5*time.Second)
}
