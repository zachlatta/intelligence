package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/redact"
)

const (
	cleanBatch = 100 // entries read, and changed, in one transaction
	cleanLimit = 50000
)

type CleanOptions struct {
	Apply bool // store the hidden entries; false only finds them
	Limit int  // entries to read at most
	// The entry to go on after, as the last pass gave it: AfterSeq of agent AfterAgent.
	AfterAgent string
	AfterSeq   int
}

// CleanedEntry is an entry that holds secrets, and the rules that found them.
type CleanedEntry struct {
	AgentID string
	Seq     int
	Rules   []string
}

// CleanResult is what a pass read: up to entry NextSeq of agent NextAgent ("" when it reached the end).
type CleanResult struct {
	Read, Found, Changed int
	NextAgent            string
	NextSeq              int
}

// CleanTranscripts hides the secrets in entries stored before StoreTranscript did, by the same rules,
// telling found of each entry that holds one. It reads the entries in order, at most o.Limit of them, and
// commits a batch at a time, so it can stop anywhere and go on, or run again: a clean entry never matches.
func CleanTranscripts(ctx context.Context, p *pgxpool.Pool, o CleanOptions, found func(CleanedEntry)) (CleanResult, error) {
	var res CleanResult
	if o.Limit <= 0 {
		return res, errors.New("limit must be above 0")
	}
	host, agent, seq := "", o.AfterAgent, o.AfterSeq
	if agent != "" {
		// the first host with the agent: should two have one of the same id, the second is read again
		err := p.QueryRow(ctx, "SELECT host FROM transcripts WHERE agent_id = $1 ORDER BY host LIMIT 1", agent).Scan(&host)
		if errors.Is(err, pgx.ErrNoRows) {
			return res, fmt.Errorf("agent %s has no transcript any more: go on after an earlier one, or start again", agent)
		}
		if err != nil {
			return res, err
		}
	}
	mode := pgx.ReadOnly
	if o.Apply {
		mode = pgx.ReadWrite
	}
	for res.Read < o.Limit {
		size := min(cleanBatch, o.Limit-res.Read)
		var hits []CleanedEntry
		var read, changed int
		err := pgx.BeginTxFunc(ctx, p, pgx.TxOptions{AccessMode: mode}, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT host, agent_id, seq_start, item FROM transcript_entries
				WHERE (host, agent_id, seq_start) > ($1, $2, $3) ORDER BY host, agent_id, seq_start LIMIT $4`, host, agent, seq, size)
			if err != nil {
				return err
			}
			type row struct {
				host, agent string
				seq         int
				item        []byte
			}
			batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
				var x row
				return x, r.Scan(&x.host, &x.agent, &x.seq, &x.item)
			})
			if err != nil {
				return err
			}
			for _, x := range batch {
				clean, rules, err := redact.JSON(json.RawMessage(x.item))
				if err != nil {
					return fmt.Errorf("agent %s seq %d: not JSON", x.agent, x.seq)
				}
				if len(rules) == 0 {
					continue
				}
				hits = append(hits, CleanedEntry{x.agent, x.seq, rules})
				if !o.Apply {
					continue
				}
				// unless its host sent it again meanwhile: that copy is clean
				tag, err := tx.Exec(ctx, `UPDATE transcript_entries SET item = $4
					WHERE host = $1 AND agent_id = $2 AND seq_start = $3 AND item = $5::jsonb`, x.host, x.agent, x.seq, []byte(clean), x.item)
				if err != nil {
					return fmt.Errorf("agent %s seq %d: could not store it", x.agent, x.seq)
				}
				changed += int(tag.RowsAffected())
			}
			if read = len(batch); read > 0 {
				last := batch[read-1]
				host, agent, seq = last.host, last.agent, last.seq
			}
			return nil
		})
		if err != nil {
			return res, err
		}
		for _, h := range hits {
			found(h)
		}
		res.Read, res.Found, res.Changed = res.Read+read, res.Found+len(hits), res.Changed+changed
		if read > 0 {
			res.NextAgent, res.NextSeq = agent, seq
		}
		if read < size {
			res.NextAgent, res.NextSeq = "", 0
			break
		}
	}
	return res, nil
}

const cleanUsage = `usage: intelligence clean-transcripts [--apply] [--limit <n>] [--after-agent <id> --after-seq <n>]

Finds stored transcript entries that hold a secret, by the rules new entries are stored by, and prints
the agent id, seq and rule names of each, never any of its text. It changes nothing without --apply,
which hides them. It reads --limit entries (50000) and then says where to go on; it can be stopped and
run again at any time. Runs where the server does, with its DATABASE_URL.`

// CleanCLI runs intelligence clean-transcripts args... and returns its exit code.
func CleanCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("clean-transcripts", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o CleanOptions
	fs.BoolVar(&o.Apply, "apply", false, "")
	fs.IntVar(&o.Limit, "limit", cleanLimit, "")
	fs.StringVar(&o.AfterAgent, "after-agent", "", "")
	fs.IntVar(&o.AfterSeq, "after-seq", 0, "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || o.Limit <= 0 {
		_, _ = fmt.Fprintln(stderr, cleanUsage)
		return 2
	}
	url := getenv("DATABASE_URL")
	if url == "" {
		_, _ = fmt.Fprintln(stderr, "DATABASE_URL is not set: run this where the server runs")
		return 2
	}
	p, err := db.OpenPool(ctx, url)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "could not open the database")
		return 1
	}
	defer p.Close()
	res, err := CleanTranscripts(ctx, p, o, func(e CleanedEntry) {
		_, _ = fmt.Fprintln(stdout, e.AgentID, e.Seq, strings.Join(e.Rules, ","))
	})
	_, _ = fmt.Fprintf(stderr, "read %d entries, %d hold a secret, %d changed\n", res.Read, res.Found, res.Changed)
	if !o.Apply {
		_, _ = fmt.Fprintln(stderr, "a dry run: --apply hides them")
	}
	if res.NextAgent != "" {
		_, _ = fmt.Fprintf(stderr, "go on with --after-agent %s --after-seq %d\n", res.NextAgent, res.NextSeq)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "stopped: %v\n", err)
		return 1
	}
	return 0
}
