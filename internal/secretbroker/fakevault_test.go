package secretbroker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeVault is `bw serve`'s Vault Management API, enough of it for the static engine: status,
// unlock, sync and item reads, as one signed-in account. It holds made-up values only.
type fakeVault struct {
	mu       sync.Mutex
	email    string
	password string
	locked   bool
	items    map[string]map[string]any
	unlocks  int
	syncs    int
	reads    int
	srv      *httptest.Server
}

func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	v := &fakeVault{email: "broker@example.com", password: "unlock-me", locked: true, items: map[string]map[string]any{}}
	v.srv = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

// item adds a login item with password, a custom field and a collection.
func (v *fakeVault) item(id, password string, fields map[string]string, collections ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var fs []map[string]any
	for k, val := range fields {
		fs = append(fs, map[string]any{"name": k, "value": val, "type": 1})
	}
	if collections == nil {
		collections = []string{}
	}
	v.items[id] = map[string]any{"object": "item", "id": id, "name": "Item " + id, "type": 1,
		"collectionIds": collections, "notes": "notes of " + id,
		"login": map[string]any{"username": "user-" + id, "password": password}, "fields": fs}
}

func (v *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "message": msg})
	}
	ok := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data}) }
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/status":
		status := "unlocked"
		if v.locked {
			status = "locked"
		}
		ok(map[string]any{"object": "template", "template": map[string]any{
			"serverUrl": "https://vault.example.com", "lastSync": "2026-12-04T00:00:00.000Z", "userEmail": v.email, "status": status}})
	case r.Method == http.MethodPost && r.URL.Path == "/unlock":
		var in struct{ Password string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Password != v.password {
			fail(http.StatusBadRequest, "Invalid master password.")
			return
		}
		v.locked = false
		v.unlocks++
		ok(map[string]any{"object": "message", "title": "Your vault is now unlocked!", "raw": "session-key"})
	case r.Method == http.MethodPost && r.URL.Path == "/sync":
		v.syncs++
		ok(map[string]any{"object": "message", "title": "Syncing complete."})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/object/item/"):
		if v.locked {
			fail(http.StatusBadRequest, "Vault is locked.")
			return
		}
		it, found := v.items[strings.TrimPrefix(r.URL.Path, "/object/item/")]
		if !found {
			fail(http.StatusNotFound, "Not found.")
			return
		}
		v.reads++
		ok(it)
	default:
		fail(http.StatusNotFound, "Not found.")
	}
}

func (v *fakeVault) engine(t *testing.T) *VaultEngine {
	t.Helper()
	e, err := NewVaultEngine(VaultConfig{URL: v.srv.URL, Account: v.email, Password: v.password})
	if err != nil {
		t.Fatal(err)
	}
	return e
}
