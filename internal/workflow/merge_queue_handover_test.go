package workflow

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

func TestHandoverRoundTrip(t *testing.T) {
	t.Parallel()
	current := handover{Since: time.Now(), Item: runner.PlanItem{RunID: "first", Patch: []string{}}}
	var saved handover
	if err := json.Unmarshal(mustJSON(current), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Item.Patch != nil || !saved.equal(current) {
		t.Fatal("empty patch did not survive the handover round trip")
	}
	current.Since = current.Since.In(time.FixedZone("other", 3600))
	if !saved.equal(current) {
		t.Fatal("same instant in another time zone changed the handover")
	}
	items := []runner.PlanItem{current.Item, {RunID: "second"}}
	args := []runner.PlanItem{saved.Item, {RunID: "second"}}
	if !equalPlanItems(items, args) {
		t.Fatal("empty patch changed assembly inputs")
	}
	args[0].Patch = []string{"a file.go"}
	if equalPlanItems(items, args) {
		t.Fatal("new patch left assembly inputs unchanged")
	}
}

func TestHandoverDetectsChanges(t *testing.T) {
	t.Parallel()
	h := handover{
		Step: 1, Change: 2, Approval: 3, Entry: 4, Control: 5, Since: time.Now(),
		Host: "worker", Runtime: RuntimeContainer, Orchestrator: "agent",
		Item: runner.PlanItem{
			RunID: "first", Sha: "head", Base: "base", Patch: []string{"a file.go"},
			Bundle: "bundle", Bytes: 10, SHA256: "digest", SoloWhy: "isolate",
		},
	}
	if !h.equal(h) {
		t.Fatal("identical handovers differ")
	}
	mutations := map[string]func(*handover){
		"Step":              func(h *handover) { h.Step++ },
		"Change":            func(h *handover) { h.Change++ },
		"Approval":          func(h *handover) { h.Approval++ },
		"Entry":             func(h *handover) { h.Entry++ },
		"Control":           func(h *handover) { h.Control++ },
		"Since":             func(h *handover) { h.Since = h.Since.Add(time.Nanosecond) },
		"Host":              func(h *handover) { h.Host += "2" },
		"Runtime":           func(h *handover) { h.Runtime = RuntimePaseo },
		"Orchestrator":      func(h *handover) { h.Orchestrator += "2" },
		"Item.RunID":        func(h *handover) { h.Item.RunID = "second" },
		"Item.Sha":          func(h *handover) { h.Item.Sha = "edited" },
		"Item.Base":         func(h *handover) { h.Item.Base = "new-base" },
		"Item.ReviewDigest": func(h *handover) { h.Item.ReviewDigest = "changed" },
		"Item.Patch":        func(h *handover) { h.Item.Patch = []string{"b file.go"} },
		"Item.Bundle":       func(h *handover) { h.Item.Bundle += "2" },
		"Item.Bytes":        func(h *handover) { h.Item.Bytes++ },
		"Item.SHA256":       func(h *handover) { h.Item.SHA256 += "2" },
		"Item.SoloWhy":      func(h *handover) { h.Item.SoloWhy = "" },
		"Item.ReviewedOn":   func(h *handover) { h.Item.ReviewedOn = "main" },
	}
	// Item is covered by its individual fields.
	if len(mutations) != reflect.TypeOf(h).NumField()-1+reflect.TypeOf(h.Item).NumField() {
		t.Fatal("update the mutations for the new handover or plan item fields")
	}
	for field, mutate := range mutations {
		changed := h
		mutate(&changed)
		if h.equal(changed) {
			t.Errorf("ignored change to %s", field)
		}
	}
}
