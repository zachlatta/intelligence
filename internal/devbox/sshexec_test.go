package devbox_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// sshServer is an in-process SSH server on loopback: "exec" echoes the command and stdin back;
// "fail" exits 3 with a message on stderr; "hang" waits for the client to go away.
func sshServer(t *testing.T, hostKey ssh.Signer, client ssh.PublicKey) string {
	t.Helper()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if bytes.Equal(k.Marshal(), client.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("unknown key")
	}}
	cfg.AddHostKey(hostKey)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSH(c, cfg)
		}
	}()
	return ln.Addr().String()
}

func serveSSH(c net.Conn, cfg *ssh.ServerConfig) {
	defer c.Close()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			defer ch.Close()
			for r := range creqs {
				if r.Type != "exec" {
					_ = r.Reply(false, nil)
					continue
				}
				cmd := string(r.Payload[4:])
				_ = r.Reply(true, nil)
				status := uint32(0)
				switch cmd {
				case "fail":
					_, _ = ch.Stderr().Write([]byte("it broke\n"))
					_, _ = ch.Write([]byte(`{"ok":false}`))
					status = 3
				case "hang":
					_, _ = io.Copy(io.Discard, ch)
					time.Sleep(time.Second)
				default:
					in, _ := io.ReadAll(ch)
					_, _ = ch.Write([]byte("cmd=" + cmd + " stdin=" + string(in)))
				}
				var b [4]byte
				binary.BigEndian.PutUint32(b[:], status)
				_, _ = ch.SendRequest("exit-status", false, b[:])
				return
			}
		}()
	}
}

func TestSSHExecutorPinsHostKeysAndReturnsOutput(t *testing.T) {
	t.Parallel()
	host, client, other := newSigner(t), newSigner(t), newSigner(t)
	addr := sshServer(t, host, client.PublicKey())
	x := devbox.SSHExecutor{DialTimeout: 5 * time.Second}
	ctx := context.Background()

	for name, pin := range map[string]string{
		"authorized key line": authLine(host.PublicKey()) + " dropbear",
		"sha256 fingerprint":  ssh.FingerprintSHA256(host.PublicKey()),
		"robot md5":           ssh.FingerprintLegacyMD5(host.PublicKey()),
	} {
		out, err := x.Run(ctx, devbox.SSHTarget{Addr: addr, User: "root", Signer: client, HostKeys: []string{pin}}, "echo", []byte("secret-stdin"))
		if err != nil || string(out) != "cmd=echo stdin=secret-stdin" {
			t.Errorf("%s: out = %q, err = %v", name, out, err)
		}
	}

	for name, target := range map[string]devbox.SSHTarget{
		"wrong pin": {Addr: addr, User: "root", Signer: client, HostKeys: []string{authLine(other.PublicKey())}},
		"no pin":    {Addr: addr, User: "root", Signer: client},
	} {
		if _, err := x.Run(ctx, target, "echo", nil); err == nil {
			t.Errorf("%s: connected", name)
		}
	}
	if _, err := x.Run(ctx, devbox.SSHTarget{Addr: addr, User: "root", Signer: client,
		HostKeys: []string{authLine(other.PublicKey())}}, "echo", nil); err == nil ||
		!strings.Contains(err.Error(), devbox.ErrHostKeyMismatch.Error()) {
		t.Errorf("mismatch err = %v", err)
	}
	if _, err := x.Run(ctx, devbox.SSHTarget{Addr: addr, User: "root", Signer: client, AcceptAnyHostKey: true}, "echo", nil); err != nil {
		t.Errorf("accept any: %v", err)
	}
	if _, err := x.Run(ctx, devbox.SSHTarget{Addr: addr, User: "root", Signer: other, AcceptAnyHostKey: true}, "echo", nil); err == nil {
		t.Error("unauthorized client key accepted")
	}

	out, err := x.Run(ctx, devbox.SSHTarget{Addr: addr, User: "root", Signer: client, AcceptAnyHostKey: true}, "fail", nil)
	var ee *devbox.ExitError
	if !errors.As(err, &ee) || ee.Status != 3 || ee.Stderr != "it broke" || string(out) != `{"ok":false}` {
		t.Errorf("fail: out = %q, err = %#v", out, err)
	}

	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := x.Run(cctx, devbox.SSHTarget{Addr: addr, User: "root", Signer: client, AcceptAnyHostKey: true}, "hang", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("hang err = %v", err)
	}
}

func TestCheckHostKey(t *testing.T) {
	t.Parallel()
	k := newSigner(t).PublicKey()
	if err := devbox.CheckHostKey(nil, k); err == nil {
		t.Error("empty pins accepted")
	}
	if err := devbox.CheckHostKey([]string{"SHA256:nope", "00:11:22:33:44:55:66:77:88:99:aa:bb:cc:dd:ee:ff", "garbage"}, k); !errors.Is(err, devbox.ErrHostKeyMismatch) {
		t.Errorf("err = %v", err)
	}
	if err := devbox.CheckHostKey([]string{strings.ToUpper(ssh.FingerprintLegacyMD5(k))}, k); err != nil {
		t.Errorf("upper-case md5: %v", err)
	}
}
