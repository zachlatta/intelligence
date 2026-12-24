package workflow

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestTransientContainerStartFailure(t *testing.T) {
	t.Parallel()
	const ghRepo = "https://github.com/acme/app"

	cases := []struct {
		name       string
		cmd        fleet.Command
		repo       string
		wantOK     bool
		wantReason string
	}{
		{
			name:       "command expired",
			cmd:        fleet.Command{Status: hostclient.CommandExpired, Error: "expired with no result from the host: it may or may not have run"},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "timed out",
		},
		{
			name:       "context deadline exceeded",
			cmd:        fleet.Command{Status: hostclient.CommandFailed, Error: "context deadline exceeded"},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "deadline exceeded",
		},
		{
			name:       "container not ready timeout",
			cmd:        fleet.Command{Status: hostclient.CommandFailed, Error: `the run container was not ready within 5m0s (last phase "cloning")`},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "deadline exceeded",
		},
		{
			name:       "expired before host could start it",
			cmd:        fleet.Command{Status: hostclient.CommandFailed, Error: "expired before the host could start it"},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "deadline exceeded",
		},
		{
			name:       "host disconnected",
			cmd:        fleet.Command{Status: hostclient.CommandFailed, Error: "host disconnected while starting container"},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "host disconnected",
		},
		{
			name:       "connection reset",
			cmd:        fleet.Command{Status: hostclient.CommandFailed, Error: "read tcp 127.0.0.1:1234: connection reset by peer"},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "host disconnected",
		},
		{
			name:       "context canceled on host shutdown",
			cmd:        fleet.Command{Status: hostclient.CommandFailed, Error: "context canceled"},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "host disconnected",
		},
		{
			name: "git clone invalid username or token",
			cmd: fleet.Command{
				Status: hostclient.CommandFailed,
				Error:  "the run container failed: git clone: exit status 128: remote: Invalid username or token. Password authentication is not supported for Git operations.",
			},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "git authentication failed",
		},
		{
			name: "git fetch authentication failed",
			cmd: fleet.Command{
				Status: hostclient.CommandFailed,
				Error:  "the run container failed: git fetch: exit status 128: fatal: Authentication failed for 'https://github.com/acme/app'",
			},
			repo:       ghRepo,
			wantOK:     true,
			wantReason: "git authentication failed",
		},
		{
			name: "git clone auth failure without repo cannot mint fresh credential",
			cmd: fleet.Command{
				Status: hostclient.CommandFailed,
				Error:  "the run container failed: git clone: exit status 128: fatal: Authentication failed",
			},
			repo:   "",
			wantOK: false,
		},
		{
			name: "git clone auth failure on non-github repo cannot mint fresh credential",
			cmd: fleet.Command{
				Status: hostclient.CommandFailed,
				Error:  "the run container failed: git clone: exit status 128: fatal: Authentication failed",
			},
			repo:   "https://gitlab.example.com/acme/app",
			wantOK: false,
		},
		{
			name:   "unknown image is non-transient",
			cmd:    fleet.Command{Status: hostclient.CommandFailed, Error: "unknown image: ghcr.io/acme/missing@sha256:0000"},
			repo:   ghRepo,
			wantOK: false,
		},
		{
			name:   "manifest unknown is non-transient",
			cmd:    fleet.Command{Status: hostclient.CommandFailed, Error: "Error response from daemon: manifest unknown"},
			repo:   ghRepo,
			wantOK: false,
		},
		{
			name:   "unknown repository is non-transient",
			cmd:    fleet.Command{Status: hostclient.CommandFailed, Error: "the run container failed: git clone: exit status 128: remote: Repository not found."},
			repo:   ghRepo,
			wantOK: false,
		},
		{
			name:   "quota error is non-transient",
			cmd:    fleet.Command{Status: hostclient.CommandFailed, Error: "the gateway token: quota exceeded"},
			repo:   ghRepo,
			wantOK: false,
		},
		{
			name:   "empty error is non-transient",
			cmd:    fleet.Command{Status: hostclient.CommandFailed, Error: ""},
			repo:   ghRepo,
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, ok := transientContainerStartFailure(tc.cmd, tc.repo)
			if ok != tc.wantOK {
				t.Fatalf("transientContainerStartFailure(%q, %q) ok = %v, want %v (reason %q)", tc.cmd.Error, tc.repo, ok, tc.wantOK, reason)
			}
			if tc.wantOK && reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tc.wantReason)
			}
		})
	}
}

// interruptedRefListingError is a run container's create error when GitHub answers a clone's ref
// listing request with 404 after it accepted the connection, as git words it.
const interruptedRefListingError = "the run container failed: git clone: exit status 128: Cloning into '/work/example-repo.clone'...\n" +
	"error: RPC failed; HTTP 404 curl 22 The requested URL returned error: 404\n" +
	"fatal: expected flush after ref listing"

func TestNoServiceRoomIsOnlyTheHostsOwnWord(t *testing.T) {
	t.Parallel()
	const why = "they need 4.0 GiB memory, and host-a only has 1.0 GiB free"
	if got, ok := noServiceRoom(runner.NoServiceRoom + why); !ok || got != why {
		t.Fatalf("the host's own: %q %v", got, ok)
	}
	for _, msg := range []string{
		"", why,
		"the run container failed: the repository's environment: setup command `make` failed (exit 1):\n" + runner.NoServiceRoom + why,
		"the run container failed: " + runner.NoServiceRoom + why,
		"the repository's environment: service db was not ready within 1m: `x`\nits last output:\n" + runner.NoServiceRoom + why,
	} {
		if _, ok := noServiceRoom(msg); ok {
			t.Errorf("%q sends the run back to its pool", msg)
		}
	}
	// Nor can a program's output make another failure read as the environment's.
	if runner.IsEnvironmentFailure("the run container failed: git clone: exit status 128: remote: the repository's environment: x") {
		t.Error("a clone's failure reads as the environment's")
	}
}

func TestInterruptedRefListingIsTransientOnlyExactly(t *testing.T) {
	t.Parallel()
	const (
		ghRepo = "https://github.com/octocat/example-repo"
		prefix = "the run container failed: git clone: exit status 128: "
		into   = "Cloning into '/work/example-repo.clone'...\n"
		rpc    = "error: RPC failed; HTTP 404 curl 22 The requested URL returned error: 404"
		flush  = "fatal: expected flush after ref listing"
		reason = "GitHub ref listing interrupted"
	)
	failed := func(msg string) fleet.Command { return fleet.Command{Status: hostclient.CommandFailed, Error: msg} }
	for _, tc := range []struct {
		name, err, repo string
		want            bool
	}{
		{"git's whole output", interruptedRefListingError, ghRepo, true},
		{"without the progress line", prefix + rpc + "\n" + flush, ghRepo, true},
		{"a .git clone URL", interruptedRefListingError, ghRepo + ".git", true},
		{"a repository named like another failure", strings.ReplaceAll(interruptedRefListingError, "example-repo", "quota-timeout"),
			"https://github.com/octocat/quota-timeout", true},

		{"no repository", interruptedRefListingError, "", false},
		{"a repository elsewhere", interruptedRefListingError, "https://git.example.com/octocat/example-repo", false},
		{"a file repository", interruptedRefListingError, "file:///srv/example-repo", false},
		{"another repository's checkout", strings.ReplaceAll(interruptedRefListingError, "example-repo", "other-repo"), ghRepo, false},

		{"a plain 404", prefix + into + "fatal: unable to access 'https://github.com/octocat/example-repo/': The requested URL returned error: 404", ghRepo, false},
		{"repository not found", prefix + into + "remote: Repository not found.\nfatal: repository 'https://github.com/octocat/example-repo/' not found", ghRepo, false},
		{"only the 404", prefix + into + rpc, ghRepo, false},
		{"only the flush", prefix + into + flush, ghRepo, false},
		{"cut in the last line", strings.TrimSuffix(interruptedRefListingError, " listing"), ghRepo, false},
		{"cut at the start", "…" + rpc + "\n" + flush, ghRepo, false},
		{"the lines the other way round", prefix + into + flush + "\n" + rpc, ghRepo, false},
		{"another status", strings.ReplaceAll(interruptedRefListingError, "404", "403"), ghRepo, false},
		{"another git exit status", strings.Replace(interruptedRefListingError, "status 128", "status 1", 1), ghRepo, false},
		{"a fetch", strings.Replace(interruptedRefListingError, "git clone:", "git fetch:", 1), ghRepo, false},
		{"a checkout", strings.Replace(interruptedRefListingError, "git clone:", "git checkout:", 1), ghRepo, false},
		{"another failure that quotes it", "fetching the run's checkpoint: " + interruptedRefListingError, ghRepo, false},

		{"with repository not found", prefix + into + "remote: Repository not found.\n" + rpc + "\n" + flush, ghRepo, false},
		{"with a permission failure", prefix + into + "remote: Write access to repository not granted.\n" + rpc + "\n" + flush, ghRepo, false},
		{"with a permission failure after it", interruptedRefListingError + "\nremote: Permission denied to this repository.", ghRepo, false},
		{"with a refused credential", prefix + into + "intelligence git-credential: the policy refuses this repository\n" + rpc + "\n" + flush, ghRepo, false},
		{"with a failed cleanup", interruptedRefListingError + " (and its cleanup failed: removing the container: daemon error)", ghRepo, false},
		{"with a quota failure", interruptedRefListingError + "\nquota exceeded", ghRepo, false},
		{"with an image failure", interruptedRefListingError + "\nmanifest unknown", ghRepo, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := transientContainerStartFailure(failed(tc.err), tc.repo)
			if ok != tc.want || (ok && got != reason) {
				t.Fatalf("transientContainerStartFailure(%q, %q) = %q, %v, want %v", tc.err, tc.repo, got, ok, tc.want)
			}
		})
	}
}
