package workflow

import (
	"context"
	"errors"
	"log"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The built-in "Set up a repository" workflow (README, Repository environments, Set up a
// repository): one V2 run is one conversation with Zach that ends with the repository's
// .intelligence/environment.yaml landed. Its runs start only when the GitHub App reaches the
// repository they name, so what is missing is said before a container could fail to clone it.

// BuiltinRepositorySetup marks the workflow in workflows.builtin, whatever its owner names it.
const BuiltinRepositorySetup = "repository_setup"

// Its name and description as an account gets it; the owner may change both.
const (
	RepositorySetupName        = "Set up a repository"
	RepositorySetupDescription = "Talk with Zach to write a repository's .intelligence/environment.yaml, prove it in an empty container, and land it after his sign-off. Name the repository, like github.com/example/demo."
)

// RepositorySetup is what a new account gets; an account's own copy is its owner's to edit.
var RepositorySetup = Definition{
	Trigger: TriggerTask,
	Runtime: RuntimeContainer,
	Signoff: "always",
	Project: Project{Mode: ProjectMatch, Provider: "claude", Model: "claude-opus-5-6", Thinking: "medium",
		Instructions: "Every run of this workflow names its repository when it starts, so there is nothing to choose. If you are asked anyway, answer with the one repository the task names."},
	Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-6", Thinking: "medium", Instructions: OrchestratorInstructions + `

This run is a conversation with Zach about setting up this run's repository, on this run's page. Talk to him in plain words, one short note at a time: what you found, what you recommend, and the one thing you need from him. Find out everything the repository can tell you before you ask, and never ask what a file already answers. His replies come as your next message; go on from where you were.`},
	Steps: []Step{
		{ID: "look", Kind: KindStep, Title: "Look at the repository", Instructions: "What started this run:\n\n{{input}}\n\n" +
			"Have a sub-agent read {{repo}} and change nothing. It reports, with the file each answer comes from:\n\n" +
			"- what the README and AGENTS.md say about setting up and testing;\n" +
			"- the languages, the lockfiles and the install command for each;\n" +
			"- how the tests run, here and in CI, and the one quick command that proves a checkout works;\n" +
			"- .agents/setup and any .intelligence/ files there already are;\n" +
			"- the databases and other services the tests need, with their versions;\n" +
			"- every secret the setup or the tests need: its name, what needs it, and whether the work can go on without it.\n\n" +
			"Move on when each of those has an answer or is known to be missing. Ask Zach only when the repository does not say what it should be set up to do."},
		{ID: "build", Kind: KindStep, Title: "Write it and prove it", Instructions: "Have sub-agents write .intelligence/environment.yaml for {{repo}}: the services (public images, by digest), env, setup, check and secrets the work needs, and nothing it does not. " +
			"Add .intelligence/gates.yaml too when the repository has checks every change should pass.\n\n" +
			"1. intelligence environment check: fix what it says until it exits 0.\n" +
			"2. Commit.\n" +
			"3. intelligence environment try: it starts that commit in an empty container and runs its services, setup and check. " +
			"Exit 0: proven. Exit 1: read the output, fix the file, commit and try again. " +
			"Exit 3: it could not be tried now, usually because the host is busy; say so with intelligence workflow status, wait a few minutes and try the same commit again. " +
			"Never treat 3 as a pass or as a failure of the file. If this container has no such command, or it keeps answering 3 for an hour, ask Zach.\n\n" +
			"The container the file starts in (a run's, and a try's) has a /tmp that cannot run programs (noexec), and only the work folder is writable. " +
			"When the setup or the check writes a program to its temporary folder and runs it, as compilers and test runners do, set TMPDIR: /work/tmp under env and make the folder first in setup: mkdir -p /work/tmp. " +
			"Point every lock or capacity folder of the tests at a folder under $TMPDIR too. env may not set a name that starts with INTELLIGENCE_, so give that one in the command itself, " +
			"like INTELLIGENCE_TEST_CAPACITY_DIR=\"$TMPDIR/test-capacity\" make test.\n\n" +
			"Secrets: never write a value into a file, a commit, a log, a note or a command, and never ask Zach to paste one into a reply.\n\n" +
			"- A key the repository's work always needs goes under secrets: in environment.yaml, by its name in the secret catalog, with a why that says in plain English what uses it. " +
			"The file only asks. Then ask Zach to register it if it is not registered yet, and to grant it to this repository, with this link in the note: " +
			"[Repository secrets](/proxy-secrets?repo={{repo}}#repos). A run started after the file lands and he grants it reaches the key's API through the gateway, at $INTELLIGENCE_SECRETS_URL/<name>/<path> (a / in the name is %2F); the value never enters the container, so the setup and check must pass without it.\n" +
			"- A value needed once, for this conversation only, that does not belong to the repository: ask with intelligence workflow ask --secret '<name>: <purpose>', which gives Zach a private box.\n\n" +
			"Move on when intelligence environment try exits 0 at HEAD and git status is clean."},
		{ID: "review", Kind: KindGate, Title: "Check the setup", Instructions: "Have a fresh sub-agent that did none of the work read the diff and the output of intelligence environment try at HEAD. It checks that:\n\n" +
			"- the try passed at exactly this commit;\n" +
			"- check proves the repository works, not only that a command exists;\n" +
			"- each service, setup command and secret is needed, and each why is true and plain;\n" +
			"- no secret value, private host name or home-directory path is in any commit;\n" +
			"- nothing outside .intelligence/ changed unless Zach agreed to it.\n\n" +
			"Send it back to Write it and prove it with what is wrong. Otherwise move on."},
		{ID: "signoff", Kind: KindSignoff, Title: "Zach's sign-off", RequireHumanSignoff: true, Instructions: "Write Zach a short note: what a run of {{repo}} now starts with, how long the try took, " +
			"the whole environment.yaml, and each secret with its why and whether it is granted yet, with the link [Repository secrets](/proxy-secrets?repo={{repo}}#repos) when one is not. " +
			"Then ask, and do what his reply says."},
		{ID: LandStepID, Kind: KindStep, Title: "Land it", Instructions: "Land the change. A changed .intelligence/environment.yaml lands only with a passing intelligence environment try of the exact commit that lands: " +
			"if the land is refused for want of one, try that commit and land again. When it has landed, tell Zach in one line that new runs of {{repo}} start with this environment, and what he still has to grant, if anything. Then move on, which finishes the run."},
	},
}

// SeedRepositorySetup gives the workflow to each account that has workflows of its own and never
// had this one (a deleted one is not made again), while V2 runs are on.
func (e *Engine) SeedRepositorySetup(ctx context.Context) error {
	if !e.ContainerRuntime {
		return nil
	}
	rows, err := e.p.Query(ctx, `SELECT a.id FROM accounts a
		WHERE EXISTS (SELECT 1 FROM workflows w WHERE w.account_id = a.id AND w.deleted_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM workflows w WHERE w.account_id = a.id AND w.builtin = $1) ORDER BY a.id`, BuiltinRepositorySetup)
	if err != nil {
		return err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	var errs []error
	for _, account := range accounts {
		errs = append(errs, pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			if err := lockWorkflowAccount(ctx, tx, account); err != nil {
				return err
			}
			var has bool // another server's, meanwhile
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE account_id = $1 AND builtin = $2)`, account, BuiltinRepositorySetup).Scan(&has); err != nil || has {
				return err
			}
			id, _, err := e.applyWorkflowState(ctx, tx, account, "", nil,
				&WorkflowState{Name: RepositorySetupName, Description: RepositorySetupDescription, Definition: RepositorySetup})
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE workflows SET builtin = $2 WHERE id = $1`, id, BuiltinRepositorySetup)
			return err
		}))
	}
	return errors.Join(errs...)
}

// SeedRepositorySetupLogged is SeedRepositorySetup for a caller that goes on without it.
func (e *Engine) SeedRepositorySetupLogged(ctx context.Context) {
	if err := e.SeedRepositorySetup(ctx); err != nil && ctx.Err() == nil {
		log.Printf("adding the %q workflow: %v", RepositorySetupName, err)
	}
}

// CanonicalRepository is raw, in any form a V2 run's repository may be named, as
// github.com/<owner>/<repo>, or "" when it is not a GitHub repository.
func CanonicalRepository(raw string) string {
	clone, ok := v2RepoURL(raw)
	if !ok {
		return ""
	}
	return canonicalRepo(clone)
}

// repositoryChecked is the outcome of the App check of one repository, made before a start's
// transaction so the start holds no lock while GitHub answers.
type repositoryChecked struct {
	account int64
	repo    string
	err     error
	final   bool // the start is not made again for another repository (checkSetupRepository)
}

// repositoryUnchecked ends the transaction of a setup run's start that nothing asked GitHub for yet:
// CheckingRepository asks, and starts it again. It is no Refusal, so no caller records it as one.
type repositoryUnchecked struct {
	account int64
	repo    string
}

func (u *repositoryUnchecked) Error() string {
	return "GitHub was not asked whether the App reaches " + u.repo + " before this start"
}

type repositoryCheckedKey struct{}

// isRepositorySetup is whether workflowID is account's built-in setup workflow, or a model variant
// of it.
func isRepositorySetup(ctx context.Context, q repoQuerier, account int64, workflowID string) (bool, error) {
	if !uuidRe.MatchString(workflowID) {
		return false, nil
	}
	var setup bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflows w LEFT JOIN workflows s ON s.id = w.variant_of
		WHERE w.id = $1 AND w.account_id = $2 AND $3 IN (w.builtin, s.builtin))`, workflowID, account, BuiltinRepositorySetup).Scan(&setup)
	return setup, err
}

var githubInText = regexp.MustCompile(`(?i)(?:^|[^a-z0-9.-])github\.com[/:]([a-z0-9][a-z0-9-]*/[a-z0-9._-]+)`)

// repositoryIn is the one GitHub repository input names, "" for none or several.
func repositoryIn(input string) string {
	found := ""
	for _, m := range githubInText.FindAllStringSubmatch(input, -1) {
		c := CanonicalRepository("github.com/" + strings.TrimRight(m[1], "."))
		if c == "" || (found != "" && c != found) {
			return ""
		}
		found = c
	}
	return found
}

// checkSetupRepository asks, for a start of the setup workflow, whether the GitHub App reaches its
// repository, and keeps the answer in ctx for the start's transaction, which refuses the run by
// it. Any other workflow's start asks nothing. Call it before the transaction. A start that knows
// its workflow or input only inside its transaction uses CheckingRepository.
func (e *Engine) checkSetupRepository(ctx context.Context, account int64, workflowID, input, repo string) context.Context {
	if setup, err := isRepositorySetup(ctx, e.p, account, workflowID); err != nil || !setup {
		return ctx // an error comes again in the transaction
	}
	if strings.TrimSpace(repo) == "" {
		repo = repositoryIn(input)
	}
	c := repositoryChecked{account: account, final: true}
	if clone, err := resolveV2Repo(ctx, e.p, account, repo); err == nil { // the transaction refuses one that is none
		if c.repo = canonicalRepo(clone); c.repo != "" {
			c.err = e.repositoryAccess(ctx, account, c.repo)
		}
	}
	return context.WithValue(ctx, repositoryCheckedKey{}, c)
}

// CheckingRepository runs start, which begins and ends a transaction of its own that may start a
// run, for a caller that learns which only inside it: a schedule's slot, an email, a voice memo. When
// the run is a setup of a repository, start is rolled back, GitHub is asked with no transaction of
// start's open, and start runs again with the answer. So start does nothing outside its transaction
// before that has committed.
func (e *Engine) CheckingRepository(ctx context.Context, start func(context.Context) error) error {
	for asked := 0; ; asked++ {
		err := start(ctx)
		var u *repositoryUnchecked
		if !errors.As(err, &u) || asked == 3 { // its repository changed each time
			return err
		}
		ctx = context.WithValue(ctx, repositoryCheckedKey{}, repositoryChecked{account: u.account, repo: u.repo, err: e.repositoryAccess(ctx, u.account, u.repo)})
	}
}

func (e *Engine) repositoryAccess(ctx context.Context, account int64, repo string) error {
	if e.RepositoryAccess == nil {
		return bad("This server cannot check whether its GitHub App reaches %s, so the setup did not start.", repo)
	}
	return e.RepositoryAccess(ctx, account, repo)
}

// allowSetupRun refuses a run of the setup workflow whose repository, clone, the GitHub App does
// not reach, by the answer from before its transaction: it never asks GitHub itself, for the caller
// holds locks.
func (e *Engine) allowSetupRun(ctx context.Context, account int64, clone string) error {
	repo := canonicalRepo(clone)
	if repo == "" {
		return bad("Name the GitHub repository to set up, like github.com/example/demo.")
	}
	c, _ := ctx.Value(repositoryCheckedKey{}).(repositoryChecked)
	switch {
	case c.account == account && c.repo == repo:
		return c.err
	case c.final:
		return bad("This run would set up %s, which its start did not name, so GitHub was not asked about it. Name that repository when you start it.", repo)
	}
	return &repositoryUnchecked{account: account, repo: repo}
}
