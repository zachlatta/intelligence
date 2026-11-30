package hostclient

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FleetHostsFileName is the file, next to the host's key in ~/.config/intelligence, that holds
// the names of the hosts in its account, from each stream's hello. Preflight reads it as private
// strings: the repository is public, so no host's name belongs in it. The host client rewrites it
// whole; a person's own private strings go in private-strings beside it, which nothing writes.
const FleetHostsFileName = "fleet-hosts"

// WriteFleetHosts replaces file with hosts, one a line, each machine hostname's first label
// (host-b of host-b.local) too. No hosts, from a server that sends none, keeps the last list.
func WriteFleetHosts(file string, hosts []string) error {
	if len(hosts) == 0 {
		return nil
	}
	var names []string
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || strings.ContainsAny(h, "\n\r") {
			continue
		}
		names = append(names, h)
		if short, _, ok := strings.Cut(h, "."); ok && short != "" {
			names = append(names, short)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	body := "# Written by the Intelligence host client from the server: the hosts in this host's account.\n" +
		"# Rewritten on every connection; put your own private strings in private-strings.\n" +
		strings.Join(names, "\n") + "\n"
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "."+FleetHostsFileName+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}
