package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// proposeRoutine fills req, the proposal that intelligence bot propose routine files, from what follows on the
// command line: <what> <bot> [<routine id>]. added and changed read a new routine's flags and those of a change.
func proposeRoutine(req map[string]any, pos []string, added, changed func() (map[string]any, error)) error {
	if len(pos) < 2 || !botRefRe.MatchString(pos[1]) {
		return errors.New("propose routine needs create, update, pause, resume or delete, then the bot: its slug or id")
	}
	what := pos[0]
	req["botId"] = pos[1]
	if what != "create" {
		if len(pos) < 3 {
			return fmt.Errorf("propose routine %s needs the bot and the routine's id", what)
		}
		req["routineId"] = pos[2]
	}
	var err error
	switch what {
	case "create":
		req["operation"] = "bot_routine_create"
		req["routine"], err = added()
	case "update":
		var change map[string]any
		if change, err = changed(); err == nil && len(change) == 0 {
			err = errors.New("propose routine update needs at least one field flag")
		}
		req["operation"], req["routine"] = "bot_routine_update", change
	case "pause":
		req["operation"], req["routine"] = "bot_routine_update", map[string]any{"status": "paused"}
	case "resume":
		req["operation"], req["routine"] = "bot_routine_update", map[string]any{"status": "active"}
	case "delete":
		req["operation"] = "bot_routine_delete"
	default:
		err = fmt.Errorf("propose routine %q: want create, update, pause, resume or delete", what)
	}
	return err
}

// turnKeyOf is the key that proves a request is from bot turn id, which the turn's host keeps in the bot's
// folder; "" when there is none.
func turnKeyOf(getenv func(string) string, id string) string {
	dir := strings.TrimSpace(getenv("INTELLIGENCE_BOT_DIR"))
	if dir == "" || !uuidRe.MatchString(id) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, hostclient.BotTurnKeys, id))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// showTurnKey has a request to path show its turn's key, when path changes the turn's bot's routines. In a container
// there is none, and the run token stands for it.
func (c *agentTokenClient) showTurnKey(path string) {
	if turn, ok := strings.CutSuffix(strings.TrimPrefix(path, "/api/bot-turns/"), "/routines"); ok {
		c.provenTurn, c.turnKey = turn, turnKeyOf(c.getenv, turn)
	}
}

// sayWhoAndWhy adds to proposal req what the flags say of its reason, run and asker, and notes on stderr when
// nothing says who asks or why.
func (c agentTokenClient) sayWhoAndWhy(req map[string]any, readText func(flagName, raw string) (string, error), visited map[string]bool, reason, why, run, by string) error {
	reason, err := proposalReason(readText, visited, reason, why)
	if err != nil {
		return err
	}
	if run = strings.TrimSpace(run); run == "" {
		run = strings.TrimSpace(c.getenv("INTELLIGENCE_RUN_ID"))
	}
	by = strings.TrimSpace(by)
	for key, v := range map[string]string{"reason": reason, "runId": run, "proposedBy": by} {
		if v != "" {
			req[key] = v
		}
	}
	if strings.TrimSpace(c.getenv("PASEO_AGENT_ID")) == "" && run == "" && by == "" && currentBotTurn(c.getenv) == "" && reason == "" {
		fmt.Fprintln(c.stderr, "Note: neither who asked nor why is known (the review card will say the asker did not say who it is). Add --reason \"<which request of the owner's this belongs to>\", and identify the asker with --run <run-id>, --proposed-by <name>, or PASEO_AGENT_ID.")
	}
	return nil
}
