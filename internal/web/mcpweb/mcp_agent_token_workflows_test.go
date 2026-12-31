package mcpweb

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// agentTokenGrantRow is what was granted, as the table holds it.
func agentTokenGrantRow(t *testing.T, h http.Handler, id string) (status, scope, actions, workflows, repos string) {
	t.Helper()
	if err := h.(*testServer).DB.Owner.QueryRow(t.Context(), `SELECT status, coalesce(scope, ''), array_to_string(coalesce(actions, '{}'), ','),
		array_to_string(ARRAY(SELECT x::text FROM unnest(workflow_ids) x ORDER BY 1), ','), array_to_string(launch_repos, ',')
		FROM agent_approval_tokens WHERE id = $1`, id).Scan(&status, &scope, &actions, &workflows, &repos); err != nil {
		t.Fatal(err)
	}
	return
}

func sortedJoin(ids ...string) string {
	out := append([]string(nil), ids...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return strings.Join(out, ",")
}

// TestAgentTokenInlineReviewOfAWorkflowSelection: the inline MCP panel shows a request over a
// selection of workflows by name, id and project reach, with every action asked for (launch and
// create included) shown and checked, an unrestricted matched project called out, and the launch
// repository field saying it restricts launches only. Approving the panel as it opens grants
// everything asked over the whole selection, launch and create included; the owner may uncheck
// actions, narrow the selection and restrict launch repositories; anything wider, or no action at
// all, is refused; and the panel then shows the effective grant.
func TestAgentTokenInlineReviewOfAWorkflowSelection(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	fixed := fixedWorkflow(t, h)
	mappedDef := workflow.Starting
	mappedDef.Project = workflow.Project{Mode: workflow.ProjectMap, Routes: []workflow.ProjectRoute{
		{Keys: []string{"alpha"}, Directory: "/w/app", Slug: "example/app"},
	}}
	mapped := createWorkflow(t, h, mappedDef)
	match := createWorkflow(t, h, workflow.Starting)
	outside := createWorkflow(t, h, workflow.Starting)
	_, token := mintMCP(t, h)
	selection := `"scope":"workflows","workflows":["` + fixed + `","` + mapped + `","` + match + `"]`

	asked := requestAgentToken(t, h, key, `{`+selection+`,"actions":["approve","input","launch","create"],"ttl":"8h","reason":"Run the docs workflows"}`)
	s := showAgentToken(t, h, token, asked.ID)
	body, version := agentTokenPanel(t, h, s.EmbedURL)
	for _, want := range []string{"Selected workflows", fixed, mapped, match, "fixed: /w/app", "routes: /w/app (example/app)",
		"match: any repository host host-1 reports", "data-open-launch", "launches only",
		"Launch a run of a selected workflow", "Create a new workflow",
		`name="workflows" value="` + fixed + `" checked`, `name="workflows" value="` + match + `" checked`,
		`name="actions" value="approve" checked`, `name="actions" value="input" checked`,
		`name="actions" value="launch" checked`, `name="actions" value="create" checked`} {
		if !strings.Contains(body, want) {
			t.Errorf("panel lacks %q", want)
		}
	}
	if regexp.MustCompile(`value="(launch|create)">`).MatchString(body) {
		t.Errorf("panel leaves launch or create, which were asked for, unchecked")
	}
	if strings.Contains(body, "stay off") || strings.Contains(body, "never grants") {
		t.Errorf("panel still says launch and create stay off")
	}
	if strings.Contains(body, "cannot show") || strings.Contains(body, outside) {
		t.Errorf("panel fails closed on, or offers more than, the request")
	}
	tok := extractEmbedToken(t, s.EmbedURL)
	// What the panel posts when the owner approves it as it opens.
	asOpened := url.Values{"token": {tok}, "version": {version},
		"actionsShown": {"1"}, "actions": {"approve", "input", "launch", "create"},
		"workflowsShown": {"1"}, "workflows": {fixed, mapped, match}, "launchReposShown": {"1"}, "launchRepos": {""}}
	if code, q := decideInline(t, h, asked.ID, "approve", asOpened, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve as opened = %d %v", code, q)
	}
	if status, scope, actions, wfs, repos := agentTokenGrantRow(t, h, asked.ID); status != "approved" || scope != "workflows" ||
		actions != "approve,input,launch,create" || wfs != sortedJoin(fixed, mapped, match) || repos != "" {
		t.Errorf("approved as opened = %s %s %s [%s] [%s]", status, scope, actions, wfs, repos)
	}
	body, _ = agentTokenPanel(t, h, s.EmbedURL)
	granted := body[strings.Index(body, `aria-label="What was granted"`):]
	for _, want := range []string{"Selected workflows", fixed, mapped, match, "fixed: /w/app", "approve", "input", "<b>launch</b>", "<b>create</b>"} {
		if !strings.Contains(granted, want) {
			t.Errorf("granted panel lacks %q", want)
		}
	}

	// A post that never showed the actions (approve as asked) grants every action asked, too.
	plain := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+fixed+`","actions":["approve","launch","create"]}`)
	s = showAgentToken(t, h, token, plain.ID)
	_, version = agentTokenPanel(t, h, s.EmbedURL)
	if code, q := decideInline(t, h, plain.ID, "approve", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}}, opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("approve as asked = %d %v", code, q)
	}
	if _, _, actions, _, _ := agentTokenGrantRow(t, h, plain.ID); actions != "approve,launch,create" {
		t.Errorf("approved as asked = %s, want approve,launch,create", actions)
	}

	// Narrowed: two of the three, launch checked, restricted to one repository.
	narrow := requestAgentToken(t, h, key, `{`+selection+`,"actions":["approve","launch"],"ttl":"8h"}`)
	s = showAgentToken(t, h, token, narrow.ID)
	_, version = agentTokenPanel(t, h, s.EmbedURL)
	tok = extractEmbedToken(t, s.EmbedURL)
	form := func(extra url.Values) url.Values {
		f := url.Values{"token": {tok}, "version": {version}, "actionsShown": {"1"}, "workflowsShown": {"1"}, "launchReposShown": {"1"}}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	for name, tc := range map[string]struct {
		form url.Values
		err  string
	}{
		"a workflow not asked for": {form(url.Values{"actions": {"approve"}, "workflows": {fixed, outside}}), "too_wide"},
		"no workflow":              {form(url.Values{"actions": {"approve"}}), "refused"},
		"no action":                {form(url.Values{"workflows": {fixed}}), "refused"},
		"create, not asked for":    {form(url.Values{"actions": {"approve", "create"}, "workflows": {fixed}}), "too_wide"},
	} {
		if code, q := decideInline(t, h, narrow.ID, "approve", tc.form, opaqueForm); code != http.StatusSeeOther || q.Get("err") != tc.err {
			t.Errorf("%s: %d %v, want err=%s", name, code, q, tc.err)
		}
	}
	if status, _, _, _, _ := agentTokenGrantRow(t, h, narrow.ID); status != "pending" {
		t.Fatalf("a refused decision changed the request: %s", status)
	}
	if code, q := decideInline(t, h, narrow.ID, "approve", form(url.Values{"actions": {"approve", "launch"}, "workflows": {fixed, match}, "launchRepos": {"github.com/example/app"}}), opaqueForm); code != http.StatusSeeOther || q.Get("decided") != "approve" {
		t.Fatalf("narrowed approve = %d %v", code, q)
	}
	if _, scope, actions, wfs, repos := agentTokenGrantRow(t, h, narrow.ID); scope != "workflows" || actions != "approve,launch" ||
		wfs != sortedJoin(fixed, match) || !strings.Contains(repos, "example/app") || strings.Contains(repos, ",") {
		t.Errorf("narrowed = %s %s [%s] [%s]", scope, actions, wfs, repos)
	}
	body, _ = agentTokenPanel(t, h, s.EmbedURL)
	granted = body[strings.Index(body, `aria-label="What was granted"`):]
	for _, want := range []string{fixed, match, "<b>launch</b>", "github.com/example/app", "launches only"} {
		if !strings.Contains(granted, want) {
			t.Errorf("narrowed grant panel lacks %q", want)
		}
	}
	if strings.Contains(granted, mapped) {
		t.Errorf("narrowed grant panel shows the workflow left out")
	}

	// Asked only to launch: approving with nothing checked grants nothing.
	only := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+fixed+`","actions":["launch"]}`)
	s = showAgentToken(t, h, token, only.ID)
	body, version = agentTokenPanel(t, h, s.EmbedURL)
	if !strings.Contains(body, `name="actions" value="launch" checked`) || !strings.Contains(body, "fixed: /w/app") {
		t.Errorf("launch-only panel: %s", body)
	}
	if code, q := decideInline(t, h, only.ID, "approve", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {version}, "actionsShown": {"1"}}, opaqueForm); code != http.StatusSeeOther || q.Get("err") != "refused" {
		t.Errorf("approve of a launch-only request with nothing checked = %d %v", code, q)
	}
	if status, _, _, _, _ := agentTokenGrantRow(t, h, only.ID); status != "pending" {
		t.Errorf("launch-only request = %s, want pending", status)
	}
}
