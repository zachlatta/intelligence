package workflow

import (
	"strings"
	"testing"
)

func TestSecretEnvName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"Stripe API key": "STRIPE_API_KEY", "  db/password! ": "DB_PASSWORD", "2fa seed": "SECRET_2FA_SEED", "!!!": "SECRET"} {
		if got := secretEnvName(in); got != want {
			t.Errorf("secretEnvName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := shellWord("Stripe API key"); got != "'Stripe API key'" {
		t.Errorf("shellWord = %s", got)
	}
	if got := shellWord("PIN"); got != "PIN" {
		t.Errorf("shellWord(PIN) = %s", got)
	}
}

func TestSecretRequestValidation(t *testing.T) {
	t.Parallel()
	// Rejected on non-ask moves.
	if _, err := ValidateSecretRequests("next", []SecretRequest{{Name: "API key"}}); err == nil {
		t.Fatal("accepted secrets on non-ask move")
	}
	// Duplicate names rejected case-insensitively.
	if _, err := ValidateSecretRequests("ask", []SecretRequest{{Name: "API Key"}, {Name: "api key"}}); err == nil {
		t.Fatal("accepted duplicate secret names")
	}
	// A name that is a UUID is rejected (fetches take a name or an id).
	if _, err := ValidateSecretRequests("ask", []SecretRequest{{Name: "11111111-2222-4333-8444-555555555555"}}); err == nil {
		t.Fatal("accepted a UUID as a secret name")
	}
	// Multiline name rejected.
	if _, err := ValidateSecretRequests("ask", []SecretRequest{{Name: "bad\nname"}}); err == nil {
		t.Fatal("accepted multiline secret name")
	}
	// Too many secrets rejected.
	many := make([]SecretRequest, maxSecretsPerAsk+1)
	for i := range many {
		many[i] = SecretRequest{Name: "key-" + string(rune('a'+i))}
	}
	if _, err := ValidateSecretRequests("ask", many); err == nil {
		t.Fatal("accepted more than maxSecretsPerAsk")
	}
}

func TestOrchestratorPromptMentionsSecretAskFlag(t *testing.T) {
	t.Parallel()
	prompt, err := OrchestratorPrompt("Demo", Starting, Vars{Run: "run-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, `--secret '<name>[: <purpose>]'`) || !strings.Contains(prompt, "intelligence secret") || strings.Contains(prompt, "Vaultwarden") {
		t.Fatalf("orchestrator prompt missing --secret instructions")
	}
	if !strings.Contains(prompt, "/account?host=<host>&providers=<csv>&name=<name>#gateway-tokens") {
		t.Fatalf("orchestrator prompt does not say how to link a prefilled client gateway token form")
	}
}
