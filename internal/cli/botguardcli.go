package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/botguard"
)

// BotGuardUsage is the help of `intelligence bot-guard`.
const BotGuardUsage = `usage: intelligence bot-guard check <command>|-
       intelligence bot-guard review [--days <n>] [--missed] [--full] [--rows <file>|-]
       intelligence bot-guard hook claude|codex|antigravity

The reminder that a bot's own turn changes no outside system by hand (docs/bots.md). Nothing here runs a command or
changes anything.

  check   says what a turn would be told about one shell command, or that it runs.
  review  puts every shell command that bots' turns ran on this account's hosts through the rule, read with read-only SQL:
          how many it would refuse of each kind, then each of those. --missed lists instead those that it lets run though
          words of a change stand in them, to look for one it did not see. Commands are cut to 300 characters unless --full.
          They are private: do not publish them. --rows reads them from a file instead, one {"at", "provider", "cmd"} a line.
  hook    is what the agent program of a turn asks before each command (JSON on standard input).`

// BotGuardCLI runs `intelligence bot-guard`.
func BotGuardCLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, BotGuardUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want check, review or hook"))
	}
	switch cmd, rest := args[0], args[1:]; cmd {
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, BotGuardUsage)
		return 0
	case "hook":
		if len(rest) != 1 {
			return usage(errors.New("hook needs the agent program: claude, codex or antigravity"))
		}
		_, _ = stdout.Write(botguard.Hook(rest[0], stdin)) // never an exit code of its own: some programs take one for a no
		return 0
	case "check":
		if len(rest) != 1 {
			return usage(errors.New("check needs one command, quoted, or -"))
		}
		script := rest[0]
		if script == "-" {
			b, err := io.ReadAll(stdin)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			script = string(b)
		}
		if k := botguard.Check(script); k != botguard.None {
			fmt.Fprintf(stdout, "refused (%s): %s\n", k, k.Refusal())
		} else {
			fmt.Fprintln(stdout, "it runs")
		}
		return 0
	case "review":
		fs := flag.NewFlagSet("intelligence bot-guard review", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		days, missed, full, rows := fs.Int("days", 7, ""), fs.Bool("missed", false, ""), fs.Bool("full", false, ""), fs.String("rows", "", "")
		if err := fs.Parse(rest); err != nil {
			return usage(err)
		}
		if fs.NArg() != 0 || *days < 1 || *days > 30 {
			return usage(errors.New("review takes --days 1 to 30, and no arguments"))
		}
		v := &guardReview{out: bufio.NewWriter(stdout), missed: *missed, full: *full, refused: map[botguard.Kind]int{}, began: time.Now()}
		var err error
		if *rows != "" {
			err = v.file(*rows, stdin)
		} else {
			err = v.server(ctx, *days, func(q string) (sqlAnswer, error) { return sqlRows(ctx, q, getenv, client) })
		}
		v.done()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	default:
		return usage(fmt.Errorf("unknown command %q", cmd))
	}
}

// sqlRows is one read-only query's whole answer.
func sqlRows(ctx context.Context, query string, getenv func(string) string, client *http.Client) (sqlAnswer, error) {
	var out, errb bytes.Buffer
	var a sqlAnswer
	if SQLCLI(ctx, "sql", []string{"--json", "--limit", fmt.Sprint(maxCLISQLLimit), query}, getenv, nil, &out, &errb, client) != 0 {
		return a, errors.New(strings.TrimSpace(errb.String()))
	}
	if err := json.Unmarshal(out.Bytes(), &a); err != nil {
		return a, err
	}
	if a.Truncated {
		return a, errors.New("the answer is cut off")
	}
	return a, nil
}

type guardReview struct {
	out          *bufio.Writer
	missed, full bool
	seen, listed int
	refused      map[botguard.Kind]int
	began        time.Time
	checking     time.Duration
	slowest      time.Duration
}

// changeWords stand in a command that may change something, as in much that does not.
var changeWords = regexp.MustCompile(`(?i)gh\s[^\n]*\b(rerun|workflow run|create|merge|close|edit|comment|delete|cancel)\b|gh api[^\n]*(-X|--method|\s-f|\s-F|--input|/rerun|/dispatches)|` +
	`systemctl[^\n]*\b(start|stop|restart|reload|enable|disable|mask|kill|daemon-reload)\b|launchctl\s+(load|unload|start|stop|kick|boot|enable|disable|kill|remove|submit)|systemd-run[^\n]*--on-|crontab|` +
	`docker[^\n]*\b(restart|stop|start|kill|rm|update|up|down)\b|coolify-tinker|--write|psql(?s:.*)\b(insert|update|delete|alter|drop|truncate|pg_terminate_backend)\b|\b(adb|pm)\b[^\n]*install`)

func (v *guardReview) command(at, provider, cmd string) {
	v.seen++
	began := time.Now()
	k := botguard.Check(cmd)
	took := time.Since(began)
	v.checking += took
	v.slowest = max(v.slowest, took)
	if k != botguard.None {
		v.refused[k]++
	}
	if v.missed == (k != botguard.None) || v.missed && !changeWords.MatchString(cmd) {
		return
	}
	v.listed++
	show := strings.Join(strings.Fields(cmd), " ")
	if r := []rune(show); !v.full && len(r) > 300 {
		show = string(r[:300]) + "…"
	}
	fmt.Fprintf(v.out, "%-14s %.16s %-11s %s\n", k, at, provider, show)
}

func (v *guardReview) done() {
	total := 0
	for _, k := range botguard.Kinds {
		total += v.refused[k]
	}
	fmt.Fprintf(v.out, "\n%d commands, %d refused, %d listed above. Read and checked in %s; checking alone %s, the slowest %s.\n", v.seen, total, v.listed,
		time.Since(v.began).Round(time.Second), v.checking.Round(time.Millisecond), v.slowest.Round(time.Microsecond))
	for _, k := range botguard.Kinds {
		fmt.Fprintf(v.out, "  %-14s %d\n", k, v.refused[k])
	}
	_ = v.out.Flush()
}

func (v *guardReview) file(name string, stdin io.Reader) error {
	in := stdin
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	for dec := json.NewDecoder(in); ; {
		var row struct{ At, Provider, Cmd string }
		if err := dec.Decode(&row); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		v.command(row.At, row.Provider, row.Cmd)
	}
}

// server reads the shell commands of every agent that ran a V1 bot turn in the last days, some agents at a time: one query is cut off after 5 seconds.
func (v *guardReview) server(ctx context.Context, days int, query func(string) (sqlAnswer, error)) error {
	agents := map[string]bool{}
	for d := range days {
		a, err := query(fmt.Sprintf(`SELECT DISTINCT '(' || quote_literal(host) || ',' || quote_literal(agent_id) || ')' FROM bot_turns WHERE runtime = 'paseo' AND agent_id <> ''
			AND started_at > now() - interval '%d days' AND started_at <= now() - interval '%d days'`, d+1, d))
		if err != nil {
			return err
		}
		for _, r := range a.Rows {
			if s, ok := r[0].(string); ok {
				agents[s] = true
			}
		}
	}
	list := make([]string, 0, len(agents))
	for a := range agents {
		list = append(list, a)
	}
	slices.Sort(list)
	const some = 15
	var read func(part []string) error
	read = func(part []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		a, err := query(`SELECT to_char(coalesce(e.at, e.received_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI'), e.provider, e.item->'detail'->>'command' FROM (VALUES ` + strings.Join(part, ",") + `) a(host, agent)
			JOIN transcript_entries e ON e.host = a.host AND e.agent_id = a.agent WHERE e.kind = 'tool_call' AND e.item->'detail'->>'type' = 'shell'
			AND coalesce(e.at, e.received_at) > now() - interval '` + fmt.Sprint(days) + ` days' ORDER BY e.agent_id, e.seq_start`)
		if err != nil {
			if len(part) == 1 {
				return fmt.Errorf("the commands of agent %s: %w", part[0], err)
			}
			return errors.Join(read(part[:len(part)/2]), read(part[len(part)/2:]))
		}
		for _, r := range a.Rows {
			at, _ := r[0].(string)
			provider, _ := r[1].(string)
			cmd, _ := r[2].(string)
			v.command(at, provider, cmd)
		}
		return nil
	}
	var errs []error
	for part := range slices.Chunk(list, some) {
		errs = append(errs, read(part))
	}
	fmt.Fprintf(v.out, "\n%d agents of bots' turns in %d days.", len(list), days)
	return errors.Join(errs...)
}
