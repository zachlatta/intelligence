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
	return writeConfigFile(file, "# Written by the Intelligence host client from the server: the hosts in this host's account.\n"+
		"# Rewritten on every connection; put your own private strings in private-strings.\n", names)
}

// PrivateReposFileName, RecentIDsFileName and SecretNamesFileName are the files, beside
// FleetHostsFileName, that hold the private repositories the account's hosts report (owner/name),
// its recent runs, proposals and sessions ("<kind> <id>") and its secret catalog's names, from the
// server's hello and private_strings frames. The commit hooks a host installs in a public
// repository's workflow worktree (HostHooks) and preflight read them.
const (
	PrivateReposFileName = "private-repos"
	RecentIDsFileName    = "recent-ids"
	SecretNamesFileName  = "secret-names"
)

// FleetPrivate is what a public repository must not name, from the account's own data.
type FleetPrivate struct {
	Repos []string   `json:"repos,omitempty"` // private repositories the account's hosts report, owner/name
	IDs   []RecentID `json:"ids,omitempty"`   // the account's recent runs, proposals and sessions
	// Secrets are the names in the account's secret catalog: a --secret ask's, a secret slot's, a
	// broker entry's (group/NAME). Never a value.
	Secrets []string `json:"secrets,omitempty"`
}

// RecentID names a run, proposal or session by its full id; the hooks refuse any 8-digit prefix.
type RecentID struct {
	Kind string `json:"kind"` // run, proposal or session
	ID   string `json:"id"`
}

// PrivateFiles are where WritePrivate writes each part of a FleetPrivate; "" skips that part.
type PrivateFiles struct {
	Repos, IDs, Secrets string
}

// WritePrivate replaces files with p. A nil p, from a server that sends none, keeps the last, as
// does a hello with no secret names from a server older than them.
func WritePrivate(files PrivateFiles, p *FleetPrivate) error {
	if p == nil {
		return nil
	}
	reposFile, idsFile := files.Repos, files.IDs
	if reposFile != "" {
		var repos []string
		for _, r := range p.Repos {
			if r = strings.ToLower(strings.TrimSpace(r)); r != "" && !strings.ContainsAny(r, "\n\r") {
				repos = append(repos, r)
			}
		}
		slices.Sort(repos)
		if err := writeConfigFile(reposFile, "# Written by the Intelligence host client from the server: the private repositories\n"+
			"# this account's hosts report. Commit hooks in public repositories refuse their names.\n", slices.Compact(repos)); err != nil {
			return err
		}
	}
	if idsFile != "" {
		var ids []string
		for _, id := range p.IDs {
			kind, v := strings.TrimSpace(id.Kind), strings.TrimSpace(id.ID)
			if kind == "" || v == "" || strings.ContainsAny(kind+v, " \n\r") {
				continue
			}
			ids = append(ids, kind+" "+v)
		}
		if err := writeConfigFile(idsFile, "# Written by the Intelligence host client from the server: this account's recent runs,\n"+
			"# proposals and sessions. Commit hooks in public repositories refuse their ids.\n", ids); err != nil {
			return err
		}
	}
	if files.Secrets != "" && p.Secrets != nil {
		var names []string
		for _, n := range p.Secrets {
			if n = strings.TrimSpace(n); n != "" && !strings.ContainsAny(n, "\n\r") {
				names = append(names, n)
			}
		}
		slices.Sort(names)
		if err := writeConfigFile(files.Secrets, "# Written by the Intelligence host client from the server: the names in this account's\n"+
			"# secret catalog (never a value). Commit hooks in public repositories refuse them.\n", slices.Compact(names)); err != nil {
			return err
		}
	}
	return nil
}

// writeConfigFile replaces file with header and lines, one a line, all at once.
func writeConfigFile(file, header string, lines []string) error {
	body := header + strings.Join(lines, "\n") + "\n"
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+"-*")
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
