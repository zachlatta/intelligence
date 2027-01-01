package hostsweb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// handoverRig is a run on a burst devbox that was asked for its work, its home host, and another
// host of the same account.
type handoverRig struct {
	*moveRig
	command string
}

const elsewhere = "host-3"

func newHandoverRig(t *testing.T) *handoverRig {
	t.Helper()
	r := &handoverRig{moveRig: &moveRig{t: t, d: dbtest.New(t), repo: "/w/app"}}
	r.h = newServer(t, r.d, r.d.Owner, "v", func(c *Config) { c.SecretBox = testSecretBox(t) })
	for _, host := range []string{moveBox, moveHome, elsewhere} {
		r.exec(`INSERT INTO hosts (name, last_seen, features, projects) VALUES ($1, now(), '{run_handovers}', '[{"directory":"/w/app","name":"app","kind":"git"}]')
			ON CONFLICT (name) DO UPDATE SET features = excluded.features, projects = excluded.projects`, host)
		keyOf(t, r.h, host)
	}
	r.onBox(time.Now())
	r.command = r.str(`WITH c AS (INSERT INTO commands (host, kind, run_id, args, created_at, expires_at)
		VALUES ($1, $2, $3::text::uuid, jsonb_build_object('runId', $3::text, 'workspaceId', 'ws-box', 'branch', $4::text), now(), now() + interval '1 minute') RETURNING id) SELECT id FROM c`,
		moveBox, hostclient.DevboxSaveBranchKind, r.run, moveBranch)
	return r
}

func (r *handoverRig) call(method, key string, q map[string]string, body []byte) (int, string, http.Header) {
	r.t.Helper()
	req := httptest.NewRequest(method, "/api/workflow-runs/"+r.run+"/handover", bytes.NewReader(body))
	v := req.URL.Query()
	for k, s := range q {
		v.Set(k, s)
	}
	req.URL.RawQuery = v.Encode()
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b), rec.Header()
}

func (r *handoverRig) meta(body []byte) map[string]string {
	sum := sha256.Sum256(body)
	return map[string]string{"command": r.command, "head": strings.Repeat("1", 40), "saved": "", "bytes": strconv.Itoa(len(body)), "sha256": hex.EncodeToString(sum[:])}
}

func (r *handoverRig) account() (id int64) {
	r.t.Helper()
	if err := r.d.Owner.QueryRow(r.t.Context(), `SELECT account_id FROM workflow_runs WHERE id = $1`, r.run).Scan(&id); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *handoverRig) state() string {
	return r.str(`SELECT count(*) || ' stored, ' || (SELECT count(*) FROM run_handovers) || ' rows, ' || (SELECT count(*) FROM run_handover_chunks) || ' pieces' FROM run_handovers WHERE stored_at IS NOT NULL`)
}

// Only the burst devbox a run is on may store its work, and only when asked; only the run's home
// host may read it, once the run has left the box.
func TestOnlyTheRunsHostsMayStoreAndReadItsWork(t *testing.T) {
	t.Parallel()
	r := newHandoverRig(t)
	body := bytes.Repeat([]byte("sentinel text "), 200_000) // 2.7 MiB: three pieces
	box, home, other := keyOf(t, r.h, moveBox), keyOf(t, r.h, moveHome), keyOf(t, r.h, elsewhere)
	stranger := strings.Repeat("0", 64)
	for who, key := range map[string]string{"home": home, "another host": other} {
		if code, msg, _ := r.call(http.MethodPut, key, r.meta(body), body); code != http.StatusForbidden {
			t.Errorf("%s stored: %d %s", who, code, msg)
		}
	}
	for _, key := range []string{"", stranger} {
		if code, _, _ := r.call(http.MethodPut, key, r.meta(body), body); code != http.StatusUnauthorized {
			t.Errorf("no key stored: %d", code)
		}
		if code, _, _ := r.call(http.MethodGet, key, nil, nil); code != http.StatusUnauthorized {
			t.Errorf("no key read: %d", code)
		}
	}
	unasked := r.meta(body)
	unasked["command"] = "11111111-1111-4111-8111-111111111111"
	if code, msg, _ := r.call(http.MethodPut, box, unasked, body); code != http.StatusForbidden {
		t.Errorf("unasked: %d %s", code, msg)
	}
	if s := r.state(); s != "0 stored, 0 rows, 0 pieces" {
		t.Fatalf("after refusals: %s", s)
	}
	if code, msg, _ := r.call(http.MethodPut, box, r.meta(body), body); code != http.StatusOK {
		t.Fatalf("store: %d %s", code, msg)
	}
	if s := r.state(); s != "1 stored, 1 rows, 3 pieces" {
		t.Errorf("stored: %s", s)
	}
	for who, key := range map[string]string{"the box": box, "home, before the run left the box,": home, "another host": other} {
		if code, msg, _ := r.call(http.MethodGet, key, nil, nil); code != http.StatusForbidden {
			t.Errorf("%s read: %d %s", who, code, msg)
		}
	}
	// Any host key of the account reads its rows by SQL: they do not show the work.
	if n := r.str(`SELECT count(*) FROM run_handover_chunks WHERE position('sentinel'::bytea IN sealed) > 0`); n != "0" {
		t.Error("the work is readable by SQL")
	}
	if err := r.h.App.Workflows().EvacuateFromDevbox(t.Context(), r.account(), r.run, "test"); err != nil {
		t.Fatal(err)
	}
	for who, key := range map[string]string{"the box": box, "another host": other} {
		if code, msg, _ := r.call(http.MethodGet, key, nil, nil); code != http.StatusForbidden {
			t.Errorf("%s read after the move: %d %s", who, code, msg)
		}
	}
	code, got, head := r.call(http.MethodGet, home, nil, nil)
	if code != http.StatusOK || got != string(body) {
		t.Errorf("home read: %d, %d bytes", code, len(got))
	}
	if head.Get("X-Handover-Head") != strings.Repeat("1", 40) || head.Get("X-Handover-Branch") != moveBranch || head.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", head)
	}
	if code, msg, _ := r.call(http.MethodPut, box, r.meta(body), body); code != http.StatusForbidden {
		t.Errorf("the box stored after the run left it: %d %s", code, msg)
	}
	if n := r.str(`SELECT count(*) FROM workflow_run_events WHERE text LIKE '%sentinel%'`); n != "0" {
		t.Error("the work is in the run's events")
	}
}

// What is not whole, or over the limit, is refused and leaves nothing behind.
func TestStoredWorkMustBeWholeAndWithinTheLimit(t *testing.T) {
	t.Parallel()
	r := newHandoverRig(t)
	box := keyOf(t, r.h, moveBox)
	body := bytes.Repeat([]byte("x"), 3<<20/2)
	with := func(k, v string) map[string]string { m := r.meta(body); m[k] = v; return m }
	for name, c := range map[string]struct {
		q    map[string]string
		body []byte
		code int
	}{
		"cut short":      {r.meta(body), body[:len(body)-1], http.StatusBadRequest},
		"longer":         {r.meta(body), append(bytes.Clone(body), 'x'), http.StatusBadRequest},
		"another sum":    {with("sha256", strings.Repeat("0", 64)), body, http.StatusBadRequest},
		"no head":        {with("head", "HEAD"), body, http.StatusBadRequest},
		"made no commit": {with("made", strings.Repeat("1", 40)+",HEAD"), body, http.StatusBadRequest},
		"no size":        {with("bytes", ""), body, http.StatusBadRequest},
		"over the limit": {with("bytes", strconv.Itoa(hostclient.MaxHandoverBytes+1)), body, http.StatusRequestEntityTooLarge},
	} {
		if code, msg, _ := r.call(http.MethodPut, box, c.q, c.body); code != c.code {
			t.Errorf("%s: %d %s, want %d", name, code, msg, c.code)
		}
		if s := r.state(); s != "0 stored, 0 rows, 0 pieces" {
			t.Errorf("%s left %s", name, s)
		}
	}
	// A second save replaces the first.
	for range 2 {
		if code, msg, _ := r.call(http.MethodPut, box, r.meta(body), body); code != http.StatusOK {
			t.Fatalf("store: %d %s", code, msg)
		}
	}
	if s := r.state(); s != "2 stored, 2 rows, 2 pieces" {
		t.Errorf("after two saves: %s", s)
	}
	if why := r.str(`SELECT string_agg(dropped_why, ',') FROM run_handovers WHERE dropped_at IS NOT NULL`); why != "superseded" {
		t.Errorf("dropped: %q", why)
	}
}

// endingReader ends the run on its first read.
type endingReader struct {
	io.Reader
	end func()
}

func (e *endingReader) Read(p []byte) (int, error) {
	if e.end != nil {
		e.end()
		e.end = nil
	}
	return e.Reader.Read(p)
}

// Work that arrives just after its run was stopped is kept, and the run says so; its home host may
// read it though the run never left the box.
func TestWorkThatArrivesAfterTheRunStoppedIsKept(t *testing.T) {
	t.Parallel()
	r := newHandoverRig(t)
	body := []byte("late work")
	sum := sha256.Sum256(body)
	err := r.h.App.Workflows().StoreHandover(t.Context(), r.account(), r.run, moveBox, r.command,
		hostclient.HandoverMeta{Head: strings.Repeat("1", 40), Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])},
		&endingReader{Reader: bytes.NewReader(body), end: func() {
			if err := r.h.App.Workflows().CancelWithReason(t.Context(), r.account(), r.run, "out of time"); err != nil {
				t.Error(err)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	if said := r.str(`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'devbox_save'`, r.run); !strings.Contains(said, "arrived after it stopped") || !strings.Contains(said, "saved-work --run "+r.run) {
		t.Errorf("the run says %q", said)
	}
	for host, want := range map[string]int{moveHome: http.StatusOK, moveBox: http.StatusForbidden, elsewhere: http.StatusForbidden} {
		if code, msg, _ := r.call(http.MethodGet, keyOf(t, r.h, host), nil, nil); code != want {
			t.Errorf("%s read: %d %s, want %d", host, code, msg, want)
		}
	}
	if code, msg, _ := r.call(http.MethodPut, keyOf(t, r.h, moveBox), r.meta(body), body); code != http.StatusForbidden {
		t.Errorf("a new save of a stopped run: %d %s", code, msg)
	}
}

// A teardown and a missing login may both send a run home. The second finds it there already: it is
// no error (the teardown would cancel the run for one), and the run stays, with its saved work.
func TestARunAlreadyHomeIsNotMovedAgain(t *testing.T) {
	t.Parallel()
	r := newHandoverRig(t)
	body := []byte("work")
	if code, msg, _ := r.call(http.MethodPut, keyOf(t, r.h, moveBox), r.meta(body), body); code != http.StatusOK {
		t.Fatalf("store: %d %s", code, msg)
	}
	for n := range 2 {
		if err := r.h.App.Workflows().EvacuateFromDevbox(t.Context(), r.account(), r.run, "test"); err != nil {
			t.Errorf("move %d: %v", n+1, err)
		}
		if s, moves := r.status(), r.str(`SELECT count(*) FROM workflow_run_host_moves WHERE run_id = $1 AND kind = 'reschedule'`, r.run); s != "queued "+moveHome || moves != "1" {
			t.Errorf("after move %d the run is %q with %s moves, want it queued on %s with 1", n+1, s, moves, moveHome)
		}
	}
	if s := r.state(); s != "1 stored, 1 rows, 1 pieces" {
		t.Errorf("its saved work: %s", s)
	}
}
