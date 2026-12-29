package hostclient

import (
	"os"
	"strings"
)

// A bot's own turn never pushes to GitHub: a Factory Task does, with its checks and its place in the merge queue. Its
// agent's git is told to refuse such a push, in one sentence that says so. This is a reminder, not a wall: a remote with a
// push URL of its own, or a changed environment, gets by, and no credential is touched.
//
// git puts the sentence in place of the start of a GitHub URL that it is to push to, and fails on it as the name of a
// protocol, before it runs a hook or reaches the network. Nothing else reads it: clone, fetch, pull and other remotes work
// as ever. It goes in the one variable git itself uses for `git -c`, not GIT_CONFIG_KEY_<n>: an agent CLI that hides
// variables named like a key from its shell would leave a count without its keys, on which every git command fails.
const (
	gitParametersEnv = "GIT_CONFIG_PARAMETERS"
	pushRefusal      = "a bot turn never pushes to GitHub: use a Factory Task instead"
)

// githubPushURLs are the starts of the URLs that push to GitHub.
var githubPushURLs = []string{"https://github.com/", "http://github.com/", "https://www.github.com/", "https://git@" + "github.com/", "git@" + "github.com:", "github.com:",
	"ssh://git@" + "github.com/", "ssh://github.com/", "ssh://git@" + "ssh.github.com", "git://github.com/"}

// NoPushToGitHub is the refusal as git reads it from gitParametersEnv.
var NoPushToGitHub = func() string {
	var out []string
	for _, u := range githubPushURLs {
		out = append(out, "'url."+pushRefusal+"://.pushInsteadOf="+u+"'")
	}
	return strings.Join(out, " ")
}()

// AllowPush takes the refusal out of this process's environment, and so of all it starts: an intelligence command does its
// own work (landing a run, a checkout), also when a bot's turn runs it.
func AllowPush() {
	had := os.Getenv(gitParametersEnv)
	if !strings.Contains(had, NoPushToGitHub) {
		return
	}
	if left := strings.TrimSpace(strings.Replace(had, NoPushToGitHub, "", 1)); left != "" {
		_ = os.Setenv(gitParametersEnv, left)
	} else {
		_ = os.Unsetenv(gitParametersEnv)
	}
}
