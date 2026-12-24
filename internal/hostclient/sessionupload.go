package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// uploaderUnit is the devbox image's user unit (deploy/devbox) that uploads agent sessions to PDW
// as they are written. Its .path unit starts it when the env file with the upload key appears.
const uploaderUnit = "personal-data-warehouse-agent-sessions-upload"

const (
	// DefaultFinalUploadLimit bounds the whole of a box's last upload, stopping the unit included.
	DefaultFinalUploadLimit = 90 * time.Second
	uploaderStopLimit       = 15 * time.Second
	uploaderStatusLimit     = 10 * time.Second
)

// How a box's last session upload ended (SessionUploadResult.Outcome).
const (
	SessionsSent     = "sent"
	SessionsFailed   = "failed"
	SessionsTimedOut = "timed out"
	SessionsSkipped  = "skipped"
)

// UploadSessionsArgs are devbox_upload_sessions's arguments: none. The key is in the box's RAM.
type UploadSessionsArgs struct{}

// SessionUploadResult is how a box's last session upload ended, in plain words: never pdw's own
// output, which can name files and signed URLs.
type SessionUploadResult struct {
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// SessionUploaderStatus is how the box's uploader is doing, sent with each lease sync.
type SessionUploaderStatus struct {
	Running    bool      `json:"running"`
	LastPassAt time.Time `json:"lastPassAt,omitzero"` // when it last finished a pass; zero: not yet
}

// SessionUploader is a burst devbox's PDW agent-sessions uploader. Nil on any other host.
type SessionUploader struct {
	Home    string
	EnvFile string        // devboxsecrets.PDWIngestFile, in RAM
	Limit   time.Duration // default DefaultFinalUploadLimit
	// Run runs a command and returns its output; nil env: the host client's own. Tests replace it.
	Run func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
}

func (u *SessionUploader) run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	if u.Run != nil {
		return u.Run(ctx, env, name, args...)
	}
	return runSessionTool(ctx, env, name, args...)
}

func runSessionTool(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second // a child that keeps the output open does not hold the wipe
	return cmd.CombinedOutput()
}

var (
	uploadDoneRe = regexp.MustCompile(`(?m)^Agent sessions upload complete:.* lines=(\d+)`)
	uploadHTTPRe = regexp.MustCompile(`HTTP ([1-5]\d\d)\b`)
)

// Final stops the uploader and runs one incremental pass, so the last lines the box's agents wrote
// reach PDW before its disk is wiped. It ends within Limit whatever happens.
func (u *SessionUploader) Final(ctx context.Context) SessionUploadResult {
	limit := u.Limit
	if limit <= 0 {
		limit = DefaultFinalUploadLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// read before anything else: the lease sync removes it once the server stops sending the key
	key, err := os.ReadFile(u.EnvFile)
	if errors.Is(err, os.ErrNotExist) {
		return SessionUploadResult{Outcome: SessionsSkipped, Detail: "the box had no upload key"}
	}
	if err != nil {
		return SessionUploadResult{Outcome: SessionsFailed, Detail: "the upload key could not be read"}
	}
	u.stop(ctx)
	env := []string{"HOME=" + u.Home, "PATH=" + os.Getenv("PATH"), "PDW_NO_AUTO_UPDATE=1"}
	env = append(env, strings.Split(strings.TrimSpace(string(key)), "\n")...)
	out, err := u.run(ctx, env, filepath.Join(u.Home, ".local", "bin", "pdw"), "ingest", "agent-sessions", "--mode", "incremental")
	failed := func(why string) SessionUploadResult { return SessionUploadResult{Outcome: SessionsFailed, Detail: why} }
	// pdw also exits 0 when it skipped the upload, so only its last line says that it finished
	done := uploadDoneRe.FindSubmatch(out)
	switch {
	case err == nil && done != nil:
		n := string(done[1])
		if n == "1" {
			return SessionUploadResult{Outcome: SessionsSent, Detail: "1 new line"}
		}
		return SessionUploadResult{Outcome: SessionsSent, Detail: n + " new lines"}
	case ctx.Err() != nil:
		return SessionUploadResult{Outcome: SessionsTimedOut}
	case errors.Is(err, os.ErrNotExist):
		return failed("pdw is not installed")
	case bytes.Contains(out, []byte("another uploader run is active")):
		return failed("another upload was still running")
	case bytes.Contains(out, []byte("ingest preflight failed")):
		return failed("PDW could not be reached")
	}
	if m := uploadHTTPRe.FindSubmatch(out); m != nil {
		return failed("PDW answered HTTP " + string(m[1]))
	}
	return failed("pdw ended without finishing")
}

// stop ends the uploader, whose lock would make the last pass skip. The .path unit goes with it:
// systemd starts a path unit's service again as soon as it stops while the path still exists.
func (u *SessionUploader) stop(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, uploaderStopLimit)
	defer cancel()
	if _, err := u.run(sctx, nil, "systemctl", "--user", "stop", uploaderUnit+".path", uploaderUnit+".service"); err != nil {
		_, _ = u.run(ctx, nil, "systemctl", "--user", "kill", "--signal=SIGKILL", uploaderUnit+".service")
	}
}

// Status is how the uploader is doing, or nil where there is none: not a devbox, no key yet, or
// systemd did not answer. pdw logs a "complete" line only for a pass, or a five-minute window of
// them, that failed at nothing.
func (u *SessionUploader) Status(ctx context.Context) *SessionUploaderStatus {
	if u == nil {
		return nil
	}
	if _, err := os.Stat(u.EnvFile); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, uploaderStatusLimit)
	defer cancel()
	out, err := u.run(ctx, nil, "systemctl", "--user", "show", "--property=ActiveState", "--value", uploaderUnit+".service")
	if err != nil {
		return nil
	}
	state := strings.TrimSpace(string(out))
	// "activating" is the few seconds between two windows (Restart=always)
	st := &SessionUploaderStatus{Running: state == "active" || state == "activating"}
	out, err = u.run(ctx, nil, "journalctl", "--user", "--unit="+uploaderUnit+".service", "--lines=1", "--output=json",
		"--output-fields=MESSAGE", "--grep=^Agent sessions (watch|upload) complete:")
	var last struct {
		At string `json:"__REALTIME_TIMESTAMP"`
	}
	if err == nil && json.Unmarshal(bytes.TrimSpace(out), &last) == nil {
		if us, err := strconv.ParseInt(last.At, 10, 64); err == nil {
			st.LastPassAt = time.UnixMicro(us).UTC()
		}
	}
	return st
}
