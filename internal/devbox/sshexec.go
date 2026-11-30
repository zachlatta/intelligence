package devbox

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// SSHTarget is one SSH login on a box: Rescue (root, pinned to the host keys Robot reports) or the
// initramfs dropbear (root, pinned to the host key the installer printed).
type SSHTarget struct {
	Addr   string // host:port
	User   string
	Signer ssh.Signer
	// HostKeys pins the server: OpenSSH public key lines, "SHA256:..." fingerprints, or Robot's
	// colon-separated MD5 fingerprints. Empty refuses every host unless AcceptAnyHostKey.
	HostKeys         []string
	AcceptAnyHostKey bool
}

// Executor runs one command on a box and returns its stdout. stdin is sent as given and never
// copied, so the caller can zero it afterwards. A command that exits non-zero returns its stdout
// and an *ExitError.
type Executor interface {
	Run(ctx context.Context, t SSHTarget, cmd string, stdin []byte) ([]byte, error)
}

// ExitError is a remote command's non-zero exit.
type ExitError struct {
	Status int
	Stderr string
}

func (e *ExitError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("exit status %d: %s", e.Status, e.Stderr)
	}
	return fmt.Sprintf("exit status %d", e.Status)
}

// ErrHostKeyMismatch: the server's host key is not one of the pinned keys.
var ErrHostKeyMismatch = errors.New("ssh host key is not the pinned host key")

// CheckHostKey accepts key only if it matches one of pins.
func CheckHostKey(pins []string, key ssh.PublicKey) error {
	if len(pins) == 0 {
		return errors.New("no pinned ssh host key to check against")
	}
	sha := ssh.FingerprintSHA256(key)
	md5 := ssh.FingerprintLegacyMD5(key)
	wire := key.Marshal()
	for _, pin := range pins {
		pin = strings.TrimSpace(pin)
		switch {
		case strings.HasPrefix(pin, "SHA256:"):
			if subtle.ConstantTimeCompare([]byte(pin), []byte(sha)) == 1 {
				return nil
			}
		case strings.Count(pin, ":") == 15:
			if strings.EqualFold(pin, md5) {
				return nil
			}
		default:
			if pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pin)); err == nil && bytes.Equal(pk.Marshal(), wire) {
				return nil
			}
		}
	}
	return fmt.Errorf("%w (got %s)", ErrHostKeyMismatch, sha)
}

// SSHExecutor is the real Executor (golang.org/x/crypto/ssh).
type SSHExecutor struct {
	DialTimeout time.Duration // default 15 s
}

func (e SSHExecutor) Run(ctx context.Context, t SSHTarget, cmd string, stdin []byte) ([]byte, error) {
	if t.Signer == nil {
		return nil, errors.New("ssh: no key")
	}
	hostKeys := t.HostKeys
	accept := t.AcceptAnyHostKey
	cfg := &ssh.ClientConfig{
		User: t.User,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(t.Signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if accept && len(hostKeys) == 0 {
				return nil
			}
			return CheckHostKey(hostKeys, key)
		},
		Timeout: e.DialTimeout,
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	d := net.Dialer{Timeout: cfg.Timeout}
	conn, err := d.DialContext(ctx, "tcp", t.Addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	sc, chans, reqs, err := ssh.NewClientConn(conn, t.Addr, cfg)
	if err != nil {
		conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout = &out
	sess.Stderr = &limitedBuffer{buf: &errb, max: 8 << 10}
	if stdin != nil {
		sess.Stdin = bytes.NewReader(stdin)
	}
	err = sess.Run(cmd)
	if ctx.Err() != nil {
		return out.Bytes(), ctx.Err()
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), &ExitError{Status: ee.ExitStatus(), Stderr: strings.TrimSpace(errb.String())}
	}
	return out.Bytes(), err
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}
