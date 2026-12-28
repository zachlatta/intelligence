package gateway

import (
	"strings"
	"testing"
	"time"
)

// A reading from a clock that runs hours ahead would stay fresh for hours, so it holds no group:
// only the refused model is held.
func TestAReadingFromTheFutureHoldsNoGroup(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.meter(t, "gemini/5h", 100, -3*time.Hour, 3*time.Hour)
	f.refuses("a", "flash-lite", oneModelRefusal)
	f.want(t, f.generate(t, flashModel), 429, "a streamGenerateContent "+flashModel)
	f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
	f.wantRefusal(t, f.generate(t, flashModel), oneModelWait, "the model "+flashModel, "model group")
}

// A group stays held only on readings that could have begun the hold: a newer one from the future,
// or whose reset is unknown or further off than the window is long, ends it, and leaves the model's
// own hold.
func TestAnImplausibleReadingKeepsNoGroupHeld(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		window    string
		age, left time.Duration
		noReset   bool
	}{
		{name: "from the future", window: "gemini/5h", age: -3 * time.Hour, left: 3 * time.Hour},
		{name: "no reset", window: "gemini/5h", left: 3 * time.Hour, noReset: true},
		{name: "reset 30 days off, 5h window", window: "gemini/5h", left: 30 * 24 * time.Hour},
		{name: "reset 30 days off, 7d window", window: "gemini/7d", left: 30 * 24 * time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newGroupFixture(t, "a")
			f.meter(t, c.window, 100, 2*time.Minute, 3*time.Hour)
			f.refuses("a", "flash-lite", oneModelRefusal)
			f.want(t, f.generate(t, flashModel), 429, "a streamGenerateContent "+flashModel)
			f.wantRefusal(t, f.generate(t, geminiModel), 3*time.Hour, "gemini model group", "the model ")

			f.meter(t, c.window, 100, c.age, c.left)
			if c.noReset {
				if _, err := f.d.Owner.Exec(t.Context(), `UPDATE usage_readings SET resets_at = NULL WHERE last_observed = $1`, f.clk.now()); err != nil {
					t.Fatal(err)
				}
			}
			f.want(t, f.generate(t, geminiModel), 200, "a streamGenerateContent "+geminiModel)
			f.wantRefusal(t, f.generate(t, flashModel), oneModelWait, "the model "+flashModel, "model group")
		})
	}
}

// With both groups used up on the only login, neither refusal says that anything still works.
func TestWithBothGroupsUsedUpNoRefusalPromisesTheOther(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "a")
	f.meter(t, "claude-gpt/5h", 100, time.Minute, 2*time.Hour)
	f.meter(t, "gemini/5h", 100, time.Minute, 3*time.Hour)
	f.refuses("a", "claude", bareRefusal)
	f.refuses("a", "gemini", bareRefusal)
	f.want(t, f.generate(t, claudeModel), 429, "a streamGenerateContent "+claudeModel)
	f.want(t, f.generate(t, geminiModel), 429, "a streamGenerateContent "+geminiModel)
	for model, held := range map[string]struct {
		group string
		wait  time.Duration
	}{claudeModel: {"claude-gpt", 2 * time.Hour}, geminiModel: {"gemini", 3 * time.Hour}} {
		r := f.generate(t, model)
		f.wantRefusal(t, r, held.wait, "the "+held.group+" model group", "still work")
		if strings.Contains(strings.ToLower(r.body), "other") {
			t.Errorf("the refusal speaks of others: %s", r.body)
		}
	}
}
