package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// How a CLI command files a proposal, with what may pre-approve it (docs/workflows.md): an agent
// approval token named by a flag or in the environment, else the session of the bot whose turn it runs in.

type proposeFlags struct {
	auto                 bool
	autoGiven            bool // --auto-approve or --auto-approve=false, not left out
	tokenFile, tokenID   string
	idempotencyKey, turn string
}

// proposeCLI is `intelligence workflow propose <file.json>|- [flags]`.
func proposeCLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, CLIUsage)
		return 2
	}
	var f proposeFlags
	fs := flag.NewFlagSet("propose", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&f.auto, "auto-approve", false, "")
	fs.StringVar(&f.tokenFile, "token-file", "", "")
	fs.StringVar(&f.tokenID, "token", "", "")
	fs.StringVar(&f.idempotencyKey, "idempotency-key", "", "")
	fs.StringVar(&f.turn, "turn", "", "")
	pos, err := botFlags(fs, args)
	if err != nil {
		return usage(err)
	}
	fs.Visit(func(fl *flag.Flag) { f.autoGiven = f.autoGiven || fl.Name == "auto-approve" })
	if len(pos) != 1 {
		return usage(errors.New("propose needs <file.json> (or - for standard input)"))
	}
	in := stdin
	if pos[0] != "-" {
		file, err := os.Open(pos[0])
		if err != nil {
			return usage(err)
		}
		defer file.Close()
		in = file
	}
	b, err := io.ReadAll(io.LimitReader(in, 1<<20+1))
	if err != nil {
		return usage(err)
	}
	var body map[string]any
	if len(b) > 1<<20 || json.Unmarshal(b, &body) != nil || body == nil {
		return usage(errors.New("proposal must be a JSON object, at most 1 MiB"))
	}
	c := agentTokenClient{ctx: ctx, getenv: getenv, stdout: stdout, stderr: stderr, client: client, sleep: time.Sleep}
	a, err := c.propose(body, f)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var out struct {
		Warning string `json:"warning"`
	}
	if a.err == nil && a.status/100 == 2 && json.Unmarshal(a.body, &out) == nil && out.Warning != "" {
		fmt.Fprintln(stderr, "Warning: "+out.Warning)
	}
	return c.print(a)
}

// propose files body. Only what may be applied at once is sent again when its answer is lost: under one key.
func (c agentTokenClient) propose(body map[string]any, f proposeFlags) (agentTokenAnswer, error) {
	if f.autoGiven {
		body["autoApprove"] = f.auto
	}
	path, turn := "/api/workflow-proposals", cmp.Or(strings.TrimSpace(f.turn), currentBotTurn(c.getenv))
	if agentSock(c.getenv) != "" { // the agent socket carries a bot turn's own route, and no token
		if turn == "" {
			return agentTokenAnswer{}, errors.New("inside a run's container, intelligence workflow propose does not work: its agent socket serves only the run's own moves")
		}
		if f.tokenFile != "" || f.tokenID != "" {
			return agentTokenAnswer{}, errors.New("inside a bot's container a proposal goes with the bot's own session, not a token: leave --token and --token-file out")
		}
		path = "/v2/bot-turns/" + turn + "/proposals"
	} else {
		c.botTurn, c.provenTurn, c.turnKey = turn, turn, turnKeyOf(c.getenv, turn)
		if f.tokenFile != "" || f.tokenID != "" || strings.TrimSpace(c.getenv("INTELLIGENCE_AGENT_TOKEN")) != "" {
			var err error
			if c.approval, _, err = c.token(f.tokenFile, f.tokenID); err != nil {
				return agentTokenAnswer{}, err
			}
		}
	}
	if f.idempotencyKey == "" && c.approval == "" && turn == "" {
		return c.do(http.MethodPost, path, "", body), nil
	}
	key, err := workflow.CleanIdempotencyKey(f.idempotencyKey)
	if err == nil && key == "" {
		if named, ok := body["idempotencyKey"].(string); ok && named != "" {
			key = named
		} else {
			key, err = workflow.RandomSecret("propose-")
		}
	}
	if err != nil {
		return agentTokenAnswer{}, err
	}
	return c.retrying(path, "", key, body), nil
}
