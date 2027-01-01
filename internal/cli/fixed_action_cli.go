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

// fixedActionCLI is `intelligence bot runs action`, for the bot whose turn this is.
func fixedActionCLI(c agentTokenClient, args []string, inContainer bool, stdin io.Reader, usage func(error) int) int {
	fs := flag.NewFlagSet("intelligence bot runs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	turn, workflowID, input := fs.String("turn", "", ""), fs.String("workflow", "", ""), fs.String("input", "", "")
	pos, err := botFlags(fs, args)
	if err != nil {
		return usage(err)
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
	case !uuidRe.MatchString(wf):
		return usage(errors.New("runs action needs --workflow <id>: the UUID of a workflow your session may launch"))
	}
	var stdinUsed bool
	in, err := readTextFlag("--input", *input, stdin, &stdinUsed)
	if err != nil {
		return usage(err)
	}
	var req workflow.FixedActionRequest
	if err := json.NewDecoder(strings.NewReader(in)).Decode(&req); err != nil {
		return usage(fmt.Errorf("it needs --input @<file>: one request as JSON (docs/workflows.md#fixed-actions): %w", err))
	}
	return c.print(c.do(http.MethodPost, "/api/bot-turns/"+id+"/workflows/"+wf+"/actions", "", req))
}
