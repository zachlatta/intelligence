package devbox_test

// A fake Hetzner Robot webservice and a fake box (Rescue, dropbear, the booted OS) for the Robot
// provider's tests. Every fixture is synthetic: documentation IP addresses (RFC 5737), made-up
// product ids, keys generated per test. Nothing here reaches a real service.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	deploydevbox "github.com/zachlatta/intelligence/deploy/devbox"
	"github.com/zachlatta/intelligence/internal/devbox"
)

const (
	robotUser = "devboxes-test-user"
	robotPass = "robot-password-not-real"
)

type product struct {
	ID          int      `json:"id"`
	Name        string   `json:"name"`
	Description []string `json:"description"`
	CPU         string   `json:"cpu"`
	Benchmark   int      `json:"cpu_benchmark"`
	MemoryGB    int      `json:"memory_size"`
	HDDSize     int      `json:"hdd_size"`
	HDDText     string   `json:"hdd_text"`
	HDDCount    int      `json:"hdd_count"`
	Datacenter  string   `json:"datacenter"`
	Price       string   `json:"price"`
	PriceVAT    string   `json:"price_vat"`
	Hourly      *string  `json:"price_hourly"`
	HourlyVAT   *string  `json:"price_hourly_vat"`
	Setup       string   `json:"price_setup"`
}

func str(s string) *string { return &s }

// nvme builds an hourly-billed NVMe listing; hourly is the net EUR price, VAT is 19% on top.
func nvme(id int, cpu string, ramGB int, hourly float64, dc string, bench int) product {
	return product{
		ID: id, Name: "SB-" + strconv.Itoa(id), CPU: cpu, Benchmark: bench, MemoryGB: ramGB,
		Description: []string{cpu, fmt.Sprintf("%d GB DDR4", ramGB), "2x SSD M.2 NVMe 512 GB"},
		HDDSize:     512, HDDText: "NVMe", HDDCount: 2, Datacenter: dc,
		Price: fmt.Sprintf("%.4f", hourly*730), PriceVAT: fmt.Sprintf("%.4f", hourly*730*1.19),
		Hourly: str(fmt.Sprintf("%.4f", hourly)), HourlyVAT: str(fmt.Sprintf("%.4f", hourly*1.19)),
		Setup: "0.0000",
	}
}

type robotReq struct {
	Method, Path string
	Form         url.Values
}

type fakeServer struct {
	Number    int
	IP        string
	Name      string
	Status    string
	Cancelled bool
	ProductID int
}

type fakeRobot struct {
	t   *testing.T
	srv *httptest.Server
	box *fakeBox

	mu           sync.Mutex
	products     map[int]product
	soldOnOrder  map[int]bool // listed, but the order finds it gone
	orderErr     map[int]int  // listing -> the status its order is refused with
	reqs         []robotReq
	keys         map[string]string // fingerprint -> public key line
	txs          map[string]*fakeTx
	servers      map[int]*fakeServer
	nextServer   int
	readyAfter   int // transaction polls before ready
	rescueActive map[int][]string
	// Host keys, as Robot reports them (live, 2026-12-02): a ready market order carries the host
	// keys of the Rescue the server is delivered in; Rescue activation answers "host_key": [].
	noOrderHostKeys        bool   // the ready order carries no host keys
	rescueHostOnActivation bool   // POST and GET /boot/{n}/rescue report the keys of the Rescue to boot
	noRescueHost           bool   // GET /boot/{n}/rescue/last never reports host keys either
	rescueHostShape        string // how one host_key entry is shaped; see hostKeyJSON
	staleLastRescue        bool   // GET /boot/{n}/rescue/last describes another key's activation
	rescueReadErr          string // GET /boot/{n}/rescue and /last fail with this 403 code
	// resetLag: a hardware reset lands only after this many GET /boot reads; until then the old
	// system keeps answering, the activation stays armed and /last describes the Rescue before.
	resetLag      int
	pending       map[int]int          // server -> GET /boot reads left before its reset lands
	rescueBooted  map[int]bootedRescue // server -> the Rescue last booted
	cancelErr     map[int]string       // server -> error code on cancellation
	productGetErr int                  // status for GET product/{id}
	// listMarket, if set, runs before the auction is listed, with nothing locked; false answers 503.
	listMarket func(r *http.Request) bool
}

// bootedRescue is one Rescue boot: the keys its activation authorized and its host key.
type bootedRescue struct {
	keys []string
	host ssh.PublicKey
}

type fakeTx struct {
	ID       string
	Status   string
	polls    int
	server   int
	product  product
	test     bool
	keys     []string
	addons   []string
	hasComnt bool
}

func newFakeRobot(t *testing.T, box *fakeBox, products ...product) *fakeRobot {
	f := &fakeRobot{t: t, box: box, products: map[int]product{}, soldOnOrder: map[int]bool{},
		keys: map[string]string{}, txs: map[string]*fakeTx{}, servers: map[int]*fakeServer{},
		nextServer: 2300100, readyAfter: 2, rescueActive: map[int][]string{}, rescueBooted: map[int]bootedRescue{}, pending: map[int]int{}, cancelErr: map[int]string{}}
	for _, p := range products {
		f.products[p.ID] = p
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// with runs fn holding the fake's lock (tests touch its state between requests).
func (f *fakeRobot) with(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeRobot) keyCount() (n int) {
	f.with(func() { n = len(f.keys) })
	return n
}

func (f *fakeRobot) cancelled(n int) (c bool) {
	f.with(func() { c = f.servers[n] != nil && f.servers[n].Cancelled })
	return c
}

func (b *fakeBox) stateOf(ip string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state[ip]
}

func (f *fakeRobot) client() *devbox.RobotClient {
	return &devbox.RobotClient{BaseURL: f.srv.URL, User: robotUser, Password: robotPass}
}

func (f *fakeRobot) requests() []robotReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]robotReq(nil), f.reqs...)
}

// calls lists "METHOD /path" for every request, polls of one transaction collapsed into one.
func (f *fakeRobot) calls() []string {
	var out []string
	for _, r := range f.requests() {
		c := r.Method + " " + r.Path
		if len(out) > 0 && out[len(out)-1] == c && r.Method == http.MethodGet {
			continue
		}
		out = append(out, c)
	}
	return out
}

func robotErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"status": status, "code": code, "message": "fake " + code}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeRobot) serve(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok || u != robotUser || p != robotPass {
		robotErr(w, http.StatusUnauthorized, "UNAUTHORIZED")
		return
	}
	if r.Method == http.MethodPost && r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		robotErr(w, http.StatusBadRequest, "INVALID_INPUT")
		return
	}
	_ = r.ParseForm()
	f.mu.Lock()
	list := f.listMarket
	f.mu.Unlock()
	if list != nil && r.URL.Path == "/order/server_market/product" && !list(r) {
		robotErr(w, http.StatusServiceUnavailable, "MAINTENANCE")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, robotReq{r.Method, r.URL.Path, r.PostForm})
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/order/server_market/product":
		var list []map[string]product
		for _, p := range f.products {
			list = append(list, map[string]product{"product": p})
		}
		writeJSON(w, 200, list)
	case r.Method == http.MethodGet && len(parts) == 4 && parts[2] == "product":
		if f.productGetErr != 0 {
			robotErr(w, f.productGetErr, "INTERNAL_ERROR")
			return
		}
		id, _ := strconv.Atoi(parts[3])
		p, ok := f.products[id]
		if !ok {
			robotErr(w, 404, "NOT_FOUND")
			return
		}
		writeJSON(w, 200, map[string]product{"product": p})
	case r.Method == http.MethodPost && r.URL.Path == "/order/server_market/transaction":
		id, _ := strconv.Atoi(r.PostForm.Get("product_id"))
		p, ok := f.products[id]
		if !ok || f.soldOnOrder[id] {
			delete(f.products, id)
			robotErr(w, 404, "NOT_FOUND")
			return
		}
		if status := f.orderErr[id]; status != 0 {
			robotErr(w, status, strings.ToUpper(strings.ReplaceAll(http.StatusText(status), " ", "_")))
			return
		}
		for _, fp := range r.PostForm["authorized_key[]"] {
			if _, ok := f.keys[fp]; !ok {
				robotErr(w, 400, "INVALID_INPUT")
				return
			}
		}
		tx := &fakeTx{ID: fmt.Sprintf("B20261129-%d", len(f.txs)+1), Status: "in process", product: p,
			test: r.PostForm.Get("test") == "true", keys: r.PostForm["authorized_key[]"],
			addons: r.PostForm["addon[]"], hasComnt: r.PostForm.Has("comment")}
		f.txs[tx.ID] = tx
		if !tx.test {
			delete(f.products, id)
		}
		writeJSON(w, 201, map[string]any{"transaction": f.txJSON(tx)})
	case r.Method == http.MethodGet && len(parts) == 4 && parts[2] == "transaction":
		tx, ok := f.txs[parts[3]]
		if !ok {
			robotErr(w, 404, "NOT_FOUND")
			return
		}
		tx.polls++
		if tx.Status == "in process" && !tx.test && tx.polls >= f.readyAfter {
			f.nextServer++
			n := f.nextServer
			ip := fmt.Sprintf("203.0.113.%d", n%250+1)
			f.servers[n] = &fakeServer{Number: n, IP: ip, Status: "ready", ProductID: tx.product.ID}
			tx.server, tx.Status = n, "ready"
			f.box.deliver(ip, tx.keys)
			f.rescueBooted[n] = bootedRescue{tx.keys, f.box.hostKey()}
		}
		writeJSON(w, 200, map[string]any{"transaction": f.txJSON(tx)})
	case r.Method == http.MethodPost && r.URL.Path == "/key":
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.PostForm.Get("data")))
		if err != nil || r.PostForm.Get("name") == "" {
			robotErr(w, 400, "INVALID_INPUT")
			return
		}
		fp := ssh.FingerprintLegacyMD5(pub)
		f.keys[fp] = r.PostForm.Get("data")
		writeJSON(w, 201, map[string]any{"key": map[string]any{"name": r.PostForm.Get("name"), "fingerprint": fp, "type": "ED25519", "size": 256}})
	case r.Method == http.MethodDelete && len(parts) == 2 && parts[0] == "key":
		if _, ok := f.keys[parts[1]]; !ok {
			robotErr(w, 404, "NOT_FOUND")
			return
		}
		delete(f.keys, parts[1])
		w.WriteHeader(200)
	case r.URL.Path == "/server" && r.Method == http.MethodGet:
		var list []map[string]any
		for _, s := range f.servers {
			list = append(list, map[string]any{"server": f.serverJSON(s)})
		}
		if len(list) == 0 {
			robotErr(w, 404, "NOT_FOUND")
			return
		}
		writeJSON(w, 200, list)
	case len(parts) == 2 && parts[0] == "server":
		s := f.server(parts[1])
		if s == nil {
			robotErr(w, 404, "SERVER_NOT_FOUND")
			return
		}
		if r.Method == http.MethodPost {
			s.Name = r.PostForm.Get("server_name")
		}
		writeJSON(w, 200, map[string]any{"server": f.serverJSON(s)})
	case len(parts) == 3 && parts[0] == "server" && parts[2] == "cancellation":
		s := f.server(parts[1])
		if s == nil {
			robotErr(w, 404, "SERVER_NOT_FOUND")
			return
		}
		if r.Method == http.MethodPost {
			if code := f.cancelErr[s.Number]; code != "" {
				robotErr(w, 500, code)
				return
			}
			if s.Cancelled {
				robotErr(w, 409, "CONFLICT")
				return
			}
			s.Cancelled = true
			f.box.power(s.IP, "off")
		}
		writeJSON(w, 200, map[string]any{"cancellation": map[string]any{"server_number": s.Number, "cancelled": s.Cancelled,
			"cancellation_date": "2026-11-29", "reserved": false, "reservation_possible": false}})
	case len(parts) == 3 && parts[0] == "boot" && parts[2] == "rescue" && r.Method == http.MethodPost:
		s := f.server(parts[1])
		if s == nil || s.Cancelled {
			robotErr(w, 404, "SERVER_NOT_FOUND")
			return
		}
		if r.PostForm.Get("os") != "linux" {
			robotErr(w, 400, "INVALID_INPUT")
			return
		}
		f.rescueActive[s.Number] = r.PostForm["authorized_key[]"]
		var hostKeys []any
		if f.rescueHostOnActivation {
			hostKeys = f.hostKeyJSON(f.box.hostKey())
		}
		writeJSON(w, 200, f.rescueJSON(s, true, r.PostForm["authorized_key[]"], hostKeys))
	case len(parts) >= 3 && parts[0] == "boot" && parts[2] == "rescue" && r.Method == http.MethodGet:
		s := f.server(parts[1])
		if s == nil || s.Cancelled {
			robotErr(w, 404, "SERVER_NOT_FOUND")
			return
		}
		if f.rescueReadErr != "" {
			robotErr(w, 403, f.rescueReadErr)
			return
		}
		if f.pending[s.Number] > 0 {
			if f.pending[s.Number]--; f.pending[s.Number] == 0 {
				f.land(s)
			}
		}
		if len(parts) == 3 {
			keys, active := f.rescueActive[s.Number]
			var hostKeys []any
			if active && f.rescueHostOnActivation {
				hostKeys = f.hostKeyJSON(f.box.hostKey())
			}
			writeJSON(w, 200, f.rescueJSON(s, active, keys, hostKeys))
			return
		}
		last, booted := f.rescueBooted[s.Number]
		if f.staleLastRescue {
			last.keys = []string{"00:11:22:33:44:55:66:77:88:99:aa:bb:cc:dd:ee:ff"}
		}
		var hostKeys []any
		if booted && !f.noRescueHost {
			hostKeys = f.hostKeyJSON(last.host)
		}
		writeJSON(w, 200, f.rescueJSON(s, false, last.keys, hostKeys))
	case len(parts) == 2 && parts[0] == "reset" && r.Method == http.MethodPost:
		s := f.server(parts[1])
		if s == nil {
			robotErr(w, 404, "SERVER_NOT_FOUND")
			return
		}
		if r.PostForm.Get("type") != "hw" {
			robotErr(w, 400, "INVALID_INPUT")
			return
		}
		if f.resetLag > 0 {
			f.pending[s.Number] = f.resetLag
		} else {
			f.land(s)
		}
		writeJSON(w, 200, map[string]any{"reset": map[string]any{"server_ip": s.IP, "type": "hw"}})
	default:
		robotErr(w, 404, "NOT_FOUND")
	}
}

// land completes a hardware reset: into an armed Rescue (consuming the activation) or the OS.
func (f *fakeRobot) land(s *fakeServer) {
	if keys, ok := f.rescueActive[s.Number]; ok {
		delete(f.rescueActive, s.Number)
		f.box.bootRescue(s.IP, keys)
		f.rescueBooted[s.Number] = bootedRescue{keys, f.box.hostKey()}
		return
	}
	f.box.power(s.IP, "os")
}

func (f *fakeRobot) server(num string) *fakeServer {
	n, _ := strconv.Atoi(num)
	return f.servers[n]
}

func (f *fakeRobot) serverJSON(s *fakeServer) map[string]any {
	return map[string]any{"server_number": s.Number, "server_ip": s.IP, "server_name": s.Name, "status": s.Status,
		"cancelled": s.Cancelled, "product": "SB", "dc": "FSN1-DC14"}
}

// keyRefs is authorized_key as Robot reports it: {"key": {...}} entries with colon MD5 fingerprints.
func keyRefs(fps []string) []any {
	out := []any{}
	for _, fp := range fps {
		out = append(out, map[string]any{"key": map[string]any{"name": "devbox-rescue", "fingerprint": fp, "type": "ED25519", "size": 256}})
	}
	return out
}

func (f *fakeRobot) txJSON(tx *fakeTx) map[string]any {
	m := map[string]any{"id": tx.ID, "status": tx.Status, "server_number": nil, "server_ip": nil,
		"authorized_key": keyRefs(tx.keys), "host_key": []any{}, "comment": nil,
		"product": map[string]any{"id": tx.product.ID, "name": tx.product.Name, "dist": "Rescue system"}}
	if tx.server != 0 {
		m["server_number"] = tx.server
		m["server_ip"] = f.servers[tx.server].IP
		if b, ok := f.rescueBooted[tx.server]; ok && !f.noOrderHostKeys {
			m["host_key"] = f.hostKeyJSON(b.host)
		}
	}
	return m
}

// rescueJSON is a /boot/{n}/rescue response with the fields in Robot's docs (output table and
// examples); its key entries have the shape a real ready order's do.
func (f *fakeRobot) rescueJSON(s *fakeServer, active bool, authorized []string, hostKeys []any) map[string]any {
	if hostKeys == nil {
		hostKeys = []any{}
	}
	return map[string]any{"rescue": map[string]any{"server_ip": s.IP, "server_ipv6_net": "2001:db8::", "server_number": s.Number,
		"os": "linux", "arch": 64, "active": active, "password": nil, "authorized_key": keyRefs(authorized), "host_key": hostKeys}}
}

// hostKeyJSON is a Rescue's host keys as Robot reports them. By default it is the live shape (a
// ready order, 2026-12-02): {"key": {"fingerprint", "type", "size"}} entries whose fingerprint is
// OpenSSH's SHA256 as unpadded base64 without "SHA256:", the box's ED25519 key beside ECDSA and
// RSA keys the fake box does not serve. f.rescueHostShape varies it: "md5" is the docs' old colon
// MD5 example, "flat" drops the {"key"} wrapper, "data" carries an OpenSSH public key line and
// "prefixed" a "SHA256:" fingerprint.
func (f *fakeRobot) hostKeyJSON(pub ssh.PublicKey) []any {
	sha := strings.TrimPrefix(ssh.FingerprintSHA256(pub), "SHA256:")
	switch f.rescueHostShape {
	case "md5":
		return []any{map[string]any{"key": map[string]any{"fingerprint": ssh.FingerprintLegacyMD5(pub), "type": "ED25519", "size": 256}}}
	case "flat":
		return []any{map[string]any{"fingerprint": sha, "type": "ED25519", "size": 256}}
	case "data":
		return []any{map[string]any{"key": map[string]any{"type": "ED25519", "size": 256, "data": authLine(pub)}}}
	case "prefixed":
		return []any{map[string]any{"key": map[string]any{"fingerprint": ssh.FingerprintSHA256(pub), "type": "ED25519", "size": 256}}}
	}
	other := func(typ string, size int) any {
		k := strings.TrimPrefix(ssh.FingerprintSHA256(newSigner(f.t).PublicKey()), "SHA256:")
		return map[string]any{"key": map[string]any{"fingerprint": k, "type": typ, "size": size}}
	}
	return []any{other("ECDSA", 256), map[string]any{"key": map[string]any{"fingerprint": sha, "type": "ED25519", "size": 256}}, other("RSA", 3072)}
}

// fakeBox simulates the servers' consoles: Rescue (pinned by the host key Robot reports), the
// initramfs dropbear (pinned by the host key the installer printed) and the booted OS.
type fakeBox struct {
	t           *testing.T
	rescueKey   ssh.Signer
	dropbearKey ssh.Signer

	mu         sync.Mutex
	state      map[string]string   // ip -> off | os | rescue | dropbear
	rescueAuth map[string][]string // ip -> authorized fingerprints in Rescue
	files      map[string][]byte   // what was written in Rescue
	overlay    map[string][]byte
	overlayHdr map[string]*tar.Header
	commands   []string
	installCmd string
	wipeCmd    string
	installed  map[string]bool
	unlockKey  string
	passphrase []byte
	stdins     [][]byte // every stdin buffer the provider passed, kept to check it was zeroed
	unlocks    int
	unpinned   int  // SSH attempts on Rescue with no pinned host key
	rotate     bool // every Rescue boot makes new host keys, as Hetzner's does
	boots      int  // Rescue boots so far, the delivery included
	installOn  int  // the Rescue boot the installer ran in
	failUnlock int  // refuse this many unlock attempts (box still booting)
	// notPrompting: cryptroot-unlock's stderr for each early attempt that reaches dropbear before
	// cryptsetup asks for the passphrase (it exits 1 with these)
	notPrompting []string
	// answerLate: cryptroot-unlock's stderr for each attempt that reached the prompt and sent the
	// passphrase but gave up waiting for cryptsetup's answer (it exits 1 with these)
	answerLate []string
	// hangUnlock: once notPrompting is used up, every unlock attempt hangs until the caller's
	// context ends and returns its error, as SSHExecutor does when the deadline cuts a session
	hangUnlock   bool
	refuseUnlock bool // cryptroot-unlock rejects every passphrase
	// refuseStderr replaces cryptroot-unlock's stderr when it refuses ("" keeps "bad password")
	refuseStderr string

	installFail    bool
	installStarted chan struct{} // closed when the installer starts, if set
	installGate    chan struct{} // the installer blocks until closed, if set
	wipeJSON       string
	wipeExit       int
	wipeDelay      chan struct{} // if set, the wipe blocks until closed

	diagnosis       string // what devbox-diagnose prints
	diagnoseStdin   []byte
	diagnoseErr     error
	diagnoseCopyErr error
	diagnoseHangs   bool
}

func newFakeBox(t *testing.T) *fakeBox {
	return &fakeBox{t: t, rescueKey: newSigner(t), dropbearKey: newSigner(t),
		state: map[string]string{}, rescueAuth: map[string][]string{}, files: map[string][]byte{},
		overlay: map[string][]byte{}, overlayHdr: map[string]*tar.Header{}, installed: map[string]bool{},
		wipeJSON: `{"ok":true,"action":"wipe","wipe_method":"nvme_user","disks":[` +
			`{"device":"/dev/nvme0n1","method":"nvme_crypto","verified":true},` +
			`{"device":"/dev/nvme1n1","method":"nvme_user","verified":true}]}`}
}

func newSigner(t *testing.T) ssh.Signer {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func authLine(k ssh.PublicKey) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) }

func (b *fakeBox) deliver(ip string, keys []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state[ip] = "rescue" // auction servers arrive in Rescue
	b.boots++
	if b.rotate {
		b.rescueKey = newSigner(b.t)
	}
	b.rescueAuth[ip] = keys
}

func (b *fakeBox) bootRescue(ip string, keys []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state[ip] = "rescue"
	b.rescueAuth[ip] = keys
	b.boots++
	if b.rotate {
		b.rescueKey = newSigner(b.t)
	}
}

// hostKey reads under the lock: a rotating box replaces its key on every Rescue boot.
func (b *fakeBox) hostKey() ssh.PublicKey {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rescueKey.PublicKey()
}

func (b *fakeBox) power(ip, state string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state[ip] = state
}

var errConnRefused = errors.New("dial tcp: connection refused")

func (b *fakeBox) Run(ctx context.Context, t devbox.SSHTarget, cmd string, stdin []byte) ([]byte, error) {
	ip, port, _ := strings.Cut(t.Addr, ":")
	if port != "22" {
		return nil, fmt.Errorf("unexpected port %q", port)
	}
	b.mu.Lock()
	b.stdins = append(b.stdins, stdin)
	state := b.state[ip]
	b.mu.Unlock()
	switch state {
	case "rescue":
		return b.rescue(ctx, ip, t, cmd, stdin)
	case "dropbear":
		return b.dropbear(ctx, ip, t, cmd, stdin)
	default:
		return nil, errConnRefused
	}
}

func (b *fakeBox) rescue(ctx context.Context, ip string, t devbox.SSHTarget, cmd string, stdin []byte) ([]byte, error) {
	if len(t.HostKeys) == 0 {
		b.mu.Lock()
		b.unpinned++
		b.mu.Unlock()
	}
	if err := devbox.CheckHostKey(t.HostKeys, b.hostKey()); err != nil && !t.AcceptAnyHostKey {
		return nil, err
	}
	b.mu.Lock()
	authorized := false
	for _, fp := range b.rescueAuth[ip] {
		if t.Signer != nil && fp == ssh.FingerprintLegacyMD5(t.Signer.PublicKey()) {
			authorized = true
		}
	}
	b.commands = append(b.commands, cmd)
	b.mu.Unlock()
	if t.User != "root" || !authorized {
		return nil, errors.New("ssh: unable to authenticate")
	}
	switch {
	case strings.HasPrefix(cmd, "umask 077 && cat > /root/devbox-install "):
		b.write("devbox-install", stdin)
		return nil, nil
	case strings.HasPrefix(cmd, "umask 077 && cat > /root/devbox-unlock "):
		b.write("devbox-unlock", stdin)
		return nil, nil
	case strings.HasPrefix(cmd, "umask 077 && cat > /root/devbox-wipe "):
		b.write("devbox-wipe", stdin)
		return nil, nil
	case strings.HasPrefix(cmd, "umask 077 && cat > /root/devbox-diagnose "):
		b.write("devbox-diagnose", stdin)
		return nil, b.diagnoseCopyErr
	case strings.HasPrefix(cmd, "timeout ") && strings.HasSuffix(cmd, " /root/devbox-diagnose"):
		if b.diagnoseHangs {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.diagnoseStdin = append([]byte(nil), stdin...)
		return []byte(b.diagnosis), b.diagnoseErr
	case strings.Contains(cmd, "tar -x"):
		tr := tar.NewReader(bytes.NewReader(stdin))
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			data, _ := io.ReadAll(tr)
			b.mu.Lock()
			b.overlay[h.Name] = data
			b.overlayHdr[h.Name] = h
			b.mu.Unlock()
		}
		return nil, nil
	case strings.HasPrefix(cmd, "/root/devbox-install "):
		return b.install(ip, cmd, stdin)
	case strings.HasPrefix(cmd, "/root/devbox-wipe "):
		b.mu.Lock()
		b.wipeCmd = cmd
		delay := b.wipeDelay
		out, code := b.wipeJSON, b.wipeExit
		b.mu.Unlock()
		if delay != nil {
			select {
			case <-delay:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if code != 0 {
			return []byte(out + "\n"), &devbox.ExitError{Status: code}
		}
		return []byte(out + "\n"), nil
	case cmd == "reboot":
		b.mu.Lock()
		if b.installed[ip] {
			b.state[ip] = "dropbear"
		} else {
			b.state[ip] = "off"
		}
		b.mu.Unlock()
		return nil, errors.New("ssh: connection lost")
	case cmd == "true":
		return nil, nil
	}
	return nil, fmt.Errorf("fake rescue: unexpected command %q", cmd)
}

func (b *fakeBox) write(name string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.files[name] = append([]byte(nil), data...)
}

func (b *fakeBox) install(ip, cmd string, stdin []byte) ([]byte, error) {
	b.mu.Lock()
	started, gate := b.installStarted, b.installGate
	b.installStarted = nil
	b.mu.Unlock()
	if started != nil {
		close(started)
	}
	if gate != nil {
		<-gate
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.installCmd = cmd
	b.installOn = b.boots
	if !bytes.Equal(b.files["devbox-install"], deploydevbox.InstallScript) ||
		!bytes.Equal(b.files["devbox-unlock"], deploydevbox.UnlockScript) {
		return nil, &devbox.ExitError{Status: 127}
	}
	pass := bytes.TrimSuffix(stdin, []byte("\n"))
	if len(stdin) != 65 || stdin[64] != '\n' || !isHex(pass) {
		return nil, &devbox.ExitError{Status: 1}
	}
	b.passphrase = append([]byte(nil), pass...)
	if b.installFail {
		return []byte(`{"ok":false}`), &devbox.ExitError{Status: 1}
	}
	args := shellWords(cmd)
	b.unlockKey = flagValue(args, "--unlock-key")
	sha := flagValue(args, "--image-sha256")
	b.installed[ip] = true
	out := fmt.Sprintf(`{"ok":true,"hostname":%q,"disks":["/dev/nvme0n1","/dev/nvme1n1"],"raid":true,"image_sha256":%q,`+
		`"dropbear_host_key":%q,"ssh_host_key":%q}`, flagValue(args, "--hostname"), sha,
		authLine(b.dropbearKey.PublicKey()), authLine(newSigner(b.t).PublicKey()))
	return []byte(out + "\n"), nil
}

func (b *fakeBox) dropbear(ctx context.Context, ip string, t devbox.SSHTarget, cmd string, stdin []byte) ([]byte, error) {
	if err := devbox.CheckHostKey(t.HostKeys, b.dropbearKey.PublicKey()); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.hangUnlock && len(b.notPrompting) == 0 {
		b.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer b.mu.Unlock()
	b.commands = append(b.commands, "dropbear: "+cmd)
	if t.User != "root" || t.Signer == nil || authLine(t.Signer.PublicKey()) != strings.Join(strings.Fields(b.unlockKey)[:2], " ") {
		return nil, errors.New("ssh: unable to authenticate")
	}
	if b.failUnlock > 0 {
		b.failUnlock--
		return nil, errConnRefused
	}
	if len(b.notPrompting) > 0 {
		msg := b.notPrompting[0]
		b.notPrompting = b.notPrompting[1:]
		return nil, &devbox.ExitError{Status: 1, Stderr: msg}
	}
	if len(b.answerLate) > 0 {
		msg := b.answerLate[0]
		b.answerLate = b.answerLate[1:]
		return []byte("Please unlock disk cryptroot\n"), &devbox.ExitError{Status: 1, Stderr: msg}
	}
	b.unlocks++
	if b.refuseUnlock {
		stderr := b.refuseStderr
		if stderr == "" {
			stderr = "cryptsetup: cryptsetup failed, bad password or options?\n"
		}
		return []byte("Please unlock disk cryptroot\n"), &devbox.ExitError{Status: 1, Stderr: stderr}
	}
	if !bytes.Equal(stdin, b.passphrase) {
		return []byte("cryptsetup: cryptroot: bad passphrase"), &devbox.ExitError{Status: 1}
	}
	b.state[ip] = "os"
	return []byte("cryptsetup: cryptroot set up successfully\n"), nil
}

func isHex(b []byte) bool {
	for _, c := range b {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return len(b) > 0
}

// shellWords splits a command the provider built, undoing its single quoting.
func shellWords(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote, have := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote && c == '\'':
			inQuote = false
		case inQuote:
			cur.WriteByte(c)
		case c == '\'':
			inQuote, have = true, true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			have = true
		case c == ' ':
			if have || cur.Len() > 0 {
				out = append(out, cur.String())
			}
			cur.Reset()
			have = false
		default:
			cur.WriteByte(c)
			have = true
		}
	}
	if have || cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func flagValue(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// allZero reports whether every buffer the provider handed the box has been zeroed.
func (b *fakeBox) secretBuffersZeroed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.stdins {
		if bytes.Contains(s, b.passphrase) && len(b.passphrase) > 0 {
			return false
		}
	}
	return true
}
