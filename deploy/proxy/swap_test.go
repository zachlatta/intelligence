package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	oldVersion = "aaaaaaaaaaaa"
	newVersion = "bbbbbbbbbbbb"
)

// answer is one request of a load, or one connection of a stream (then until it ended).
type answer struct {
	kind       string
	begin, end time.Time
	version    string
	failure    string // "": it was answered as it should be
}

// load sends steady requests of every kind to base until stopped.
type load struct {
	base    string
	client  *http.Client
	host    string // enrolled, with key
	key     string
	ctx     context.Context
	cancel  context.CancelFunc
	running sync.WaitGroup

	mu      sync.Mutex
	answers []answer
	written map[string]bool // each write sent, by name: whether its answer said it was done
	updates []string        // each version the host updated itself to
}

func (l *load) call(ctx context.Context, method, path, body string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, l.base+path, strings.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", l.base)
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp, b, err
}

// must is a call before the load starts, or after it.
func (l *load) must(t *testing.T, method, path, body string, out any) {
	t.Helper()
	resp, b, err := l.call(t.Context(), method, path, body)
	if err != nil || resp.StatusCode >= 300 {
		t.Fatalf("%s %s: %v %v %s", method, path, resp, err, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
}

type enrollment struct{ ID, Code, Secret string }

func (l *load) add(a answer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answers = append(l.answers, a)
}

// steady runs one after another until the load stops.
func (l *load) steady(every time.Duration, one func(i int)) {
	l.running.Go(func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for i := 0; l.ctx.Err() == nil; i++ {
			one(i)
			select {
			case <-l.ctx.Done():
			case <-t.C:
			}
		}
	})
}

// request sends one and notes how it went. A request under way when the load stops still ends.
func (l *load) request(kind, method, path, body string, want int) (ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	a := answer{kind: kind, begin: time.Now()}
	resp, b, err := l.call(ctx, method, path, body)
	a.end = time.Now()
	switch {
	case err != nil:
		a.failure = err.Error()
	case resp.StatusCode != want:
		a.failure = fmt.Sprintf("%d %.80s", resp.StatusCode, b)
	default:
		a.version = resp.Header.Get(hostclient.VersionHeader)
	}
	l.add(a)
	return a.failure == ""
}

// startLoad signs an account up, joins a host to it, and starts the requests.
func startLoad(t *testing.T, base string) *load {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	l := &load{base: base, client: &http.Client{Jar: jar, Transport: &http.Transport{MaxIdleConnsPerHost: 20}}, host: "host-1", written: map[string]bool{}}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	t.Cleanup(func() { l.cancel(); l.running.Wait() })
	l.must(t, "POST", "/api/accounts", `{"username":"someone","password":"an invented password"}`, nil)
	l.key = l.join(t, l.host)

	l.steady(40*time.Millisecond, func(int) { l.request("page", "GET", "/account", "", 200) })
	l.steady(40*time.Millisecond, func(int) { l.request("asset", "GET", "/ui.css", "", 200) })
	l.steady(40*time.Millisecond, func(int) { l.request("API read", "GET", "/api/sql?q=select+1+as+one", "", 200) })
	for w := range 2 {
		l.steady(40*time.Millisecond, func(i int) {
			name := fmt.Sprintf("write-%d-%d.txt", w, i)
			l.mu.Lock()
			l.written[name] = false
			l.mu.Unlock()
			if l.request("API write", "POST", "/api/attachments", `{"name":"`+name+`","data":"aGVsbG8K"}`, 201) {
				l.mu.Lock()
				l.written[name] = true
				l.mu.Unlock()
			}
		})
	}
	// a browser's event stream and a host's stream, taken up again as soon as they end (a browser
	// waits about 3 s first, a host 5 s)
	l.steady(50*time.Millisecond, func(int) { l.stream("event stream", l.events) })
	l.steady(50*time.Millisecond, func(int) { l.stream("host stream", l.hostStream) })
	l.selfUpdate(t)
	return l
}

// join adds a host to the account, and returns its key.
func (l *load) join(t *testing.T, host string) string {
	t.Helper()
	var e enrollment
	l.must(t, "POST", "/api/host-enrollments", `{"host":"`+host+`"}`, &e)
	l.must(t, "POST", "/api/host-enrollments/claim", `{"code":"`+e.Code+`"}`, nil)
	key, err := l.collect(e, "0s")
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// collect waits for an enrollment's code to be entered: a request that can take long.
func (l *load) collect(e enrollment, wait string) (string, error) {
	req, err := http.NewRequest("POST", l.base+"/api/host-enrollments/"+e.ID+"/key?wait="+wait, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+e.Secret)
	resp, err := l.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var got struct{ Key string }
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || got.Key == "" {
		return "", fmt.Errorf("%s: no key (%v)", resp.Status, err)
	}
	return got.Key, nil
}

// stream opens a stream, whose failure is not to open: that it ends in a deploy is as it should be.
func (l *load) stream(kind string, open func(opened func(version string)) error) {
	a := answer{kind: kind, begin: time.Now()}
	err := open(func(v string) { a.version, a.begin = v, time.Now() })
	a.end = time.Now()
	if a.version == "" {
		if l.ctx.Err() != nil {
			return
		}
		a.failure = fmt.Sprint(err)
	}
	l.add(a)
}

func (l *load) events(opened func(string)) error {
	req, err := http.NewRequestWithContext(l.ctx, "GET", l.base+"/api/notifications/stream?clientId=client-1", nil)
	if err != nil {
		return err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s", resp.Status)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		return fmt.Errorf("no first line: %w", err)
	}
	opened(resp.Header.Get(hostclient.VersionHeader))
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

func (l *load) hostStream(opened func(string)) error {
	conn, resp, err := websocket.Dial(l.ctx, "ws"+strings.TrimPrefix(l.base, "http")+hostclient.StreamPath(l.host),
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + l.key}}})
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(hostclient.MaxFrame)
	if _, _, err := conn.Read(l.ctx); err != nil {
		return fmt.Errorf("no hello: %w", err)
	}
	opened(resp.Header.Get(hostclient.VersionHeader))
	for {
		if _, _, err := conn.Read(l.ctx); err != nil {
			return err
		}
	}
}

// selfUpdate is a host keeping itself on the server's version, with the updater hosts run. A new
// process starts at each update, so nothing but the versions it sees keeps it from going back.
func (l *load) selfUpdate(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "intelligence")
	current := oldVersion
	updater := func() *hostclient.Updater {
		return &hostclient.Updater{Server: l.base, Client: http.DefaultClient, Current: current, Exe: exe, OS: "linux", Arch: "amd64", Now: time.Now,
			Verify: func(_ context.Context, path string) (string, error) {
				b, err := os.ReadFile(path)
				return string(b), err
			},
			Exec: func(path string) error {
				b, err := os.ReadFile(path)
				current = string(b)
				l.mu.Lock()
				l.updates = append(l.updates, current)
				l.mu.Unlock()
				return err
			}}
	}
	u := updater()
	l.steady(20*time.Millisecond, func(int) {
		resp, _, err := l.call(l.ctx, "GET", "/login", "")
		if err != nil {
			return
		}
		if err := u.Maybe(l.ctx, resp.Header.Get(hostclient.VersionHeader)); err != nil && l.ctx.Err() == nil {
			l.add(answer{kind: "host update", begin: time.Now(), end: time.Now(), failure: err.Error()})
		}
		if u.Current != current {
			u = updater()
		}
	})
}

// result is what a load saw.
type result struct {
	failures  map[string][]answer
	total     map[string]int
	reconnect map[string]time.Duration // the longest a stream was closed
	twice     []string                 // writes done more than once
	lost      []string                 // writes answered as done that are not
	back      int                      // answers from the old version to requests begun after one from the new had ended
}

func (l *load) stop(t *testing.T, d dbtest.DB) result {
	t.Helper()
	l.cancel()
	l.running.Wait()
	r := result{failures: map[string][]answer{}, total: map[string]int{}, reconnect: map[string]time.Duration{}}
	var firstNew time.Time // when the new version's first answer had come
	for _, a := range l.answers {
		if a.version == newVersion && !strings.HasSuffix(a.kind, "stream") && (firstNew.IsZero() || a.end.Before(firstNew)) {
			firstNew = a.end
		}
	}
	closed := map[string]time.Time{}
	for _, a := range l.answers {
		r.total[a.kind]++
		if a.failure != "" {
			r.failures[a.kind] = append(r.failures[a.kind], a)
			continue
		}
		if strings.HasSuffix(a.kind, "stream") {
			if was, ok := closed[a.kind]; ok {
				r.reconnect[a.kind] = max(r.reconnect[a.kind], a.begin.Sub(was))
			}
			closed[a.kind] = a.end
		}
		if a.version == oldVersion && !firstNew.IsZero() && a.begin.After(firstNew) {
			r.back++
		}
	}
	rows, err := d.Owner.Query(t.Context(), "SELECT name, count(*) FROM attachments GROUP BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	done := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			t.Fatal(err)
		}
		done[name] = n
		if n > 1 {
			r.twice = append(r.twice, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for name, ok := range l.written {
		if ok && done[name] == 0 {
			r.lost = append(r.lost, name)
		}
	}
	for _, kind := range slices.Sorted(func(yield func(string) bool) {
		for k := range r.total {
			if !yield(k) {
				return
			}
		}
	}) {
		line := fmt.Sprintf("%-13s %4d, %d failed", kind, r.total[kind], len(r.failures[kind]))
		if f := r.failures[kind]; len(f) > 0 {
			line += fmt.Sprintf(" over %v (%s)", f[len(f)-1].end.Sub(f[0].begin).Round(time.Millisecond), f[0].failure)
		}
		if gap, ok := r.reconnect[kind]; ok {
			line += fmt.Sprintf(", open again after %v", gap.Round(time.Millisecond))
		}
		t.Log(line)
	}
	t.Logf("writes done twice: %d, lost: %d; answers from the old version after the new: %d; host updates: %v", len(r.twice), len(r.lost), r.back, l.updates)
	return r
}

// none fails the test for anything that went wrong.
func (r result) none(t *testing.T) {
	t.Helper()
	for kind, f := range r.failures {
		t.Errorf("%d failed of %d (%s): %s", len(f), r.total[kind], kind, f[0].failure)
	}
	if len(r.twice)+len(r.lost) > 0 {
		t.Errorf("writes done twice: %v; lost: %v", r.twice, r.lost)
	}
}

// A deploy behind the proxy: the new server starts beside the old one, which is then stopped, under
// steady requests. None fails, no write is done twice, each stream opens again, and a host updates
// itself once. A request that began before and takes until after the swap is answered too.
func TestSwapUnderLoad(t *testing.T) {
	t.Parallel()
	d, n, port := dbtest.New(t), newNames(t), freePort(t)
	proxy := startProxy(t, n, port)
	old := startServer(t, d, oldVersion, "127.0.0.2", port)
	n.set("127.0.0.2")
	eventually(t, "the proxy sends requests to the server", func() bool { code, _ := status(proxy + "/healthz"); return code == 200 })
	l := startLoad(t, proxy)
	time.Sleep(time.Second)

	next := startServer(t, d, newVersion, "127.0.0.3", port)
	n.set("127.0.0.3", "127.0.0.2") // Docker lists them in any order
	next.answers(t, "/healthz")     // Coolify now stops the old one
	time.Sleep(time.Second)
	if code, body := status(next.base + "/readyz"); code != 503 || !strings.Contains(body, "standby") {
		t.Errorf("beside the old server, the new one's /readyz = %d %s", code, body)
	}
	var backends int
	if err := d.Owner.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()").Scan(&backends); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d database connections with both servers up, this test's own among them", backends)

	var e enrollment
	l.must(t, "POST", "/api/host-enrollments", `{"host":"host-2"}`, &e)
	collected := make(chan error, 1)
	go func() { _, err := l.collect(e, "20s"); collected <- err }()
	time.Sleep(100 * time.Millisecond)
	go func() {
		next.answers(t, "/readyz")
		time.Sleep(4 * time.Second) // the old server has left, but for this request
		if resp, b, err := l.call(context.Background(), "POST", "/api/host-enrollments/claim", `{"code":"`+e.Code+`"}`); err != nil || resp.StatusCode != 200 {
			t.Errorf("claim: %v %v %s", resp, err, b)
		}
	}()
	t.Logf("the old server stopped in %v", old.stop(t).Round(time.Millisecond))
	n.set("127.0.0.3")
	if err := <-collected; err != nil {
		t.Errorf("the long request: %v", err)
	}
	time.Sleep(time.Second)
	r := l.stop(t, d)
	r.none(t)
	if r.back != 0 {
		t.Errorf("%d answers came from the old version after the new one had answered", r.back)
	}
	if !slices.Equal(l.updates, []string{newVersion}) {
		t.Errorf("the host updated itself to %v, want once, to %s", l.updates, newVersion)
	}
	for _, kind := range []string{"event stream", "host stream"} {
		if gap, ok := r.reconnect[kind]; !ok || gap > 2*time.Second {
			t.Errorf("the %s opened again after %v (%v), want within 2s", kind, gap, ok)
		}
	}
}

// The same requests while the server stops and only then the next one starts, with no proxy: the
// load does see the gap.
func TestStopThenStartFails(t *testing.T) {
	t.Parallel()
	newNames(t)
	d, port := dbtest.New(t), freePort(t)
	startProxy(t, newNames(t), port) // only for its reasons to skip
	old := startServer(t, d, oldVersion, "127.0.0.2", port)
	old.answers(t, "/readyz")
	l := startLoad(t, old.base)
	time.Sleep(time.Second)
	t.Logf("the old server stopped in %v", old.stop(t).Round(time.Millisecond))
	startServer(t, d, newVersion, "127.0.0.2", port).answers(t, "/readyz")
	time.Sleep(time.Second)
	r := l.stop(t, d)
	for _, kind := range []string{"page", "API read", "API write", "event stream", "host stream"} {
		if len(r.failures[kind]) == 0 {
			t.Errorf("no %s failed", kind)
		}
	}
}

// A new server that ends as it starts, and one that never leads and is stopped again: the old one
// goes on, and nobody notices. With no server left, the proxy says so.
func TestANewServerThatFails(t *testing.T) {
	t.Parallel()
	d, n, port := dbtest.New(t), newNames(t), freePort(t)
	proxy := startProxy(t, n, port)
	old := startServer(t, d, oldVersion, "127.0.0.2", port)
	n.set("127.0.0.2")
	eventually(t, "the proxy sends requests to the server", func() bool { code, _ := status(proxy + "/healthz"); return code == 200 })
	l := startLoad(t, proxy)

	n.set("127.0.0.3", "127.0.0.2")
	crash := startServer(t, d, newVersion, "127.0.0.3", port, "EMAIL_POLL_INTERVAL=never")
	select {
	case <-crash.exited:
	case <-time.After(15 * time.Second):
		t.Fatal("the server with a bad setting still runs")
	}
	stuck := startServer(t, d, newVersion, "127.0.0.3", port)
	stuck.answers(t, "/healthz")
	time.Sleep(time.Second)
	stuck.stop(t)
	time.Sleep(time.Second)
	l.stop(t, d).none(t)
	if len(l.updates) != 0 {
		t.Errorf("the host updated itself to %v", l.updates)
	}

	_ = old.cmd.Process.Kill()
	<-old.exited
	for i := range 40 { // from the moment it is gone
		if resp, body := do(t, "GET", proxy+"/account", browser, nil); resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, "trying again") {
			t.Fatalf("page %d with no server: %d %v %s", i, resp.StatusCode, resp.Header, body)
		}
		if resp, body := do(t, "POST", proxy+"/api/attachments", "*/*", bytes.NewReader([]byte("{}"))); resp.StatusCode != 503 || strings.Contains(body, "<") {
			t.Fatalf("API write %d with no server: %d %s", i, resp.StatusCode, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// marked builds the server with one more migration, which no older server may run beside. It takes two
// seconds, and fails until there is an attachment named "go".
func marked(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sql, overlay, bin := filepath.Join(dir, "marked.sql"), filepath.Join(dir, "overlay.json"), filepath.Join(dir, "intelligence")
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	replace, err := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(root, "internal/db/migrations", markedMigration+".sql"): sql}})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{overlay: string(replace),
		sql: "-- deploy: restart (a test)\nSELECT pg_sleep(2);\nSELECT 1 / count(*) FROM attachments WHERE name = 'go';\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-overlay", overlay, "-o", bin, "../../cmd/intelligence").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

const markedMigration = "29991231T0000_marked"

// A migration that needs the old server out of the way and fails: Docker starts the container again and
// again, but the old server steps aside only once and then goes on. When a later deploy's works, the old
// server holds no stream and answers nothing while it runs.
func TestAMigrationThatNeedsARestart(t *testing.T) {
	t.Parallel()
	d, n, port := dbtest.New(t), newNames(t), freePort(t)
	proxy := startProxy(t, n, port)
	bin := marked(t)
	t.Cleanup(func() {
		if _, err := d.Owner.Exec(context.Background(), "DELETE FROM schema_migrations WHERE version = $1", markedMigration); err != nil {
			t.Error(err)
		}
	})
	old := startServer(t, d, oldVersion, "127.0.0.2", port)
	n.set("127.0.0.2", "127.0.0.3")
	eventually(t, "the proxy sends requests to the server", func() bool { code, _ := status(proxy + "/healthz"); return code == 200 })
	l := startLoad(t, proxy)
	time.Sleep(500 * time.Millisecond)

	began := time.Now()
	var again time.Time
	for try, wait := 0, 100*time.Millisecond; try < 6; try, wait = try+1, wait*2 {
		failed := startBinary(t, bin, d, newVersion, "127.0.0.3", port)
		select {
		case <-failed.exited:
		case <-time.After(30 * time.Second):
			t.Fatal("a server whose migration fails still runs")
		}
		if try == 0 {
			old.answers(t, "/readyz")
			time.Sleep(time.Second) // for the proxy to see it
			again = time.Now()
		}
		time.Sleep(wait)
	}
	if asides := strings.Count(old.log.String(), "lead: aside"); asides != 1 {
		t.Errorf("the old server stepped aside %d times for one failing deploy", asides)
	}
	l.mu.Lock()
	failures := 0
	for _, a := range l.answers {
		if a.failure != "" && a.begin.After(again) {
			failures++
		}
	}
	l.mu.Unlock()
	t.Logf("6 starts in %v; the old server answered again within %v", time.Since(began).Round(time.Millisecond), again.Sub(began).Round(time.Millisecond))
	if failures > 0 {
		t.Errorf("%d requests failed after the first try", failures)
	}

	l.must(t, "POST", "/api/attachments", `{"name":"go","data":"aGVsbG8K"}`, nil)
	next := startBinary(t, bin, d, "cccccccccccc", "127.0.0.3", port)
	eventually(t, "the migration runs", func() bool {
		var running bool
		err := d.Owner.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND state = 'active' AND query LIKE '%pg_sleep(2)%' AND pid <> pg_backend_pid())").Scan(&running)
		return err == nil && running
	})
	migrating := time.Now()
	for time.Since(migrating) < time.Second {
		if code, body := status(old.base + "/login"); code != 503 {
			t.Fatalf("the old server answered %d %.80s while the migration runs", code, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	next.answers(t, "/readyz")
	old.stop(t)
	time.Sleep(time.Second)
	r := l.stop(t, d)
	for _, a := range l.answers {
		if strings.HasSuffix(a.kind, "stream") && a.version == oldVersion && a.end.After(migrating) {
			t.Errorf("the old server held the %s until %v into the migration", a.kind, a.end.Sub(migrating))
		}
	}
	if len(r.twice)+len(r.lost) > 0 {
		t.Errorf("writes done twice: %v; lost: %v", r.twice, r.lost)
	}
}
