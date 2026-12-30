package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// fixedActionCLI is `intelligence bot runs action`, for the bot whose turn this is, and `intelligence bot maintains`, `clears` and `starts`.
func fixedActionCLI(c agentTokenClient, cmd string, args []string, inContainer bool, stdin io.Reader, usage func(error) int) int {
	fs := flag.NewFlagSet("intelligence bot "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	turn, workflowID, input := fs.String("turn", "", ""), fs.String("workflow", "", ""), fs.String("input", "", "")
	inputs := fs.String("inputs", "", "")
	tokenFile, tokenID := fs.String("token-file", "", ""), fs.String("token", "", "")
	pos, err := botFlags(fs, args)
	if err != nil {
		return usage(err)
	}
	if *inputs != "" && cmd != "starts" {
		return usage(errors.New("--inputs is for starts"))
	}
	if cmd == "starts" {
		if len(pos) != 4 || !botRefRe.MatchString(pos[0]) || pos[3] != "on" && pos[3] != "off" {
			return usage(errors.New("want: starts <bot> <owner/repo> <workflow file> on|off [--inputs <name>[,<name>...]]"))
		}
		body := map[string]any{"repo": pos[1], "workflow": pos[2], "starts": pos[3] == "on"}
		if *inputs != "" {
			body["inputs"] = strings.Split(*inputs, ",")
		}
		t, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(c.stderr, err)
			return 1
		}
		return c.print(c.do(http.MethodPost, "/api/bots/"+pos[0]+"/starts", t, body))
	}
	if cmd == "maintains" {
		if len(pos) != 3 || !botRefRe.MatchString(pos[0]) || pos[2] != "on" && pos[2] != "off" {
			return usage(errors.New("want: maintains <bot> <shared skill> on|off"))
		}
		t, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(c.stderr, err)
			return 1
		}
		return c.print(c.do(http.MethodPost, "/api/bots/"+pos[0]+"/maintains", t, map[string]any{"skill": pos[1], "maintains": pos[2] == "on"}))
	}
	if cmd == "clears" {
		if len(pos) != 1 || !botRefRe.MatchString(pos[0]) {
			return usage(errors.New("want: clears <bot> --input @<file>"))
		}
		app, err := fixedInput[map[string]any](*input, stdin)
		if err != nil {
			return usage(err)
		}
		t, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(c.stderr, err)
			return 1
		}
		return c.print(c.do(http.MethodPost, "/api/bots/"+pos[0]+"/clears", t, app))
	}
	if inContainer {
		fmt.Fprintln(c.stderr, "a turn in a container cannot ask for a fixed action yet: launch an ordinary run with intelligence bot runs launch")
		return 1
	}
	id := strings.TrimSpace(*turn)
	if id == "" {
		id = currentBotTurn(c.getenv)
	}
	wf := strings.ToLower(strings.TrimSpace(*workflowID))
	switch {
	case len(pos) != 1:
		return usage(fmt.Errorf("unexpected arguments %q", pos))
	case !uuidRe.MatchString(id):
		return usage(errors.New("--turn is the turn's id"))
	case pos[0] == "clear":
		clearance, err := fixedInput[workflow.ProductionClearance](*input, stdin)
		if err != nil {
			return usage(err)
		}
		return c.print(c.do(http.MethodPost, "/api/bot-turns/"+id+"/production-clearances", "", clearance))
	case !uuidRe.MatchString(wf):
		return usage(errors.New("runs action needs --workflow <id>: the UUID of a workflow your session may launch"))
	}
	req, err := fixedInput[workflow.FixedActionRequest](*input, stdin)
	if err != nil {
		return usage(err)
	}
	return c.print(c.do(http.MethodPost, "/api/bot-turns/"+id+"/workflows/"+wf+"/actions", "", req))
}

// fixedInput is the one JSON object that --input gives.
func fixedInput[T any](input string, stdin io.Reader) (T, error) {
	var v T
	var stdinUsed bool
	in, err := readTextFlag("--input", input, stdin, &stdinUsed)
	if err != nil {
		return v, err
	}
	dec := json.NewDecoder(strings.NewReader(in))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("it needs --input @<file>: one request as JSON (docs/workflows.md#fixed-actions): %w", err)
	}
	return v, nil
}
