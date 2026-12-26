package workflow

import (
	"context"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// Reasons and errors name other runs by id ("Merged into run 0a1b2c3d"), which tells people nothing.
// Here such a text gives up the runs it names, and is shown without an id.

const (
	// runNoun is what a run is called before its id: "run", "runs", "run ID", "retry chains".
	runNoun = `(?:runs?|(?:retry\s+)?chains?)(?:[\s_-]+ids?)?`
	// anyRun is what may stand before that.
	anyRun = `(?:\s+(?:the|live|new|newer|other|later))*`
)

var (
	// runRef is a run's id, whole or its first digits, alone or at the end of a run page's address.
	runRef = regexp.MustCompile(`(?i)(?:https?://[^\s()]*/)?\b([0-9a-f]{8}(?:-[0-9a-f]{1,12}){0,4}|[0-9a-f]{6,7})\b`)
	// tookOver is what leads up to a run that took over the work, unless its first group says it did not.
	tookOver = regexp.MustCompile(`(?i)(\b(?:not|never)\b[^.;:]{0,20})?\b(?:(?:merged|folded|combined) into|continued (?:by|in|as)|replaced (?:by|with)|superseded by|refiled as|duplicate of|(?:already|being) (?:done|handled|covered)\b[^.;:]{0,40}?\b(?:by|in|of))` + anyRun + `(?:(?:\s+[\w-]+)?\s+` + runNoun + `)?[\s:=#]*$`)
	runWord  = regexp.MustCompile(`(?i)(?:\b(?:the\s+)?(?:(?:live|new|newer|other|later)\s+)*` + runNoun + `[\s:=]*#?|#)$`)
	commitOf = regexp.MustCompile(`(?i)\b(?:commits?|sha)$`)
	// refList is what stands between two ids of one list.
	refList  = regexp.MustCompile("(?i)^[\\s,/+&\"'`()]*(?:(?:and|or)\\s+)?(?:" + runNoun + ")?[\\s:=#\"'`(]*$")
	linkOpen = regexp.MustCompile(`\[[^\]]*\]\($`)
	refDay   = regexp.MustCompile(`^20[0-9]{6}$`)
)

// runNamed is a run that a text names, in plain words.
type runNamed struct{ id, title string }

// runsNamed are the account's runs by each id or first digits that texts name; an id that is no run
// of the account, or that more than one begins with, is not in it.
func runsNamed(ctx context.Context, q Querier, account int64, texts []string) (map[string]runNamed, error) {
	seen := map[string]bool{}
	var prefixes []string
	for _, text := range texts {
		for _, m := range runRef.FindAllStringSubmatch(text, -1) {
			if p := strings.ToLower(m[1]); !seen[p] {
				seen[p] = true
				prefixes = append(prefixes, p)
			}
		}
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT p.prefix, min(r.id::text), min(coalesce(nullif(r.task_summary, ''), r.title))
		FROM unnest($2::text[]) p(prefix) JOIN workflow_runs r ON r.account_id = $1 AND starts_with(r.id::text, p.prefix)
		GROUP BY p.prefix HAVING count(*) = 1`, account, prefixes)
	if err != nil {
		return nil, err
	}
	named := map[string]runNamed{}
	var prefix string
	var n runNamed
	_, err = pgx.ForEachRow(rows, []any{&prefix, &n.id, &n.title}, func() error {
		n.title = plainRunTitle(n.title)
		named[prefix] = n
		return nil
	})
	return named, err
}

// plainRunTitle is a run's title in plain words, without an id.
func plainRunTitle(title string) string {
	title, _ = withoutRunIDs(title, "", nil)
	return webpush.PlainTitle(title)
}

// ShownRunTitle is what people are shown for a run that another one names: its title in plain words, or
// "another run" when it has none.
func ShownRunTitle(title string) string {
	if title = plainRunTitle(title); title != "" {
		return clipRunes(title, 80)
	}
	return "another run"
}

// withoutRunIDs is a text about the run self with each other run it names called by its title, or
// "another run" when it is not in named, and the run it says took over from self, if any. That one
// stays "another run" in the text: the reader shows it on its own.
func withoutRunIDs(text, self string, named map[string]runNamed) (string, runNamed) {
	var out strings.Builder
	var next runNamed
	end := 0
	var called, led, over bool // whether the id before was called a run, may be one, and is one that took over
	for _, m := range runRef.FindAllStringSubmatchIndex(text, -1) {
		between, id := text[end:m[0]], strings.ToLower(text[m[2]:m[3]])
		lead, quote := splitQuote(text[:m[0]])
		linked := linkOpen.FindString(text[:m[0]])
		if linked != "" {
			lead, _ = splitQuote(strings.TrimSuffix(text[:m[0]], linked))
		}
		if end == 0 || !refList.MatchString(between) {
			t := tookOver.FindStringSubmatch(lead)
			over = t != nil && t[1] == ""
			called = runWord.MatchString(lead)
			led = t != nil || called
		}
		n, known := named[id]
		letters, digits := strings.ContainsAny(id, "abcdef"), strings.ContainsAny(id, "0123456789")
		joined := strings.HasSuffix(lead, "-") || strings.HasSuffix(lead, "/")
		name := ""
		switch {
		case commitOf.MatchString(lead):
		case known && n.id == self && (led || len(id) >= 8 && !joined):
			name = "this run"
		case known && over:
			name = "another run"
			if next.id == "" {
				next = n
			}
		case known && (led || len(id) >= 8 && !joined):
			name = "“" + clipRunes(n.title, 80) + "”"
			if n.title == "" {
				name = "another run"
			}
		case led && (called || !refDay.MatchString(id)) && (len(id) >= 8 || letters && digits): // shorter ones may be words
			name = "another run"
		case len(id) == 36, len(id) >= 8 && letters && digits && !joined: // a run's, for all that is known
			name = "…"
		}
		if name == "" || linked != "" { // a link's address is not shown
			out.WriteString(text[end:m[1]])
			end = m[1]
			continue
		}
		before, _ := splitQuote(between)
		before = runWord.ReplaceAllString(before, "")
		if end == 0 && strings.TrimSpace(before) == "" {
			name = upperFirst(name)
		}
		if before != "" && len(strings.TrimRight(before, " \t\n")) == len(before) && !strings.HasSuffix(before, "/") {
			before += " "
		}
		out.WriteString(before + quote + name)
		end = m[1]
	}
	return out.String() + text[end:], next
}

// splitQuote is s without the space and opening quotes at its end, and those quotes.
func splitQuote(s string) (lead, quote string) {
	lead = strings.TrimRight(s, " \t\n\"'`(")
	return lead, strings.TrimSpace(s[len(lead):])
}
