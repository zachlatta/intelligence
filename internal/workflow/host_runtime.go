package workflow

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// The end of V1 (docs/workflows.md, Ending V1). With HostRuntimeOff no new run starts on a host's Paseo
// daemon, and no workflow or schedule that would start one is saved or proposed. A V1 run that is open
// goes on to its end: what starts it again, moves it or ends it does not ask here.

const (
	v1Off = "V1 is off on this server (WORKFLOW_HOST_RUNTIME)"
	useV2 = "runtime v2 (“Run in a V2 container” in its editor), with a repository's https URL wherever it names a folder on a host"
)

// refuseV1Run refuses a new run of d that would be on V1, while V1 is off.
func (e *Engine) refuseV1Run(d Definition) error {
	if !e.HostRuntimeOff || d.IsV2() {
		return nil
	}
	return bad("%s, and this workflow still runs on it: no run was started. Use a V2 workflow, or first give this one %s.", v1Off, useV2)
}

// refuseV1Workflow refuses to save or propose d on V1, while V1 is off.
func (e *Engine) refuseV1Workflow(d Definition) error {
	if !e.HostRuntimeOff || d.IsV2() {
		return nil
	}
	return bad("%s: a workflow can no longer be saved or proposed on it. Give this one %s.", v1Off, useV2)
}

// refuseV1ProposalTx refuses a proposal of op that is to wait for approval (new, edited or reopened), while V1
// is off, when it saves a V1 workflow, starts a run of one, or changes, runs or resumes a schedule of one. One
// that deletes or pauses may wait.
func (e *Engine) refuseV1ProposalTx(ctx context.Context, tx pgx.Tx, account int64, op string, before, proposed []byte) error {
	if !e.HostRuntimeOff {
		return nil
	}
	check := func(state []byte) error {
		var s struct {
			Definition Definition `json:"definition"` // a workflow's
			WorkflowID string     `json:"workflowId"` // a schedule's
		}
		if err := json.Unmarshal(state, &s); err != nil {
			return err
		}
		switch op {
		case "run":
			return e.refuseV1Run(s.Definition)
		case "create", "update", OpWorkflowUpdate:
			return e.refuseV1Workflow(s.Definition)
		}
		why, err := e.WhyNoScheduleTx(ctx, tx, account, s.WorkflowID)
		if err == nil && why != "" {
			err = bad("%s", why)
		}
		return err
	}
	switch op {
	case "create", "update", "run":
		return check(proposed)
	case "schedule_run", "schedule_resume":
		return check(before) // the proposed state names only the schedule
	case OpWorkflowUpdate, OpScheduleUpdate:
		group, err := readGroupState(proposed)
		if err != nil {
			return err
		}
		for _, it := range group.Items {
			if err := check(it.State); err != nil {
				return ofItem(op, it.Name, err, "nothing was proposed")
			}
		}
	}
	return nil
}

// WhyNoScheduleTx is why a schedule of account's workflow id is not to be saved, approved, resumed or proposed:
// V1 is off, and each of its slots would be refused. "" when it may be.
func (e *Engine) WhyNoScheduleTx(ctx context.Context, tx pgx.Tx, account int64, workflowID string) (string, error) {
	if !e.HostRuntimeOff {
		return "", nil
	}
	d, err := currentDefinitionTx(ctx, tx, account, workflowID)
	if errors.Is(err, ErrNotFound) {
		return "", nil // deleted: its slots are refused for that
	}
	if err != nil || d.IsV2() {
		return "", err
	}
	return v1Off + ", and this schedule's workflow still runs on it, so none of its runs would start. Choose a V2 workflow, or first give that one " + useV2 + ".", nil
}
