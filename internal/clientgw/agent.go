package clientgw

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/sandbox"
)

// AgentRoute is the client gateway for Paseo's agents (sandbox.ClientRoute): the provider wrapper
// (`intelligence sandbox exec`) asks it about every agent the relay does not take (Zach's own, a
// schedule's, a run's agy), and it gives each what `intelligence client exec` gives an interactive
// CLI, with the setup and token in the agent's HOME. A host with no client gateway, a HOME-less
// agent and a CLI it does not route are declined silently; any other refusal says why, and leaves
// env and args as they were. A routed agy's note is what its overlay left alone (Overlay.Notes).
func AgentRoute(probe func(gatewayURL string) error, now func() time.Time) sandbox.ClientRoute {
	return func(env, args []string) ([]string, []string, string, bool) {
		home := envValue(env, "HOME")
		if home == "" || len(args) == 0 || providerOf(filepath.Base(args[0])) == "" {
			return env, args, "", false
		}
		cfg, err := ReadConfig(ConfigPath(home))
		if err != nil {
			return env, args, fmt.Sprintf("client gateway: %v", err), false
		}
		if cfg.GatewayURL == "" {
			return env, args, "", false
		}
		tok := ""
		if !cfg.Off {
			t, err := ReadToken(TokenPath(home))
			switch {
			case err == nil:
				tok = t
			case !errors.Is(err, os.ErrNotExist):
				return env, args, fmt.Sprintf("client gateway: %v", err), false
			}
		}
		outEnv, outArgs, note, o := RouteWithOverlay(env, args, cfg, tok, probe)
		if note != "" {
			return env, args, note, false
		}
		if o != nil {
			if err := BuildOverlay(o, tok, now()); err != nil {
				return env, args, fmt.Sprintf("agy's overlay: %v: starting %s on this host's own login", err, filepath.Base(args[0])), false
			}
			note = strings.Join(o.Notes, "; ")
		}
		return outEnv, outArgs, note, true
	}
}

// RoutedProviders are the providers the client gateway set up in home routes (sorted): its setup
// is on and names them, its token is readable, and for antigravity a gateway CA is installed. On
// such a host the interactive CLIs and every Paseo agent of those providers run on the gateway's
// logins, not the host's own, so the usage meters leave the host's own logins alone. It reads only
// the setup: a gateway that is briefly down does not change it.
func RoutedProviders(home string) []string {
	if home == "" {
		return nil
	}
	cfg, err := ReadConfig(ConfigPath(home))
	if err != nil || cfg.Off || cfg.GatewayURL == "" {
		return nil
	}
	if _, err := ReadToken(TokenPath(home)); err != nil {
		return nil
	}
	var out []string
	for _, p := range cfg.Providers {
		if !slices.Contains(Providers, p) || slices.Contains(out, p) {
			continue
		}
		if p == "antigravity" && cfg.GatewayCA == "" {
			continue
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
