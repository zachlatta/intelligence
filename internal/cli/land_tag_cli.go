package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// tagLander is the host's side of a release tag (internal/workflow/land_tag.go): `intelligence workflow ask --tag` and
// `intelligence workflow land --tag`. Everything before the dispatch can refuse, changes nothing on origin
// and leaves the approval as it was. After it there is one push at most, whatever happens.
type tagLander struct {
	getenv         func(string) string
	stdout, stderr io.Writer
	client         *http.Client
	env            []string
	repo           string
	key            func(remote string) (string, bool)
	ciAPI          string // "" is GitHub's
}

func newTagLander(getenv func(string) string, stdout, stderr io.Writer, client *http.Client) *tagLander {
	return &tagLander{getenv: getenv, stdout: stdout, stderr: stderr, client: client, env: os.Environ(), repo: workflow.ReleaseTagRepo, key: workflow.RemoteKey}
}

func (l *tagLander) checkout(ctx context.Context) (runner.TagCheckout, error) {
	if agentSock(l.getenv) != "" {
		return runner.TagCheckout{}, errors.New("a release tag is published from a V1 run's worktree, not from a run's container")
	}
	top := gitTop(ctx, l.getenv("PWD"))
	if top == "" {
		return runner.TagCheckout{}, errors.New("a release tag is published from the run's worktree: a git checkout with an origin")
	}
	return runner.TagCheckout{Env: l.env, Dir: top, Repo: l.repo, Key: l.key}, nil
}

// live is the commit the server runs, when the server and its database say they are well.
func (l *tagLander) live(ctx context.Context) (string, error) {
	server, _, err := hostConfig(l.getenv)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(server, "/")+"/healthz", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := HostClient(l.getenv, l.client).Do(req)
	if err != nil {
		return "", errors.New("the live server does not answer")
	}
	defer resp.Body.Close()
	var h struct{ Status, Version, Database string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&h); err != nil || resp.StatusCode != http.StatusOK || h.Status != "ok" || h.Database != "ok" {
		return "", errors.New("the live server is not healthy")
	}
	if !runner.FullCommitID(h.Version) {
		return "", errors.New("the live server does not name the whole commit it runs")
	}
	return h.Version, nil
}

// passedCI is the CI checks that target's release rules require, once each of them, and all others that ran,
// passed on that very commit.
func (l *tagLander) passedCI(ctx context.Context, c runner.TagCheckout, target string) ([]string, error) {
	names, err := c.RequiredCI(ctx, target)
	if err != nil {
		return nil, err
	}
	check := hostclient.ReleaseChecks(hostclient.ReleaseCheckOptions{Repo: l.repo, API: l.ciAPI})
	for _, name := range append([]string{""}, names...) {
		got, err := check(ctx, target, "ci:"+name)
		if err != nil {
			return nil, fmt.Errorf("CI on %s could not be read", target)
		}
		if got.Head != target || got.Result != "pass" {
			return nil, fmt.Errorf("CI has not passed on %s: %s is %q", target, strings.TrimSpace("check "+name), got.Result)
		}
	}
	return names, nil
}

// check reads everything a release tag rests on, and refuses where it is not what want says was reviewed.
func (l *tagLander) check(ctx context.Context, want workflow.ReleaseTag) (runner.TagCheckout, workflow.ReleaseTag, error) {
	fail := func(err error) (runner.TagCheckout, workflow.ReleaseTag, error) {
		return runner.TagCheckout{}, workflow.ReleaseTag{}, err
	}
	if err := want.Valid(); err != nil {
		return fail(err)
	}
	if want.Repo != l.repo {
		return fail(fmt.Errorf("release tags go to %s alone, not to %s", l.repo, want.Repo))
	}
	c, err := l.checkout(ctx)
	if err != nil {
		return fail(err)
	}
	live, err := l.live(ctx)
	if err != nil {
		return fail(err)
	}
	if live != want.Live {
		return fail(fmt.Errorf("the live server runs %s, not the reviewed %s: review the release again", live, want.Live))
	}
	main, between, err := c.Review(ctx, want.Name, want.Target, live)
	if err != nil {
		return fail(err)
	}
	if main != want.Main {
		return fail(fmt.Errorf("origin's main is at %s, not at the reviewed %s: review the release again", main, want.Main))
	}
	if !workflow.SameCommits(between, want.Intervening) {
		noun := "commits"
		if len(between) == 1 {
			noun = "commit"
		}
		return fail(fmt.Errorf("main has %d %s that %s does not, and each one is accounted for by name (--intervening), no more and no less:\n%s",
			len(between), noun, want.Target, strings.Join(between, "\n")))
	}
	ci, err := l.passedCI(ctx, c, want.Target)
	if err != nil {
		return fail(err)
	}
	return c, workflow.ReleaseTag{Name: want.Name, Repo: want.Repo, Target: want.Target, Main: main, Live: live, Intervening: between, CISha: want.Target, CI: ci}, nil
}

// ask checks what an ask for a release tag says was reviewed, before anybody is asked.
func (l *tagLander) ask(ctx context.Context, v *workflow.ReleaseTag) error {
	v.Repo = l.repo
	_, _, err := l.check(ctx, *v)
	return err
}

// tagApproval is the run's newest request for a tag, as the server has it.
type tagApproval struct {
	State  string `json:"state"`
	Object string `json:"object"`
	Repo   string `json:"repo"`
	Target string `json:"target"`
	Main   string `json:"main"`
	Live   string `json:"live"`

	Intervening []string `json:"intervening"`
}

func (l *tagLander) approval(ctx context.Context, run, name string) (*tagApproval, error) {
	var out, errb bytes.Buffer
	if SQLCLI(ctx, "sql", []string{"--json", `SELECT json_build_object('state', state, 'object', tag_object, 'repo', repo, 'target', target_sha,
			'main', reviewed_main, 'live', reviewed_live, 'intervening', intervening)::text
		FROM release_tag_requests WHERE run_id = '` + run + `' AND tag = '` + name + `' ORDER BY id DESC LIMIT 1`},
		l.getenv, strings.NewReader(""), &out, &errb, l.client) != 0 {
		return nil, fmt.Errorf("reading the tag's approval: %s", strings.TrimSpace(errb.String()))
	}
	var res sqlAnswer
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		return nil, fmt.Errorf("reading the tag's approval: %w", err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return nil, nil
	}
	var a tagApproval
	row, _ := res.Rows[0][0].(string)
	if err := json.Unmarshal([]byte(row), &a); err != nil {
		return nil, fmt.Errorf("reading the tag's approval: %w", err)
	}
	return &a, nil
}

// post makes the land move with v and returns the server's words.
func (l *tagLander) post(ctx context.Context, run string, v workflow.ReleaseTag) (string, error) {
	server, key, err := hostConfig(l.getenv)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(workflow.Move{Move: "land", Tag: &v})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+"/api/workflow-runs/"+run+"/moves", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	if agent := strings.TrimSpace(l.getenv("PASEO_AGENT_ID")); agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	resp, err := HostClient(l.getenv, l.client).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var out struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.Message == "" {
		return "", fmt.Errorf("the server's answer cannot be read (%s)", resp.Status)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%s (%s)", out.Message, resp.Status)
	}
	return out.Message, nil
}

// land publishes the approved tag name of run, and returns the exit code: 0 only with a recorded receipt.
func (l *tagLander) land(ctx context.Context, run, name string) int {
	refuse := func(err error) int {
		fmt.Fprintf(l.stderr, "Not published: %v\nNothing was pushed.\n", err)
		return 1
	}
	if !uuidRe.MatchString(run) {
		return refuse(fmt.Errorf("%q is not a run's id", run))
	}
	if !runner.ValidGatewayTag(name) {
		return refuse(fmt.Errorf("%q is not a gateway release tag: want gateway-v<N>", name))
	}
	a, err := l.approval(ctx, run, name)
	if err != nil {
		return refuse(err)
	}
	switch {
	case a == nil:
		return refuse(fmt.Errorf("this run has no approval to publish %s. A sign-off of a change, a note or a dry run is none: ask at the sign-off step with --tag", name))
	case a.State == workflow.TagStateRequested:
		return refuse(fmt.Errorf("%s is asked for and not approved", name))
	case a.State == workflow.TagStateDispatched || a.State == runner.TagUnknown:
		return l.settle(ctx, run, name, *a)
	case a.State != workflow.TagStateApproved:
		return refuse(fmt.Errorf("the approval of %s is used up (%s): an approval is good for one push", name, a.State))
	}
	c, v, err := l.check(ctx, workflow.ReleaseTag{Name: name, Repo: a.Repo, Target: a.Target, Main: a.Main, Live: a.Live, Intervening: a.Intervening})
	if err != nil {
		return refuse(err)
	}
	if v.Object, err = c.Make(ctx, name, v.Target); err != nil {
		return refuse(err)
	}
	if v.DryRun, err = c.DryRun(ctx, name, v.Object); err != nil {
		return refuse(err)
	}
	v.Phase = workflow.TagPhaseDispatch
	msg, err := l.post(ctx, run, v)
	if err != nil {
		return refuse(err)
	}
	fmt.Fprintln(l.stdout, msg)
	// The approval is used up: from here on the result is recorded, whatever it is.
	o := runner.TagOutcome{Outcome: runner.TagNotSent}
	if err := l.unchanged(ctx, c, v); err != nil {
		o.Detail = err.Error()
	} else {
		o = c.Publish(ctx, name, v.Object, v.Target)
	}
	return l.report(ctx, run, name, v.Object, o)
}

// unchanged is the last look before the push.
func (l *tagLander) unchanged(ctx context.Context, c runner.TagCheckout, v workflow.ReleaseTag) error {
	live, err := l.live(ctx)
	if err != nil {
		return err
	}
	now, err := c.Remote(ctx, v.Name)
	switch {
	case err != nil:
		return err
	case live != v.Live:
		return fmt.Errorf("the live server changed to %s", live)
	case now.Main != v.Main:
		return fmt.Errorf("origin's main moved to %s", now.Main)
	case now.Object != "":
		return fmt.Errorf("origin has a tag %s now, which was left as it is", v.Name)
	}
	return ctx.Err()
}

// settle records what origin shows of a push whose result was never recorded, or not known. It pushes nothing.
func (l *tagLander) settle(ctx context.Context, run, name string, a tagApproval) int {
	fmt.Fprintf(l.stdout, "A push of %s was allowed before and its result is not known. Only reading the remote; nothing is pushed.\n", name)
	c, err := l.checkout(ctx)
	if err == nil && a.Repo != l.repo {
		err = fmt.Errorf("release tags go to %s alone, not to %s", l.repo, a.Repo)
	}
	if err != nil {
		fmt.Fprintf(l.stderr, "Not settled: %v\n", err)
		return 1
	}
	return l.report(ctx, run, name, a.Object, c.Look(ctx, name, a.Object, a.Target))
}

func (l *tagLander) report(ctx context.Context, run, name, object string, o runner.TagOutcome) int {
	msg, err := l.post(context.WithoutCancel(ctx), run, workflow.ReleaseTag{Name: name, Phase: workflow.TagPhaseOutcome, Object: object,
		Outcome: o.Outcome, RemoteObject: o.Object, RemoteTarget: o.Target, Detail: o.Detail})
	if err != nil {
		fmt.Fprintf(l.stderr, "Result of %s: %s (%s). It is not recorded: %v\nDo not push. Run intelligence workflow land --run %s --tag %s again, which then only reads the remote.\n",
			name, o.Outcome, o.Detail, err, run, name)
		return 1
	}
	if o.Outcome != runner.TagPublished {
		fmt.Fprintln(l.stderr, msg)
		return 1
	}
	fmt.Fprintln(l.stdout, msg)
	return 0
}
