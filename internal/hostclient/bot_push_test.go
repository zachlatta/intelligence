package hostclient

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// pushGit runs git in dir with env beside a clean one, never reaching the network, and returns all it printed.
func pushGit(t *testing.T, dir string, env map[string]string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=false", "GIT_PROXY_COMMAND=false",
		"https_proxy=http://127.0.0.1:1", "http_proxy=http://127.0.0.1:1", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustGit(t *testing.T, dir string, env map[string]string, args ...string) string {
	t.Helper()
	out, err := pushGit(t, dir, env, args...)
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return out
}

func botTurnEnvFor(t *testing.T, provider string) map[string]string {
	t.Helper()
	w := &Watcher{AgentEnv: map[string]string{"EXAMPLE": "1"}}
	a := BotTurnStartArgs{BotID: "0a1b2c3d-0000-4000-8000-000000000001", TurnID: "0a1b2c3d-0000-4000-8000-000000000002", Provider: provider}
	return w.botTurnEnv(a, botLane{a.BotID, ""}, "/srv/bot")
}

// A push to GitHub from a bot's own turn is refused before it reaches the network, in one plain sentence, whatever form its URL has.
func TestABotsTurnCannotPushToGitHub(t *testing.T) {
	for _, provider := range []string{"claude", "codex", "antigravity"} {
		env := botTurnEnvFor(t, provider)
		dir := t.TempDir()
		mustGit(t, dir, env, "init", "-q", "-b", "main")
		mustGit(t, dir, env, "commit", "-q", "--allow-empty", "-m", "one")
		mustGit(t, dir, env, "remote", "add", "origin", "https://github.com/example/shed.git")
		for _, to := range []string{"origin", "https://github.com/example/shed.git", "http://github.com/example/shed", "https://www.github.com/example/shed", "https://git@" + "github.com/example/shed",
			"git@" + "github.com:example/shed.git", "github.com:example/shed.git", "ssh://git@" + "github.com/example/shed.git", "ssh://git@" + "ssh.github.com:443/example/shed.git", "git://github.com/example/shed.git"} {
			out, err := pushGit(t, dir, env, "push", to, "HEAD:refs/heads/main")
			if err == nil || !strings.Contains(out, "a bot turn never pushes to GitHub: use a Factory Task") || strings.Contains(out, "\n") {
				t.Errorf("%s: git push %s = %v, %q, want one sentence that names a Factory Task", provider, to, err, out)
			}
		}
	}
}

// Only that push: other remotes take one, and clone, fetch, pull and git's own -c work, as does a read of GitHub.
func TestABotsTurnMayUseGitOtherwise(t *testing.T) {
	env := botTurnEnvFor(t, "claude")
	top := t.TempDir()
	bare, a, b := filepath.Join(top, "remote.git"), filepath.Join(top, "a"), filepath.Join(top, "b")
	mustGit(t, top, env, "init", "-q", "--bare", "-b", "main", bare)
	mustGit(t, top, env, "clone", "-q", bare, a)
	mustGit(t, a, env, "commit", "-q", "--allow-empty", "-m", "one")
	mustGit(t, a, env, "push", "-q", "origin", "HEAD:refs/heads/main")
	mustGit(t, top, env, "clone", "-q", bare, b)
	mustGit(t, a, env, "commit", "-q", "--allow-empty", "-m", "two")
	mustGit(t, a, env, "push", "-q", "origin", "HEAD:refs/heads/main")
	mustGit(t, b, env, "fetch", "-q")
	mustGit(t, b, env, "pull", "-q", "--ff-only", "origin", "main")
	if got := mustGit(t, b, env, "-c", "user.name=x", "log", "-1", "--format=%s"); got != "two" {
		t.Errorf("pulled %q", got)
	}
	// Reads of a GitHub URL go where they did: here to the bare one, that the repository puts in its place.
	mustGit(t, b, env, "config", "url."+bare+".insteadOf", "https://github.com/example/shed.git")
	mustGit(t, b, env, "remote", "add", "hub", "https://github.com/example/shed.git")
	mustGit(t, b, env, "fetch", "-q", "hub")
	if got := mustGit(t, b, env, "config", "remote.hub.url"); got != "https://github.com/example/shed.git" {
		t.Errorf("the remote's URL reads %q", got)
	}
}

// The refusal is the bot's own turn's: no other agent the host starts gets it, a run that a bot started included, nor a bot's
// container; and an intelligence command that the bot runs drops it before it does anything.
func TestThePushRefusalStaysInTheBotsTurn(t *testing.T) {
	if env := botTurnEnvFor(t, "claude"); env[gitParametersEnv] == "" {
		t.Fatal("a bot's turn has no refusal")
	}
	w := &Watcher{AgentEnv: map[string]string{"EXAMPLE": "1"}}
	_ = w.botTurnEnv(BotTurnStartArgs{Provider: "claude"}, botLane{"b", ""}, "/srv/bot")
	if w.AgentEnv[gitParametersEnv] != "" {
		t.Error("the env of every agent got it")
	}
	if env := botAgentEnv(BotTurnStartArgs{Provider: "claude"}, "/work/bot"); env[gitParametersEnv] != "" {
		t.Error("a container's agent got it")
	}
	for name, c := range map[string]struct{ had, want string }{
		"only it":        {NoPushToGitHub, ""},
		"after another":  {"'user.name=a' " + NoPushToGitHub, "'user.name=a'"},
		"before another": {NoPushToGitHub + " 'user.name'='a'", "'user.name'='a'"},
		"without it":     {"'user.name=a'", "'user.name=a'"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(gitParametersEnv, c.had)
			AllowPush()
			if got, set := os.LookupEnv(gitParametersEnv); got != c.want || set != (c.want != "") {
				t.Errorf("then %q (set %v), want %q", got, set, c.want)
			}
		})
	}
}

// A warm session from before the refusal does not go on without it.
func TestThePushRefusalCountsInTheEnvFingerprint(t *testing.T) {
	env := botTurnEnvFor(t, "claude")
	with := botEnvFingerprint(env)
	delete(env, gitParametersEnv)
	if botEnvFingerprint(env) == with {
		t.Error("the fingerprint is the same without it")
	}
}

// Through the daemon: the same host gives the refusal to the agent of a bot's turn, and not to one that a run launches.
func TestOnlyTheAgentOfABotsTurnIsLaunchedWithThePushRefusal(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond,
		BotsDir: filepath.Join(t.TempDir(), "bots"), AgentEnv: map[string]string{"EXAMPLE": "1"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	if _, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "# Memory\n"}, nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, w, CreateAgentKind, `{"workspaceId":"w1","provider":"claude","prompt":"Tidy the shed."}`); err != nil {
		t.Fatal(err)
	}
	made := d.Requests("agent.create.request")
	if len(made) != 2 {
		t.Fatalf("agent creates = %d, want 2", len(made))
	}
	for i, want := range []any{NoPushToGitHub, nil} {
		env, _ := made[i]["env"].(map[string]any)
		if env["EXAMPLE"] != "1" || env[gitParametersEnv] != want {
			t.Errorf("agent %d: %s = %v, want %v (env %v)", i, gitParametersEnv, env[gitParametersEnv], want, env)
		}
	}
}
