package secretbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Value is a secret's value. It prints, logs and marshals as a placeholder; Reveal returns it, for
// the one response that delivers it.
type Value struct{ s string }

// Reveal is the only way to the value: call it where the value is handed over.
func (v Value) Reveal() string { return v.s }

func (v Value) String() string   { return "[secret value]" }
func (v Value) GoString() string { return "secretbroker.Value{[secret value]}" }

// LogValue keeps the value out of structured logs.
func (v Value) LogValue() slog.Value { return slog.StringValue(v.String()) }

// MarshalText keeps the value out of JSON and other text encodings by accident.
func (v Value) MarshalText() ([]byte, error) { return []byte(v.String()), nil }

// Item is a catalog entry, as an engine reads it: where the value is, never the value.
type Item struct {
	Name        string
	VaultItemID string
	Field       string
}

// Engine reads a catalog entry's value. The static engine reads a Vaultwarden item; later engines
// mint upstream credentials.
type Engine interface {
	Fetch(ctx context.Context, it Item) (Value, error)
}

// Engine refusals. None carries a value, a password or the vault's account.
var (
	ErrVaultAccount = errors.New("the vault is signed in as another account than BROKER_VAULTWARDEN_ACCOUNT")
	ErrVaultLocked  = errors.New("the vault would not unlock with BROKER_VAULTWARDEN_PASSWORD")
	ErrVaultSignIn  = errors.New("the vault is not signed in: run bw login as the broker's account before bw serve")
	ErrVaultItem    = errors.New("the vault has no such item, field or collection for this catalog entry")
)

// SyncEvery is how often the static engine pulls the vault's changes (bw sync).
const SyncEvery = time.Hour

// statusEvery is how long the engine trusts that the vault is unlocked as the right account.
const statusEvery = 5 * time.Minute

// VaultConfig is how the static engine reaches Vaultwarden: through `bw serve` on loopback (the
// Vault Management API), signed in as the broker's own account, which sees only the run-secrets
// collection. From the environment: BROKER_VAULTWARDEN_URL, BROKER_VAULTWARDEN_ACCOUNT,
// BROKER_VAULTWARDEN_PASSWORD (or _FILE) and BROKER_VAULTWARDEN_COLLECTION.
type VaultConfig struct {
	URL        string // bw serve, on loopback: http://127.0.0.1:8087
	Account    string // the account bw serve must be signed in as
	Password   string // its master password, to unlock
	Collection string // when set, only items in this collection are read
	HTTP       *http.Client
}

// VaultEngine is the static engine: it reads catalog entries' Vaultwarden items through bw serve.
type VaultEngine struct {
	cfg  VaultConfig
	base *url.URL
	now  func() time.Time

	mu       sync.Mutex
	okUntil  time.Time // unlocked as the right account until then
	lastSync time.Time
}

// NewVaultEngine checks cfg: bw serve must be on loopback, since it answers anyone who reaches it.
func NewVaultEngine(cfg VaultConfig) (*VaultEngine, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, errors.New("BROKER_VAULTWARDEN_URL must be bw serve's http:// address on loopback, like http://127.0.0.1:8087")
	}
	if h := u.Hostname(); h != "localhost" {
		if ip := net.ParseIP(h); ip == nil || !ip.IsLoopback() {
			return nil, errors.New("BROKER_VAULTWARDEN_URL must be on loopback: bw serve answers anyone who reaches it")
		}
	}
	if strings.TrimSpace(cfg.Account) == "" || cfg.Password == "" {
		return nil, errors.New("the static engine needs BROKER_VAULTWARDEN_ACCOUNT and BROKER_VAULTWARDEN_PASSWORD")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	return &VaultEngine{cfg: cfg, base: u, now: time.Now}, nil
}

// envelope wraps every bw serve answer: success false carries bw's message, never a value.
type envelope struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *VaultEngine) call(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base.JoinPath(path).String(), rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.cfg.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bw serve: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var env envelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return nil, fmt.Errorf("bw serve %s %s: status %d, unreadable answer", method, path, resp.StatusCode)
	}
	if !env.Success || resp.StatusCode >= 300 {
		return nil, &vaultError{status: resp.StatusCode, msg: env.Message}
	}
	return env.Data, nil
}

// vaultError is bw serve's refusal. Its message is bw's own ("Not found.", "Vault is locked."),
// never a value.
type vaultError struct {
	status int
	msg    string
}

func (e *vaultError) Error() string { return fmt.Sprintf("bw serve: %d %s", e.status, e.msg) }

// ready makes sure bw serve is signed in as the configured account and unlocked, and synced in
// the last SyncEvery.
func (e *VaultEngine) ready(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if now.Before(e.okUntil) && now.Sub(e.lastSync) < SyncEvery {
		return nil
	}
	data, err := e.call(ctx, http.MethodGet, "/status", nil)
	if err != nil {
		return err
	}
	var st struct {
		Template struct {
			UserEmail string `json:"userEmail"`
			Status    string `json:"status"`
		} `json:"template"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return errors.New("bw serve: unreadable status")
	}
	if st.Template.Status == "unauthenticated" {
		return ErrVaultSignIn
	}
	if !strings.EqualFold(strings.TrimSpace(st.Template.UserEmail), strings.TrimSpace(e.cfg.Account)) {
		return ErrVaultAccount
	}
	if st.Template.Status != "unlocked" {
		if _, err := e.call(ctx, http.MethodPost, "/unlock", map[string]string{"password": e.cfg.Password}); err != nil {
			return ErrVaultLocked
		}
	}
	if now.Sub(e.lastSync) >= SyncEvery {
		if _, err := e.call(ctx, http.MethodPost, "/sync", nil); err != nil {
			return err
		}
		e.lastSync = now
	}
	e.okUntil = now.Add(statusEvery)
	return nil
}

// Fetch reads it.Field from its Vaultwarden item: password, username or notes, else the custom
// field of that name. When bw serve has locked itself since, it unlocks and reads again once.
func (e *VaultEngine) Fetch(ctx context.Context, it Item) (Value, error) {
	if it.VaultItemID == "" || it.Field == "" {
		return Value{}, ErrVaultItem
	}
	var data json.RawMessage
	for attempt := 0; ; attempt++ {
		if err := e.ready(ctx); err != nil {
			return Value{}, err
		}
		var err error
		data, err = e.call(ctx, http.MethodGet, "/object/item/"+url.PathEscape(it.VaultItemID), nil)
		var ve *vaultError
		if errors.As(err, &ve) && strings.Contains(strings.ToLower(ve.msg), "locked") && attempt == 0 {
			e.mu.Lock()
			e.okUntil = time.Time{}
			e.mu.Unlock()
			continue
		}
		if errors.As(err, &ve) && (ve.status == http.StatusNotFound || strings.Contains(strings.ToLower(ve.msg), "not found")) {
			return Value{}, ErrVaultItem
		}
		if err != nil {
			return Value{}, err
		}
		break
	}
	var item struct {
		CollectionIDs []string `json:"collectionIds"`
		Notes         *string  `json:"notes"`
		Login         *struct {
			Username *string `json:"username"`
			Password *string `json:"password"`
		} `json:"login"`
		Fields []struct {
			Name  string  `json:"name"`
			Value *string `json:"value"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return Value{}, errors.New("bw serve: unreadable item")
	}
	if e.cfg.Collection != "" && !slices.Contains(item.CollectionIDs, e.cfg.Collection) {
		return Value{}, ErrVaultItem
	}
	var v *string
	switch it.Field {
	case "password":
		if item.Login != nil {
			v = item.Login.Password
		}
	case "username":
		if item.Login != nil {
			v = item.Login.Username
		}
	case "notes":
		v = item.Notes
	default:
		for _, f := range item.Fields {
			if f.Name == it.Field {
				v = f.Value
				break
			}
		}
	}
	if v == nil || *v == "" {
		return Value{}, ErrVaultItem
	}
	return Value{s: *v}, nil
}
