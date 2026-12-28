package gateway

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	flashModel = "gemini-3.5-flash-lite"
	gptModel   = "gpt-oss-120b-medium"
	// oneModelRefusal is how Google refuses one model that is out of capacity, whatever its group has left.
	oneModelRefusal = `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 7m54s.","status":"RESOURCE_EXHAUSTED"}}`
	oneModelWait    = 7*time.Minute + 54*time.Second
)

// wantRefusal checks that the gateway itself refused r for wait, in a message that has the first
// word and not the second.
func (f *groupFixture) wantRefusal(t *testing.T, r routedResponse, wait time.Duration, has, lacks string) {
	t.Helper()
	f.want(t, r, 429, "")
	var e struct {
		Error struct{ Message, Status string }
	}
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.Error.Status != errNoLogin {
		t.Fatalf("not the gateway's refusal (%v): %s", err, r.body)
	}
	if got, want := r.header.Get("Retry-After"), strconv.Itoa(int(wait/time.Second)); got != want {
		t.Fatalf("retry-after %s, want %s: %s", got, want, r.body)
	}
	if until := f.clk.now().Add(wait).UTC().Format(time.RFC3339); !strings.Contains(e.Error.Message, until) {
		t.Fatalf("the refusal does not say %s: %s", until, r.body)
	}
	if !strings.Contains(e.Error.Message, has) || strings.Contains(e.Error.Message, lacks) {
		t.Fatalf("the refusal should say %q and not %q: %s", has, lacks, r.body)
	}
}

// Google refuses one small model that is out of capacity: the group's main model goes on at once,
// and only the small one is refused, by name, until the time Google gave.
func TestOneRefusedModelLeavesItsGroupWorking(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.refuses("a", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 429, "a streamGenerateContent "+flashModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.wantRefusal(t, f.generate(t, flashModel), oneModelWait, "the model "+flashModel, "model group")
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)

	f.refuses("a", "flash-lite", "")
	f.clk.add(oneModelWait + time.Second)
	f.want(t, f.generate(t, flashModel), 200, "a streamGenerateContent "+flashModel)
}

// The same refusal while a fresh reading shows the group used up holds the whole group.
func TestARefusalWithTheGroupUsedUpHoldsTheGroup(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.meter(t, "gemini/5h", 100, time.Minute, 3*time.Hour)
	f.refuses("a", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 429, "a streamGenerateContent "+flashModel)
	f.wantRefusal(t, f.generate(t, geminiModel), 3*time.Hour, "gemini model group", "the model ")
	// The group's hold outlasts the model's own, so it is what the model waits for too.
	f.wantRefusal(t, f.generate(t, flashModel), 3*time.Hour, "gemini model group", "the model ")
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
	f.want(t, f.call(t, "fetchAvailableModels", `{}`), 200, "a fetchAvailableModels")
}

// A newer reading with quota left ends the group's hold at once, and leaves the model's own.
func TestANewerReadingLeavesOnlyTheModelsOwnHold(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.meter(t, "gemini/5h", 100, 2*time.Minute, 3*time.Hour)
	f.refuses("a", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 429, "a streamGenerateContent "+flashModel)
	f.wantRefusal(t, f.generate(t, geminiModel), 3*time.Hour, "gemini model group", "the model ")
	f.meter(t, "gemini/5h", 60, 0, 3*time.Hour)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.wantRefusal(t, f.generate(t, flashModel), oneModelWait, "the model "+flashModel, "model group")
}

// With no reading at all, nothing says a refused Claude model's group is used up: the group's other
// model is tried, once, and then held by its own refusal.
func TestWithNoReadingEachModelIsTriedOnce(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.refuses("a", "claude", bareRefusal)
	f.refuses("a", "gpt", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel)
	f.wantRefusal(t, f.generate(t, claudeModel), time.Minute, "the model "+claudeModel, "model group")
	f.want(t, f.generate(t, gptModel), 429, "a streamGenerateContent "+gptModel)
	f.wantRefusal(t, f.generate(t, gptModel), time.Minute, "the model "+gptModel, "model group")
}

// A model held for longer than its used-up group waits for its own end, and the rest of the group
// for the group's.
func TestAModelHeldPastItsGroupWaitsForItsOwnEnd(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.meter(t, "gemini/5h", 100, time.Minute, 3*time.Minute)
	f.refuses("a", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 429, "a streamGenerateContent "+flashModel)
	r := f.generate(t, flashModel)
	f.wantRefusal(t, r, oneModelWait, "the model "+flashModel, "model group")
	f.wantRefusal(t, f.generate(t, geminiModel), 3*time.Minute, "gemini model group", "the model ")

	f.clk.add(3*time.Minute + time.Second)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.wantRefusal(t, f.generate(t, flashModel), oneModelWait-3*time.Minute-time.Second, "the model "+flashModel, "model group")
}

// With two logins, a held model moves alone: the group's other model keeps its login, and with it
// its prompt cache.
func TestAHeldModelAloneFailsOver(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a", "b")
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.refuses("a", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 200, "a streamGenerateContent "+flashModel+", b streamGenerateContent "+flashModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.want(t, f.generate(t, flashModel), 200, "b streamGenerateContent "+flashModel)
	f.want(t, f.call(t, "loadCodeAssist", `{}`), 200, "a loadCodeAssist")

	// Refused on b too, with a's group used up by now: the logins are held for different reasons, so
	// the refusal names the model, and the first to come back is b.
	f.clk.add(oneModelWait + time.Second)
	f.meter(t, "gemini/5h", 100, oneModelWait+time.Second, 3*time.Hour) // read just now by the database's clock, which stands
	f.refuses("b", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 429, "b streamGenerateContent "+flashModel+", a streamGenerateContent "+flashModel)
	f.wantRefusal(t, f.generate(t, flashModel), oneModelWait, "the model "+flashModel, "model group")
	f.want(t, f.generate(t, geminiModel), 200, "b streamGenerateContent "+geminiModel) // b has the group free
	f.want(t, f.generate(t, claudeModel), 200, "a streamGenerateContent "+claudeModel)
}
