// Package gitcredential is `intelligence git-credential` (V2): git's credential helper inside a
// run's container. For https://github.com/<owner>/<repo> it asks the container's agent socket for
// a read token on every request; the host agent adds the run credential and its own identity, and
// the secret broker rechecks the current root and repository before reusing a valid scoped
// installation token (contents:read, metadata:read) or minting a fresh one. No token is cached on
// disk, so every Git read uses current run authorization even when the container's home or cache
// directory survives a host restart. A write token never comes here: pushes go through the
// gateway's /git/ route.
//
// The container's git config names it:
//
//	[credential "https://github.com"]
//		helper = !intelligence git-credential
//		useHttpPath = true
package gitcredential

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Route is the agent socket's route for a read token: POST {"host", "path"} →
// {"repo", "token", "expires_at"}, or an error JSON ({"error"} or {"message"}).
const Route = "/v2/git-credential"

// CacheEnv is retained for compatibility; git-credential never reads or writes a local token
// cache so every Git read checks current run authorization through the agent socket.
const CacheEnv = "INTELLIGENCE_GIT_CREDENTIAL_CACHE"

// Run is `intelligence git-credential get|store|erase`, with git's request on stdin. It returns
// the exit code.
func Run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, now func() time.Time) int {
	if now == nil {
		now = time.Now
	}
	if len(args) != 1 || (args[0] != "get" && args[0] != "store" && args[0] != "erase") {
		_, _ = fmt.Fprintln(stderr, "usage: intelligence git-credential get|store|erase (git's credential helper; see git help credentials)")
		return 2
	}
	in, err := readRequest(stdin)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "intelligence git-credential: "+err.Error())
		return 1
	}
	if in["host"] != "github.com" || (in["protocol"] != "" && in["protocol"] != "https") {
		return 0 // not ours: git tries its other helpers
	}
	op := args[0]
	if op == "store" || op == "erase" {
		return 0 // no local token cache is kept
	}
	fail := func(msg string) int {
		_, _ = fmt.Fprintln(stderr, "intelligence git-credential: "+msg)
		_, _ = fmt.Fprintln(stdout, "quit=1") // stop git here, instead of prompting for a password
		return 1
	}
	path := strings.Trim(in["path"], "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" || strings.Count(path, "/") != 1 {
		return fail("git did not say which repository on github.com: set git config credential.https://github.com.useHttpPath true")
	}
	t, err := ask(ctx, getenv, path)
	if err != nil {
		return fail(err.Error())
	}
	if !t.ExpiresAt.After(now()) {
		return fail("the agent socket returned an expired token for github.com/" + path)
	}
	writeAnswer(stdout, t)
	return 0
}

// readRequest reads git's key=value lines up to a blank line or the end.
func readRequest(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(r, 64<<10))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, errors.New("git sent a line that is not key=value")
		}
		out[k] = v
	}
	return out, sc.Err()
}

// token is a read token and when it expires.
type token struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func writeAnswer(w io.Writer, t token) {
	_, _ = fmt.Fprintf(w, "username=x-access-token\npassword=%s\npassword_expiry_utc=%d\n", t.Token, t.ExpiresAt.Unix())
}

// ask asks the agent socket for a read token to github.com/<path>.
func ask(ctx context.Context, getenv func(string) string, path string) (token, error) {
	sock := strings.TrimSpace(getenv(runner.EnvAgentSock))
	if sock == "" {
		sock = runner.IODir + "/" + runner.AgentSockName
	}
	c := &http.Client{Timeout: 2 * time.Minute, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}}
	defer c.CloseIdleConnections()
	body, err := json.Marshal(map[string]string{"host": "github.com", "path": path})
	if err != nil {
		return token{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://intelligence-agent-sock"+Route, strings.NewReader(string(body)))
	if err != nil {
		return token{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return token{}, fmt.Errorf("cannot reach the agent socket %s (is this a V2 run's container?): %v", sock, errors.Unwrap(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error, Message string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		msg := strings.TrimPrefix(e.Error, "secret refused: ")
		if msg == "" {
			msg = e.Message
		}
		if msg == "" {
			msg = "the agent socket answered " + strconv.Itoa(resp.StatusCode)
		}
		return token{}, errors.New("no token for github.com/" + path + ": " + msg)
	}
	var t token
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&t); err != nil || t.Token == "" || t.ExpiresAt.IsZero() ||
		strings.ContainsAny(t.Token, "\r\n\x00") {
		return token{}, errors.New("the agent socket's answer has no token")
	}
	return t, nil
}
