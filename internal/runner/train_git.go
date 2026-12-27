package runner

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

var errTrainRead = errors.New("release evidence unavailable")

// Only a separately provisioned service can supply the two distinct
// identities and the isolation boundary. The normal runner has neither.
type GitHubTrain struct {
	Target                      TrainTarget
	Dir, ReadIdentity, Identity string
	Rules                       ReleaseRules
	Credentials                 TrainCredentials
	Isolation                   TrainIsolation

	testAPI, testGit, testCA string
	testRoots                *x509.CertPool
}

func (h GitHubTrain) local() TrainHost {
	return TrainHost{Dir: h.Dir, Remote: h.Target.Repo, Name: h.Target.Host, Rules: h.Rules}
}

func (h GitHubTrain) ready() bool {
	info, err := os.Lstat(h.Dir)
	return err == nil && info != nil && info.IsDir() && info.Mode().Perm()&0o077 == 0 && filepath.IsAbs(h.Dir) &&
		h.Target.Valid() && h.Credentials != nil && trainName.MatchString(h.ReadIdentity) &&
		trainName.MatchString(h.Identity) && h.ReadIdentity != h.Identity &&
		h.Target.Branch == h.Rules.Branch && h.Target.Lane == h.Rules.Lane &&
		slices.Contains(h.Rules.Hosts, h.Target.Host) && TrainDigest(h.Rules) == h.Target.PolicyDigest
}

func (h GitHubTrain) remote() string {
	if h.testGit != "" {
		return h.testGit
	}
	return "https://" + h.Target.Repo + ".git"
}

func trainCheckEnv() []string {
	return []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"}
}

type trainBuffer struct{ data bytes.Buffer }

func (b *trainBuffer) Write(p []byte) (int, error) {
	if len(p) > 1<<20-b.data.Len() {
		return 0, errTrainRead
	}
	return b.data.Write(p)
}

// Headers are scoped to one URL and one transport process. Never return
// stderr, an exec error, a response body, or the command's environment.
func (h GitHubTrain) transport(ctx context.Context, secret *TrainSecret, dir, hooks string, args ...string) (string, error) {
	if secret == nil || !time.Now().Before(secret.Expires) {
		return "", errTrainRead
	}
	if hooks == "" {
		hooks = "/dev/null"
	}
	env := append(trainCheckEnv(), "HOME="+h.Dir, "GIT_ALLOW_PROTOCOL=https", "GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_1=http."+h.remote()+".extraHeader", "GIT_CONFIG_VALUE_1=Connection: close",
		"GIT_CONFIG_KEY_0=http."+h.remote()+".extraHeader")
	auth := append([]byte("x-access-token:"), secret.Token...)
	env = append(env, "GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString(auth))
	clear(auth)
	defer clear(env)
	if h.testCA != "" {
		env = append(env, "GIT_SSL_CAINFO="+h.testCA)
	}
	// A reused connection can cause a transparent retry after a lost POST
	// response. Require a fresh transport for each request.
	opts := []string{"-c", "http.version=HTTP/1.1",
		"-c", "credential.helper=", "-c", "http.proxy=", "-c", "http.followRedirects=false",
		"-c", "core.hooksPath=" + hooks, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(opts, args...)...)
	var buf trainBuffer
	cmd.Dir, cmd.Env, cmd.Stdout = dir, env, &buf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil || ctx.Err() != nil || buf.data.Len() > 1<<20 {
		return "", errTrainRead
	}
	return buf.data.String(), nil
}

func (h GitHubTrain) read(ctx context.Context) (*TrainSecret, error) {
	if !h.ready() {
		return nil, errTrainRead
	}
	s, err := h.Credentials.Read(ctx, h.Target)
	if err != nil || !s.valid(h.Target, h.ReadIdentity, "read") {
		s.Close()
		return nil, errTrainRead
	}
	return s, nil
}

func (h GitHubTrain) Current(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	s, err := h.read(ctx)
	if err != nil {
		return "", err
	}
	defer s.Close()
	api := "https://api.github.com"
	if h.testAPI != "" {
		api = h.testAPI
	}
	name := strings.TrimPrefix(h.Target.Repo, "github.com/")
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: h.testRoots}}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, dst any) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/repos/"+name+path, nil)
		if err != nil || s == nil || !time.Now().Before(s.Expires) {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+string(s.Token))
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		return err == nil && resp.StatusCode == http.StatusOK && len(data) <= 1<<20 && json.Unmarshal(data, dst) == nil
	}
	var repo struct {
		ID      int64  `json:"id"`
		Name    string `json:"full_name"`
		Default string `json:"default_branch"`
	}
	var ref struct {
		Name      string
		Protected bool
		Commit    struct{ SHA string }
	}
	type flag struct{ Enabled *bool }
	var rules struct {
		Admins  flag            `json:"enforce_admins"`
		Force   flag            `json:"allow_force_pushes"`
		Delete  flag            `json:"allow_deletions"`
		Reviews json.RawMessage `json:"required_pull_request_reviews"`
		Bypass  json.RawMessage `json:"bypass_pull_request_allowances"`
		Lock    flag            `json:"lock_branch"`
		Forks   flag            `json:"allow_fork_syncing"`
	}
	branch := "/branches/" + h.Target.Branch
	if !get("", &repo) || repo.ID != h.Target.GitHubRepoID || !strings.EqualFold(repo.Name, name) || repo.Default != h.Target.Branch ||
		!get(branch, &ref) || ref.Name != h.Target.Branch || !ref.Protected || !shaRE.MatchString(ref.Commit.SHA) ||
		!get(branch+"/protection", &rules) || rules.Admins.Enabled == nil || !*rules.Admins.Enabled ||
		rules.Force.Enabled == nil || *rules.Force.Enabled || rules.Delete.Enabled == nil || *rules.Delete.Enabled ||
		rules.Lock.Enabled != nil && *rules.Lock.Enabled || rules.Forks.Enabled != nil && *rules.Forks.Enabled ||
		len(rules.Bypass) != 0 || len(rules.Reviews) != 0 && string(rules.Reviews) != "null" {
		return "", errTrainRead
	}
	dst := "refs/heads/" + h.Target.Branch
	out, err := h.transport(ctx, s, h.Dir, "", "ls-remote", "--symref", "--", h.remote(), "HEAD", dst)
	want := "ref: " + dst + "\tHEAD\n" + ref.Commit.SHA + "\tHEAD\n" + ref.Commit.SHA + "\t" + dst + "\n"
	if err != nil || out != want {
		return "", errTrainRead
	}
	return ref.Commit.SHA, nil
}

func (h GitHubTrain) fetch(ctx context.Context, repo, dst, expected string) error {
	s, err := h.read(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = h.transport(ctx, s, repo, "", "fetch", "--no-tags", "--no-recurse-submodules", "--", h.remote(), "refs/heads/"+h.Target.Branch+":"+dst)
	if err != nil {
		return err
	}
	env := h.local().env()
	tip, err := git(ctx, env, repo, "rev-parse", "--verify", dst+"^{commit}")
	if err != nil || tip != expected {
		return errTrainRead
	}
	shallow, err := git(ctx, env, repo, "rev-parse", "--is-shallow-repository")
	if err != nil || shallow != "false" {
		return errTrainRead
	}
	return nil
}

// historyFill bounds one fetch of the branch's history: a large repository's first takes minutes.
const historyFill = 10 * time.Minute

// history is the branch's tip now, and a host whose remote is this host's own copy of the branch's
// whole history, up to that tip. The copy stays, so only commits added since are fetched. A first copy
// can outlast the question that asked for it: it goes on, and answers the next one.
func (h GitHubTrain) history(ctx context.Context) (string, TrainHost, error) {
	local := h.local()
	tip, err := h.Current(ctx)
	if err != nil {
		return "", local, err
	}
	local.Remote = filepath.Join(h.Dir, "history.git")
	unlock, err := lockFile(ctx, filepath.Join(h.Dir, "history.lock"))
	if err != nil {
		return "", local, errTrainRead
	}
	filled := make(chan error, 1)
	go func() {
		defer unlock()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), historyFill)
		defer cancel()
		filled <- h.fillHistory(ctx, local.Remote, tip)
	}()
	select {
	case err = <-filled:
	case <-ctx.Done():
		err = errTrainRead
	}
	return tip, local, err
}

// fillHistory brings the copy in dir up to tip. Only the holder of its lock calls it. The fetch never
// forces, so a branch that was rewound is refused, not followed.
func (h GitHubTrain) fillHistory(ctx context.Context, dir, tip string) error {
	env, ref := h.local().env(), "refs/remotes/origin/"+h.Target.Branch
	held := func() string {
		if bare, err := git(ctx, env, dir, "rev-parse", "--is-bare-repository"); err != nil || bare != "true" {
			return ""
		}
		at, err := git(ctx, env, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		if err != nil {
			return ""
		}
		return at
	}
	if held() == tip {
		return nil
	}
	// What a fetch that was killed left behind: no other fetch goes on while the lock is held.
	for _, name := range []string{ref + ".lock", "packed-refs.lock", "objects/pack/tmp_*"} {
		left, _ := filepath.Glob(filepath.Join(dir, name))
		for _, path := range left {
			_ = os.Remove(path)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errTrainRead
	}
	if _, err := git(ctx, env, dir, "init", "-q", "--bare"); err != nil {
		_ = os.RemoveAll(dir)
		return errTrainRead
	}
	if err := h.fetch(ctx, dir, ref, tip); err != nil {
		if ctx.Err() == nil && held() == "" {
			_ = os.RemoveAll(dir) // damaged, or never complete: the next question starts over
		}
		return errTrainRead
	}
	return nil
}

func (h GitHubTrain) ExcludesPush(ctx context.Context, base, candidate string) (string, bool, error) {
	tip, local, err := h.history(ctx)
	if err != nil || !local.ExcludesPush(ctx, base, candidate, tip) {
		return "", false, errTrainRead
	}
	return tip, true, nil
}

// ContainsPush is the branch's tip now, with nil when candidate is in its history.
func (h GitHubTrain) ContainsPush(ctx context.Context, candidate string) (string, error) {
	tip, local, err := h.history(ctx)
	if err != nil {
		return "", err
	}
	return tip, local.ContainsPush(ctx, candidate, tip)
}
