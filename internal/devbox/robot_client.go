package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultRobotURL is the Robot webservice; the robot.hetzner.com console is not an API.
const DefaultRobotURL = "https://robot-ws.your-server.de"

// RobotClient calls the Hetzner Robot webservice with one account's webservice login (HTTP basic
// auth). The devboxes provider uses its own account, separate from every other Hetzner server.
type RobotClient struct {
	BaseURL  string // default DefaultRobotURL
	User     string
	Password string
	HTTP     *http.Client // default: 30 s timeout, no redirects
}

// RobotError is an error response from Robot: {"error":{"status","code","message"}}.
type RobotError struct {
	Method, Path string
	Status       int
	Code         string
	Message      string
	Invalid      []string // INVALID_INPUT: the parameters Robot rejected
}

func (e *RobotError) Error() string {
	return fmt.Sprintf("hetzner robot: %s %s: %d %s: %s", e.Method, e.Path, e.Status, e.Code, e.Message)
}

func isRobotCode(err error, status int, codes ...string) bool {
	var re *RobotError
	if !errors.As(err, &re) || (status != 0 && re.Status != status) {
		return false
	}
	if len(codes) == 0 {
		return true
	}
	for _, c := range codes {
		if re.Code == c {
			return true
		}
	}
	return false
}

func robotNotFound(err error) bool {
	return isRobotCode(err, http.StatusNotFound, "NOT_FOUND", "SERVER_NOT_FOUND")
}

var noRedirects = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *RobotClient) do(ctx context.Context, method, path string, form url.Values, out any) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultRobotURL
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.User, c.Password)
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	hc := c.HTTP
	if hc == nil {
		hc = noRedirects
	}
	resp, err := hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			// url.Error repeats the URL; ours carries no credentials, but keep the message short.
			return fmt.Errorf("hetzner robot: %s %s: %w", method, path, ue.Err)
		}
		return fmt.Errorf("hetzner robot: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("hetzner robot: %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		re := &RobotError{Method: method, Path: path, Status: resp.StatusCode}
		var e struct {
			Error struct {
				Status  int      `json:"status"`
				Code    string   `json:"code"`
				Message string   `json:"message"`
				Invalid []string `json:"invalid"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &e) == nil && e.Error.Code != "" {
			re.Code, re.Message, re.Invalid = e.Error.Code, e.Error.Message, e.Error.Invalid
		} else {
			re.Code = http.StatusText(resp.StatusCode)
		}
		return re
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("hetzner robot: %s %s: decoding: %w", method, path, err)
	}
	return nil
}

// RobotProduct is one server auction ("server market") listing.
type RobotProduct struct {
	ID             int      `json:"id"`
	Name           string   `json:"name"`
	Description    []string `json:"description"`
	CPU            string   `json:"cpu"`
	CPUBenchmark   int      `json:"cpu_benchmark"`
	MemoryGB       int      `json:"memory_size"`
	HDDSizeGB      int      `json:"hdd_size"`
	HDDText        string   `json:"hdd_text"`
	HDDCount       int      `json:"hdd_count"`
	Datacenter     string   `json:"datacenter"`
	Price          string   `json:"price"`
	PriceVAT       string   `json:"price_vat"`
	PriceHourly    *string  `json:"price_hourly"`
	PriceHourlyVAT *string  `json:"price_hourly_vat"`
	PriceSetup     string   `json:"price_setup"`
	PriceSetupVAT  string   `json:"price_setup_vat"`
}

// MarketProducts lists the live server auction; an empty auction (404) is no listings.
func (c *RobotClient) MarketProducts(ctx context.Context) ([]RobotProduct, error) {
	var list []struct {
		Product RobotProduct `json:"product"`
	}
	if err := c.do(ctx, http.MethodGet, "/order/server_market/product", nil, &list); err != nil {
		if robotNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]RobotProduct, 0, len(list))
	for _, p := range list {
		out = append(out, p.Product)
	}
	return out, nil
}

// MarketProduct returns one listing; a sold listing is a RobotError with status 404.
func (c *RobotClient) MarketProduct(ctx context.Context, id int) (RobotProduct, error) {
	var v struct {
		Product RobotProduct `json:"product"`
	}
	err := c.do(ctx, http.MethodGet, "/order/server_market/product/"+strconv.Itoa(id), nil, &v)
	return v.Product, err
}

// RobotTransaction is a server market order; ServerNumber and ServerIP are set once Status is ready.
type RobotTransaction struct {
	ID           string `json:"id"`
	Status       string `json:"status"` // ready, in process, cancelled
	ServerNumber *int   `json:"server_number"`
	ServerIP     string `json:"server_ip"`
	// HostKey is "Array with servers public host keys": on a ready market order, the keys of the
	// Rescue the server is delivered in with the order's authorized keys (dist "Rescue system").
	HostKey []json.RawMessage `json:"host_key"`
}

// HostKeys pins the delivered server's host keys (see robotHostKeyPins).
func (t RobotTransaction) HostKeys() []string { return robotHostKeyPins(t.HostKey) }

// OrderMarket orders listing productID with the SSH keys (Robot fingerprints) for its Rescue and
// a primary IPv4 address. test validates the order without placing it.
func (c *RobotClient) OrderMarket(ctx context.Context, productID int, keyFingerprints []string, test bool) (RobotTransaction, error) {
	form := url.Values{"product_id": {strconv.Itoa(productID)}, "addon[]": {"primary_ipv4"}}
	for _, fp := range keyFingerprints {
		form.Add("authorized_key[]", fp)
	}
	if test {
		form.Set("test", "true")
	}
	var v struct {
		Transaction RobotTransaction `json:"transaction"`
	}
	err := c.do(ctx, http.MethodPost, "/order/server_market/transaction", form, &v)
	return v.Transaction, err
}

// MarketTransaction reads an order (Robot allows 500 reads an hour).
func (c *RobotClient) MarketTransaction(ctx context.Context, id string) (RobotTransaction, error) {
	var v struct {
		Transaction RobotTransaction `json:"transaction"`
	}
	err := c.do(ctx, http.MethodGet, "/order/server_market/transaction/"+url.PathEscape(id), nil, &v)
	return v.Transaction, err
}

// RobotServer is one of the account's servers; Cancelled is true from a recorded cancellation on.
type RobotServer struct {
	ServerNumber int    `json:"server_number"`
	ServerIP     string `json:"server_ip"`
	ServerName   string `json:"server_name"`
	Status       string `json:"status"` // ready, in process
	Cancelled    bool   `json:"cancelled"`
	Product      string `json:"product"`
	DC           string `json:"dc"`
}

// Servers lists the account's servers; an account with none (404) is an empty list.
func (c *RobotClient) Servers(ctx context.Context) ([]RobotServer, error) {
	var list []struct {
		Server RobotServer `json:"server"`
	}
	if err := c.do(ctx, http.MethodGet, "/server", nil, &list); err != nil {
		if robotNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]RobotServer, 0, len(list))
	for _, s := range list {
		out = append(out, s.Server)
	}
	return out, nil
}

// Server reads one server; an unknown number is a RobotError with status 404.
func (c *RobotClient) Server(ctx context.Context, number int) (RobotServer, error) {
	var v struct {
		Server RobotServer `json:"server"`
	}
	err := c.do(ctx, http.MethodGet, "/server/"+strconv.Itoa(number), nil, &v)
	return v.Server, err
}

// SetServerName names a server (the devbox host name, so sweeps can tell it is a devbox).
func (c *RobotClient) SetServerName(ctx context.Context, number int, name string) error {
	return c.do(ctx, http.MethodPost, "/server/"+strconv.Itoa(number), url.Values{"server_name": {name}}, nil)
}

// RobotKeyRef is a stored key as Robot returns it (POST /key).
type RobotKeyRef struct {
	Key struct {
		Name        string `json:"name"`
		Fingerprint string `json:"fingerprint"`
		Type        string `json:"type"`
	} `json:"key"`
}

// RobotRescue is a Rescue activation as Robot reports it.
type RobotRescue struct {
	Active bool
	// AuthorizedKeys are the Robot fingerprints of the keys the activation authorized.
	AuthorizedKeys []string
	// HostKeys pins the Rescue's SSH host keys in CheckHostKey's forms. Robot's docs show every
	// /boot/{n}/rescue response with "host_key": [], and a live activation on 2026-12-02 returned
	// none, so these are often empty.
	HostKeys []string
}

// For returns whether r is the activation that authorized keyFingerprint (Robot's MD5 form).
func (r RobotRescue) For(keyFingerprint string) bool {
	return slices.ContainsFunc(r.AuthorizedKeys, func(fp string) bool { return strings.EqualFold(fp, keyFingerprint) })
}

// robotRescueJSON is the rescue object of Robot's /boot/{n}/rescue responses.
type robotRescueJSON struct {
	Rescue struct {
		Active        bool              `json:"active"`
		AuthorizedKey []json.RawMessage `json:"authorized_key"`
		HostKey       []json.RawMessage `json:"host_key"`
	} `json:"rescue"`
}

func (v robotRescueJSON) parse() RobotRescue {
	r := RobotRescue{Active: v.Rescue.Active, HostKeys: robotHostKeyPins(v.Rescue.HostKey)}
	for _, raw := range v.Rescue.AuthorizedKey {
		if fp, _ := robotKeyEntry(raw); fp != "" {
			r.AuthorizedKeys = append(r.AuthorizedKeys, fp)
		}
	}
	return r
}

// robotHostKeyPins turns Robot's host_key entries into CheckHostKey pins. Live entries (a ready
// market order, 2026-12-02) are {"key": {"fingerprint", "type", "size"}} with the OpenSSH SHA256
// fingerprint as unpadded base64 and no "SHA256:" prefix; that gets the prefix. Other shapes
// (colon MD5 as in the docs' example, no {"key"} wrapper, a "data" public key line, a bare
// string) are read too, so an unexpected shape pins what it carries instead of nothing.
func robotHostKeyPins(raws []json.RawMessage) []string {
	var pins []string
	for _, raw := range raws {
		fp, data := robotKeyEntry(raw)
		if bareSHA256.MatchString(fp) {
			fp = "SHA256:" + strings.TrimRight(fp, "=")
		}
		for _, pin := range []string{data, fp} {
			if pin != "" && !slices.Contains(pins, pin) {
				pins = append(pins, pin)
			}
		}
	}
	return pins
}

// bareSHA256 is an OpenSSH SHA256 fingerprint without its "SHA256:" prefix: 32 bytes of base64.
var bareSHA256 = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=?$`)

// robotKeyEntry reads one key entry: {"key": {...}}, {...} or a string (a fingerprint, or an
// OpenSSH public key line). It returns the fingerprint and the public key line, either "".
func robotKeyEntry(raw json.RawMessage) (fingerprint, data string) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.TrimSpace(s)
		if strings.Contains(s, " ") {
			return "", s
		}
		return s, ""
	}
	type key struct {
		Fingerprint string `json:"fingerprint"`
		Data        string `json:"data"`
	}
	var v struct {
		Key *key `json:"key"`
		key
	}
	if json.Unmarshal(raw, &v) != nil {
		return "", ""
	}
	k := v.key
	if v.Key != nil {
		k = *v.Key
	}
	return strings.TrimSpace(k.Fingerprint), strings.TrimSpace(k.Data)
}

// ActivateRescue arms the Linux Rescue system for the next boot with the given authorized keys.
func (c *RobotClient) ActivateRescue(ctx context.Context, number int, keyFingerprints []string) (RobotRescue, error) {
	form := url.Values{"os": {"linux"}}
	for _, fp := range keyFingerprints {
		form.Add("authorized_key[]", fp)
	}
	var v robotRescueJSON
	if err := c.do(ctx, http.MethodPost, "/boot/"+strconv.Itoa(number)+"/rescue", form, &v); err != nil {
		return RobotRescue{}, err
	}
	return v.parse(), nil
}

// Rescue reads the armed Rescue activation (GET /boot/{n}/rescue).
func (c *RobotClient) Rescue(ctx context.Context, number int) (RobotRescue, error) {
	var v robotRescueJSON
	err := c.do(ctx, http.MethodGet, "/boot/"+strconv.Itoa(number)+"/rescue", nil, &v)
	return v.parse(), err
}

// LastRescue reads the last Rescue activation, the one that booted (GET /boot/{n}/rescue/last).
func (c *RobotClient) LastRescue(ctx context.Context, number int) (RobotRescue, error) {
	var v robotRescueJSON
	err := c.do(ctx, http.MethodGet, "/boot/"+strconv.Itoa(number)+"/rescue/last", nil, &v)
	return v.parse(), err
}

// Reset resets a server; "hw" is a hardware reset, which also boots an armed Rescue.
func (c *RobotClient) Reset(ctx context.Context, number int, kind string) error {
	return c.do(ctx, http.MethodPost, "/reset/"+strconv.Itoa(number), url.Values{"type": {kind}}, nil)
}

// CancelNow cancels a server immediately, without reserving its location.
func (c *RobotClient) CancelNow(ctx context.Context, number int) error {
	return c.do(ctx, http.MethodPost, "/server/"+strconv.Itoa(number)+"/cancellation",
		url.Values{"cancellation_date": {"now"}, "reserve_location": {"false"}}, nil)
}

// Cancelled reports whether a server's cancellation is recorded.
func (c *RobotClient) Cancelled(ctx context.Context, number int) (bool, error) {
	var v struct {
		Cancellation struct {
			Cancelled bool `json:"cancelled"`
		} `json:"cancellation"`
	}
	err := c.do(ctx, http.MethodGet, "/server/"+strconv.Itoa(number)+"/cancellation", nil, &v)
	return v.Cancellation.Cancelled, err
}

// AddKey stores a public key (OpenSSH format) and returns its Robot fingerprint.
func (c *RobotClient) AddKey(ctx context.Context, name, authorizedKey string) (string, error) {
	var v RobotKeyRef
	if err := c.do(ctx, http.MethodPost, "/key", url.Values{"name": {name}, "data": {authorizedKey}}, &v); err != nil {
		return "", err
	}
	if v.Key.Fingerprint == "" {
		return "", errors.New("hetzner robot: POST /key returned no fingerprint")
	}
	return v.Key.Fingerprint, nil
}

// DeleteKey removes a stored key; a missing key is not an error.
func (c *RobotClient) DeleteKey(ctx context.Context, fingerprint string) error {
	err := c.do(ctx, http.MethodDelete, "/key/"+url.PathEscape(fingerprint), nil, nil)
	if robotNotFound(err) {
		return nil
	}
	return err
}
