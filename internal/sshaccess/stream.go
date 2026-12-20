package sshaccess

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// UpgradeProtocol is the HTTP upgrade an `intelligence ssh` session asks the gateway's /ssh/
// route for. After the 101 both sides speak frames: a type byte, a big-endian uint32 length and
// that many bytes, at most MaxFrame.
const UpgradeProtocol = "intelligence-ssh/1"

// CommandHeader carries the session's command, base64url (no padding), on the upgrade request.
const CommandHeader = "X-Intelligence-Ssh-Command"

// MaxCommand bounds a session's command.
const MaxCommand = 16 << 10

// MaxFrame bounds one frame's payload.
const MaxFrame = 64 << 10

// Frame types. The agent sends stdin and its end; the gateway sends stdout, stderr and the end.
const (
	frameStdin    byte = 1
	frameStdinEOF byte = 2
	frameStdout   byte = 3
	frameStderr   byte = 4
	frameEnd      byte = 5
)

// How a brokered session ended, as the agent sees it (End.Ended): EndExit, EndLost, and these.
const (
	EndExpired    = "expired"     // the grant (or the run's credential) reached its end
	EndRevoked    = "revoked"     // the grant was revoked, or the run ended
	EndDrained    = "drained"     // the gateway stopped
	EndError      = "error"       // the gateway could not run it (Message says why)
	EndClientGone = "client_gone" // the agent went away
)

// End is the session's last frame, sent once; an agent that sees the connection drop without one
// treats the session as lost.
type End struct {
	Ended      string `json:"ended"`
	ExitStatus int    `json:"exit_status"`
	Signal     string `json:"signal,omitempty"`
	Message    string `json:"message,omitempty"`
}

func writeFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxFrame {
		return errors.New("sshaccess: frame too large")
	}
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(p)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(p) == 0 {
		return nil
	}
	_, err := w.Write(p)
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrame {
		return 0, nil, errors.New("sshaccess: frame too large")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return hdr[0], p, nil
}

// frameWriter writes each Write as frames of one type, under a lock shared with the other
// writers of the same connection.
type frameWriter struct {
	mu  *sync.Mutex
	w   io.Writer
	typ byte
}

func (f frameWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > MaxFrame {
			chunk = chunk[:MaxFrame]
		}
		if err := writeFrame(f.w, f.typ, chunk); err != nil {
			return n, err
		}
		n += len(chunk)
		p = p[len(chunk):]
	}
	return n, nil
}

// ServeConn is the gateway's side of one upgraded session: it feeds the agent's stdin frames to
// run's stdin, sends run's output as frames, and sends run's End last. When the agent's side
// goes (its frames stop with an error), clientGone is called once, so the caller can end run.
func ServeConn(conn io.ReadWriter, clientGone func(), run func(stdin io.Reader, stdout, stderr io.Writer) End) error {
	inR, inW := io.Pipe()
	go func() {
		for {
			typ, p, err := readFrame(conn)
			if err != nil {
				_ = inW.CloseWithError(io.ErrUnexpectedEOF)
				if clientGone != nil {
					clientGone()
				}
				return
			}
			switch typ {
			case frameStdin:
				if _, err := inW.Write(p); err != nil {
					// run stopped reading stdin; keep reading frames to see the agent go
					continue
				}
			case frameStdinEOF:
				_ = inW.Close()
			}
		}
	}()
	var mu sync.Mutex
	end := run(inR, frameWriter{&mu, conn, frameStdout}, frameWriter{&mu, conn, frameStderr})
	_ = inR.Close()
	b, _ := json.Marshal(end)
	mu.Lock()
	defer mu.Unlock()
	return writeFrame(conn, frameEnd, b)
}

// Error is the gateway's refusal of a session before it began (an HTTP error answer).
type Error struct {
	Status  int
	Type    string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (%d %s)", e.Message, e.Status, e.Type)
	}
	return fmt.Sprintf("the gateway answered %d", e.Status)
}

// Exec is the agent's side: it asks rawURL (http://127.0.0.1:<port>/ssh/<target>, the run's
// relay) for a session running command, copies stdin to it and its output to stdout and stderr,
// and returns its End. A refusal before the session began is an *Error. When ctx ends the
// connection is closed, which ends the session.
func Exec(ctx context.Context, rawURL, command string, stdin io.Reader, stdout, stderr io.Writer) (End, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return End{}, errors.New("sshaccess: the ssh URL must be http://<relay>/ssh/<target>")
	}
	if command == "" || len(command) > MaxCommand {
		return End{}, errors.New("sshaccess: no command, or one over 16 KiB")
	}
	conn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return End{}, fmt.Errorf("sshaccess: reaching the gateway relay: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() { _ = conn.Close() }()
	path := u.EscapedPath()
	req := "POST " + path + " HTTP/1.1\r\nHost: " + u.Host + "\r\nConnection: Upgrade\r\nUpgrade: " + UpgradeProtocol +
		"\r\n" + CommandHeader + ": " + base64.RawURLEncoding.EncodeToString([]byte(command)) + "\r\nContent-Length: 0\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return End{}, fmt.Errorf("sshaccess: asking for the session: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		if ctx.Err() != nil {
			return End{}, ctx.Err()
		}
		return End{}, fmt.Errorf("sshaccess: reading the gateway's answer: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		e := &Error{Status: resp.StatusCode}
		var shaped struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &shaped) == nil && shaped.Error.Message != "" {
			e.Type, e.Message = shaped.Error.Type, shaped.Error.Message
		} else {
			e.Message = strings.TrimSpace(string(body))
		}
		return End{}, e
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), UpgradeProtocol) {
		return End{}, errors.New("sshaccess: the gateway upgraded to another protocol")
	}
	var wmu sync.Mutex
	go func() {
		w := frameWriter{&wmu, conn, frameStdin}
		if stdin != nil {
			if _, err := io.Copy(w, stdin); err != nil {
				return
			}
		}
		wmu.Lock()
		_ = writeFrame(conn, frameStdinEOF, nil)
		wmu.Unlock()
	}()
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	for {
		typ, p, err := readFrame(br)
		if err != nil {
			if ctx.Err() != nil {
				return End{Ended: EndClientGone}, ctx.Err()
			}
			return End{Ended: EndLost}, fmt.Errorf("sshaccess: the session's connection dropped: %w", err)
		}
		switch typ {
		case frameStdout:
			if _, err := stdout.Write(p); err != nil {
				return End{}, err
			}
		case frameStderr:
			if _, err := stderr.Write(p); err != nil {
				return End{}, err
			}
		case frameEnd:
			var e End
			if err := json.Unmarshal(p, &e); err != nil {
				return End{}, errors.New("sshaccess: unreadable end of session")
			}
			return e, nil
		}
	}
}

// ParseCommand reads CommandHeader's value: base64url without padding, at most MaxCommand bytes,
// not empty.
func ParseCommand(h http.Header) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(h.Get(CommandHeader))
	if err != nil || len(b) == 0 || len(b) > MaxCommand {
		return "", false
	}
	return string(b), true
}

// IsUpgrade says whether r asks for an ssh session.
func IsUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), UpgradeProtocol) &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}
