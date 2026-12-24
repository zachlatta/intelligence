package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

const testIngestKey = "test-ingest-key-aaaaaaaaaaaaaaaaaaaaa"

type ran struct {
	line string
	env  []string
}

// uploader is a SessionUploader whose key has arrived in a RAM directory, and whose commands answer
// answers by the program's name.
func uploader(t *testing.T, calls *[]ran, answers map[string]func(context.Context) ([]byte, error)) *SessionUploader {
	t.Helper()
	d := devboxsecrets.Dir{Path: t.TempDir()}
	if _, err := d.ApplyBundle(nil, nil, nil, &devboxsecrets.PDWIngest{BaseURL: "https://pdw.example.com", Secret: testIngestKey, Account: "person@example.com"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return &SessionUploader{Home: "/home/someone", EnvFile: d.PDWIngestPath(),
		Run: func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
			*calls = append(*calls, ran{line: name + " " + strings.Join(args, " "), env: env})
			if f := answers[filepath.Base(name)]; f != nil {
				return f(ctx)
			}
			return nil, nil
		}}
}

func says(out string, err error) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return []byte(out), err }
}

// The last upload stops the uploader (its .path unit first, which would start it again at once
// while the env file is there), then runs one incremental pass with the key in the environment only.
func TestFinalSessionUpload(t *testing.T) {
	t.Parallel()
	var calls []ran
	u := uploader(t, &calls, map[string]func(context.Context) ([]byte, error){
		"pdw": says("Uploaded agent-sessions batch  with 3 records\nAgent sessions upload complete: files=2 new=1 lines=3 skipped=0 batches=1\n", nil)})
	if got := u.Final(t.Context()); got != (SessionUploadResult{Outcome: SessionsSent, Detail: "3 new lines"}) {
		t.Fatalf("result %+v", got)
	}
	var lines []string
	for _, c := range calls {
		lines = append(lines, c.line)
		if strings.Contains(c.line, testIngestKey) {
			t.Fatalf("the key is in a command line: %s", c.line)
		}
	}
	want := []string{
		"systemctl --user stop personal-data-warehouse-agent-sessions-upload.path personal-data-warehouse-agent-sessions-upload.service",
		"/home/someone/.local/bin/pdw ingest agent-sessions --mode incremental"}
	if !slices.Equal(lines, want) {
		t.Fatalf("ran %q, want %q", lines, want)
	}
	env := calls[1].env
	for _, kv := range []string{"HOME=/home/someone", "PDW_NO_AUTO_UPDATE=1", "PDW_API_URL=https://pdw.example.com", "PDW_INGEST_SECRET=" + testIngestKey, "AGENT_SESSIONS_ACCOUNT=person@example.com"} {
		if !slices.Contains(env, kv) {
			t.Errorf("pdw's environment lacks %s", kv[:strings.IndexByte(kv, '=')])
		}
	}
}

// Every way it can go wrong is a plain outcome, never an error, never pdw's own output (which may
// name a signed URL), and never longer than its limit.
func TestFinalSessionUploadFailures(t *testing.T) {
	t.Parallel()
	signed := "Post \"https://pdw.example.com/ingest/agent-sessions/batch?sig=abc\": "
	for name, tc := range map[string]struct {
		pdw  func(context.Context) ([]byte, error)
		want SessionUploadResult
	}{
		"refused":  {says(signed+"/ingest/agent-sessions/batch: HTTP 403: no", errors.New("exit status 1")), SessionUploadResult{SessionsFailed, "PDW answered HTTP 403"}},
		"offline":  {says(signed+"\nAgent sessions upload skipped: app ingest preflight failed: dial tcp: connection refused", nil), SessionUploadResult{SessionsFailed, "PDW could not be reached"}},
		"locked":   {says("Agent sessions upload skipped: another uploader run is active", nil), SessionUploadResult{SessionsFailed, "another upload was still running"}},
		"crashed":  {says(signed+"panic", errors.New("exit status 2")), SessionUploadResult{SessionsFailed, "pdw ended without finishing"}},
		"no pdw":   {says("", os.ErrNotExist), SessionUploadResult{SessionsFailed, "pdw is not installed"}},
		"says nil": {says("", nil), SessionUploadResult{SessionsFailed, "pdw ended without finishing"}},
		"hung": {func(ctx context.Context) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() },
			SessionUploadResult{Outcome: SessionsTimedOut}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls []ran
			u := uploader(t, &calls, map[string]func(context.Context) ([]byte, error){"pdw": tc.pdw})
			u.Limit = 200 * time.Millisecond
			start := time.Now()
			if got := u.Final(t.Context()); got != tc.want {
				t.Fatalf("result %+v, want %+v", got, tc.want)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("took %s past its limit", d)
			}
		})
	}
	t.Run("a stop that fails", func(t *testing.T) {
		t.Parallel()
		var calls []ran
		u := uploader(t, &calls, map[string]func(context.Context) ([]byte, error){"systemctl": says("", errors.New("exit status 1")),
			"pdw": says("Agent sessions upload complete: files=2 new=0 lines=0 skipped=0 batches=0", nil)})
		if got := u.Final(t.Context()); got != (SessionUploadResult{SessionsSent, "0 new lines"}) {
			t.Fatalf("result %+v", got)
		}
		if len(calls) != 3 || calls[1].line != "systemctl --user kill --signal=SIGKILL personal-data-warehouse-agent-sessions-upload.service" {
			t.Fatalf("an uploader that would not stop was not killed: %+v", calls)
		}
	})
	t.Run("no key", func(t *testing.T) {
		t.Parallel()
		var calls []ran
		u := uploader(t, &calls, nil)
		u.EnvFile = filepath.Join(t.TempDir(), "none")
		if got := u.Final(t.Context()); got != (SessionUploadResult{SessionsSkipped, "the box had no upload key"}) || len(calls) != 0 {
			t.Fatalf("result %+v, ran %v", got, calls)
		}
	})
}

// A real process that hangs, with a child holding its output, still ends at the limit.
func TestFinalSessionUploadKillsAHungProcess(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := runSessionTool(ctx, nil, "sh", "-c", "sleep 30 & sleep 30"); err == nil {
		t.Fatal("a killed process is not an error")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestExecuteUploadSessionsOnlyOnADevbox(t *testing.T) {
	t.Parallel()
	if _, err := ParseCommand(DevboxUploadSessionsKind, []byte(`{"env":"x"}`)); err == nil {
		t.Error("devbox_upload_sessions took an argument")
	}
	cmd := Command{ID: "c1", Kind: DevboxUploadSessionsKind}
	w := &Watcher{}
	if _, err := w.Execute(t.Context(), cmd); err == nil || !strings.Contains(err.Error(), "not a devbox") {
		t.Errorf("plain host: err = %v", err)
	}
	var calls []ran
	w.SessionUploader = uploader(t, &calls, map[string]func(context.Context) ([]byte, error){
		"pdw": says("Agent sessions upload complete: files=1 new=1 lines=1 skipped=0 batches=1", nil)})
	res, err := w.Execute(t.Context(), cmd)
	if err != nil || res.SessionUpload == nil || *res.SessionUpload != (SessionUploadResult{SessionsSent, "1 new line"}) {
		t.Errorf("devbox: %+v %v", res.SessionUpload, err)
	}
}

// Each lease sync says how the box's uploader is doing: whether its unit runs, and when it last
// finished a pass, from the journal. A box with no key yet says nothing.
func TestSessionUploaderStatus(t *testing.T) {
	t.Parallel()
	var calls []ran
	answers := map[string]func(context.Context) ([]byte, error){
		"systemctl":  says("active\n", nil),
		"journalctl": says(`{"__REALTIME_TIMESTAMP":"1798088041003749","MESSAGE":"Agent sessions watch complete: passes=7"}`+"\n", nil)}
	u := uploader(t, &calls, answers)
	st := u.Status(t.Context())
	if st == nil || !st.Running || !st.LastPassAt.Equal(time.UnixMicro(1798088041003749)) {
		t.Fatalf("status %+v", st)
	}
	answers["systemctl"], answers["journalctl"] = says("inactive\n", nil), says("", errors.New("exit status 1"))
	if st = u.Status(t.Context()); st == nil || st.Running || !st.LastPassAt.IsZero() {
		t.Fatalf("stopped, no pass yet: %+v", st)
	}
	answers["systemctl"] = says("activating\n", nil) // between two five-minute windows
	if st = u.Status(t.Context()); st == nil || !st.Running {
		t.Fatalf("restarting: %+v", st)
	}
	answers["systemctl"] = says("", errors.New("no bus"))
	if st = u.Status(t.Context()); st != nil {
		t.Fatalf("unknown: %+v", st)
	}
	u.EnvFile = filepath.Join(t.TempDir(), "none")
	if st = u.Status(t.Context()); st != nil {
		t.Fatalf("no key: %+v", st)
	}
	if st = (*SessionUploader)(nil).Status(t.Context()); st != nil {
		t.Fatalf("not a devbox: %+v", st)
	}
}

// The key the server sends reaches the uploader's env file, and goes when the server stops sending
// it; the sync carries the uploader's status.
func TestLeaseSyncDeliversTheIngestKey(t *testing.T) {
	t.Parallel()
	send := true
	var asked map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = nil
		_ = json.NewDecoder(r.Body).Decode(&asked)
		out := map[string]any{"leases": []any{}}
		if send {
			out["pdwIngest"] = map[string]string{"baseUrl": "https://pdw.example.com", "secret": testIngestKey, "account": "person@example.com"}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("hk_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var status *SessionUploaderStatus
	dir := devboxsecrets.Dir{Path: t.TempDir()}
	s := &LeaseSync{Dir: dir, Logf: t.Logf, FetchBundle: FetchLeaseBundle(srv.Client(), srv.URL, &Keys{File: keyFile, Server: srv.URL, Host: "devbox-1"},
		func(context.Context) *SessionUploaderStatus { return status })}
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dir.PDWIngestPath())
	if err != nil || !strings.Contains(string(b), "PDW_INGEST_SECRET="+testIngestKey+"\n") {
		t.Fatalf("env file: %v", err)
	}
	if len(asked) != 0 {
		t.Fatalf("a host with no uploader reported one: %v", asked)
	}
	status = &SessionUploaderStatus{Running: true, LastPassAt: time.Unix(1798088041, 0).UTC()}
	send = false
	if err := s.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if up, _ := asked["sessionUploader"].(map[string]any); up["running"] != true || up["lastPassAt"] != "2026-12-24T04:54:01Z" {
		t.Fatalf("sync said %v", asked)
	}
	if _, err := os.Lstat(dir.PDWIngestPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key outlived the server's stop: %v", err)
	}
}
