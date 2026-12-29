package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"path/filepath"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/paseo"
)

const paseoUsage = `usage: intelligence paseo reconcile-workspaces [--home DIR] [--check]
       intelligence paseo proven-version [--installed <version>]`

// runPaseo is `intelligence paseo`: host-side maintenance of the local Paseo daemon's state.
//
// reconcile-workspaces merges into Paseo 0.22's projects/workspaces.v2.json the workspaces a
// rollback to an earlier Paseo wrote only to projects/workspaces.json (paseo.ReconcileWorkspaces).
// Run it with the daemon stopped, before a host returns to 0.22. --check only reports, and exits 1
// when the v2 registry is missing a change. On a home that Paseo 0.23 has moved into paseo.db it
// refuses, with --check too (exit 1, the reason on stderr).
//
// proven-version is cli.ProvenPaseoCLI.
func runPaseo(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	if len(args) > 0 && args[0] == "proven-version" {
		return cli.ProvenPaseoCLI(ctx, args[1:], getenv, stdout, stderr, client)
	}
	if len(args) == 0 || args[0] != "reconcile-workspaces" {
		fmt.Fprintln(stderr, paseoUsage)
		return 2
	}
	fs := flag.NewFlagSet("paseo reconcile-workspaces", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "the Paseo daemon's home (default HOST_PASEO_HOME, else ~/.paseo)")
	check := fs.Bool("check", false, "only report; exit 1 when the v2 registry is missing a change")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(stderr, paseoUsage)
		return 2
	}
	if *home == "" {
		*home = getenv("HOST_PASEO_HOME")
	}
	if *home == "" {
		*home = filepath.Join(getenv("HOME"), ".paseo")
	}
	r, err := paseo.ReconcileWorkspaces(*home, *check)
	if err != nil {
		fmt.Fprintln(stderr, "reconcile-workspaces:", err)
		return 1
	}
	switch {
	case !r.Changed():
		fmt.Fprintln(stdout, "workspaces.v2.json has every workspace in workspaces.json: nothing to do")
	case *check:
		fmt.Fprintf(stdout, "workspaces.v2.json is missing changes from workspaces.json: %d to add, %d to update\n", r.Added, r.Updated)
		return 1
	default:
		fmt.Fprintf(stdout, "workspaces.v2.json: added %d, updated %d (the previous file is %s)\n", r.Added, r.Updated, r.Backup)
	}
	return 0
}
