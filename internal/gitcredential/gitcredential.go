// Package gitcredential is `intelligence git-credential` (V2): git's credential helper inside a
// run's container. For https://github.com/<owner>/<repo> it asks the container's agent socket for
// a read token; the host agent adds the run credential and its own identity, and the secret
// broker mints a repository-scoped installation token (contents:read, metadata:read) if the
// repository is the run's own or granted to it. A token is cached in a private directory until
// ten minutes before it expires. A write token never comes here: pushes go through the gateway's
// /git/ route.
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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Route is the agent socket's route for a read token: POST {"host", "path"} →
// {"repo", "token", "expires_at"}, or an error JSON ({"error"} or {"message"}).
const Route = "/v2/git-credential"

// CacheEnv overrides where tokens are cached (default $XDG_RUNTIME_DIR/intelligence-git-credential,
// else $HOME/.cache/intelligence/git-credential).
const CacheEnv = "INTELLIGENCE_GIT_CREDENTIAL_CACHE"

// refreshBefore: a cached token with less than this left is not used.
const refreshBefore = 10 * time.Minute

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
	if op == "store" {
		return 0 // the token is cached as it is fetched; git's copy is not kept
	}
	fail := func(msg string) int {
		_, _ = fmt.Fprintln(stderr, "intelligence git-credential: "+msg)
		_, _ = fmt.Fprintln(stdout, "quit=1") // stop git here, instead of prompting for a password
		return 1
	}
	path := strings.Trim(in["path"], "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" || strings.Count(path, "/") != 1 {
		if op == "erase" {
			return 0
		}
		return fail("git did not say which repository on github.com: set git config credential.https://github.com.useHttpPath true")
	}
	repo := "github.com/" + strings.ToLower(path)
	dir := cacheDir(getenv)
	if op == "erase" {
		if dir != "" {
			_ = os.Remove(cacheFile(dir, repo))
		}
		return 0
	}
	if dir != "" {
		if t, ok := readCache(dir, repo, now()); ok {
			writeAnswer(stdout, t)
			return 0
		}
	}
	t, err := ask(ctx, getenv, path)
	if err != nil {
		return fail(err.Error())
	}
	if dir != "" {
		writeCache(dir, repo, t)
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

// cacheDir is the token cache, if it is a directory only this user can read and write ("" if
// none can be had).
func cacheDir(getenv func(string) string) string {
	dir := strings.TrimSpace(getenv(CacheEnv))
	switch {
	case dir != "":
	case getenv("XDG_RUNTIME_DIR") != "":
		dir = filepath.Join(getenv("XDG_RUNTIME_DIR"), "intelligence-git-credential")
	case getenv("HOME") != "":
		dir = filepath.Join(getenv("HOME"), ".cache", "intelligence", "git-credential")
	default:
		return ""
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return ""
	}
	return dir
}

// cacheFile is a repository's cache file, named by a hash so a listing does not show which
// repositories the run reached.
func cacheFile(dir, repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func readCache(dir, repo string, now time.Time) (token, bool) {
	b, err := os.ReadFile(cacheFile(dir, repo))
	if err != nil {
		return token{}, false
	}
	var t token
	if json.Unmarshal(b, &t) != nil || t.Token == "" || strings.ContainsAny(t.Token, "\r\n\x00") || t.ExpiresAt.Sub(now) <= refreshBefore {
		return token{}, false
	}
	return t, true
}

func writeCache(dir, repo string, t token) {
	b, err := json.Marshal(t)
	if err != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Rename(f.Name(), cacheFile(dir, repo)) != nil {
		_ = os.Remove(f.Name())
	}
}
