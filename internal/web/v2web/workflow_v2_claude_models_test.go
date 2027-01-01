package v2web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// offers makes name a host of the rig's account that reports providers and runs client version.
func (g *v2Rig) offers(name, version, providers string) {
	g.t.Helper()
	keyOf(g.t, g.h, name)
	if _, err := g.d.Owner.Exec(g.t.Context(), `INSERT INTO hosts (name, last_seen, client_version, providers) VALUES ($1, now(), $2, $3::text::jsonb)
		ON CONFLICT (name) DO UPDATE SET last_seen = now(), client_version = $2, providers = $3::text::jsonb`, name, version, providers); err != nil {
		g.t.Fatal(err)
	}
}

// createRaw is the run's create command as its host gets it.
func (g *v2Rig) createRaw(run string) string {
	g.t.Helper()
	var raw json.RawMessage
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT args FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1`, run).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	return string(raw)
}

func (g *v2Rig) paseoConfig(run string) string {
	return filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", ".paseo", "config.json")
}

// A V2 run's container offers the Claude models the account's permanent hosts do, so an
// orchestrator on one the runtime image's own catalog (images.manifest) lacks starts: nothing
// refuses it for the image's catalog, and the container's Paseo finds it in its config.
func TestV2ContainerGetsThePermanentHostsClaudeModels(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	g.offers("host-a", "v", `[]`)
	g.offers("host-b", "an-older-one", `[
		{"name":"claude","available":true,"models":[{"id":"claude-opus-5-6","label":"Opus 5.6","thinking":["low","medium"],"defaultThinking":"medium"}]},
		{"name":"codex","available":true,"models":[{"id":"gpt-x"}]}]`)
	g.offers("burst-1", "v", `[{"name":"claude","available":true,"models":[{"id":"claude-burst"}]}]`)
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET ephemeral = true WHERE name = 'burst-1'`); err != nil {
		t.Fatal(err)
	}
	def := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	def.Orchestrator.Model = "claude-opus-5-6"
	run := g.start(g.workflow("Newer model", def), "Add a feature")
	var listed int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM images WHERE kind = 'runtime' AND (manifest -> 'catalog')::text LIKE '%claude-opus-5-6%'`).Scan(&listed); err != nil || listed != 0 {
		t.Fatalf("the image lists the model (%d, %v): this test needs one it lacks", listed, err)
	}
	g.pass()
	models := g.createArgs(run).ClaudeModels
	if len(models) != 1 || models[0].ID != "claude-opus-5-6" || models[0].Label != "Opus 5.6" || strings.Join(models[0].Thinking, ",") != "low,medium" ||
		models[0].DefaultThinking != "medium" {
		t.Fatalf("claudeModels = %+v", models)
	}

	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		t.Fatalf("host-a ran %v", kinds)
	}
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("the run is %s", status)
	}
	b, err := os.ReadFile(g.paseoConfig(run))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Agents struct {
			Providers struct {
				Claude struct {
					AdditionalModels []struct {
						ID              string `json:"id"`
						ThinkingOptions []struct {
							ID        string `json:"id"`
							IsDefault bool   `json:"isDefault"`
						} `json:"thinkingOptions"`
					} `json:"additionalModels"`
				} `json:"claude"`
			} `json:"providers"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	got := cfg.Agents.Providers.Claude.AdditionalModels
	if len(got) != 1 || got[0].ID != "claude-opus-5-6" || len(got[0].ThinkingOptions) != 2 || got[0].ThinkingOptions[0].IsDefault || !got[0].ThinkingOptions[1].IsDefault {
		t.Fatalf("the container's Paseo config: %s", b)
	}
}

// With no Claude model on a permanent host, or on a host whose client is not the server's version
// (it would refuse the field), the create command is what it was, and so is the container.
func TestV2ContainerWithoutClaudeModels(t *testing.T) {
	t.Parallel()
	const claude = `[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-6"}]}]`
	for name, host := range map[string]struct{ version, providers string }{
		"none offered":   {"v", `[{"name":"codex","available":true,"models":[{"id":"gpt-x"}]}]`},
		"an older host":  {"an-older-one", claude},
		"never reported": {"", claude},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newV2Rig(t)
			g.offers("host-a", host.version, host.providers)
			run := g.start(g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Add a feature")
			g.pass()
			if raw := g.createRaw(run); strings.Contains(raw, "claudeModels") {
				t.Fatalf("run_container_create %s", raw)
			}
			g.deliver()
			if status, _, _ := g.run(run); status != workflow.Running {
				t.Fatalf("the run is %s", status)
			}
			if _, err := os.Stat(g.paseoConfig(run)); !os.IsNotExist(err) {
				t.Fatalf("the container has a Paseo config (%v)", err)
			}
		})
	}
}
