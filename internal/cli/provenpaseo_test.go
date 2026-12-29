package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// provenHost is an image builder: its updater's files in a throwaway home, and a server whose
// host_status answers with hosts, a list of [name, paseo_version].
type provenHost struct {
	t       *testing.T
	home    string
	hosts   string // the rows as JSON
	fail    int    // answer this many queries with 503 first
	raw     string // answer this instead, when set
	queries []string
	url     string
}

func newProvenHost(t *testing.T) *provenHost {
	t.Helper()
	h := &provenHost{t: t, home: t.TempDir(), hosts: `[["host-1","0.22.4"],["host-2","0.22.4"]]`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var q struct{ Query string }
		_ = json.Unmarshal(b, &q)
		h.queries = append(h.queries, r.URL.Path+" "+q.Query)
		switch {
		case h.fail > 0:
			h.fail--
			http.Error(w, "deploying", http.StatusServiceUnavailable)
		case h.raw != "":
			_, _ = io.WriteString(w, h.raw)
		default:
			_, _ = io.WriteString(w, `{"columns":[],"rows":`+h.hosts+`,"rowCount":1,"truncated":false}`)
		}
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	h.write(".config/intelligence/host.key", "key")
	return h
}

func (h *provenHost) write(name, body string) {
	h.t.Helper()
	path := filepath.Join(h.home, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *provenHost) state(body string) { h.write(".local/state/paseo-update/state.json", body) }

func (h *provenHost) hold(version, until string) {
	h.write(".config/paseo-update/holds/"+version+".json",
		`{"version":"`+version+`","owner":"someone","reason":"r","createdAt":"2024-01-01T00:00:00+00:00","until":"`+until+`"}`)
}

func (h *provenHost) run(args ...string) (stdout, stderr string, code int) {
	h.t.Helper()
	getenv := func(k string) string {
		return map[string]string{"HOME": h.home, "HOST_SERVER": h.url}[k]
	}
	var out, errb bytes.Buffer
	now := time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)
	code = provenPaseoCLI(context.Background(), args, getenv, &out, &errb, http.DefaultClient, now, time.Millisecond)
	return out.String(), errb.String(), code
}

func (h *provenHost) wants(version string) {
	h.t.Helper()
	if out, errOut, code := h.run(); code != 0 || out != version+"\n" {
		h.t.Errorf("proven version = %q, exit %d (%s); want %s", out, code, errOut, version)
	}
}

func (h *provenHost) refuses(why string) {
	h.t.Helper()
	if out, errOut, code := h.run(); code != 1 || out != "" || !strings.Contains(errOut, why) {
		h.t.Errorf("proven version = %q, exit %d (%s); want a refusal with %q", out, code, errOut, why)
	}
}

const provenAt = `{"host":"host-1","at":"2024-01-05T10:00:00.123456+00:00"}`

// The updater's record says which versions a machine has proven. The newest counts, by number and
// not by text, whatever other machines still run or already try.
func TestProvenPaseoVersionIsTheNewestTheUpdaterProved(t *testing.T) {
	t.Parallel()
	h := newProvenHost(t)
	h.state(`{"proven":{"0.9.9":` + provenAt + `,"0.23.0":` + provenAt + `,"0.22.10":` + provenAt + `,"0.24.0-beta.1":` + provenAt + `},"first":{"0.24.0":"host-2"}}`)
	h.wants("0.23.0")
	h.hosts = `[["host-1","0.23.0"],["host-2","0.22.4"]]`
	h.wants("0.23.0")
	h.fail = 100 // the record needs no server
	h.wants("0.23.0")
}

// The updater spends no proof on a release every machine already has (an app that updates itself),
// so its record then stays behind: what every connected machine runs counts when it is newer.
func TestPaseoVersionEveryMachineRunsBeatsAnOlderRecord(t *testing.T) {
	t.Parallel()
	h := newProvenHost(t)
	h.state(`{"proven":{"0.22.4":` + provenAt + `}}`)
	h.hosts = `[["host-1","0.22.10"],["host-2","0.22.10"]]`
	h.wants("0.22.10")
	h.hosts = `[["host-1","0.22.10"],["host-2","0.22.4"]]`
	h.wants("0.22.4")
	h.hosts = `[["host-1","0.22.10"]]`
	h.state(`{"proven":{"0.22.4":` + provenAt + `},"first":{"0.22.10":"host-1"}}`)
	h.wants("0.22.4") // still being tried
	h.state(`{"proven":{"0.22.4":` + provenAt + `}}`)
	h.hold("0.22.10", "2024-01-12T00:00:00+00:00")
	h.wants("0.22.4")
}

// A release one machine is trying is not proven: without a proven entry only what every connected
// machine runs counts.
func TestUnprovenPaseoVersionIsNotChosen(t *testing.T) {
	t.Parallel()
	h := newProvenHost(t)
	h.wants("0.22.4") // no updater here
	if len(h.queries) != 1 || !strings.Contains(h.queries[0], "/api/sql ") || !strings.Contains(h.queries[0], "host_status") ||
		!strings.Contains(h.queries[0], "online AND connected AND NOT archived") {
		t.Errorf("queries = %q", h.queries)
	}
	h.state(`{"hosts":{},"first":{"0.23.0":"host-1"}}`)
	h.wants("0.22.4")

	h.hosts = `[["host-1","0.23.0"],["host-2","0.22.4"]]`
	h.refuses("not all the same")
	h.hosts = `[["host-1","0.23.0"]]` // the only one connected is the one that tries it
	h.refuses("still being tried")
	h.hosts = `[["host-1","0.23.0-beta.1"],["host-2","0.23.0-beta.1"]]`
	h.refuses("0.23.0-beta.1")
	h.hosts = `[["host-1","0.22.4"],["host-2",""]]`
	h.refuses("host-2")
	h.hosts = `[["host-1","0.22.4"],["host-2",null]]`
	h.refuses("host-2")
	h.hosts = `[]`
	h.refuses("no machine is connected")
}

// A version held after it was proven (a rollback writes a hold and leaves the entry) is not taken
// while the hold lasts.
func TestHeldPaseoVersionIsNotProven(t *testing.T) {
	t.Parallel()
	h := newProvenHost(t)
	h.state(`{"proven":{"0.22.4":` + provenAt + `,"0.23.0":` + provenAt + `}}`)
	h.write(".config/paseo-update/hold", "2024-01-01T00:00:00Z no updates for now") // stops updates; withdraws nothing
	h.wants("0.23.0")
	h.hold("0.23.0", "2024-01-09T00:00:00+00:00") // over
	h.wants("0.23.0")
	h.hold("0.23.0", "2024-01-12T00:00:00+00:00")
	h.wants("0.22.4")
	h.state(`{"proven":{"0.23.0":` + provenAt + `}}`)
	h.wants("0.22.4") // as every connected machine runs
	h.hold("0.22.4", "2024-01-12T00:00:00+00:00")
	h.refuses("held")
	h.write(".config/paseo-update/holds/0.22.4.json", `{"version":"0.22.4"}`)
	h.refuses("0.22.4.json")
}

func TestProvenPaseoVersionRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	h := newProvenHost(t)
	for _, body := range []string{``, `{"proven":`, `null`, `[]`, `{"proven":["0.23.0"]}`, `{"proven":{"newest":` + provenAt + `}}`,
		`{"proven":{"0.23.0":{}}}`, `{"proven":{"0.23.0":{"host":"host-1","at":"yesterday"}}}`} {
		h.state(body)
		h.refuses("state.json")
	}
	if len(h.queries) != 0 {
		t.Errorf("a broken record fell back to the server: %q", h.queries)
	}
	h.state(`{"proven":{}}`)
	h.fail = 2 // the server is being deployed
	h.wants("0.22.4")
	h.fail = 100
	h.refuses("503")
	h.fail = 0
	h.raw = `{"rows":[["host-1","0.22.4"]],"truncated":true}`
	h.refuses("too many")
	h.raw = `{"rows":[["0.22.4"]]}`
	h.refuses("unexpected")
}

// --installed is what the built image's own `paseo --version` said: anything but the proven
// version is refused.
func TestProvenPaseoVersionChecksABuiltImage(t *testing.T) {
	t.Parallel()
	h := newProvenHost(t)
	h.state(`{"proven":{"0.22.4":` + provenAt + `}}`)
	if out, errOut, code := h.run("--installed", "0.22.4"); code != 0 || out != "0.22.4\n" {
		t.Errorf("the proven version = %q, exit %d (%s)", out, code, errOut)
	}
	for installed, why := range map[string]string{
		"0.18.2":        "older than 0.22.4",
		"0.9.9":         "older than 0.22.4",
		"0.23.0":        "not been proven",
		"0.22.4-beta.1": "0.22.4-beta.1",
		"10.22.4":       "not been proven",
		"":              "no Paseo version",
		"sh: not found": "no Paseo version",
	} {
		if out, errOut, code := h.run("--installed", installed); code != 1 || out != "" || !strings.Contains(errOut, why) {
			t.Errorf("--installed %q = %q, exit %d (%s); want a refusal with %q", installed, out, code, errOut, why)
		}
	}
	for _, args := range [][]string{{"extra"}, {"--bogus"}} {
		if _, _, code := h.run(args...); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
}
