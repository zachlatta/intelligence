package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/runner"
)

const remoteUsage = `usage: intelligence shell [--repo owner/name] [--branch name]
       intelligence shell list
       intelligence shell status|stop|resume <id>
       intelligence shell attach <id> [--terminal <id>]
       intelligence shell exec <id> -- command [args...]
       intelligence shell remove <id> [--discard]

Opens a persistent workspace on an available host. Press Ctrl-] to detach.
Exit ends a terminal. Stop ends access and keeps the files. Resume starts a new session.
The box can use the account's proxy secrets, read-only warehouse and App repositories.
Only run trusted code. Git pushes are disabled.

For a temporary shell in a container on this host, or to ask for one secret with --secret,
see intelligence shell --local -h
`

type boxCLI struct {
	server, key  string
	in, out, err *os.File
}

func remoteShell(ctx context.Context, args []string, getenv func(string) string, in, out, stderr *os.File) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(out, remoteUsage)
		return 0
	}
	fail := func(err error) int { fmt.Fprintln(stderr, "intelligence shell:", err); return 1 }
	if getenv(runner.EnvAgentSock) != "" || getenv("INTELLIGENCE_AGENT_SOCKET") != "" || getenv(runner.EnvRunID) != "" {
		return fail(errors.New("already a V2 container, use a connected host"))
	}
	server, key, err := cli.HostConfig(getenv)
	if err != nil {
		return fail(err)
	}
	if !boxwire.Secure(server) {
		return fail(errors.New("use HTTPS for remote shells"))
	}
	c := boxCLI{server: strings.TrimRight(server, "/"), key: key, in: in, out: out, err: stderr}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	defer cancel()
	code, err := c.run(ctx, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stderr, remoteUsage)
		return 2
	}
	if err != nil {
		return fail(err)
	}
	return code
}

func (c boxCLI) post(ctx context.Context, path string, in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.server+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	if path == "/api/sql" {
		req.Header.Set(boxwire.ReadHeader, "1")
	}
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	dec := json.NewDecoder(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode/100 != 2 {
		var result struct{ Message, Error string }
		_ = dec.Decode(&result)
		return fmt.Errorf("%s %s %s", res.Status, result.Message, result.Error)
	}
	if out == nil {
		return nil
	}
	return dec.Decode(out)
}

type boxRow struct {
	id, phase, reason, manifest string
	generation                  int
	values                      []any
}

func (c boxCLI) lookup(ctx context.Context, id string) (boxRow, error) {
	var result struct {
		Rows      [][]any
		Truncated bool
	}
	if err := c.post(ctx, "/api/sql", map[string]any{"query": boxwire.ListQuery, "limit": 10000}, &result); err != nil {
		return boxRow{}, err
	}
	if result.Truncated {
		return boxRow{}, errors.New("box list truncated")
	}
	for _, row := range result.Rows {
		if len(row) != 15 {
			return boxRow{}, errors.New("unexpected box columns")
		}
		str := func(i int) string { s, _ := row[i].(string); return s }
		n, _ := row[1].(float64)
		b := boxRow{id: str(0), phase: str(5), reason: str(6), manifest: str(11), generation: int(n), values: row}
		if id == "" {
			b.print(c.out, false)
		} else if id == b.id {
			return b, nil
		}
	}
	if id != "" {
		return boxRow{}, errors.New("no such box")
	}
	return boxRow{}, nil
}
func (b boxRow) print(out io.Writer, detail bool) {
	fmt.Fprintf(out, "%s  %s", b.id, b.phase)
	labels := []string{"", "generation", "repo", "branch", "host", "", "queue", "last activity", "stopped", "idle warning", "retention reminder", "", "terminals", "image", "recovery"}
	for i, label := range labels {
		v := b.values[i]
		if label != "" && v != nil && v != "" && (detail || i != 13 && i != 1) {
			fmt.Fprintf(out, "  %s=%v", label, v)
		}
	}
	fmt.Fprintln(out)
}

func (c boxCLI) run(ctx context.Context, args []string) (int, error) {
	var in boxwire.Action
	action, id := "create", ""
	discard := false
	switch {
	case len(args) == 1 && args[0] == "list":
		_, err := c.lookup(ctx, "")
		return 0, err
	case len(args) == 0 || strings.HasPrefix(args[0], "-"):
		fs := flag.NewFlagSet("shell", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.StringVar(&in.Repo, "repo", "", "")
		fs.StringVar(&in.Branch, "branch", "", "")
		if fs.Parse(args) != nil || fs.NArg() != 0 || in.Repo == "" && (repoGiven(fs) || in.Branch != "") {
			return 0, flag.ErrHelp
		}
		in.Request = uuid.NewString()
		var b struct{ ID string }
		if err := c.post(ctx, "/api/boxes", in, &b); err != nil {
			return 0, err
		}
		id = b.ID
		fmt.Fprintln(c.err, "Box", id)
	case len(args) >= 2:
		action, id = args[0], args[1]
		switch {
		case action == "exec" && len(args) >= 4 && args[2] == "--":
			in.Args = args[3:]
		case action == "attach" && len(args) == 4 && args[2] == "--terminal":
			in.Terminal = args[3]
		case action == "remove" && len(args) == 3 && args[2] == "--discard":
			discard = true
		case len(args) == 2 && (action == "status" || action == "attach" || action == "stop" || action == "resume" || action == "remove"):
		default:
			return 0, flag.ErrHelp
		}
	default:
		return 0, flag.ErrHelp
	}
	if uuid.Validate(id) != nil {
		return 0, flag.ErrHelp
	}
	b, err := c.lookup(ctx, id)
	if err != nil {
		return 0, err
	}
	if action == "create" {
		var previous string
		for b.phase == "starting" || b.phase == "queued" {
			if b.reason != "" && b.reason != previous {
				fmt.Fprintln(c.err, "Queued:", b.reason)
			}
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(3 * time.Second):
			}
			previous = b.reason
			b, err = c.lookup(ctx, id)
			if err != nil {
				return 0, err
			}
		}
		if b.phase != "running" {
			return 0, fmt.Errorf("box %s is %s", id, b.phase)
		}
		action = "attach"
		if _, tty := termios(c.in); !tty {
			action = "exec"
			in.Args = []string{"bash", "-s"}
		}
	}
	in.Generation = b.generation
	path := "/api/boxes/" + id + "/" + action
	switch action {
	case "status":
		b.print(c.out, true)
		return 0, nil
	case "remove":
		if b.phase != "stopped" {
			return 0, errors.New("stop the box before checking retained files")
		}
		fmt.Fprintln(c.err, "Removal permanently discards all retained files, including unpushed commits, dirty, untracked, ignored and unknown work.")
		b.print(c.err, true)
		if !discard {
			return 0, errors.New("review the files, then repeat with --discard to confirm removal")
		}
		in.Manifest = b.manifest
	case "attach", "exec":
		var ticket boxwire.Ticket
		if err := c.post(ctx, path, in, &ticket); err != nil {
			return 0, err
		}
		if action == "attach" {
			fmt.Fprintf(c.err, "Reconnect with intelligence shell attach %s --terminal %s\n", id, ticket.Terminal)
		}
		return c.display(ctx, ticket.Token, action == "attach")
	}
	return 0, c.post(ctx, path, in, nil)
}

func (c boxCLI) display(ctx context.Context, token string, interactive bool) (int, error) {
	ws, err := boxwire.Dial(ctx, c.server, c.key, token, nil)
	if err != nil {
		return 0, err
	}
	defer ws.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if saved, ok := termios(c.in); ok && saved != nil && interactive {
		fd := int(c.in.Fd())
		raw := *saved
		raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
		raw.Oflag &^= unix.OPOST
		raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
		raw.Cflag &^= unix.CSIZE | unix.PARENB
		raw.Cflag |= unix.CS8
		raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
		if err := unix.IoctlSetTermios(fd, setTermios, &raw); err != nil {
			return 0, err
		}
		defer func() { _ = unix.IoctlSetTermios(fd, setTermios, saved) }()
		resize := make(chan os.Signal, 1)
		signal.Notify(resize, syscall.SIGWINCH)
		defer signal.Stop(resize)
		select {
		case resize <- syscall.SIGWINCH:
		default:
		}
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-resize:
					if size, e := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); e == nil {
						_ = boxwire.Send(ctx, ws, boxwire.Number(boxwire.Resize, int(size.Row)<<16|int(size.Col)))
					}
				}
			}
		}()
	}
	detached := make(chan struct{})
	go c.input(ctx, ws, interactive, detached)
	for {
		p, err := boxwire.Receive(ctx, ws, true)
		if err != nil {
			select {
			case <-detached:
				return 0, nil
			default:
				return 1, fmt.Errorf("display ended: %w", err)
			}
		}
		switch p[1] {
		case boxwire.Exit:
			return boxwire.Code(p), nil
		case boxwire.Output, boxwire.Stderr:
			out := c.out
			if p[1] == boxwire.Stderr {
				out = c.err
			}
			if _, err = out.Write(p[2:]); err != nil {
				return 1, err
			}
		}
	}
}
func (c boxCLI) input(ctx context.Context, ws *websocket.Conn, interactive bool, detached chan struct{}) {
	buf := make([]byte, boxwire.Max)
	for ctx.Err() == nil {
		n, err := c.in.Read(buf)
		if n > 0 {
			if interactive && bytes.Contains(buf[:n], []byte{29}) {
				close(detached)
				_ = boxwire.Send(ctx, ws, boxwire.Frame(boxwire.Detach, nil))
				return
			}
			if boxwire.Send(ctx, ws, boxwire.Frame(boxwire.Input, buf[:n])) != nil {
				return
			}
		}
		if err != nil {
			_ = boxwire.Send(ctx, ws, boxwire.Frame(boxwire.EOF, nil))
			return
		}
	}
}
