package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Publishing one gateway release tag at a commit that already landed (README, Workflows, Release tags).
// Nothing here decides: the server's approval names the tag, the commit and what was reviewed, and
// `intelligence workflow land --tag` calls these in order. The tag object is made without a local ref, so
// a land that stops leaves no tag behind, and the one push names that very object.

// tagBranch is the branch a release tag's commit must be on.
const tagBranch = "main"

const (
	tagReadTimeout = 5 * time.Minute
	tagPushTimeout = 5 * time.Minute
)

var (
	gatewayTagRE = regexp.MustCompile(`^gateway-v[1-9][0-9]{0,8}$`)
	tagCommitRE  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ValidGatewayTag says name is a gateway release's tag (deploy/gateway/README.md): no other tag is published.
func ValidGatewayTag(name string) bool { return gatewayTagRE.MatchString(name) }

// FullCommitID says s is a whole SHA-1 object id, as a release tag's approval has them.
func FullCommitID(s string) bool { return tagCommitRE.MatchString(s) }

func tagRef(name string) string { return "refs/tags/" + name }

// How the one push of a tag ended.
const (
	TagPublished = "published" // origin has our annotated tag, at the approved commit
	TagRejected  = "rejected"  // the remote refused the push, and does not have our tag
	TagNotSent   = "not_sent"  // the last look before the push found a difference: nothing was sent
	TagMismatch  = "mismatch"  // the tag there is not the one that was approved. It is left as it is
	TagUnknown   = "unknown"   // the push may have arrived, and nothing proves it either way
)

// TagOutcome is what the remote has after the push.
type TagOutcome struct {
	Outcome, Detail string
	Object, Target  string // the remote's tag object and the commit it peels to; "" for none
}

// TagCheckout is a checkout whose origin must be Repo.
type TagCheckout struct {
	Env  []string
	Dir  string
	Repo string
	Key  func(remote string) (string, bool) // a remote's canonical repository name
}

func (c TagCheckout) env() []string {
	return withEnv(c.Env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}

func (c TagCheckout) git(ctx context.Context, args ...string) (string, error) {
	return git(ctx, c.env(), c.Dir, args...)
}

// sameRepo refuses an origin that reads from, or pushes to, anything but the one repository. The URLs are
// those Git would use, so a configured rewrite counts.
func (c TagCheckout) sameRepo(ctx context.Context) error {
	for _, args := range [][]string{{"remote", "get-url", "--all", "origin"}, {"remote", "get-url", "--push", "--all", "origin"}} {
		out, err := c.git(ctx, args...)
		if err != nil {
			return errors.New("this checkout has no origin to read")
		}
		if repo, ok := c.Key(out); !ok || strings.Contains(out, "\n") || repo != c.Repo {
			return fmt.Errorf("this checkout's origin is not %s alone: a release tag goes to no other repository", c.Repo)
		}
	}
	return nil
}

// TagRemote is what origin has now. Object is "" with no such tag, and Target "" with a lightweight one.
type TagRemote struct{ Main, Object, Target string }

func (c TagCheckout) Remote(ctx context.Context, name string) (TagRemote, error) {
	var r TagRemote
	if !ValidGatewayTag(name) {
		return r, fmt.Errorf("%q is not a gateway release tag", name)
	}
	if err := c.sameRepo(ctx); err != nil {
		return r, err
	}
	ctx, cancel := context.WithTimeout(ctx, tagReadTimeout)
	defer cancel()
	main, ref := "refs/heads/"+tagBranch, tagRef(name)
	out, err := c.git(ctx, "ls-remote", "origin", main, ref, ref+"^{}")
	if err != nil {
		return r, errors.New("origin could not be read")
	}
	for line := range strings.SplitSeq(out, "\n") {
		id, at, _ := strings.Cut(line, "\t")
		var to *string
		switch at {
		case main:
			to = &r.Main
		case ref:
			to = &r.Object
		case ref + "^{}":
			to = &r.Target
		default:
			continue // another ref whose name ends the same
		}
		if !tagCommitRE.MatchString(id) || *to != "" {
			return TagRemote{}, errors.New("origin's answer cannot be read")
		}
		*to = id
	}
	if r.Main == "" {
		return TagRemote{}, errors.New("origin did not name its " + tagBranch)
	}
	return r, nil
}

func (c TagCheckout) ancestor(ctx context.Context, older, newer string) bool {
	_, code := gitCode(ctx, c.env(), c.Dir, "merge-base", "--is-ancestor", older, newer)
	return code == 0
}

// Review reads the state a tag's approval names: origin's main, and every commit of it past target. It
// refuses when the tag exists here or there, when target or live is not on main, or live lacks target.
func (c TagCheckout) Review(ctx context.Context, name, target, live string) (main string, intervening []string, err error) {
	if !tagCommitRE.MatchString(target) || !tagCommitRE.MatchString(live) {
		return "", nil, errors.New("a release tag needs whole 40-digit commit ids")
	}
	before, err := c.Remote(ctx, name)
	if err != nil {
		return "", nil, err
	}
	if before.Object != "" {
		return "", nil, fmt.Errorf("origin already has the tag %s: a release tag is never moved or replaced", name)
	}
	if local, err := c.git(ctx, "for-each-ref", "--format=%(refname)", tagRef(name)); err != nil {
		return "", nil, err
	} else if local != "" {
		return "", nil, fmt.Errorf("this checkout already has a tag %s, which was not made by this land: look at it first", name)
	}
	if shallow, err := c.git(ctx, "rev-parse", "--is-shallow-repository"); err != nil || shallow != "false" {
		return "", nil, errors.New("this checkout does not have the whole history")
	}
	fctx, cancel := context.WithTimeout(ctx, tagReadTimeout)
	defer cancel()
	ref := "refs/remotes/origin/" + tagBranch
	if _, err := c.git(fctx, "fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+tagBranch+":"+ref); err != nil {
		return "", nil, errors.New("origin's " + tagBranch + " could not be fetched")
	}
	if main, err = c.git(ctx, "rev-parse", "--verify", ref+"^{commit}"); err != nil {
		return "", nil, err
	}
	switch {
	case main != before.Main:
		return "", nil, errors.New("origin's " + tagBranch + " moved while it was read: review it again")
	case !c.ancestor(ctx, target, main):
		return "", nil, fmt.Errorf("%s is not on origin's %s", target, tagBranch)
	case !c.ancestor(ctx, live, main):
		return "", nil, fmt.Errorf("the live commit %s is not on origin's %s", live, tagBranch)
	case !c.ancestor(ctx, target, live):
		return "", nil, fmt.Errorf("the live commit %s does not have %s yet", live, target)
	}
	out, err := c.git(ctx, "rev-list", "--topo-order", main, "^"+target)
	if err != nil {
		return "", nil, err
	}
	return main, strings.Fields(out), nil
}

// RequiredCI is the names of the CI checks that target's own release rules require.
func (c TagCheckout) RequiredCI(ctx context.Context, target string) ([]string, error) {
	raw, err := c.git(ctx, "show", target+":"+ReleaseFile)
	if err != nil {
		return nil, fmt.Errorf("%s has no %s, which names the CI checks a release needs", target, ReleaseFile)
	}
	rules, err := ParseReleaseRules([]byte(raw))
	if err != nil {
		return nil, err
	}
	if len(rules.CI) == 0 || slices.Contains(rules.CI, "") {
		return nil, fmt.Errorf("%s at %s names no CI checks", ReleaseFile, target)
	}
	return rules.CI, nil
}

// Make writes the annotated tag object, which no ref names, and returns its id.
func (c TagCheckout) Make(ctx context.Context, name, target string) (string, error) {
	if !ValidGatewayTag(name) || !tagCommitRE.MatchString(target) {
		return "", errors.New("not a gateway release tag at a whole commit id")
	}
	who, err := c.git(ctx, "var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "git", "mktag")
	cmd.Dir, cmd.Env = c.Dir, c.env()
	cmd.Stdin = strings.NewReader("object " + target + "\ntype commit\ntag " + name + "\ntagger " + who + "\n\nAgent API gateway release " + name + "\n")
	out, err := cmd.Output()
	object := strings.TrimSpace(string(out))
	if err != nil || !tagCommitRE.MatchString(object) {
		return "", errors.New("git did not make the annotated tag")
	}
	kind, err := c.git(ctx, "cat-file", "-t", object)
	if err != nil {
		return "", err
	}
	at, err := c.git(ctx, "rev-parse", "--verify", object+"^{commit}")
	if err != nil {
		return "", err
	}
	if kind != "tag" || at != target {
		return "", errors.New("the tag made is not an annotated tag of the approved commit")
	}
	return object, nil
}

// push offers origin the one object as the one ref. The refspec is whole and unforced, and options turn off
// what configuration could add to it: other tags, submodules, and a mirror's every ref and force.
func (c TagCheckout) push(ctx context.Context, name, object string, dry bool) (string, error) {
	if !ValidGatewayTag(name) || !tagCommitRE.MatchString(object) {
		return "", errors.New("not a gateway release tag and its object")
	}
	args := []string{"-c", "push.followTags=false", "-c", "remote.origin.mirror=false", "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no"}
	if dry {
		args = append(args, "--dry-run")
	}
	cmd := exec.CommandContext(ctx, "git", append(args, "origin", object+":"+tagRef(name))...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = c.Dir, c.env(), 5*time.Second
	var out bytes.Buffer
	cmd.Stdout = &out // stderr may name a login, so it is not kept
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // git ended well, and something a hook started still holds its output
	}
	return out.String(), err
}

// tagPush is the porcelain answer to a push of one ref.
type tagPush struct {
	to                  []string // what each "To" line names
	flag, refs, summary string
	done                bool
}

// readTagPush reads git's answer out of what a pre-push hook may have printed: the hook runs, and its
// standard output is git's own. Git gives each ref it pushes a line "<flag>\t<from>:<to>\t<summary>", with <to>
// written out in full. So every line that has a tab and ":refs/" counts as one, wherever in it they are, and
// more than one is refused. No other line can add a ref, and none is taken for one.
func readTagPush(out string) (tagPush, error) {
	var p tagPush
	refs := 0
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, "\t") && strings.Contains(line, ":refs/") {
			refs++
			if f := strings.Split(line, "\t"); len(f) == 3 {
				p.flag, p.refs, p.summary = f[0], f[1], f[2]
			}
			continue
		}
		if line == "Done" {
			p.done = true
		} else if i := strings.LastIndex(line, "To "); i >= 0 { // a hook's last line may have no end
			p.to = append(p.to, line[i+len("To "):])
		}
	}
	if refs != 1 || p.refs == "" {
		return tagPush{}, errors.New("the push did not name one ref alone")
	}
	return p, nil
}

// DryRun proves that the push would create the one tag and nothing else, and returns the ref it names.
func (c TagCheckout) DryRun(ctx context.Context, name, object string) (string, error) {
	if err := c.sameRepo(ctx); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, tagReadTimeout)
	defer cancel()
	out, err := c.push(ctx, name, object, true)
	if err != nil {
		return "", errors.New("the dry run of the push failed")
	}
	if err := c.checkDryRun(out, name, object); err != nil {
		return "", err
	}
	return tagRef(name), nil
}

func (c TagCheckout) checkDryRun(out, name, object string) error {
	p, err := readTagPush(out)
	if err != nil {
		return fmt.Errorf("dry run: %w", err)
	}
	here := slices.ContainsFunc(p.to, func(to string) bool {
		repo, ok := c.Key(to)
		return ok && repo == c.Repo
	})
	if !here || !p.done || p.flag != "*" || p.summary != "[new tag]" || p.refs != object+":"+tagRef(name) {
		return fmt.Errorf("dry run: the push is not of the new tag %s alone", name)
	}
	return nil
}

// Publish pushes the tag once and says what origin has then. It never pushes again, and never changes a
// tag that is there. The look after the push goes on when ctx ends, as the push may have arrived.
func (c TagCheckout) Publish(ctx context.Context, name, object, target string) TagOutcome {
	if err := c.sameRepo(ctx); err != nil {
		return TagOutcome{Outcome: TagNotSent, Detail: err.Error()}
	}
	pctx, cancel := context.WithTimeout(ctx, tagPushTimeout)
	defer cancel()
	out, err := c.push(pctx, name, object, false)
	word := ""
	if p, perr := readTagPush(out); perr == nil && err != nil && p.flag == "!" && p.refs == object+":"+tagRef(name) {
		word = p.summary
	}
	o, read := c.look(context.WithoutCancel(ctx), name, object, target)
	switch {
	case o.Outcome == TagPublished && err != nil:
		o.Detail += "; the push itself reported an error"
	case o.Outcome != TagPublished && read && tagRefused(word, o.Outcome):
		o.Outcome, o.Detail = TagRejected, "the remote rejected the push; "+o.Detail
	}
	return o
}

// tagRefused says that word, git's of a push with the flag '!', proves that the tag was not taken, after
// origin was read and seen as saw. git's own [rejected] does so only beside another object under the tag's name
// (remoteRefused). What origin was not read for proves nothing.
func tagRefused(word, saw string) bool {
	return remoteRefused(word) || gitRejected(word) && saw != TagUnknown
}

// Look says what origin has of a tag whose push was allowed before. It only reads.
func (c TagCheckout) Look(ctx context.Context, name, object, target string) TagOutcome {
	o, _ := c.look(ctx, name, object, target)
	return o
}

// look is Look, and whether origin could be read.
func (c TagCheckout) look(ctx context.Context, name, object, target string) (o TagOutcome, read bool) {
	r, err := c.Remote(ctx, name)
	if err != nil {
		return TagOutcome{Outcome: TagUnknown, Detail: "origin could not be read after the push: " + err.Error()}, false
	}
	o = TagOutcome{Object: r.Object, Target: r.Target}
	switch {
	case r.Object == "":
		o.Outcome, o.Detail = TagUnknown, "origin does not show the tag"
	case r.Object == object && r.Target == target && object != target:
		o.Outcome, o.Detail = TagPublished, "origin has the annotated tag, and it peels to the approved commit"
	default:
		o.Outcome, o.Detail = TagMismatch, "origin has another object under the tag's name, which was left as it is"
	}
	return o, true
}
