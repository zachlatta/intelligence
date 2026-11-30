package workflow

import (
	"strings"
	"testing"
	"time"
)

func TestValidateSecretSlotsAndLaunchSecrets(t *testing.T) {
	t.Parallel()

	// Valid slots pass and are trimmed.
	slots, err := ValidateSecretSlots([]SecretRequest{
		{Name: "  Stripe API key  ", Purpose: "  Read invoices  ", Username: "  acct_1 "},
		{Name: "Deploy key", Multiline: true},
	})
	if err != nil {
		t.Fatalf("ValidateSecretSlots: %v", err)
	}
	if len(slots) != 2 || slots[0].Name != "Stripe API key" || slots[0].Purpose != "Read invoices" || slots[0].Username != "acct_1" || !slots[1].Multiline {
		t.Fatalf("unexpected slots: %+v", slots)
	}

	// Duplicate slot names rejected case-insensitively.
	if _, err := ValidateSecretSlots([]SecretRequest{{Name: "API key"}, {Name: "api key"}}); err == nil {
		t.Fatal("accepted duplicate slot names")
	}

	// Valid launch submissions pass.
	subs, err := validateLaunchSecrets([]LaunchSecretSubmission{
		{Name: "  API key  ", Value: "s3cr3t-value-1"},
		{Name: "PEM key", Value: "line1\nline2", Multiline: true},
	})
	if err != nil {
		t.Fatalf("validateLaunchSecrets: %v", err)
	}
	if len(subs) != 2 || subs[0].Name != "API key" || !subs[1].Multiline {
		t.Fatalf("unexpected submissions: %+v", subs)
	}

	// Empty value rejected.
	if _, err := validateLaunchSecrets([]LaunchSecretSubmission{{Name: "API key", Value: ""}}); err == nil {
		t.Fatal("accepted empty launch secret value")
	}
	// Duplicate submission names rejected case-insensitively.
	if _, err := validateLaunchSecrets([]LaunchSecretSubmission{
		{Name: "API key", Value: "val-1"},
		{Name: "api key", Value: "val-2"},
	}); err == nil {
		t.Fatal("accepted duplicate launch secret names")
	}
	// NUL byte rejected.
	if _, err := validateLaunchSecrets([]LaunchSecretSubmission{{Name: "API key", Value: "abc\x00def"}}); err == nil {
		t.Fatal("accepted NUL in launch secret value")
	}
	// UUID name rejected.
	if _, err := validateLaunchSecrets([]LaunchSecretSubmission{{Name: "11111111-2222-4333-8444-555555555555", Value: "val-1"}}); err == nil {
		t.Fatal("accepted UUID as launch secret name")
	}
	// Too many submissions rejected.
	many := make([]LaunchSecretSubmission, maxSecretsPerAsk+1)
	for i := range many {
		many[i] = LaunchSecretSubmission{Name: "key-" + string(rune('a'+i)), Value: "val"}
	}
	if _, err := validateLaunchSecrets(many); err == nil {
		t.Fatal("accepted more than maxSecretsPerAsk launch secrets")
	}
}

func TestLaunchSecretLeakGuard(t *testing.T) {
	t.Parallel()
	subs := []LaunchSecretSubmission{
		{Name: "API key", Value: "super-secret-token-99"},
		{Name: "PIN", Value: "1234"}, // shorter than minLeakCheckLen (6), allowed to appear in prose
	}
	if err := checkLaunchSecretLeaks(subs, "Run billing sync with PIN 1234", "Summary"); err != nil {
		t.Fatalf("unexpected leak refusal for short PIN: %v", err)
	}
	if err := checkLaunchSecretLeaks(subs, "Use super-secret-token-99 for auth", "Summary"); err == nil {
		t.Fatal("failed to reject secret value appearing in input")
	}
	if err := checkLaunchSecretLeaks(subs, "Clean input", "Summary mentioning super-secret-token-99"); err == nil {
		t.Fatal("failed to reject secret value appearing in summary")
	}
}

func TestOrchestratorPromptIncludesLaunchSecretsNotProjectPrompt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	exp := now.Add(SecretTTL)
	sec := formatLaunchSecretsSection("run-42", "box-1", now, []launchSecretRow{
		{ID: "s1", Name: "Stripe API key", Username: "acct_demo", Status: "stored", ExpiresAt: &exp},
		{ID: "s2", Name: "Deploy key", Status: "dismissed"},
		{ID: "s3", Name: "Old token", Status: "purged", PurgeReason: "deleted"},
	})
	prompt, err := OrchestratorPrompt("Demo", Starting, Vars{
		Run:           "run-42",
		Input:         "Sync billing data",
		LaunchSecrets: sec,
	})
	if err != nil {
		t.Fatalf("OrchestratorPrompt: %v", err)
	}
	for _, want := range []string{
		"Secrets attached at launch",
		"intelligence secret env --run run-42 STRIPE_API_KEY='Stripe API key' -- <command>",
		"intelligence secret get --run run-42 --to-file <path> 'Stripe API key'",
		"(username: acct_demo)",
		"Not available at launch (skipped): \"Deploy key\"",
		"Not available at launch (deleted): \"Old token\"",
		"intelligence workflow ask --secret",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("OrchestratorPrompt missing %q:\n%s", want, prompt)
		}
	}
	// ProjectPrompt must never include launch secrets.
	proj, err := ProjectPrompt("run-42", Starting, "Sync billing data", []string{"/w/demo"})
	if err != nil {
		t.Fatalf("ProjectPrompt: %v", err)
	}
	if strings.Contains(proj, "Secrets attached at launch") || strings.Contains(proj, "intelligence secret") {
		t.Fatalf("ProjectPrompt unexpectedly contains launch secret instructions:\n%s", proj)
	}
}
