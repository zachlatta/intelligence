package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var errTrainRead = errors.New("release evidence unavailable")

// Only a separately provisioned service can supply the identity that pushes
// and the isolation boundary. The normal runner has neither. Reading the
// repository takes no identity.
type GitHubTrain struct {
	Target        TrainTarget
	Dir, Identity string
	Rules         ReleaseRules
	Credentials   TrainCredentials
	Isolation     TrainIsolation
	// Before asks the server right before each check of a triage. An error starts none, and without it
	// no triage runs.
	Before func(context.Context) error

	testGit, testCA string
}

func (h GitHubTrain) local() TrainHost {
	return TrainHost{Dir: h.Dir, Remote: h.Target.Repo, Name: h.Target.Host, Rules: h.Rules}
}

// bound says whether h has its own folder, and the policy and branch of its target. That is enough to
// read the repository. The target, which the server and the host each pin, names the host.
func (h GitHubTrain) bound() bool {
	info, err := os.Lstat(h.Dir)
	return err == nil && info != nil && info.IsDir() && info.Mode().Perm()&0o077 == 0 && filepath.IsAbs(h.Dir) &&
		h.Target.Valid() && h.Target.Branch == h.Rules.Branch && h.Target.Lane == h.Rules.Lane &&
		TrainDigest(h.Rules) == h.Target.PolicyDigest
}

// ready says whether h is bound and can also push.
func (h GitHubTrain) ready() bool {
	return h.bound() && h.Credentials != nil && trainName.MatchString(h.Identity)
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
// With no secret the request has no login, and git has nowhere to find one:
// its home is new and empty (no .netrc), and what a repository's own
// configuration says of headers, helpers and cookies is put aside.
// With no dir, git runs in that home, outside any repository.
func (h GitHubTrain) transport(ctx context.Context, secret *TrainSecret, dir, hooks string, args ...string) (string, error) {
	if secret != nil && !time.Now().Before(secret.Expires) {
		return "", errTrainRead
	}
	if hooks == "" {
		hooks = "/dev/null"
	}
	home, err := os.MkdirTemp(h.Dir, "incoming-") // Clean removes one that a killed process left
	if err != nil {
		return "", errTrainRead
	}
	defer func() { _ = os.RemoveAll(home) }()
	if dir == "" {
		dir = home
	}
	// An empty header ends the list that a repository's configuration began.
	headers := []string{"", "Connection: close"}
	if secret != nil {
		auth := append([]byte("x-access-token:"), secret.Token...)
		headers = append(headers, "Authorization: Basic "+base64.StdEncoding.EncodeToString(auth))
		clear(auth)
	}
	// The ceiling stops git from using h.Dir, or a folder above it, as the repository.
	env := append(trainCheckEnv(), "HOME="+home, "GIT_CEILING_DIRECTORIES="+h.Dir, "GIT_ALLOW_PROTOCOL=https",
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(headers)))
	for i, header := range headers {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=http.%s.extraHeader", i, h.remote()), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, header))
	}
	defer func() { clear(headers); clear(env) }()
	if h.testCA != "" {
		env = append(env, "GIT_SSL_CAINFO="+h.testCA)
	}
	// A reused connection can cause a transparent retry after a lost POST
	// response. Require a fresh transport for each request.
	opts := []string{"-c", "http.version=HTTP/1.1",
		"-c", "credential.helper=", "-c", "core.askPass=", "-c", "http.cookieFile=", "-c", "http.proxy=", "-c", "http.followRedirects=false",
		"-c", "core.hooksPath=" + hooks, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(opts, args...)...)
	var buf trainBuffer
	cmd.Dir, cmd.Env, cmd.Stdout = dir, env, &buf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil || ctx.Err() != nil || buf.data.Len() > 1<<20 {
		return "", errTrainRead
	}
	return buf.data.String(), nil
}

// read runs one git command that reads the repository, with no login at all. The repository is public:
// one that asks for a login is refused, never logged in to.
func (h GitHubTrain) read(ctx context.Context, dir string, args ...string) (string, error) {
	if !h.bound() {
		return "", errTrainRead
	}
	return h.transport(ctx, nil, dir, "", args...)
}

// Current is the branch's commit now, when it is the repository's default branch. It does not read the
// branch's rules: the server asks the secret broker for those (workflow, releaseBranch).
func (h GitHubTrain) Current(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dst := "refs/heads/" + h.Target.Branch
	out, err := h.read(ctx, "", "ls-remote", "--symref", "--", h.remote(), "HEAD", dst)
	if err != nil {
		return "", err
	}
	head := "ref: " + dst + "\tHEAD\n"
	tip, _, _ := strings.Cut(strings.TrimPrefix(out, head), "\t")
	// Anything beside these three lines, such as another ref with the same end to its name, is refused, and
	// so is the name of no commit, all zeros.
	if len(tip) != 40 || !shaRE.MatchString(tip) || strings.Trim(tip, "0") == "" || out != head+tip+"\tHEAD\n"+tip+"\t"+dst+"\n" {
		return "", errTrainRead
	}
	return tip, nil
}

func (h GitHubTrain) fetch(ctx context.Context, repo, dst, expected string) error {
	_, err := h.read(ctx, repo, "fetch", "--no-tags", "--no-recurse-submodules", "--", h.remote(), "refs/heads/"+h.Target.Branch+":"+dst)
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
