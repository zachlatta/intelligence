package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Resolve only images owned by the destination host's account. Workflow input retains the
// references, so both the project finder and the later orchestrator receive delivery copies.
func resolveImages(ctx context.Context, tx pgx.Tx, host, kind string, args json.RawMessage) (json.RawMessage, error) {
	parsed, err := hostclient.ParseCommand(kind, args)
	if err != nil {
		return nil, err
	}
	var text *string
	var images *[]attachment.Image
	var after func(before string, replacements [][2]string)
	switch a := parsed.(type) {
	case hostclient.BotTurnStartArgs:
		// Only the turn's own part (its messages or routine) is resolved, never the bot's files
		// or history in the rest of a new agent's prompt. When TurnPrompt carries continuing-only
		// notes (away time, changed files, refreshed goals/roster) that Prompt omits, apply the
		// same replacements to the turn section at the end of Prompt (after "--- Turn <turnId> (").
		parsed = &a
		text = &a.TurnPrompt
		images = &a.Attachments
		after = func(before string, replacements [][2]string) {
			if head, ok := strings.CutSuffix(a.Prompt, before); ok {
				a.Prompt = head + a.TurnPrompt
				return
			}
			marker := "--- Turn " + a.TurnID + " ("
			if idx := strings.LastIndex(a.Prompt, marker); idx >= 0 {
				tail := a.Prompt[idx:]
				for _, rep := range replacements {
					tail = strings.ReplaceAll(tail, rep[0], rep[1])
				}
				a.Prompt = a.Prompt[:idx] + tail
			}
		}
	case hostclient.CreateAgentArgs:
		parsed = &a
		text = &a.Prompt
		images = &a.Attachments
	case hostclient.CreateWorkspaceArgs:
		if a.Agent == nil {
			return args, nil
		}
		parsed = &a
		text = &a.Agent.Prompt
		images = &a.Agent.Attachments
	case hostclient.AgentArgs:
		if kind != hostclient.SendMessageKind {
			return args, nil
		}
		parsed = &a
		text = &a.Text
		images = &a.Attachments
	default:
		return args, nil
	}
	if len(*images) > 0 {
		return nil, fmt.Errorf("upload attachments through /api/attachments and use their references")
	}
	if !attachment.Reference.MatchString(*text) {
		return args, nil
	}
	before := *text
	seen := map[string]bool{}
	var replacements [][2]string
	total := 0
	for _, m := range attachment.Reference.FindAllStringSubmatch(*text, -1) {
		id := m[1]
		if seen[id] {
			continue
		}
		seen[id] = true
		var img attachment.Image
		img.ID = id
		err := tx.QueryRow(ctx, `SELECT a.name,a.media_type,a.data FROM attachments a JOIN host_keys h ON h.account_id=a.account_id WHERE a.id=$1 AND h.host=$2`, id, host).Scan(&img.Name, &img.MediaType, &img.Data)
		if err != nil {
			return nil, fmt.Errorf("attachment is unavailable for this account")
		}
		total += len(img.Data)
		if len(seen) > attachment.MaxCount || total > attachment.MaxTotal {
			return nil, fmt.Errorf("attach at most 8 files, 8 MiB total")
		}
		*images = append(*images, img)
		label := attachmentLabel(img)
		*text = strings.ReplaceAll(*text, m[0], label)
		replacements = append(replacements, [2]string{m[0], label})
	}
	if after != nil {
		after(before, replacements)
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return nil, err
	}
	// The run whose container the command runs in is not one of the arguments in parsed.
	run, err := hostclient.RunContainerOf(kind, args)
	if err != nil || run == "" {
		return out, err
	}
	return hostclient.WithRunContainer(out, run)
}

// attachmentLabel is what a message says in place of the reference to img.
func attachmentLabel(img attachment.Image) string {
	if attachment.IsImage(img.MediaType) {
		return "Image (open this file; pass its path to any sub-agents): " + img.Path()
	}
	if name := attachment.SafeDisplayName(img.Name); name != "" {
		return "File (" + name + "; open this file; pass its path to any sub-agents): " + img.Path()
	}
	return "File (open this file; pass its path to any sub-agents): " + img.Path()
}

// MessageText is the agent and the text of a queued send_message with args, its attachments as the
// references it was sent with (resolveImages), so that it can be sent to an agent on another host.
func MessageText(args json.RawMessage) (agent, text string, _ error) {
	var a hostclient.AgentArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return "", "", err
	}
	text = a.Text
	for _, img := range a.Attachments {
		text = strings.ReplaceAll(text, attachmentLabel(img), "[attachment:"+img.ID+"]")
	}
	return a.AgentID, text, nil
}
