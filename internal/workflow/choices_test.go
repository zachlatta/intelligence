package workflow

import (
	"slices"
	"strings"
	"testing"
)

func TestChoicesOfAnAsk(t *testing.T) {
	t.Parallel()
	two := func(a, b Choice) []Choice { return []Choice{a, b} }
	wait := Choice{"B", "Wait"}
	many := make([]Choice, 7)
	for i := range many {
		k := string(rune('A' + i))
		many[i] = Choice{k, "Option " + k}
	}
	for name, tc := range map[string]struct {
		move Move
		err  string // "" when it is taken
	}{
		"none":                         {Move{Move: "ask"}, ""},
		"two":                          {Move{Move: "ask", Choices: two(Choice{"A", "Go"}, wait)}, ""},
		"six":                          {Move{Move: "ask", Choices: many[:6]}, ""},
		"with a reason":                {Move{Move: "ask", BlockedBy: "security", Choices: two(Choice{"A", "Go"}, wait)}, ""},
		"80 characters, not bytes":     {Move{Move: "ask", Choices: two(Choice{"A", strings.Repeat("é", 80)}, wait)}, ""},
		"81 characters":                {Move{Move: "ask", Choices: two(Choice{"A", strings.Repeat("e", 81)}, wait)}, "1 to 80 characters"},
		"one":                          {Move{Move: "ask", Choices: many[:1]}, "2 to 6"},
		"seven":                        {Move{Move: "ask", Choices: many}, "2 to 6"},
		"no key":                       {Move{Move: "ask", Choices: two(Choice{"", "Go"}, wait)}, "key"},
		"a key for no address":         {Move{Move: "ask", Choices: two(Choice{"a/b", "Go"}, wait)}, "key"},
		"a key twice":                  {Move{Move: "ask", Choices: two(Choice{"b", "Go"}, wait)}, "have the key"},
		"no text":                      {Move{Move: "ask", Choices: two(Choice{"A", "  "}, wait)}, "1 to 80 characters"},
		"only a blank letter":          {Move{Move: "ask", Choices: two(Choice{"A", "\u3164"}, wait)}, "can be seen"},
		"only blank symbols":           {Move{Move: "ask", Choices: two(Choice{"A", "\u2800 \u2800"}, wait)}, "can be seen"},
		"only a mark":                  {Move{Move: "ask", Choices: two(Choice{"A", "\u0301"}, wait)}, "can be seen"},
		"one symbol":                   {Move{Move: "ask", Choices: two(Choice{"A", "👍"}, wait)}, ""},
		"a blank letter among others":  {Move{Move: "ask", Choices: two(Choice{"A", "Go\u3164now"}, wait)}, ""},
		"a text twice":                 {Move{Move: "ask", Choices: two(Choice{"A", "wait"}, wait)}, "same text"},
		"texts that differ in spaces":  {Move{Move: "ask", Choices: two(Choice{"A", "Keep  both\u00a0beds"}, Choice{"B", "keep both beds"})}, "same text"},
		"a line break":                 {Move{Move: "ask", Choices: two(Choice{"A", "Go\nnow"}, wait)}, "one line"},
		"a line separator":             {Move{Move: "ask", Choices: two(Choice{"A", "Go\u2028now"}, wait)}, "one line"},
		"a control character":          {Move{Move: "ask", Choices: two(Choice{"A", "Go\x07"}, wait)}, "one line"},
		"text drawn backwards":         {Move{Move: "ask", Choices: two(Choice{"A", "Go \u202enow"}, wait)}, "one line"},
		"not UTF-8":                    {Move{Move: "ask", Choices: two(Choice{"A", "Go\xff"}, wait)}, "one line"},
		"what would be kept as secret": {Move{Move: "ask", Choices: two(Choice{"A", "Use sk-" + strings.Repeat("a1", 10)}, wait)}, "secret"},
		"ahead of a step":              {Move{Move: "ask", ForStep: "land", Choices: two(Choice{"A", "Go"}, wait)}, "--for-step"},
		"with a secret":                {Move{Move: "ask", Secrets: []SecretRequest{{Name: "Key"}}, Choices: two(Choice{"A", "Go"}, wait)}, "secret"},
		"about a credential":           {Move{Move: "ask", BlockedBy: " Credential", Choices: two(Choice{"A", "Go"}, wait)}, "secret"},
		"on another move":              {Move{Move: "next", Choices: two(Choice{"A", "Go"}, wait)}, "goes with ask"},
	} {
		got, err := ValidateChoices(tc.move)
		switch {
		case tc.err == "" && (err != nil || !slices.Equal(got, tc.move.Choices)):
			t.Errorf("%s: %v %v", name, got, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: %v, want %q", name, err, tc.err)
		}
	}
	got, err := ValidateChoices(Move{Move: "ask", Choices: two(Choice{" A ", " Go "}, wait)})
	spaced := Choice{"A", "Keep  both"}
	if got, err := ValidateChoices(Move{Move: "ask", Choices: two(spaced, wait)}); err != nil || got[0] != spaced {
		t.Errorf("inner spaces are not kept as written: %v %v", got, err)
	}
	if err != nil || got[0] != (Choice{"A", "Go"}) {
		t.Errorf("outer spaces: %v %v", got, err)
	}
}

// Which ask is a sign-off's is a matter of the ask alone.
func TestIsSignoffAsk(t *testing.T) {
	t.Parallel()
	d := Definition{Steps: []Step{{Kind: KindStep}, {Kind: KindSignoff}, {Kind: KindStep}}}
	later := 1
	for step, want := range map[int]bool{-1: false, 0: false, 1: true, 2: false, 3: false} {
		if isSignoffAsk(d, step, nil) != want {
			t.Errorf("step %d", step)
		}
	}
	if isSignoffAsk(d, 0, &later) {
		t.Error("an ask ahead of the sign-off is a question")
	}
}

// The orchestrator of every workflow, saved ones like Factory Task too, hears of --choice.
func TestOrchestratorsAreToldOfChoices(t *testing.T) {
	t.Parallel()
	prompt, err := OrchestratorPrompt("Factory Task", Starting, Vars{Run: "r1", Input: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[--choice '<key>=<short text>']", "Zach gets a button for each"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
}
