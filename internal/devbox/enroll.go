package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/clientgw"
	"github.com/zachlatta/intelligence/internal/devboxsecrets"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Enrollment is what a devbox needs to join Intelligence as a host, installed by the Robot
// provider as its overlay (onto the encrypted root, before the first boot):
//
//   - ~/.config/intelligence/host.env and host.key for the image's intelligence-host user unit,
//     which starts once host.env exists. HOST_DEVBOX_WIPE=on lets the host run the teardown's
//     live header wipe (devbox_header_wipe).
//   - /etc/intelligence/probe.env for the image's intelligence-probe unit, which starts once it exists.
//   - A one-time Tailscale join: the server, and the box's own SSH (UFW allows in only tailscale0 and
//     the box's own containers), are reachable only on the tailnet. The auth key goes in a root-only file that a tailscaled drop-in
//     feeds to `tailscale up` when tailscaled starts, then deletes once the box has joined.
//   - With AgentProxy, HOST_AGENT_PROXY (and HOST_AGENT_NO_PROXY) in host.env: the host client
//     starts every agent with the proxy env (hostclient.AgentProxyEnv), so the agents' provider
//     traffic leaves from the proxy's US network while the box's own traffic stays direct.
//   - The account's synthetic device (CreateReq.DeviceIDs): ~/.claude.json with Claude's machineID
//     and userID, ~/.codex/installation_id and ~/.gemini/antigravity-cli/installation_id, so every
//     box presents the same device to each provider and no CLI makes a new one.
//
// The auth key should be ephemeral (the node leaves the tailnet once the cancelled box goes
// offline), tagged and pre-approved, and reusable, so one key serves every box.
type Enrollment struct {
	ServerURL        string // HOST_SERVER and PROBE_SERVER: the server's origin on the tailnet
	TailscaleAuthKey string
	User             string // the image's user; default zrl
	UID, GID         int    // default 1000
	// AgentProxy is the HTTP CONNECT proxy (http://<host>:<port>, on the tailnet) the box's agents
	// reach their providers through, and AgentNoProxy extra hosts they reach directly. "": none.
	AgentProxy   string
	AgentNoProxy []string
	// SSHAuthorizedKeys are extra OpenSSH public keys authorized for the devbox user (combined
	// with req.SSHAuthorizedKeys from fleet hosts).
	SSHAuthorizedKeys []string
	// GitUserName and GitUserEmail configure ~/.gitconfig's [user] section on the box.
	GitUserName  string
	GitUserEmail string
	// V2 container runner settings (written to host.env when CreateReq.Runtime is container or both).
	// RunnerGatewayURL and RunnerGatewayProxy also configure gateway mode (HOST_GATEWAY_*) and
	// client-gateway.{json,token} on V1 Paseo / both boxes when set.
	RunnerGatewayURL   string // HOST_RUNNER_GATEWAY_URL and HOST_GATEWAY_URL
	RunnerGatewayProxy string // HOST_RUNNER_GATEWAY_PROXY and HOST_GATEWAY_PROXY
	RunnerGatewayAddrs string // HOST_RUNNER_GATEWAY_ADDRS
	RunnerNFT          string // HOST_RUNNER_NFT; default "sudo -n nft"
	RunnerToolsDir     string // HOST_RUNNER_TOOLS_DIR
	// GatewayCA is the optional PEM CA certificate installed as client-gateway-ca.crt so V1/both
	// boxes can also route Antigravity through Intelligence's gateway.
	GatewayCA []byte
}

// GatewayProviders are the providers a V1/both devbox routes through Intelligence's gateway when
// RunnerGatewayURL is configured: claude and codex, plus antigravity when GatewayCA is set.
func (e *Enrollment) GatewayProviders() []string {
	if strings.TrimSpace(e.RunnerGatewayURL) == "" {
		return nil
	}
	if len(e.GatewayCA) > 0 {
		return []string{"claude", "codex", "antigravity"}
	}
	return []string{"claude", "codex"}
}

// Paths on the box.
const (
	TailscaleAuthKeyPath = "/etc/intelligence/tailscale-authkey"
	tailscaleJoinDropIn  = "etc/systemd/system/tailscaled.service.d/devbox-join.conf"
)

var tailscaleAuthKey = regexp.MustCompile(`^tskey-auth-[A-Za-z0-9_-]+$`)

// NewEnrollment checks the settings; an error never contains the auth key.
func NewEnrollment(serverURL, authKey string) (*Enrollment, error) {
	u, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("DEVBOXES_SERVER_URL (or PUBLIC_URL) must be the server's HTTPS origin, as the tailnet reaches it")
	}
	if !tailscaleAuthKey.MatchString(authKey) {
		return nil, errors.New("DEVBOXES_TAILSCALE_AUTH_KEY must be a Tailscale auth key (tskey-auth-...)")
	}
	return &Enrollment{ServerURL: "https://" + u.Host, TailscaleAuthKey: authKey}, nil
}

// Files are one box's overlay files; it fails without the box's host key, so no box boots
// without a way to join.
func (e *Enrollment) Files(req CreateReq) ([]OverlayFile, error) {
	if !validHostName(req.HostName) {
		return nil, fmt.Errorf("host name %q is not a DNS label", req.HostName)
	}
	if !strings.HasPrefix(req.HostKey, "ibk_") || strings.ContainsAny(req.HostKey, " \t\r\n") {
		return nil, errors.New("no host key to enroll the box with")
	}
	user, uid, gid := e.User, e.UID, e.GID
	if user == "" {
		user, uid, gid = "zrl", 1000, 1000
	}
	userHome := "home/" + user + "/"
	home := userHome + ".config/intelligence/"
	join := fmt.Sprintf(`# Written by devbox provisioning: joins the tailnet once, with the ephemeral auth key, then deletes it.
[Service]
ExecStartPost=-/bin/sh -c '[ -s %[1]s ] || exit 0; /usr/bin/tailscale up --auth-key=file:%[1]s --hostname=%[2]s --timeout=60s && rm -f %[1]s'
`, TailscaleAuthKeyPath, req.HostName)
	hostEnv := "HOST_SERVER=" + e.ServerURL + "\nHOST_NAME=" + req.HostName + "\nHOST_DEVBOX_WIPE=on\n"
	if e.AgentProxy != "" {
		hostEnv += "HOST_AGENT_PROXY=" + e.AgentProxy + "\n"
		if len(e.AgentNoProxy) > 0 {
			hostEnv += "HOST_AGENT_NO_PROXY=" + strings.Join(e.AgentNoProxy, ",") + "\n"
		}
	}
	gwURL := strings.TrimSpace(e.RunnerGatewayURL)
	gwProxy := strings.TrimSpace(e.RunnerGatewayProxy)
	paseoGateway := gwURL != "" && req.Runtime != RuntimeContainer
	if paseoGateway {
		hostEnv += "HOST_GATEWAY_URL=" + gwURL + "\n"
		if gwProxy != "" {
			hostEnv += "HOST_GATEWAY_PROXY=" + gwProxy + "\n"
		}
		hostEnv += "HOST_GATEWAY_PROVIDERS=claude,codex\nHOST_GATEWAY_AGENTS=on\n"
	}
	if req.Runtime == RuntimeContainer || req.Runtime == RuntimeBoth {
		pool := req.Pool
		if pool == "" {
			pool = DefaultContainerPool
		}
		nft := strings.TrimSpace(e.RunnerNFT)
		if nft == "" {
			nft = "sudo -n nft"
		}
		hostEnv += "HOST_RUNNER=on\nHOST_POOL=" + pool + "\nHOST_RUNNER_NFT=" + nft + "\n"
		if v := strings.TrimSpace(e.RunnerGatewayURL); v != "" {
			hostEnv += "HOST_RUNNER_GATEWAY_URL=" + v + "\n"
		}
		if v := strings.TrimSpace(e.RunnerGatewayAddrs); v != "" {
			hostEnv += "HOST_RUNNER_GATEWAY_ADDRS=" + v + "\n"
		}
		if v := strings.TrimSpace(e.RunnerGatewayProxy); v != "" {
			hostEnv += "HOST_RUNNER_GATEWAY_PROXY=" + v + "\n"
		}
		if v := strings.TrimSpace(e.RunnerToolsDir); v != "" {
			hostEnv += "HOST_RUNNER_TOOLS_DIR=" + v + "\n"
		}
		if v := strings.TrimSpace(e.GitUserName); v != "" {
			hostEnv += "HOST_RUNNER_GIT_NAME=" + v + "\n"
		}
		if v := strings.TrimSpace(e.GitUserEmail); v != "" {
			hostEnv += "HOST_RUNNER_GIT_EMAIL=" + v + "\n"
		}
	}
	files := []OverlayFile{
		{Path: home + "host.env", Mode: 0o600, UID: uid, GID: gid, Data: []byte(hostEnv)},
		{Path: home + "host.key", Mode: 0o600, UID: uid, GID: gid, Data: []byte(req.HostKey + "\n")},
		{Path: "etc/intelligence/probe.env", Mode: 0o644, Data: []byte("PROBE_SERVER=" + e.ServerURL + "\nPROBE_USER=" + user + "\n")},
		{Path: strings.TrimPrefix(TailscaleAuthKeyPath, "/"), Mode: 0o600, Data: []byte(e.TailscaleAuthKey + "\n")},
		{Path: tailscaleJoinDropIn, Mode: 0o644, Data: []byte(join)},
	}
	if paseoGateway && req.ClientGatewayToken != "" {
		if !strings.HasPrefix(req.ClientGatewayToken, "igt_") || strings.ContainsAny(req.ClientGatewayToken, " \t\r\n") {
			return nil, errors.New("invalid client gateway token for devbox enrollment")
		}
		cfg := clientgw.Config{
			GatewayURL: gwURL,
			Providers:  e.GatewayProviders(),
			Proxy:      gwProxy,
		}
		if len(e.GatewayCA) > 0 {
			caPath := home + "client-gateway-ca.crt"
			files = append(files, OverlayFile{Path: caPath, Mode: 0o644, UID: uid, GID: gid, Data: slices.Clone(e.GatewayCA)})
			cfg.GatewayCA = "/" + caPath
		}
		cfgJSON, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return nil, err
		}
		files = append(files,
			OverlayFile{Path: home + "client-gateway.token", Mode: 0o600, UID: uid, GID: gid, Data: []byte(req.ClientGatewayToken + "\n")},
			OverlayFile{Path: home + "client-gateway.json", Mode: 0o600, UID: uid, GID: gid, Data: append(cfgJSON, '\n')},
		)
	}
	// Configure ~/.gitconfig to read GitHub HTTPS credentials from RAM-only /run/devbox-secrets/git-credentials.
	var gitCfg strings.Builder
	gitCfg.WriteString("[credential \"https://github.com\"]\n\thelper =\n\thelper = store --file=" + devboxsecrets.DefaultDir + "/" + devboxsecrets.GitCredentialsFile + "\n[init]\n\tdefaultBranch = main\n")
	if strings.TrimSpace(e.GitUserName) != "" || strings.TrimSpace(e.GitUserEmail) != "" {
		gitCfg.WriteString("[user]\n")
		if u := strings.TrimSpace(e.GitUserName); u != "" {
			gitCfg.WriteString("\tname = " + u + "\n")
		}
		if em := strings.TrimSpace(e.GitUserEmail); em != "" {
			gitCfg.WriteString("\temail = " + em + "\n")
		}
	}
	files = append(files, OverlayFile{Path: userHome + ".gitconfig", Mode: 0o644, UID: uid, GID: gid, Data: []byte(gitCfg.String())})

	// Configure ~/.paseo/config.json: disable unused providers and pass the US agent proxy to
	// provider probes (claude, codex, antigravity) when AgentProxy is configured. Claude also offers
	// the models the permanent hosts do (CreateReq.ClaudeModels).
	paseoProviders := map[string]any{
		"copilot":  map[string]any{"enabled": false},
		"muse":     map[string]any{"enabled": false},
		"opencode": map[string]any{"enabled": false},
		"pi":       map[string]any{"enabled": false},
	}
	if e.AgentProxy != "" {
		if proxyEnv, err := hostclient.AgentProxyEnv(e.AgentProxy, e.ServerURL, e.AgentNoProxy); err == nil && len(proxyEnv) > 0 {
			for _, prov := range []string{"claude", "codex", "antigravity"} {
				paseoProviders[prov] = map[string]any{"env": proxyEnv}
			}
		}
	}
	// agy runs under the provider wrapper, which renews its leased token for it (internal/agylease)
	// or routes through client-gateway.json when configured. In gateway mode, claude and codex run
	// under the same wrapper so Paseo agents route through the host client's gateway relay.
	bin := "/home/" + user + "/.local/bin/"
	if paseoGateway {
		for _, wrap := range []struct{ prov, cmd string }{
			{"claude", "/usr/local/bin/claude"},
			{"codex", "/usr/local/bin/codex"},
		} {
			entry, ok := paseoProviders[wrap.prov].(map[string]any)
			if !ok {
				entry = map[string]any{}
				paseoProviders[wrap.prov] = entry
			}
			entry["command"] = []string{bin + "intelligence", "sandbox", "exec", "--", wrap.cmd}
		}
	}
	agy, ok := paseoProviders["antigravity"].(map[string]any)
	if !ok {
		agy = map[string]any{}
		paseoProviders["antigravity"] = agy
	}
	agy["command"] = []string{bin + "intelligence", "sandbox", "exec", "--", bin + "agy", "acp"}
	if models := hostclient.PaseoModels(req.ClaudeModels); len(models) > 0 {
		claude, ok := paseoProviders["claude"].(map[string]any)
		if !ok {
			claude = map[string]any{}
			paseoProviders["claude"] = claude
		}
		claude["additionalModels"] = models
	}
	if paseoCfg, err := json.MarshalIndent(map[string]any{"agents": map[string]any{"providers": paseoProviders}}, "", "  "); err == nil {
		files = append(files, OverlayFile{Path: userHome + ".paseo/config.json", Mode: 0o600, UID: uid, GID: gid, Data: append(paseoCfg, '\n')})
	}

	// Authorize fleet SSH keys for the devbox user so fleet hosts can SSH in without passwords.
	var authKeys []string
	for _, raw := range append(slices.Clone(e.SSHAuthorizedKeys), req.SSHAuthorizedKeys...) {
		line, _, err := hostclient.NormalizeSSHPublicKey(raw)
		if err != nil {
			return nil, fmt.Errorf("ssh authorized key: %w", err)
		}
		if !slices.Contains(authKeys, line) {
			authKeys = append(authKeys, line)
		}
	}
	if len(authKeys) > 0 {
		slices.Sort(authKeys)
		body := "# BEGIN intelligence-devbox-authorized-keys\n" + strings.Join(authKeys, "\n") + "\n# END intelligence-devbox-authorized-keys\n"
		files = append(files, OverlayFile{Path: userHome + ".ssh/authorized_keys", Mode: 0o600, UID: uid, GID: gid, Data: []byte(body)})
	}
	if ids := req.DeviceIDs; !ids.IsZero() {
		// Claude keeps a 64-hex machineID and userID it finds here (and writes the rest of its
		// config around them); Codex and agy keep an installation_id file, with no newline, as
		// they write it. A per-login CODEX_HOME or agy HOME (devboxsecrets) links these in.
		claude, err := json.Marshal(map[string]string{"machineID": ids.ClaudeMachineID, "userID": ids.ClaudeUserID})
		if err != nil {
			return nil, err
		}
		files = append(files,
			OverlayFile{Path: userHome + ".claude.json", Mode: 0o600, UID: uid, GID: gid, Data: claude},
			OverlayFile{Path: userHome + ".codex/installation_id", Mode: 0o644, UID: uid, GID: gid, Data: []byte(ids.CodexInstallationID)},
			OverlayFile{Path: userHome + ".gemini/antigravity-cli/installation_id", Mode: 0o644, UID: uid, GID: gid,
				Data: []byte(ids.AntigravityInstallationID)})
	}
	return files, nil
}

// DefaultHeaderWipeWait is how long HostHeaderWipe waits for the box's host client.
const DefaultHeaderWipeWait = 2 * time.Minute

// HostHeaderWipe is a RobotProvider.LiveHeaderWipe for provider's boxes: it queues
// devbox_header_wipe for the box's host (an ephemeral host with a devbox row for that server) and
// waits up to HeaderWipeWait for the host client to run `devbox-wipe header --live`. The Rescue
// wipe follows whatever it returns.
func (r *Reconciler) HostHeaderWipe(provider string) func(ctx context.Context, providerID string) error {
	return func(ctx context.Context, providerID string) error {
		wait := r.HeaderWipeWait
		if wait <= 0 {
			wait = DefaultHeaderWipeWait
		}
		var host string
		err := r.DB.QueryRow(ctx, `SELECT d.host_name FROM devbox_instances d JOIN hosts h ON h.name = d.host_name AND h.ephemeral
			WHERE d.provider = $1 AND d.provider_instance_id = $2 ORDER BY d.created_at DESC LIMIT 1`, provider, providerID).Scan(&host)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("server %s is no devbox host's", providerID)
		}
		if err != nil {
			return err
		}
		var id string
		if err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
			c, err := fleet.EnqueueTx(ctx, tx, host, hostclient.DevboxHeaderWipeKind, nil, wait, r.now())
			id = c.ID
			return err
		}); err != nil {
			return fmt.Errorf("queueing the header wipe for %s: %w", host, err)
		}
		// the wait is for the host's answer, from the moment it is queued: a slow lookup or
		// queueing must not use it up and leave nothing queued
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		reg := fleet.New(r.DB)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			c, err := reg.Command(ctx, id)
			switch {
			case err == nil && c.Status == hostclient.CommandSucceeded:
				return nil
			case err == nil && c.Status == hostclient.CommandFailed:
				return fmt.Errorf("%s: %s", host, c.Error)
			case err == nil && c.Status == hostclient.CommandExpired:
				return fmt.Errorf("%s did not take the header wipe", host)
			case err != nil && ctx.Err() == nil:
				return err
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s: no answer to the header wipe in %s", host, wait)
			case <-tick.C:
			}
		}
	}
}
