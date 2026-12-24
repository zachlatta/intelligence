package testcapacity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Which run is landing comes from the Intelligence server, never from the command or its
// environment: the server gives each repository's landing place to one run, which is at its land
// step, approved and not waiting on another (README, Test capacity), and knows that run's
// checkouts. A command is the landing run's when it runs in one of them.

const (
	askEvery = 10 * time.Second
	askLimit = 5 * time.Second
	// answerGood is how long the last answer still orders the line while the server does not
	// answer: a deploy restarts it, and a landing run should not lose its place to that.
	answerGood = 5 * time.Minute
	// answerRenew is how old the line's answer gets before a newer one with the same words goes in.
	answerRenew = time.Minute
)

const landingQuery = `SELECT run_id, title, directory FROM landing_place_directories`

type landingRun struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// landing is the checkouts of the runs that hold a landing place, by real path.
type landing map[string]landingRun

// askServer reads landing with the host's own `intelligence` command and its read-only SQL.
func askServer(ctx context.Context) (landing, error) {
	bin, err := exec.LookPath("intelligence")
	if err != nil {
		return nil, errors.New("this host has no intelligence command")
	}
	ctx, cancel := context.WithTimeout(ctx, askLimit)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "sql", "--json", landingQuery)
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &out, &errb, time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("no answer in %s", askLimit)
		}
		first, _, _ := strings.Cut(strings.TrimSpace(errb.String()), "\n")
		if first == "" {
			first = err.Error()
		}
		return nil, errors.New(first)
	}
	var res struct{ Rows [][]string }
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("its answer is not SQL results: %w", err)
	}
	l := landing{}
	for _, row := range res.Rows {
		if len(row) == 3 && row[2] != "" {
			l[realPath(row[2])] = landingRun{ID: row[0], Title: row[1]}
		}
	}
	return l, nil
}

func realPath(dir string) string {
	if p, err := filepath.EvalSymlinks(dir); err == nil {
		return p
	}
	return filepath.Clean(dir)
}

// answer is what the server said when it was asked at At. A waiting suite writes its answers in its
// ticket (place.tell), and every waiter orders the line by the newest one in any ticket
// (line.answer), never by its own: waiters that went by different answers could each step aside for
// the other, and leave a free lock free.
type answer struct {
	At      time.Time `json:"at"`
	Landing landing   `json:"landing"`
}

func (a answer) good() bool { return !a.At.IsZero() && time.Since(a.At) <= answerGood }

// order asks the server who is landing, and puts the landing run's suites before the others in what
// is otherwise the order of arrival.
type order struct {
	ask func(context.Context) (landing, error)

	mine    answer // the newest this command got itself
	known   answer // the line's
	err     error  // why this command's newest question had none
	asked   bool
	askedAt time.Time
	replies chan reply // to the question under way; nil when there is none
}

type reply struct {
	answer
	err error
}

// refresh asks again when that is due, and orders by the answer in l or a newer one of its own,
// which it adds to l through p. Without any answer to go by it waits for its first one, askLimit at
// most, and returns false: the line has changed meanwhile.
func (o *order) refresh(ctx context.Context, l line, p *place) bool {
	if o.ask != nil && o.replies == nil && (!o.asked || time.Since(o.askedAt) >= askEvery) {
		o.askedAt, o.replies = time.Now(), make(chan reply, 1)
		go func(at time.Time, to chan<- reply) {
			l, err := o.ask(ctx)
			to <- reply{answer{at, l}, err}
		}(o.askedAt.Round(0), o.replies)
	}
	take := func(r reply) {
		o.replies, o.asked, o.err = nil, true, r.err
		if r.err == nil {
			o.mine = r.answer
		}
	}
	o.known = l.answer()
	if o.replies != nil {
		if !o.asked && !o.known.good() {
			take(<-o.replies)
			return false
		}
		select {
		case r := <-o.replies:
			take(r)
		default:
		}
	}
	if !o.mine.good() || !o.mine.At.After(o.known.At) ||
		maps.Equal(o.mine.Landing, o.known.Landing) && o.mine.At.Sub(o.known.At) < answerRenew && o.known.good() {
		return true
	}
	if err := p.tell(o.mine); err != nil {
		// The others cannot read it, nor what would follow a half-written one: go by theirs from now on.
		o.ask, o.mine, o.err = nil, answer{}, err
		return true
	}
	o.known = o.mine
	return true
}

func (o *order) sort(tickets []ticket) []ticket {
	var first, rest []ticket
	for _, t := range tickets {
		if run, ok := o.known.Landing[t.Dir]; ok {
			t.landing = &run
			first = append(first, t)
		} else {
			rest = append(rest, t)
		}
	}
	return slices.Concat(first, rest)
}

// note says when nobody in the line could ask the server lately who is landing.
func (o *order) note() string {
	switch {
	case o.err == nil || time.Since(o.known.At) < 2*answerRenew:
		return ""
	case o.known.good():
		return fmt.Sprintf("the server does not say who is landing now (%v): going by its answer of %s", o.err, o.known.At.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("the server does not say who is landing (%v): plain order of arrival", o.err)
}
