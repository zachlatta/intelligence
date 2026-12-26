package main

import (
	"errors"
	"strings"
	"testing"
)

func TestHostRunnerConfig(t *testing.T) {
	exe := func() (string, error) { return "/usr/local/bin/intelligence", nil }
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if r, err := hostRunnerConfig(env(map[string]string{}), exe); r != nil || err != nil {
		t.Fatalf("off by default: %v %v", r, err)
	}
	if _, err := hostRunnerConfig(env(map[string]string{"HOST_RUNNER_GATEWAY_URL": "https://gw:8443"}), exe); err == nil {
		t.Fatal("a runner variable without HOST_RUNNER=on was accepted")
	}
	on := map[string]string{"HOST_RUNNER": "on", "HOME": "/home/someone", "HOST_RUNNER_GATEWAY_URL": "https://gw.example:8443",
		"HOST_RUNNER_GATEWAY_ADDRS": "203.0.113.9", "HOST_RUNNER_NFT": "sudo -n nft"}
	r, err := hostRunnerConfig(env(on), exe)
	if err != nil {
		t.Fatal(err)
	}
	if r.StateDir != "/home/someone/.local/state/intelligence-runs" || r.GatewayProxy != "gw.example:3128" || r.Binary != "/usr/local/bin/intelligence" ||
		strings.Join(r.NFT, " ") != "sudo -n nft" || len(r.Policy.Gateway) != 1 {
		t.Fatalf("%+v", r)
	}
	// Agent transcripts are copied into the host user's home by default, among its own sessions.
	if cfg := r.managerConfig(); cfg.Network == nil || cfg.GatewayURL != "https://gw.example:8443" || cfg.TranscriptDir != "/home/someone" {
		t.Fatalf("manager config %+v", cfg)
	}
	for v, want := range map[string]string{"off": "", "/srv/sessions": "/srv/sessions"} {
		with := map[string]string{"HOST_RUNNER_TRANSCRIPTS_DIR": v}
		for k2, v2 := range on {
			with[k2] = v2
		}
		if r, err := hostRunnerConfig(env(with), exe); err != nil || r.managerConfig().TranscriptDir != want {
			t.Fatalf("HOST_RUNNER_TRANSCRIPTS_DIR=%s: %+v %v", v, r, err)
		}
	}
	// Tools the image does not bake (pdw): none unless HOST_RUNNER_TOOLS_DIR names a directory.
	if r.managerConfig().ToolsDir != "" {
		t.Fatalf("a tools directory by default: %q", r.managerConfig().ToolsDir)
	}
	withTools := map[string]string{"HOST_RUNNER_TOOLS_DIR": "/srv/intelligence-tools"}
	for k2, v2 := range on {
		withTools[k2] = v2
	}
	if r, err := hostRunnerConfig(env(withTools), exe); err != nil || r.managerConfig().ToolsDir != "/srv/intelligence-tools" {
		t.Fatalf("HOST_RUNNER_TOOLS_DIR: %+v %v", r, err)
	}
	if _, err := hostRunnerConfig(env(map[string]string{"HOST_RUNNER_TOOLS_DIR": "/srv/intelligence-tools"}), exe); err == nil {
		t.Fatal("HOST_RUNNER_TOOLS_DIR without HOST_RUNNER=on was accepted")
	}
	// Runs start from saved copies of their repositories unless the host says off.
	for v, want := range map[string]bool{"": true, "on": true, "off": false} {
		with := map[string]string{"HOST_RUNNER_SAVED_COPIES": v}
		for k2, v2 := range on {
			with[k2] = v2
		}
		if r, err := hostRunnerConfig(env(with), exe); err != nil || r.managerConfig().SavedCopies != want {
			t.Fatalf("HOST_RUNNER_SAVED_COPIES=%q: %+v %v", v, r, err)
		}
	}
	// And from saved setups, which are made of the copies, unless it says off for either.
	for _, c := range []struct {
		copies, setups string
		want           bool
	}{{"", "", true}, {"on", "on", true}, {"", "off", false}, {"off", "", false}, {"off", "on", false}} {
		with := map[string]string{"HOST_RUNNER_SAVED_COPIES": c.copies, "HOST_RUNNER_SAVED_SETUPS": c.setups}
		for k2, v2 := range on {
			with[k2] = v2
		}
		if r, err := hostRunnerConfig(env(with), exe); err != nil || r.managerConfig().SavedSetups != c.want || r.managerConfig().SavedCopies != (c.copies != "off") {
			t.Fatalf("%+v: %+v %v", c, r, err)
		}
	}
	for k, v := range map[string]string{"HOST_RUNNER": "yes", "HOST_RUNNER_SAVED_COPIES": "no", "HOST_RUNNER_SAVED_SETUPS": "no", "HOST_RUNNER_GATEWAY_URL": "ftp://gw", "HOST_RUNNER_GATEWAY_ADDRS": "",
		"HOST_RUNNER_STATE_DIR": "relative", "HOST_RUNNER_GATEWAY_PROXY": "nope",
		"HOST_RUNNER_TRANSCRIPTS_DIR": "relative", "HOST_RUNNER_TOOLS_DIR": "relative"} {
		bad := map[string]string{}
		for k2, v2 := range on {
			bad[k2] = v2
		}
		bad[k] = v
		if _, err := hostRunnerConfig(env(bad), exe); err == nil {
			t.Errorf("%s=%q accepted", k, v)
		}
	}
	if _, err := hostRunnerConfig(env(on), func() (string, error) { return "", errors.New("no") }); err == nil {
		t.Fatal("no binary accepted")
	}
}

// A run container cannot resolve names (its DNS is a sinkhole), so the gateway's names from
// HOST_RUNNER_GATEWAY_URL and _PROXY go into its /etc/hosts, at the first gateway address (IPv4
// first); an address in the URL needs no entry.
func TestHostRunnerConfigGatewayHosts(t *testing.T) {
	exe := func() (string, error) { return "/usr/local/bin/intelligence", nil }
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	base := map[string]string{"HOST_RUNNER": "on", "HOME": "/home/someone", "HOST_RUNNER_GATEWAY_URL": "https://gw.example:8443",
		"HOST_RUNNER_GATEWAY_ADDRS": "2001:db8::9, 203.0.113.9"}
	r, err := hostRunnerConfig(env(base), exe)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.managerConfig().Hosts, ","); got != "gw.example:203.0.113.9" {
		t.Fatalf("hosts %q", got)
	}
	base["HOST_RUNNER_GATEWAY_PROXY"] = "proxy.example:3128"
	base["HOST_RUNNER_GATEWAY_ADDRS"] = "2001:db8::9"
	if r, err = hostRunnerConfig(env(base), exe); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.managerConfig().Hosts, ","); got != "gw.example:[2001:db8::9],proxy.example:[2001:db8::9]" {
		t.Fatalf("hosts %q", got)
	}
	base["HOST_RUNNER_GATEWAY_URL"], base["HOST_RUNNER_GATEWAY_ADDRS"] = "https://203.0.113.9:8443", "203.0.113.9"
	delete(base, "HOST_RUNNER_GATEWAY_PROXY")
	if r, err = hostRunnerConfig(env(base), exe); err != nil || len(r.managerConfig().Hosts) != 0 {
		t.Fatalf("an address URL got hosts: %+v %v", r, err)
	}
}

func TestRunCheckpointsConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if s, err := runCheckpointsConfig(env(nil)); s != nil || err != nil {
		t.Fatal("off by default")
	}
	full := map[string]string{"RUN_CHECKPOINTS_S3_ENDPOINT": "https://fsn1.example.com", "RUN_CHECKPOINTS_S3_BUCKET": "cp",
		"RUN_CHECKPOINTS_S3_ACCESS_KEY_ID": "AKID", "RUN_CHECKPOINTS_S3_SECRET_ACCESS_KEY": "secret"}
	if s, err := runCheckpointsConfig(env(full)); err != nil || s == nil || s.Bucket != "cp" {
		t.Fatalf("%v %v", s, err)
	}
	delete(full, "RUN_CHECKPOINTS_S3_ACCESS_KEY_ID")
	if _, err := runCheckpointsConfig(env(full)); err == nil {
		t.Fatal("no access key accepted")
	}
	if _, err := runCheckpointsConfig(env(map[string]string{"RUN_CHECKPOINTS_S3_ENDPOINT": "https://x"})); err == nil {
		t.Fatal("an endpoint with no bucket accepted")
	}
}
