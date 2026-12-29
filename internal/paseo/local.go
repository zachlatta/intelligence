package paseo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Endpoint is how the daemon running from a Paseo home dir (~/.paseo) takes its owner, from that
// home's paseo.pid:
//
//   - Paseo 0.22 and later: the owner socket the lock names (ownerEndpoint), a Unix socket only
//     the daemon's user can open. A connection there is the owner's and needs no credential; the
//     TCP listener no longer takes the local credential, and the daemon removes that file.
//   - Before 0.22: the TCP listener (listen) with the local credential (local-credential).
type Endpoint struct {
	Socket string // the owner socket; when set, Addr and Token are unused
	Addr   string // the TCP listener, on loopback when the daemon listens on every interface
	Token  string // the local credential, with Addr
}

// LocalEndpoint reads the Endpoint of the daemon running from home.
func LocalEndpoint(home string) (Endpoint, error) {
	b, err := os.ReadFile(filepath.Join(home, "paseo.pid"))
	if err != nil {
		return Endpoint{}, fmt.Errorf("no running Paseo daemon found (reading paseo.pid): %w", err)
	}
	var lock struct {
		PID           int    `json:"pid"`
		Listen        string `json:"listen"`
		OwnerEndpoint string `json:"ownerEndpoint"`
		ServerID      string `json:"serverId"`
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return Endpoint{}, fmt.Errorf("paseo.pid is not a daemon lock: %w", err)
	}
	owner := lock.OwnerEndpoint
	if owner == "" && lock.Listen != "" && lock.ServerID != "" {
		owner = workerOwnerEndpoint(home, lock.PID, lock.ServerID)
	}
	if owner != "" {
		if !filepath.IsAbs(owner) {
			return Endpoint{}, fmt.Errorf("the daemon's owner endpoint %q is not a Unix socket", owner)
		}
		return Endpoint{Socket: owner}, nil
	}
	if lock.Listen == "" {
		return Endpoint{}, errors.New("paseo.pid has neither an owner endpoint nor a listen address")
	}
	host, port, err := net.SplitHostPort(lock.Listen)
	if err != nil || strings.HasPrefix(lock.Listen, "/") {
		return Endpoint{}, fmt.Errorf("the daemon listens on %q: only TCP listen addresses are supported", lock.Listen)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1" // listening on every interface: dial loopback
	}
	tok, err := os.ReadFile(filepath.Join(home, "local-credential"))
	if err != nil {
		return Endpoint{}, fmt.Errorf("paseo.pid has no owner endpoint (Paseo 0.22 and later), and reading the daemon's local credential (earlier versions): %w", err)
	}
	return Endpoint{Addr: net.JoinHostPort(host, port), Token: strings.TrimSpace(string(tok))}, nil
}

// DaemonPID is the process of the daemon running from home: its supervisor, which the daemon and
// every agent descend from.
func DaemonPID(home string) (int, error) {
	b, err := os.ReadFile(filepath.Join(home, "paseo.pid"))
	if err != nil {
		return 0, fmt.Errorf("no running Paseo daemon found (reading paseo.pid): %w", err)
	}
	var lock struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(b, &lock); err != nil || lock.PID <= 1 {
		return 0, errors.New("paseo.pid names no process")
	}
	return lock.PID, nil
}

// workerOwnerEndpoint is the owner socket a Paseo 0.22 worker published in
// worker-owner-endpoint.json, or "". An in-place upgrade from 0.21 keeps the old supervisor
// running, and it leaves ownerEndpoint out of paseo.pid; Paseo itself trusts the record only for
// that supervisor (pid) and server, while the worker that wrote it runs in this boot.
func workerOwnerEndpoint(home string, supervisor int, serverID string) string {
	b, err := os.ReadFile(filepath.Join(home, "worker-owner-endpoint.json"))
	if err != nil {
		return ""
	}
	var r struct {
		PID           *int    `json:"pid"`
		SupervisorPID *int    `json:"supervisorPid"`
		ServerID      string  `json:"serverId"`
		OwnerEndpoint string  `json:"ownerEndpoint"`
		StartedAt     string  `json:"startedAt"`
		BootID        *string `json:"bootId"`
	}
	if json.Unmarshal(b, &r) != nil || r.PID == nil || r.SupervisorPID == nil || r.OwnerEndpoint == "" || r.StartedAt == "" {
		return ""
	}
	if *r.SupervisorPID != supervisor || r.ServerID != serverID || !processRunning(*r.PID) {
		return ""
	}
	if r.BootID != nil {
		if boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil && strings.TrimSpace(string(boot)) != *r.BootID {
			return "" // written during another boot: its pid names some other process now
		}
	}
	return r.OwnerEndpoint
}

// processRunning reports whether a process with pid exists (one of another user's counts).
func processRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

// OwnerSocketURL is the URL a client dials over an owner socket: the host is only the Host header,
// which the daemon wants loopback.
const OwnerSocketURL = "ws://localhost/ws"

// LocalTarget is the daemon running from home (LocalEndpoint), for clientID.
func LocalTarget(home, clientID string) (Target, error) {
	e, err := LocalEndpoint(home)
	if err != nil {
		return Target{}, err
	}
	if e.Socket != "" {
		return Target{URL: OwnerSocketURL, Socket: e.Socket, ClientID: clientID}, nil
	}
	return Target{URL: "ws://" + e.Addr + "/ws", Token: e.Token, ClientID: clientID}, nil
}

// CreationKey is the idempotency key a workspace was created with, from the receipt the daemon
// keeps in home (the same directory as LocalTarget's): in creations/, and since Paseo 0.23 in
// paseo.db. The daemon writes the receipt and its claim on the workspace id before the workspace
// exists, so a workspace with no receipt never gets one: it was made before the daemon kept
// receipts, or opened rather than created, or the daemon has dropped its receipt (some time after
// it finished). That is "" with no error.
//
// The files are looked at first, as a key never changes and Paseo renames them only after paseo.db
// has them: a move between the two looks loses nothing.
func CreationKey(home, workspaceID string) (string, error) {
	var id bytes.Buffer
	enc := json.NewEncoder(&id) // as the daemon's JSON.stringify: no HTML escaping
	enc.SetEscapeHTML(false)
	if err := enc.Encode([]string{"workspace", workspaceID}); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(id.Bytes(), []byte("\n")))
	claim := hex.EncodeToString(sum[:])
	receipt, fileErr := creationReceiptFile(filepath.Join(home, "creations"), claim)
	if fileErr != nil && !errors.Is(fileErr, fs.ErrNotExist) {
		return "", fmt.Errorf("workspace %s: %w", workspaceID, fileErr)
	}
	if receipt == nil {
		var err error
		if receipt, err = creationReceiptRow(home, claim); err != nil {
			return "", fmt.Errorf("workspace %s: its creation receipt: %w", workspaceID, err)
		}
	}
	if receipt == nil {
		if fileErr != nil {
			return "", fmt.Errorf("workspace %s: %w", workspaceID, fileErr)
		}
		return "", nil
	}
	var snapshot struct {
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if err := json.Unmarshal(receipt, &snapshot); err != nil {
		return "", fmt.Errorf("workspace %s: its creation receipt: %w", workspaceID, err)
	}
	return snapshot.IdempotencyKey, nil
}

// creationReceiptFile is the snapshot in the receipt that holds claim in dir, or nil with no
// error when nothing claims it.
func creationReceiptFile(dir, claim string) ([]byte, error) {
	identity, err := os.ReadFile(filepath.Join(dir, claim+".claim"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(string(identity))
	if name == "" || strings.ContainsAny(name, `/\.`) {
		return nil, errors.New("a bad creation claim")
	}
	b, err := os.ReadFile(filepath.Join(dir, name+".json"))
	if err != nil {
		return nil, fmt.Errorf("its creation receipt: %w", err)
	}
	var receipt struct {
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if err := json.Unmarshal(b, &receipt); err != nil {
		return nil, fmt.Errorf("its creation receipt: %w", err)
	}
	if receipt.Snapshot == nil {
		return []byte("{}"), nil
	}
	return receipt.Snapshot, nil
}

// creationReceiptRow is creationReceiptFile from paseo.db: nil with no error also when Paseo has
// not moved its receipts there.
func creationReceiptRow(home, claim string) ([]byte, error) {
	var snapshot []byte
	_, err := readDatabase(home, func(ctx context.Context, db *sql.DB) error {
		snapshot = nil
		moved, err := storeMoved(ctx, db, "creation_store_meta")
		if err != nil || !moved {
			return err
		}
		err = db.QueryRowContext(ctx, `SELECT r.snapshot_json FROM creation_claims c
			JOIN creation_receipts r ON r.identity = c.identity WHERE c.claim_hash = ?`, claim).Scan(&snapshot)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return snapshot, err
}

// CreatedInApp reports whether a creation's idempotency key is one the Paseo app (desktop, web or
// mobile) makes: its composer keys each draft "draft_<message id>". The CLI, MCP tools and
// Intelligence's commands use other keys.
func CreatedInApp(key string) bool { return strings.HasPrefix(key, "draft_") }
