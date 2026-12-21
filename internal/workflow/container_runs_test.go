package workflow

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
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
