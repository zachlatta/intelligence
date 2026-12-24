package testcapacity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
)

const landingQuery = `SELECT run_id, title, directory FROM landing_place_directories`

type landingRun struct{ ID, Title string }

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

// order puts the landing run's suites before the others, and otherwise keeps arrival order.
type order struct {
	ask func(context.Context) (landing, error)

	known   landing // the last answer
	knownAt time.Time
	err     error // why the newest question had none
	asked   bool
	askedAt time.Time
	answers chan answer // of the question under way; nil when there is none
}

type answer struct {
	l   landing
	err error
}

// refresh asks again when the answer is due. It waits only for the first one, askLimit at most:
// before that there is nothing to go by.
func (o *order) refresh(ctx context.Context) {
	if o.ask == nil {
		return
	}
	if o.answers == nil && (!o.asked || time.Since(o.askedAt) >= askEvery) {
		o.askedAt, o.answers = time.Now(), make(chan answer, 1)
		go func(to chan<- answer) { l, err := o.ask(ctx); to <- answer{l, err} }(o.answers)
	}
	take := func(a answer) {
		o.answers, o.asked, o.err = nil, true, a.err
		if a.err == nil {
			o.known, o.knownAt = a.l, time.Now()
		} else if time.Since(o.knownAt) > answerGood {
			o.known = nil
		}
	}
	if !o.asked {
		take(<-o.answers)
		return
	}
	select {
	case a := <-o.answers:
		take(a)
	default:
	}
}

func (o *order) sort(tickets []ticket) []ticket {
	var first, rest []ticket
	for _, t := range tickets {
		if run, ok := o.known[t.Dir]; ok {
			t.landing = &run
			first = append(first, t)
		} else {
			rest = append(rest, t)
		}
	}
	return slices.Concat(first, rest)
}

// note says when the server could not be asked who is landing.
func (o *order) note() string {
	switch {
	case o.err == nil:
		return ""
	case o.known != nil:
		return fmt.Sprintf("the server does not say who is landing now (%v): going by its answer of %s", o.err, o.knownAt.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("the server does not say who is landing (%v): plain order of arrival", o.err)
}
