package hostclient

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

// DevboxKnownHostsFileName is the managed known_hosts file written next to host.key for active
// burst devboxes, alongside the managed block in ~/.ssh/known_hosts.
const DevboxKnownHostsFileName = "devbox_known_hosts"

const (
	knownHostsBeginMarker = "# BEGIN intelligence-devbox-known-hosts"
	knownHostsEndMarker   = "# END intelligence-devbox-known-hosts"

	authorizedKeysBeginMarker = "# BEGIN intelligence-devbox-authorized-keys"
	authorizedKeysEndMarker   = "# END intelligence-devbox-authorized-keys"
)

// KnownHost is an active devbox's pinned SSH host key distributed by Intelligence to fleet hosts.
type KnownHost struct {
	Host      string `json:"host"`
	PublicKey string `json:"publicKey"`
	IP        string `json:"ip,omitempty"`
	Domain    string `json:"domain,omitempty"`
}

// HostIdentity holds non-secret SSH and tailnet identity fields reported by a host client.
type HostIdentity struct {
	SSHPublicKey   string `json:"sshPublicKey,omitempty"`
	SSHHostKey     string `json:"sshHostKey,omitempty"`
	SSHFingerprint string `json:"sshFingerprint,omitempty"`
	TailscaleIP    string `json:"tailscaleIp,omitempty"`
}

// NormalizeSSHPublicKey parses one OpenSSH public key line and returns its canonical
// "<type> <base64>" form and SHA256 fingerprint. Options and comments are stripped.
func NormalizeSSHPublicKey(raw string) (keyLine, fingerprint string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return "", "", fmt.Errorf("empty or multi-line ssh public key")
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(raw))
	if err != nil {
		return "", "", fmt.Errorf("parse ssh public key: %w", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), ssh.FingerprintSHA256(pub), nil
}

// ReadHostIdentity reads this host's non-secret SSH user public key (~/.ssh/id_ed25519.pub),
// OpenSSH ed25519 host key (/etc/ssh/ssh_host_ed25519_key.pub), and tailscale0 IPv4 address.
// Missing files or interfaces are simply omitted.
func ReadHostIdentity(home string) HostIdentity {
	return readHostIdentity(home, "/etc/ssh/ssh_host_ed25519_key.pub", tailscaleIPv4)
}

func readHostIdentity(home, hostKeyPath string, tsIP func() string) HostIdentity {
	var id HostIdentity
	if home != "" {
		if b, err := os.ReadFile(filepath.Join(home, ".ssh", "id_ed25519.pub")); err == nil {
			if line, _, err := NormalizeSSHPublicKey(string(b)); err == nil {
				id.SSHPublicKey = line
			}
		}
	}
	if hostKeyPath != "" {
		if b, err := os.ReadFile(hostKeyPath); err == nil {
			if line, fp, err := NormalizeSSHPublicKey(string(b)); err == nil {
				id.SSHHostKey = line
				id.SSHFingerprint = fp
			}
		}
	}
	if tsIP != nil {
		if ip := strings.TrimSpace(tsIP()); ip != "" {
			id.TailscaleIP = ip
		}
	}
	return id
}

func tailscaleIPv4() string {
	iface, err := net.InterfaceByName("tailscale0")
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ""
}

// WriteDevboxKnownHosts atomically writes active devbox host keys to managedFile
// (~/.config/intelligence/devbox_known_hosts) and updates the managed block in sshKnownHostsFile
// (~/.ssh/known_hosts), preserving all non-managed entries. Invalid entries are skipped.
func WriteDevboxKnownHosts(managedFile, sshKnownHostsFile string, entries []KnownHost) error {
	lines := formatKnownHostLines(entries)
	if managedFile != "" {
		body := "# Written by the Intelligence host client: pinned SSH host keys for active burst devboxes.\n"
		if len(lines) > 0 {
			body += strings.Join(lines, "\n") + "\n"
		}
		if err := writeFileAtomic(managedFile, []byte(body), 0o600, 0o700); err != nil {
			return err
		}
	}
	if sshKnownHostsFile != "" {
		if err := updateManagedBlock(sshKnownHostsFile, knownHostsBeginMarker, knownHostsEndMarker, lines, 0o600, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func formatKnownHostLines(entries []KnownHost) []string {
	var lines []string
	for _, e := range entries {
		host := strings.ToLower(strings.TrimSpace(e.Host))
		if !ValidName(host) {
			continue
		}
		keyLine, _, err := NormalizeSSHPublicKey(e.PublicKey)
		if err != nil {
			continue
		}
		names := []string{host}
		if dom := strings.ToLower(strings.Trim(strings.TrimSpace(e.Domain), ".")); dom != "" && !strings.ContainsAny(dom, " \t\r\n,") {
			fqdn := host + "." + dom
			if !slices.Contains(names, fqdn) {
				names = append(names, fqdn)
			}
		}
		if ip := strings.TrimSpace(e.IP); ip != "" && net.ParseIP(ip) != nil {
			if !slices.Contains(names, ip) {
				names = append(names, ip)
			}
		}
		lines = append(lines, strings.Join(names, ",")+" "+keyLine)
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

// SyncAuthorizedKeys installs validated OpenSSH public keys into ~/.ssh/authorized_keys inside a
// managed block (preserving any manually-added keys outside it) and returns this host's own
// OpenSSH ed25519 host key and SHA256 fingerprint if readable.
func SyncAuthorizedKeys(home string, keys []string, hostKeyPath string) (hostKey, fingerprint string, err error) {
	if home == "" {
		return "", "", fmt.Errorf("home directory is empty")
	}
	var clean []string
	for _, raw := range keys {
		line, _, err := NormalizeSSHPublicKey(raw)
		if err != nil {
			return "", "", fmt.Errorf("invalid authorized key: %w", err)
		}
		if !slices.Contains(clean, line) {
			clean = append(clean, line)
		}
	}
	slices.Sort(clean)
	authPath := filepath.Join(home, ".ssh", "authorized_keys")
	if err := updateManagedBlock(authPath, authorizedKeysBeginMarker, authorizedKeysEndMarker, clean, 0o600, 0o700); err != nil {
		return "", "", err
	}
	if hostKeyPath == "" {
		hostKeyPath = "/etc/ssh/ssh_host_ed25519_key.pub"
	}
	if b, err := os.ReadFile(hostKeyPath); err == nil {
		if k, fp, err := NormalizeSSHPublicKey(string(b)); err == nil {
			hostKey, fingerprint = k, fp
		}
	}
	return hostKey, fingerprint, nil
}

func updateManagedBlock(path, beginMarker, endMarker string, lines []string, fileMode, dirMode os.FileMode) error {
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.IsNotExist(err) && len(lines) == 0 {
		return nil
	}
	var kept []string
	inBlock := false
	for _, line := range strings.Split(strings.TrimRight(string(existing), "\n"), "\n") {
		if len(existing) == 0 {
			break
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == beginMarker {
			inBlock = true
			continue
		}
		if trimmed == endMarker {
			inBlock = false
			continue
		}
		if !inBlock {
			kept = append(kept, line)
		}
	}
	// Trim trailing empty lines before appending the managed block.
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	var out bytes.Buffer
	for _, l := range kept {
		out.WriteString(l)
		out.WriteByte('\n')
	}
	if len(lines) > 0 {
		out.WriteString(beginMarker)
		out.WriteByte('\n')
		for _, l := range lines {
			out.WriteString(l)
			out.WriteByte('\n')
		}
		out.WriteString(endMarker)
		out.WriteByte('\n')
	}
	return writeFileAtomic(path, out.Bytes(), fileMode, dirMode)
}

func writeFileAtomic(path string, data []byte, fileMode, dirMode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(fileMode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
