// Package sshaccess is a V2 run's SSH access to an administration target, brokered by the gateway: the
// run's container never holds a private key, never reaches the target itself and never forwards
// an agent.
//
//   - Mint (the secret broker) makes a fresh ed25519 key and an OpenSSH user certificate for one
//     session, signed by the account's user CA: principals the target's and the run's, valid only
//     until the grant, the run credential or the target's longest session ends, and pinned to the
//     exact remote command (force-command), with no extensions but none at all: no pty, no agent,
//     port or X11 forwarding, no user rc.
//   - Wrap is that remote command: a POSIX sh supervisor around the agent's command that ends its
//     whole process group on SIGTERM, SIGHUP or SIGINT (escalating to SIGKILL), and on its own at
//     the certificate's end, so a session cut without a word still ends on the target.
//   - Run (the gateway) dials the target, checks its host key against the pinned keys, runs the
//     command, and when its context ends (the grant expired or was revoked, the run ended, the
//     gateway drains) closes the connection, and the supervisor ends the command on the target
//     (OpenSSH refuses a signal to a forced-command session).
//   - The frame protocol carries one session's stdin, stdout, stderr and end between the agent's
//     `intelligence ssh` and the gateway, over an HTTP upgrade through the container's relay.
//
// Nothing here logs a key.
package sshaccess

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Refusals.
var (
	ErrHostKey = errors.New("the target's host key is not one of its pinned keys")
	ErrAuth    = errors.New("the target refused the session's certificate")
)

// RunPrincipal is the certificate principal that names a run, beside the target's own: a target
// may list it to admit one run only.
func RunPrincipal(runID string) string { return "intelligence-run-" + runID }

// CertSpec is what one session's certificate certifies: Mint refuses one without a login,
// principal, run, command or window.
type CertSpec struct {
	Login     string // the target account sshd logs in as
	Principal string // the principal the target's AuthorizedPrincipalsFile lists for Login
	RunID     string
	GrantID   string
	Target    string // the target's name, for the key id
	// Command is the exact remote command (Wrap's), forced by the certificate.
	Command string
	// SourceAddress, if set, is the certificate's source-address option: the gateway's egress
	// addresses (comma-separated CIDRs), so the certificate is useless from anywhere else.
	SourceAddress           string
	ValidAfter, ValidBefore time.Time
}

// Minted is one session's key and certificate. The private key lives only in the memory of the
// broker that made it and the gateway that uses it.
type Minted struct {
	key  ed25519.PrivateKey
	Cert *ssh.Certificate
}

func (Minted) String() string   { return "[ssh session key]" }
func (Minted) GoString() string { return "[ssh session key]" }

// Mint makes a fresh session key and its certificate, signed by ca.
func Mint(ca ssh.Signer, spec CertSpec) (Minted, error) {
	if ca == nil || spec.Login == "" || spec.Principal == "" || spec.Command == "" || spec.RunID == "" {
		return Minted{}, errors.New("sshaccess: incomplete certificate spec")
	}
	if !spec.ValidBefore.After(spec.ValidAfter) {
		return Minted{}, errors.New("sshaccess: the certificate's window is empty")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Minted{}, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return Minted{}, err
	}
	var serial [8]byte
	if _, err := rand.Read(serial[:]); err != nil {
		return Minted{}, err
	}
	critical := map[string]string{"force-command": spec.Command}
	if spec.SourceAddress != "" {
		critical["source-address"] = spec.SourceAddress
	}
	cert := &ssh.Certificate{
		Key:             sshPub,
		Serial:          binary.BigEndian.Uint64(serial[:]),
		CertType:        ssh.UserCert,
		KeyId:           fmt.Sprintf("intelligence run=%s grant=%s target=%s", spec.RunID, spec.GrantID, spec.Target),
		ValidPrincipals: []string{spec.Principal, RunPrincipal(spec.RunID)},
		ValidAfter:      uint64(spec.ValidAfter.Unix()),
		ValidBefore:     uint64(spec.ValidBefore.Unix()),
		// No extensions: no pty, agent, port or X11 forwarding, no user rc.
		Permissions: ssh.Permissions{CriticalOptions: critical, Extensions: map[string]string{}},
	}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		return Minted{}, err
	}
	return Minted{key: priv, Cert: cert}, nil
}

// Signer is the certificate's signer, for the session's authentication.
func (m Minted) Signer() (ssh.Signer, error) {
	if m.key == nil || m.Cert == nil {
		return nil, errors.New("sshaccess: no session key")
	}
	s, err := ssh.NewSignerFromKey(m.key)
	if err != nil {
		return nil, err
	}
	return ssh.NewCertSigner(m.Cert, s)
}

// PrivateKeyPEM is the session key in OpenSSH's PEM form, to hand over the broker's socket.
func (m Minted) PrivateKeyPEM() ([]byte, error) {
	b, err := ssh.MarshalPrivateKey(m.key, "")
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(b), nil
}

// CertificateLine is the certificate in authorized_keys form, without a comment: public, safe to
// send beside the key over the broker's socket.
func (m Minted) CertificateLine() string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(m.Cert)))
}

// ParseMinted reads what PrivateKeyPEM and CertificateLine wrote, and checks they belong together.
func ParseMinted(keyPEM []byte, certLine string) (Minted, error) {
	raw, err := ssh.ParseRawPrivateKey(keyPEM)
	if err != nil {
		return Minted{}, errors.New("sshaccess: unreadable session key")
	}
	var priv ed25519.PrivateKey
	switch k := raw.(type) {
	case ed25519.PrivateKey:
		priv = k
	case *ed25519.PrivateKey:
		priv = *k
	default:
		return Minted{}, errors.New("sshaccess: the session key is not ed25519")
	}
	pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(certLine))
	if err != nil {
		return Minted{}, errors.New("sshaccess: unreadable certificate")
	}
	cert, ok := pk.(*ssh.Certificate)
	if !ok {
		return Minted{}, errors.New("sshaccess: not a certificate")
	}
	own, err := ssh.NewPublicKey(priv.Public())
	if err != nil || string(own.Marshal()) != string(cert.Key.Marshal()) {
		return Minted{}, errors.New("sshaccess: the certificate is not for the session key")
	}
	return Minted{key: priv, Cert: cert}, nil
}

// ParseHostKeys reads pinned host keys, one authorized_keys line each (a comment is allowed).
func ParseHostKeys(lines []string) ([]ssh.PublicKey, error) {
	var out []ssh.PublicKey
	for _, l := range lines {
		pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(l)))
		if err != nil {
			return nil, fmt.Errorf("sshaccess: a pinned host key is not an OpenSSH public key line")
		}
		if _, isCert := pk.(*ssh.Certificate); isCert {
			return nil, errors.New("sshaccess: pin the host's key, not a certificate")
		}
		out = append(out, pk)
	}
	if len(out) == 0 {
		return nil, errors.New("sshaccess: no pinned host key")
	}
	return out, nil
}

// shellQuote is s as one POSIX sh word.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// QuoteArgs joins argv into one sh command line, each argument one word.
func QuoteArgs(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

// supervisor is Wrap's sh program. $1 is the agent's command, $2 the seconds it may run.
//
// OpenSSH refuses a client's signal to a forced-command session ("refusing to send signal ... to
// forced-command session"), and a session closed without a pty sends the command nothing, so the
// end has to be seen from the target's side:
//
//   - A TERM, HUP or INT ignores further ones, sends TERM to the whole process group (sshd made
//     the command a session and group leader), waits two seconds and sends KILL to the group,
//     itself included.
//   - The watchdog, in the background, sends the supervisor TERM once its parent (the sshd
//     session process, which exits when the connection closes) is gone, or once $2 seconds have
//     passed: the end of the certificate. So the gateway ends a session by closing it, and a
//     session cut without a word still ends on time.
//   - The agent's command runs in the background with the session's stdin, kept on fd 3 first (an
//     asynchronous list's stdin is /dev/null otherwise), and its exit status is the session's.
const supervisor = `trap 'trap "" TERM HUP INT; kill -TERM 0 2>/dev/null; sleep 2; kill -KILL 0 2>/dev/null' TERM HUP INT
(p=$PPID; end=$(( $(date +%s) + $2 )); while [ "$(date +%s)" -lt "$end" ] && { kill -0 "$p" 2>/dev/null || ps -p "$p" >/dev/null 2>&1; }; do sleep 1; done; kill -TERM $$ 2>/dev/null) </dev/null >/dev/null 2>&1 &
w=$!
exec 3<&0
sh -c "$1" <&3 3<&- &
c=$!
wait $c
s=$?
kill $w 2>/dev/null
exit $s`

// Wrap is the remote command for an agent's command that may run for at most d: the supervisor
// above, exec'd so the login shell does not stand between sshd's signal and it.
func Wrap(command string, d time.Duration) string {
	secs := int64(d / time.Second)
	if secs < 1 {
		secs = 1
	}
	return "exec sh -c " + shellQuote(supervisor) + " intelligence-ssh " + shellQuote(command) + " " + strconv.FormatInt(secs, 10)
}

// Target is where a session goes. HostKeys are pinned: Dial refuses every other key, and offers
// only their algorithms.
type Target struct {
	Addr     string // host:port
	Login    string
	HostKeys []ssh.PublicKey // pinned; anything else is refused
}

// Options tune Run and Dial.
type Options struct {
	// Dial reaches the target; nil is a net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Timeout bounds the TCP connect and SSH handshake (default 15 s).
	Timeout time.Duration
}

func (o Options) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return 15 * time.Second
}

// hostKeyAlgorithms are what the client offers for keys: only the pinned keys' own.
func hostKeyAlgorithms(keys []ssh.PublicKey) []string {
	var out []string
	add := func(a string) {
		for _, x := range out {
			if x == a {
				return
			}
		}
		out = append(out, a)
	}
	for _, k := range keys {
		if k.Type() == ssh.KeyAlgoRSA {
			add(ssh.KeyAlgoRSASHA512)
			add(ssh.KeyAlgoRSASHA256)
			continue
		}
		add(k.Type())
	}
	return out
}

// Dial opens an SSH connection to t with signer, after checking t's host key against its pins.
func Dial(ctx context.Context, t Target, signer ssh.Signer, o Options) (*ssh.Client, error) {
	if len(t.HostKeys) == 0 {
		return nil, ErrHostKey
	}
	dial := o.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: o.timeout(), KeepAlive: 30 * time.Second}).DialContext
	}
	dctx, cancel := context.WithTimeout(ctx, o.timeout())
	defer cancel()
	conn, err := dial(dctx, "tcp", t.Addr)
	if err != nil {
		return nil, fmt.Errorf("sshaccess: reaching the target: %w", err)
	}
	stop := context.AfterFunc(dctx, func() { _ = conn.Close() }) // a stalled handshake ends with dctx
	var hostKeyErr error
	cfg := &ssh.ClientConfig{
		User: t.Login,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			for _, k := range t.HostKeys {
				if string(k.Marshal()) == string(key.Marshal()) {
					return nil
				}
			}
			hostKeyErr = ErrHostKey
			return ErrHostKey
		},
		HostKeyAlgorithms: hostKeyAlgorithms(t.HostKeys),
		Timeout:           o.timeout(),
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, t.Addr, cfg)
	if !stop() {
		if err == nil {
			_ = c.Close()
		}
		_ = conn.Close()
		return nil, fmt.Errorf("sshaccess: handshake with the target: %w", context.Cause(dctx))
	}
	if err != nil {
		_ = conn.Close()
		if hostKeyErr != nil {
			return nil, hostKeyErr
		}
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("sshaccess: handshake with the target: %w", err)
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// How a session ended.
const (
	EndExit     = "exit"     // the command exited (ExitStatus, or Signal)
	EndCanceled = "canceled" // ctx ended: the command was signalled and the session closed
	EndLost     = "lost"     // the connection dropped before an exit status came
)

// Result is how a session ended. A canceled session has no exit status: the target ends the
// command itself (Wrap).
type Result struct {
	Ended      string
	ExitStatus int    // EndExit: the command's status (128+n for a signal n, when the target says which)
	Signal     string // EndExit: the signal that ended it, if any
}

// Run runs command on t, copying stdin to it and its output to stdout and stderr (nil: discarded),
// until it exits or ctx ends. When ctx ends it closes the connection: the supervisor (Wrap) on the
// target sees its session go and ends the command's whole process group.
func Run(ctx context.Context, t Target, signer ssh.Signer, command string, stdin io.Reader, stdout, stderr io.Writer, o Options) (Result, error) {
	client, err := Dial(ctx, t, signer, o)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	if err != nil {
		return Result{}, fmt.Errorf("sshaccess: opening a session: %w", err)
	}
	defer func() { _ = sess.Close() }()
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	sess.Stdout, sess.Stderr = stdout, stderr
	in, err := sess.StdinPipe()
	if err != nil {
		return Result{}, err
	}
	if err := sess.Start(command); err != nil {
		return Result{}, fmt.Errorf("sshaccess: starting the command: %w", err)
	}
	go func() {
		if stdin != nil {
			_, _ = io.Copy(in, stdin)
		}
		_ = in.Close()
	}()
	waited := make(chan error, 1)
	go func() { waited <- sess.Wait() }()
	select {
	case err := <-waited:
		return result(err)
	case <-ctx.Done():
	}
	// Ended from outside: the connection goes, and the supervisor on the target sees its sshd
	// session go and ends the command's process group (Wrap). A signal would be refused: the
	// session's command is forced.
	_ = sess.Close()
	_ = client.Close()
	return Result{Ended: EndCanceled}, nil
}

func result(err error) (Result, error) {
	var exit *ssh.ExitError
	var missing *ssh.ExitMissingError
	switch {
	case err == nil:
		return Result{Ended: EndExit}, nil
	case errors.As(err, &exit):
		r := Result{Ended: EndExit, ExitStatus: exit.ExitStatus(), Signal: exit.Signal()}
		if r.Signal != "" && r.ExitStatus == 0 {
			r.ExitStatus = 128 + signalNumber(r.Signal)
		}
		return r, nil
	case errors.As(err, &missing):
		return Result{Ended: EndLost}, nil
	}
	return Result{Ended: EndLost}, err
}

func signalNumber(name string) int {
	switch name {
	case "HUP":
		return 1
	case "INT":
		return 2
	case "KILL":
		return 9
	case "PIPE":
		return 13
	case "TERM":
		return 15
	}
	return 0
}
