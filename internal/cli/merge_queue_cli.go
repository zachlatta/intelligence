package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Handing over a change is a process of its own, which nothing waits for: the ask was made and answered
// before it starts, and its own limits bound it.
const (
	handOverCommand = "hand-over"
	handOverTries   = 3
	handOverLimit   = 40 * time.Second // each try
	handOverPause   = 5 * time.Second  // before the second try, and twice that before the third
)

// startHandOver starts handing over c in a session of its own, with none of this process's files: a
// shell that reads this one's output to its end does not wait for it either. It does not say how it went.
func startHandOver(exe string, getenv func(string) string, run string, c workflow.SignoffChange) error {
	cmd := exec.Command(exe, "workflow", handOverCommand, run, c.Base, c.Head) //nolint:gosec,noctx // this program; it outlives the caller
	cmd.Dir, cmd.Env = getenv("PWD"), os.Environ()
	for _, k := range []string{"HOST_SERVER", "HOST_KEY_FILE", "HOST_NAME", "HOME", "PWD"} {
		if v := getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// handOverCLI is that process: `intelligence workflow hand-over <run> <base> <head>`, in the run's worktree.
func handOverCLI(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer, client *http.Client) int {
	if len(args) != 3 || !uuidRe.MatchString(args[0]) || !commitRe.MatchString(args[1]) || !commitRe.MatchString(args[2]) {
		fmt.Fprintln(stderr, "hand-over is started by ask, with a run and its change's base and head commits")
		return 2
	}
	if err := handOver(ctx, args[0], workflow.SignoffChange{Base: args[1], Head: args[2]}, runner.ChangeBundle, getenv, client); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// bundler reads a change's commits in a checkout: runner.ChangeBundle or runner.SignedBundle.
type bundler func(ctx context.Context, env []string, dir, base, head string, limit int64) ([]byte, error)

// handOver is handOverChange, tried again when another try may help.
func handOver(ctx context.Context, run string, c workflow.SignoffChange, read bundler, getenv func(string) string, client *http.Client) error {
	server, key, err := hostConfig(getenv)
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		err := handOverChange(ctx, server, key, run, getenv("PWD"), c, read, HostClient(getenv, client), client)
		var no handOverRefused
		if err == nil || try == handOverTries || errors.As(err, &no) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try) * handOverPause):
		}
	}
}

// handOverSigned uploads the commits that run signed, a, when the server has none it can use: the ask's upload
// did not come through, or its time is over. They are the signed ones, whatever the land made of the worktree.
// The land goes on without them, the ordinary way.
func handOverSigned(ctx context.Context, run string, a runner.LandApproval, getenv func(string) string, stderr io.Writer, client *http.Client) {
	var out, errb bytes.Buffer
	if SQLCLI(ctx, "sql", []string{"--json", `SELECT coalesce((SELECT head = '` + a.Sha + `' FROM repo_change_bundles WHERE run_id = '` + run + `'
		AND uploaded_at IS NOT NULL AND deleted_at IS NULL AND expires_at > now() + interval '1 day' ORDER BY created_at DESC LIMIT 1), false)`},
		getenv, strings.NewReader(""), &out, &errb, client) == 0 {
		var res sqlAnswer
		if json.Unmarshal(out.Bytes(), &res) == nil && len(res.Rows) == 1 && len(res.Rows[0]) == 1 && res.Rows[0][0] == true {
			return
		}
	}
	if err := handOver(ctx, run, workflow.SignoffChange{Base: a.Base, Head: a.Sha}, runner.SignedBundle, getenv, client); err != nil {
		fmt.Fprintf(stderr, "The signed commits could not be uploaded for the merge queue: %v\n", err)
	}
}

// handOverRefused is an answer that another try does not change.
type handOverRefused struct{ status string }

func (r handOverRefused) Error() string { return "the server answered " + r.status }

// handOverChange uploads the commits of c, the change in dir that run asked a sign-off for, for the
// merge queue. It does nothing in a repository whose queue file does not turn the queue on.
func handOverChange(ctx context.Context, server, key, run, dir string, c workflow.SignoffChange, read bundler, api, store *http.Client) error {
	ctx, cancel := context.WithTimeout(ctx, handOverLimit)
	defer cancel()
	top := gitTop(ctx, dir)
	if top == "" || c.Head == "" || c.Base == "" || c.Head == c.Base || runner.WorktreeQueueMode(ctx, os.Environ(), top) == runner.QueueOff {
		return nil
	}
	b, err := read(ctx, os.Environ(), top, c.Base, c.Head, runner.MaxChangeBundle)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	base := strings.TrimRight(server, "/") + "/api/workflow-runs/" + run + "/change-bundle"
	post := func(url string, in, out any) error {
		body, err := json.Marshal(in)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		setHostKey(req, key)
		res, err := api.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		said, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if res.StatusCode/100 == 4 {
			return handOverRefused{res.Status}
		}
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("the server answered %s", res.Status)
		}
		return json.Unmarshal(said, out)
	}
	var up workflow.ChangeBundleUpload
	if err := post(base, workflow.ChangeBundleRequest{Head: c.Head, Base: c.Base, Bytes: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}, &up); err != nil {
		return err
	}
	if up.URL == "" {
		return nil // it has it
	}
	// The reader's length is the Content-Length, which the URL is signed for.
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, up.URL, bytes.NewReader(b))
	if err != nil {
		return errors.New("the upload URL is not usable")
	}
	if store == nil {
		store = &http.Client{}
	}
	res, err := store.Do(req)
	if err != nil {
		return errors.New("object storage did not take it") // the error names the URL
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("object storage answered %s", res.Status)
	}
	return post(base+"/"+up.ID+"/complete", struct{}{}, &struct{}{})
}

// botQueueRequest is the turn's route and body of `intelligence bot queue <sub>`.
func botQueueRequest(sub, repo, runRef, why string) (string, any, error) {
	switch sub {
	case "stop", "start":
		if repo == "" {
			return "", nil, fmt.Errorf("queue %s needs --repo <host/owner/name>", sub)
		}
		return "/queue/" + sub, map[string]any{"repo": strings.ToLower(repo), "why": why}, nil
	case "remove", "undo", "first":
		ref := strings.ToLower(strings.TrimSpace(runRef))
		if !botRunRefRe.MatchString(ref) {
			return "", nil, errors.New("--run is the run's id or a prefix of it")
		}
		if sub == "first" {
			return "/queue/items/" + ref + "/prioritize", struct{}{}, nil
		}
		return "/queue/items/" + ref + "/remove", map[string]any{"undo": sub == "undo", "why": why}, nil
	}
	return "", nil, fmt.Errorf("queue %q: want stop, start, remove, undo or first", sub)
}
