package web

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/zachlatta/intelligence/internal/schedule"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// proposalItem is one workflow or schedule of a proposal that updates several, with its own change.
type proposalItem struct {
	ID, Name, URL string
	Changes       []proposalChange
}

// groupProposalItems is what a workflow_update or schedule_update proposal changes, item by item.
func groupProposalItems(op string, beforeJSON, afterJSON []byte) (string, []proposalItem, error) {
	var before, after workflow.GroupState
	if err := json.Unmarshal(beforeJSON, &before); err != nil {
		return "", nil, err
	}
	if err := json.Unmarshal(afterJSON, &after); err != nil {
		return "", nil, err
	}
	if len(before.Items) != len(after.Items) {
		return "", nil, fmt.Errorf("a %s proposal of %d items changes %d", op, len(before.Items), len(after.Items))
	}
	items := make([]proposalItem, 0, len(before.Items))
	for i, was := range before.Items {
		item := proposalItem{ID: was.ID, Name: was.Name, URL: "/workflows/" + was.ID}
		var err error
		if op == workflow.OpScheduleUpdate {
			item.URL = "/schedules/" + was.ID
			item.Changes, err = changesOf(was.State, after.Items[i].State, scheduleChanges)
		} else {
			item.Changes, err = changesOf(was.State, after.Items[i].State, proposalChanges)
		}
		if err != nil {
			return "", nil, err
		}
		items = append(items, item)
	}
	return before.Name, items, nil
}

func changesOf[S any](before, after json.RawMessage, changes func(a, b *S) []proposalChange) ([]proposalChange, error) {
	var a, b S
	if err := json.Unmarshal(before, &a); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(after, &b); err != nil {
		return nil, err
	}
	return changes(&a, &b), nil
}

func scheduleChanges(a, b *schedule.Snapshot) []proposalChange {
	var out []proposalChange
	add := func(label, x, y string) {
		if x != y {
			out = append(out, proposalChange{label, x, y, proposalLineDiff(x, y)})
		}
	}
	// addWords shows x and y in words, or as they are saved where those are the same for both.
	addWords := func(label, x, y, savedX, savedY string) {
		if x == y {
			x, y = savedX, savedY
		}
		add(label, x, y)
	}
	number := func(n *int) string {
		if n == nil {
			return "no limit"
		}
		return strconv.Itoa(*n)
	}
	until := func(t *time.Time) string {
		if t == nil {
			return "no end date"
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	workflowOf := func(s *schedule.Snapshot) string { return s.WorkflowName + " (" + s.WorkflowID + ")" }
	catchUp := func(s *schedule.Snapshot) string {
		return schedule.Schedule{CatchUpSeconds: s.CatchUpSeconds}.CatchUpText()
	}
	add("Schedule name", a.Name, b.Name)
	if a.WorkflowID != b.WorkflowID {
		add("Workflow", workflowOf(a), workflowOf(b))
	}
	addWords("Runs", a.Cadence(), b.Cadence(), savedCadence(a), savedCadence(b))
	add("Input each run gets", a.Input, b.Input)
	addWords("Model", a.Text(nil), b.Text(nil), prettyProposal(a.Model), prettyProposal(b.Model))
	add("Host", schedule.HostText(a.Host), schedule.HostText(b.Host))
	add("Repository", a.Repo, b.Repo)
	add("While a run is unfinished", a.Overlap, b.Overlap)
	add("Queue priority", a.QueuePriority, b.QueuePriority)
	add("Still runs when late by up to", catchUp(a), catchUp(b))
	add("Most runs", number(a.MaxRuns), number(b.MaxRuns))
	add("Until", until(a.ExpiresAt), until(b.ExpiresAt))
	add("Its V2 runs may end it", strconv.FormatBool(a.RunsMayEnd), strconv.FormatBool(b.RunsMayEnd))
	add("Source", a.Source, b.Source)
	return out
}

func savedCadence(s *schedule.Snapshot) string {
	return prettyProposal(map[string]any{"cron": s.Cron, "timezone": s.Timezone, "everySeconds": s.EverySeconds, "at": s.RunAt})
}

// IsSeveral says whether the proposal is a workflow_update or schedule_update, whose changes are in Items.
func (p proposalView) IsSeveral() bool { return workflow.IsGroupOperation(p.Operation) }

// ItemNoun is what the proposal changes: a bot, a schedule or a workflow.
func (p proposalView) ItemNoun() string {
	switch {
	case p.IsBot:
		return "bot"
	case p.Operation == workflow.OpScheduleUpdate:
		return "schedule"
	}
	return "workflow"
}
