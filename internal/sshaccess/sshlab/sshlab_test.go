package sshlab

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// The port the lab picks can be taken before sshd binds it (another package's test listening on
// a free port of its own, under go test ./...). A listener there, even an SSH server announcing
// OpenSSH, is not the lab: Start moves to another port and returns only once its own sshd, with
// its own host key, answers.
func TestStartSkipsATakenPort(t *testing.T) {
	t.Parallel()
	impostor, silent := impostorSSH(t), silentListener(t)
	var picks atomic.Int32
	pick := func() (string, error) {
		switch picks.Add(1) {
		case 1:
			return impostor, nil // taken between the pick and sshd's bind
		case 2:
			return silent, nil // taken by something that accepts and never speaks
		}
		return freeLoopback()
	}
	l := start(t, pick, "example-principal")
	if l.Addr == impostor || l.Addr == silent {
		t.Fatalf("the lab is at %s, a taken port", l.Addr)
	}
	if picks.Load() < 3 {
		t.Fatalf("the lab never moved off the taken port: %d pick(s)", picks.Load())
	}
	ok, err := l.answers()
	if !ok {
		t.Fatalf("the lab at %s does not answer with its host key: %v", l.Addr, err)
	}
}

// silentListener accepts connections on a loopback port and never writes to them.
func silentListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				for _, h := range held {
					_ = h.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	return ln.Addr().String()
}

// impostorSSH serves SSH, banner and all, with a host key of its own on a loopback port.
func impostorSSH(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{NoClientAuth: true, ServerVersion: "SSH-2.0-OpenSSH_9.6"}
	conf.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				continue
			}
			go func() {
				if sc, chans, reqs, err := ssh.NewServerConn(c, conf); err == nil {
					go ssh.DiscardRequests(reqs)
					for ch := range chans {
						_ = ch.Reject(ssh.Prohibited, "impostor")
					}
					_ = sc.Close()
				}
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}
