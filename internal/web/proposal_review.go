package web

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
	"slices"
)

type proposalChange struct {
	Label, Before, After string
	Lines                []proposalDiffLine
}

func prettyProposal(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	_ = e.Encode(v)
	return b.String()
}

// Compare fields separately, matching steps by stable id. Revision numbers are
// audit metadata, not changes for the reviewer to wade through.
func proposalChanges(a, b *workflow.WorkflowState) []proposalChange {
	out := []proposalChange{}
	add := func(label, x, y string) {
		if x != y {
			out = append(out, proposalChange{label, x, y, proposalLineDiff(x, y)})
		}
	}
	if a == nil {
		a = &workflow.WorkflowState{}
	}
	if b == nil {
		b = &workflow.WorkflowState{}
	}
	add("Workflow name", a.Name, b.Name)
	add("Description", a.Description, b.Description)
	if a.Deleted != b.Deleted {
		add("Deleted", strconv.FormatBool(a.Deleted), strconv.FormatBool(b.Deleted))
	}
	if a.IsDefault != b.IsDefault {
		add("Default", strconv.FormatBool(a.IsDefault), strconv.FormatBool(b.IsDefault))
	}
	x, y := a.Definition, b.Definition
	add("Host", x.Host, y.Host)
	add("Trigger", x.Trigger, y.Trigger)
	add("API trigger", strconv.FormatBool(x.APITrigger), strconv.FormatBool(y.APITrigger))
	add("Priority", x.Priority, y.Priority)
	unset := func(v string) string {
		if v == "" {
			return "default"
		}
		return v
	}
	add("Runtime", unset(x.Runtime), unset(y.Runtime))
	add("Driver", unset(x.Driver), unset(y.Driver))
	add("Direct coding config", prettyProposal(x.Direct), prettyProposal(y.Direct))
	add("Sign-off policy", unset(x.Signoff), unset(y.Signoff))
	add("PDW access", unset(x.PDW), unset(y.PDW))
	add("Secrets", strings.Join(x.Secrets, "\n"), strings.Join(y.Secrets, "\n"))
	if x.Resources != nil || y.Resources != nil {
		add("Container resources", x.ResourcesText(), y.ResourcesText())
	}
	add("Email filter", prettyProposal(x.Email), prettyProposal(y.Email))
	add("Voice memo filter", prettyProposal(x.VoiceMemo), prettyProposal(y.VoiceMemo))
	add("Project mode", x.Project.Mode, y.Project.Mode)
	add("Project directory", x.Project.Directory, y.Project.Directory)
	add("Project routes", prettyProposal(x.Project.Routes), prettyProposal(y.Project.Routes))
	add("Project tree source", prettyProposal(x.Project.TreeSource), prettyProposal(y.Project.TreeSource))
	add("Project model group", x.Project.ModelGroup, y.Project.ModelGroup)
	add("Project provider", x.Project.Provider, y.Project.Provider)
	add("Project model", x.Project.Model, y.Project.Model)
	add("Project thinking", x.Project.Thinking, y.Project.Thinking)
	add("Project service tier", x.Project.ServiceTier, y.Project.ServiceTier)
	add("Project instructions", x.Project.Instructions, y.Project.Instructions)
	add("Orchestrator model group", x.Orchestrator.ModelGroup, y.Orchestrator.ModelGroup)
	add("Orchestrator provider", x.Orchestrator.Provider, y.Orchestrator.Provider)
	add("Orchestrator model", x.Orchestrator.Model, y.Orchestrator.Model)
	add("Orchestrator thinking", x.Orchestrator.Thinking, y.Orchestrator.Thinking)
	add("Orchestrator service tier", x.Orchestrator.ServiceTier, y.Orchestrator.ServiceTier)
	add("Orchestrator instructions", x.Orchestrator.Instructions, y.Orchestrator.Instructions)
	old := map[string]workflow.Step{}
	oldIndex := map[string]int{}
	newIDs := map[string]bool{}
	for i, s := range x.Steps {
		old[s.ID] = s
		oldIndex[s.ID] = i
	}
	whole := func(s workflow.Step) string {
		if s.RequireHumanSignoff {
			return s.Kind + ", requires a browser sign-off\n" + s.Instructions
		}
		return s.Kind + "\n" + s.Instructions
	}
	for i, s := range y.Steps {
		newIDs[s.ID] = true
		prev, exists := old[s.ID]
		label := "Step “" + s.Title + "”: "
		if !exists {
			add(label+"added", "", whole(s))
			continue
		}
		add(label+"title", prev.Title, s.Title)
		add(label+"kind", prev.Kind, s.Kind)
		add(label+"instructions", prev.Instructions, s.Instructions)
		add(label+"requires a browser sign-off", strconv.FormatBool(prev.RequireHumanSignoff), strconv.FormatBool(s.RequireHumanSignoff))
		if oldIndex[s.ID] != i {
			add(label+"position", strconv.Itoa(oldIndex[s.ID]+1), strconv.Itoa(i+1))
		}
	}
	for _, s := range x.Steps {
		if !newIDs[s.ID] {
			add("Step “"+s.Title+"”: removed", whole(s), "")
		}
	}
	return out
}

func botProposalChanges(a, b *bot.BotSnapshot) []proposalChange {
	out := []proposalChange{}
	add := func(label, x, y string) {
		if x != y {
			out = append(out, proposalChange{label, x, y, proposalLineDiff(x, y)})
		}
	}
	isCreate := a == nil
	if a == nil {
		a = &bot.BotSnapshot{}
	}
	if b == nil {
		b = &bot.BotSnapshot{}
	}
	if bot.ChangesRoutine(a, b) {
		text := func(r *bot.Routine) string {
			if r == nil {
				return ""
			}
			return prettyProposal(r)
		}
		add("Routine", text(a.Routine), text(b.Routine))
	}
	add("Bot slug", a.Slug, b.Slug)
	add("Bot name", a.Name, b.Name)
	add("Emoji", a.Emoji, b.Emoji)
	look := func(chosen *string) string {
		if chosen == nil || *chosen == "" {
			return "from its slug"
		}
		return *chosen
	}
	if a.AvatarShape != nil || b.AvatarShape != nil {
		add("Shape", look(a.AvatarShape), look(b.AvatarShape))
	}
	if a.AvatarColor != nil || b.AvatarColor != nil {
		add("Colour", look(a.AvatarColor), look(b.AvatarColor))
	}
	add("Role", a.Role, b.Role)
	if a.Primary != b.Primary {
		add("Primary", strconv.FormatBool(a.Primary), strconv.FormatBool(b.Primary))
	}
	add("Template", a.Template, b.Template)
	add("Status", a.Status, b.Status)
	if a.Deleted != b.Deleted {
		add("Deleted", strconv.FormatBool(a.Deleted), strconv.FormatBool(b.Deleted))
	}
	useFirst := func(prefer bool) string {
		if prefer {
			return "the fixed model, the group as its backup"
		}
		return "the model group"
	}
	add("Model group", a.ModelGroup, b.ModelGroup)
	if a.PreferModel != b.PreferModel {
		add("Use first", useFirst(a.PreferModel), useFirst(b.PreferModel))
	}
	add("Provider", a.Provider, b.Provider)
	add("Model", a.Model, b.Model)
	add("Thinking", a.Thinking, b.Thinking)
	add("Background model group", a.BGModelGroup, b.BGModelGroup)
	if a.BGPreferModel != b.BGPreferModel {
		add("Background use first", useFirst(a.BGPreferModel), useFirst(b.BGPreferModel))
	}
	add("Background provider", a.BGProvider, b.BGProvider)
	add("Background model", a.BGModel, b.BGModel)
	add("Background thinking", a.BGThinking, b.BGThinking)
	// only in proposals from when a bot could have the old prompt
	legacy := func(s *bot.BotSnapshot) bool { return s.LegacyPrompt != nil && *s.LegacyPrompt }
	if legacy(a) != legacy(b) {
		add("Legacy prompt (not told About you)", strconv.FormatBool(legacy(a)), strconv.FormatBool(legacy(b)))
	}
	add("Runtime", a.Runtime, b.Runtime)
	add("Host", a.Host, b.Host)
	add("Repository", a.Repo, b.Repo)
	add("Repository URL", a.RepoURL, b.RepoURL)
	add("Notify policy", a.NotifyPolicy, b.NotifyPolicy)
	turnsStr := func(n int) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	add("Turns at once", turnsStr(a.MaxTurns), turnsStr(b.MaxTurns))
	limitStr := func(s *bot.BotSnapshot) string {
		if s.TurnLimitMinutes == nil || *s.TurnLimitMinutes == 0 {
			return ""
		}
		return strconv.Itoa(*s.TurnLimitMinutes) + " minutes"
	}
	add("Longest turn", limitStr(a), limitStr(b))
	goalsStr := func(n *int) string {
		if n == nil || *n == 0 {
			return strconv.Itoa(bot.DefaultMaxGoals) + " (default)"
		}
		return strconv.Itoa(*n)
	}
	add("Goals at once", goalsStr(a.MaxGoals), goalsStr(b.MaxGoals))
	mainStr := func(on bool) string {
		if on {
			return "only you and the bot; other work in the background"
		}
		return "everyone"
	}
	if isCreate {
		add("Main chat", "", mainStr(b.OwnerMain))
	} else if a.OwnerMain != b.OwnerMain {
		add("Main chat", mainStr(a.OwnerMain), mainStr(b.OwnerMain))
	}
	emergStr := func(on bool) string {
		if on {
			return "allowed (sounds day and night)"
		}
		return "off"
	}
	if a.AllowEmergencyNotices != b.AllowEmergencyNotices {
		add("Emergency notices", emergStr(a.AllowEmergencyNotices), emergStr(b.AllowEmergencyNotices))
	}
	// a snapshot from before these settings says nothing of them
	if a.ReflectEnabled != nil || b.ReflectEnabled != nil {
		reflects := func(s *bot.BotSnapshot) string {
			switch {
			case s.ReflectEnabled == nil:
				return ""
			case *s.ReflectEnabled:
				return "yes, at most every " + strconv.Itoa(s.ReflectEveryHours) + " hours"
			}
			return "no (at most every " + strconv.Itoa(s.ReflectEveryHours) + " hours when on)"
		}
		add("Reflects by itself", reflects(a), reflects(b))
	}
	quietStr := func(q *bot.QuietHours) string {
		if q == nil || *q == (bot.QuietHours{}) {
			return ""
		}
		if q.TZ != "" {
			return q.Start + "–" + q.End + " (" + q.TZ + ")"
		}
		return q.Start + "–" + q.End
	}
	add("Quiet hours", quietStr(a.QuietHours), quietStr(b.QuietHours))
	paths := make([]string, 0, len(a.Files)+len(b.Files))
	seen := map[string]bool{}
	for p := range a.Files {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for p := range b.Files {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		add("File “"+p+"”", a.Files[p], b.Files[p])
	}
	return out
}

// settingChanges are the settings that a proposal about a routine, a model group or a plan changes.
func settingChanges(effects []needsYouBotChange) []proposalChange {
	out := make([]proposalChange, 0, len(effects))
	for _, e := range effects {
		out = append(out, proposalChange{e.Label, e.Old, e.New, proposalLineDiff(e.Old, e.New)})
	}
	return out
}

// routineName is what a proposal's routine is called: now, or for a new one, once it is made.
func routineName(was, will map[string]any) string {
	if name, ok := was["name"].(string); ok {
		return name
	}
	name, _ := will["name"].(string)
	return name
}

type proposalView struct {
	Schedule                                                                                                                           *scheduleActionReview
	WaitingBot                                                                                                                         string
	WaitUntil                                                                                                                          *time.Time
	PassReason                                                                                                                         string
	PreApproval                                                                                                                        string
	HostWarning                                                                                                                        string // a pending run's host is a burst devbox: what to know before approving it
	ID, WorkflowID, BotID, BotSlug, BotName, Summary, Operation, Proposer, ProposedBy, RunID, Status, Reason, RejectReason, ReplacesID string
	Created, Expiry                                                                                                                    time.Time
	TokenCreated                                                                                                                       *time.Time
	Decided, Undone                                                                                                                    *time.Time
	BeforeState, AfterState, AppliedState, UndoState                                                                                   *workflow.WorkflowState
	BeforeBot, AfterBot, AppliedBot, UndoBot                                                                                           *bot.BotSnapshot
	IsBot                                                                                                                              bool
	Input, StartedRunID                                                                                                                string
	RawBefore, RawAfter                                                                                                                string
	Target, Dictation                                                                                                                  string
	Host, Repo                                                                                                                         string
	BaseVersion, ResultVersion, Revision                                                                                               int
	DecidedBy, DecidedAgentTokenID, DecidedAgentID                                                                                     string
	Pending, Applied, Reopenable                                                                                                       bool
	SecretsConfigured                                                                                                                  bool
	Embed                                                                                                                              bool // framed by the workflow map (?embed=1)
	SecretSlots                                                                                                                        []workflow.SecretRequest
	Reopens                                                                                                                            []proposalReopen
	Events                                                                                                                             []proposalEventView
	Changes                                                                                                                            []proposalChange
	Comments                                                                                                                           []proposalComment
	Dependencies                                                                                                                       []dependencyItem
	Dependents                                                                                                                         []dependencyItem
	Prefill                                                                                                                            *prefillView
	AdviceBotName, AdviceVerdict, AdviceReason                                                                                         string
	AdviceAboutSelf                                                                                                                    bool
	FromPrimaryBot                                                                                                                     bool
	Why                                                                                                                                string
	Whys                                                                                                                               []botReason // instead of Why, when the group's differ
	AskerKind, AskerName, AskerRunID, AskerHost, AskerClaimed                                                                          string
	AskerVerified                                                                                                                      bool
	BotEffects                                                                                                                         []needsYouBotChange
	OwnerOnly                                                                                                                          bool
	GroupKey                                                                                                                           string
	GroupCount                                                                                                                         int
	GroupMembers                                                                                                                       []needsYouBotMember
	Post                                                                                                                               *bot.PostSnapshot // of a channel_post
	Posted                                                                                                                             *bot.PostOutcome  // once approved
	Items                                                                                                                              []proposalItem    // of a workflow_update or schedule_update
}

func (p proposalView) AdviceVerdictLabel() string { return bot.AdviceVerdictLabel(p.AdviceVerdict) }

func (p proposalView) IsGroup() bool {
	return p.Pending && p.Operation == "bot_update" && len(p.GroupMembers) > 1
}

// setGroup gives p the bots of its group; g is nil when p is in none.
func (p *proposalView) setGroup(g *needsYouBotUpdate) {
	if g == nil {
		return
	}
	p.GroupMembers, p.GroupCount, p.OwnerOnly, p.Whys = g.Members, len(g.Members), g.OwnerOnly, groupReasons(g.Members)
}

func (m needsYouBotMember) AdviceVerdictLabel() string {
	return bot.AdviceVerdictLabel(m.AdviceVerdict)
}

func (m needsYouBotMember) AdviceSpeaker() string {
	if m.AdviceAboutSelf {
		return m.AdviceBotName + ", about itself"
	}
	return m.AdviceBotName
}

func (p proposalView) AdviceSpeaker() string {
	if p.AdviceAboutSelf {
		return p.AdviceBotName + ", about itself"
	}
	return p.AdviceBotName
}

type proposalEventView struct {
	Kind, Actor, ActorAgentID, AgentTokenID, Reason string
	Grant                                           string // of an approval as it was filed: the action that pre-approved it
	Revision                                        int
	OnBehalfOf                                      bool
	At                                              time.Time
}

func (p proposalView) Headline() string {
	// Read visible text from the existing Markdown parser, preserving literal
	// punctuation inside code spans and resolving links to their labels. Parsing
	// the whole summary also resolves reference links defined on later lines.
	source := []byte(p.Summary)
	doc := md.Parser().Parse(text.NewReader(source))
	var line strings.Builder
	var block ast.Node
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if block == nil && entering {
			switch n.(type) {
			case *ast.Paragraph, *ast.Heading, *ast.TextBlock:
				block = n
			}
		}
		if block == nil {
			return ast.WalkContinue, nil
		}
		if !entering {
			if n == block {
				if strings.TrimSpace(line.String()) != "" {
					return ast.WalkStop, nil
				}
				block = nil
			}
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Text:
			value := string(n.Value(source))
			if n.Parent() != nil && n.Parent().Kind() == ast.KindCodeSpan {
				line.WriteString(strings.ReplaceAll(value, "\n", " "))
			} else {
				line.WriteString(html.UnescapeString(string(util.UnescapePunctuations([]byte(value)))))
			}
			if (n.SoftLineBreak() || n.HardLineBreak()) && strings.TrimSpace(line.String()) != "" {
				return ast.WalkStop, nil
			}
		case *ast.String:
			line.Write(n.Value)
		case *ast.AutoLink:
			line.Write(n.Label(source))
		}
		return ast.WalkContinue, nil
	})
	if headline := strings.TrimSpace(line.String()); headline != "" {
		return headline
	}
	if p.Target != "" {
		return "Proposed " + p.Operation + " to " + p.Target
	}
	return "Proposed " + p.Operation
}

// OperationIcon is the hero's badge: a run starts something, the rest edit a workflow or bot.
func (p proposalView) OperationIcon() string {
	switch p.Operation {
	case "run", "schedule_run", "schedule_resume":
		return "▶"
	case "schedule_pause":
		return "Ⅱ"
	case "create", "bot_create", "bot_routine_create", "model_group_create":
		return "+"
	case "update", "bot_update", "bot_routine_update", "model_group_update", "plan_update", workflow.OpWorkflowUpdate, workflow.OpScheduleUpdate:
		return "✎"
	case "delete", "schedule_delete", "bot_delete", "bot_routine_delete", "model_group_delete":
		return "−"
	case "bot_unarchive":
		return "↺"
	case workflow.ChannelPost:
		return "#"
	}
	return "•"
}

// Comeback is what a bot_unarchive proposal brings back and what it does not: as it was approved, else
// as it was proposed. Nil for the others.
func (p proposalView) Comeback() *bot.BotSnapshot {
	if p.Operation != "bot_unarchive" {
		return nil
	}
	if p.AppliedBot != nil {
		return p.AppliedBot
	}
	return p.AfterBot
}

// NotBack says what Undo of a bot_delete or bot_update proposal did not bring back as it was, if anything.
func (p proposalView) NotBack() []string {
	if p.Operation != "bot_delete" && p.Operation != "bot_update" || p.UndoBot == nil {
		return nil
	}
	return p.UndoBot.StaysEnded
}

// HostName is the host a run proposal starts on: the one it names, else its workflow's.
func (p proposalView) HostName() string {
	if p.Host != "" || p.Operation != "run" || p.BeforeState == nil {
		return p.Host
	}
	return p.BeforeState.Definition.Host
}

// Noun is what the proposal is about, in a word or two.
func (p proposalView) Noun() string { return workflow.ProposalNoun(p.Operation) }

// proposalDecision is the decision dock's cue: what the proposal waits for, and what acting does.
type proposalDecision struct{ Title, Detail string }

// Decision says, in a few words, where the proposal stands and what its buttons do.
func (p proposalView) Decision() proposalDecision {
	run := p.Operation == "run" || p.Operation == "schedule_run"
	if p.Schedule != nil && p.Pending {
		return proposalDecision{p.Schedule.Title, p.Schedule.Name}
	}
	if p.Operation == "schedule_delete" && p.Status == "applied" {
		return proposalDecision{"Deleted", "The schedule and its firing history are gone. Its runs stay."}
	}
	if p.Operation == workflow.ChannelPost {
		switch p.Status {
		case "pending":
			return proposalDecision{"Ready to approve", "Posts this message in your name on approval. It cannot be undone."}
		case "stale":
			return proposalDecision{"Out of date", "Its channel or topic changed after this was proposed. Propose again."}
		case "applied":
			return proposalDecision{"Posted", "The message is in Channels in your name."}
		}
	}
	noun := p.Noun()
	if p.IsSeveral() {
		// Only what is decided or undone together reads otherwise.
		switch p.Status {
		case "pending":
			return proposalDecision{"Ready to approve", "Applies all of these changes together, or none. A later edit to any one " + noun + " blocks them all."}
		case "stale":
			return proposalDecision{"Out of date", "One " + noun + " or more changed after this was proposed. None was changed by it. Propose again."}
		case "applied":
			return proposalDecision{"Applied", "Undo restores every " + noun + " together, unless one changed since."}
		case "undone":
			return proposalDecision{"Undone", "Every " + noun + " is back as it was."}
		}
	}
	switch p.Status {
	case "pending":
		if run {
			return proposalDecision{"Ready to approve", "Starts one run on approval. Nothing runs before then."}
		}
		if p.Operation == "bot_unarchive" {
			return proposalDecision{"Ready to approve", "Brings the archived bot back on approval."}
		}
		return proposalDecision{"Ready to approve", "Applies this change on approval. Later " + noun + " edits block it."}
	case "stale":
		return proposalDecision{"Out of date", "The " + noun + " changed after this was proposed. Propose again."}
	case "rejected":
		if p.Reopenable {
			return proposalDecision{"Rejected", "Reopen returns it to review."}
		}
		return proposalDecision{"Rejected", "It can no longer be reopened."}
	case "applied":
		if run {
			return proposalDecision{"Approved", "Its run started. Cancel it from the run page."}
		}
		if p.Operation == "bot_unarchive" {
			return proposalDecision{"Applied", "The bot is back. Undo archives it again unless it changed since."}
		}
		if p.PreApproval != "" {
			return proposalDecision{"Applied", "Approved in advance. Undo restores the prior " + noun + " state unless the " + noun + " changed since."}
		}
		return proposalDecision{"Applied", "Undo restores the prior " + noun + " state unless the " + noun + " changed since."}
	case "withdrawn":
		return proposalDecision{"Withdrawn", "The proposer withdrew it."}
	case "expired":
		return proposalDecision{"Expired", "Ask for a fresh proposal."}
	case "undone":
		if len(p.NotBack()) > 0 {
			return proposalDecision{"Undone", "The bot is back, but not all as it was: see What did not come back."}
		}
		return proposalDecision{"Undone", "The prior " + noun + " state is back."}
	}
	return proposalDecision{p.Status, ""}
}

func (p proposalView) HasPendingAnswers() bool {
	for _, c := range p.Comments {
		if c.AnswerPending() {
			return true
		}
	}
	return false
}

type proposalReopen struct {
	Actor              string
	Rejected, Reopened time.Time
}

type proposalComment struct {
	ID                                          int64
	Author, Text                                string
	Created                                     time.Time
	State, AnswerHost, AnswerAgent, AnswerError string
	AnswerLocation                              string
	AnswerOnline                                bool
}

func (c proposalComment) Retryable() bool { return c.State == "failed" || c.State == "timed_out" }

func (c proposalComment) AnswerPending() bool {
	return c.State == "queued" || c.State == "starting" || c.State == "answering"
}

// proposalAdviceSQL ends the columns of a query over workflow_proposal_status p with the primary
// bot's advice on a pending proposal, whether that bot asked for it, who asked and what it changes,
// and is its FROM clause ($1 a proposal id or ”, $2 a workflow id or ”).
const proposalAdviceSQL = `
 coalesce(adv.bot_name, ''), coalesce(adv.recommendation, ''), coalesce(adv.note, ''), coalesce(adv.about_self, false),
 p.effective_status='pending' AND EXISTS (SELECT 1 FROM workflow_proposals wp
   CROSS JOIN LATERAL asking_bot(wp.account_id, wp.owner_bot_id, CASE WHEN wp.proposer LIKE 'host:%' THEN substr(wp.proposer, 6) END, wp.filed_by_agent_id, wp.proposed_by, wp.created_at, wp.id) k
   JOIN bots b ON b.id = k.bot_id AND b.is_primary AND b.deleted_at IS NULL
   WHERE wp.id = p.id),
 p.reason,
 pa.asker_kind, pa.asker_name, pa.asker_verified, coalesce(pa.asker_run_id::text, ''), pa.asker_host,
 CASE WHEN pa.asker_kind = 'claimed' THEN pa.asker_name ELSE '' END,
 proposal_setting_effects(p.operation, p.before_state, p.proposed_state),
 CASE WHEN p.operation = 'bot_update' AND p.effective_status = 'pending' THEN coalesce(bg.group_key, '') ELSE '' END,
 CASE WHEN p.operation = 'bot_update' AND p.effective_status = 'pending' THEN coalesce(bg.group_count, 1) ELSE 1 END
-- the 200 are chosen first, so who asked is looked up only for them
 FROM (SELECT * FROM workflow_proposal_status s
   WHERE ($1='' OR s.id::text=$1) AND ($2='' OR s.workflow_id::text=$2 OR s.operation='workflow_update' AND s.before_state->'items' @> jsonb_build_array(jsonb_build_object('id',$2::text)))
   ORDER BY (s.effective_status='pending') DESC,s.created_at DESC,s.id LIMIT 200) p
 CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
 LEFT JOIN bot_update_proposal_groups bg ON p.operation = 'bot_update' AND p.effective_status = 'pending' AND bg.proposal_id = p.id
 LEFT JOIN LATERAL (
   SELECT pf.bot_name, pf.recommendation, pf.note, pf.about_self
   FROM workflow_prefills pf
   WHERE p.effective_status='pending' AND pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal' AND pf.proposal_id = p.id AND pf.revision = p.revision
   ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
 ) adv ON true`

// proposalOrderSQL puts pending proposals first, then the newest.
const proposalOrderSQL = ` ORDER BY (p.effective_status='pending') DESC,p.created_at DESC,p.id`

// setBotEffects reads what a bot update changes (bot_setting_effects), and whether only the owner
// may decide it.
func (p *proposalView) setBotEffects(data []byte) error {
	if len(data) == 0 || string(data) == "[]" {
		return nil
	}
	if err := json.Unmarshal(data, &p.BotEffects); err != nil {
		return err
	}
	for _, ef := range p.BotEffects {
		p.OwnerOnly = p.OwnerOnly || ef.OwnerOnly
	}
	return nil
}

func readProposalViews(ctx context.Context, v viewer, id, wid string) ([]proposalView, error) {
	rows, err := v.pool.Query(ctx, `SELECT p.id::text,coalesce(p.workflow_id::text,''),coalesce(p.bot_id::text,''),p.bot_slug,p.bot_name,p.summary,p.operation,p.proposer,p.proposed_by,p.run_id,p.effective_status,
 p.withdraw_reason,coalesce(p.reject_reason,''),coalesce(p.replaces_id::text,''),p.created_at,p.expires_at,p.decided_at,p.undone_at,p.before_state,p.proposed_state,p.after_state,p.undo_state,
 (SELECT t.created_at FROM credentials t WHERE t.kind = 'mcp' AND 'mcp:' || t.id::text = p.proposer) AS token_created_at,p.input,coalesce(p.started_run_id::text,''),p.secret_slots,p.host,p.repo,
 p.revision,p.decided_by,coalesce(p.decided_agent_token_id::text,''),p.decided_agent_id,
 coalesce(reviewer.name,''), review.due_at, coalesce(route.pass_reason,''),
 p.operation='run' AND EXISTS (SELECT 1 FROM hosts h WHERE h.name=p.host AND h.ephemeral),p.pre_approval,`+proposalAdviceSQL+`
 LEFT JOIN workflow_proposal_bot_waits review ON review.proposal_id=p.id
 LEFT JOIN bots reviewer ON reviewer.id=review.bot_id
 LEFT JOIN workflow_proposal_routes route ON route.proposal_id=p.id AND route.revision=p.revision`+proposalOrderSQL, id, wid)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (proposalView, error) {
		var p proposalView
		var before, after, applied, undo, slotsJSON, effectsJSON []byte
		var onDevbox bool
		err := row.Scan(&p.ID, &p.WorkflowID, &p.BotID, &p.BotSlug, &p.BotName, &p.Summary, &p.Operation, &p.Proposer, &p.ProposedBy, &p.RunID, &p.Status, &p.Reason, &p.RejectReason, &p.ReplacesID, &p.Created, &p.Expiry, &p.Decided, &p.Undone, &before, &after, &applied, &undo, &p.TokenCreated, &p.Input, &p.StartedRunID, &slotsJSON, &p.Host, &p.Repo, &p.Revision, &p.DecidedBy, &p.DecidedAgentTokenID, &p.DecidedAgentID, &p.WaitingBot, &p.WaitUntil, &p.PassReason, &onDevbox, &p.PreApproval, &p.AdviceBotName, &p.AdviceVerdict, &p.AdviceReason, &p.AdviceAboutSelf, &p.FromPrimaryBot, &p.Why, &p.AskerKind, &p.AskerName, &p.AskerVerified, &p.AskerRunID, &p.AskerHost, &p.AskerClaimed, &effectsJSON, &p.GroupKey, &p.GroupCount)
		if err != nil {
			return p, err
		}
		if err := p.setBotEffects(effectsJSON); err != nil {
			return p, err
		}
		if len(slotsJSON) > 0 {
			if err := json.Unmarshal(slotsJSON, &p.SecretSlots); err != nil {
				return p, err
			}
		}
		p.Pending = p.Status == "pending"
		if p.Pending && onDevbox {
			p.HostWarning = workflow.DevboxNoLogins(p.Host)
		}
		p.Reopenable = p.Status == "rejected" && time.Now().Before(p.Expiry)
		p.Applied = p.Status == "applied" && panelCanUndo(p.Operation)
		if workflow.IsScheduleAction(p.Operation) {
			action, err := reviewScheduleAction(p.Operation, before, after)
			if err != nil {
				return p, err
			}
			p.Schedule, p.Target, p.OwnerOnly = action, action.Name, true
			return p, nil
		}
		if p.Operation == workflow.ChannelPost {
			p.Post = &bot.PostSnapshot{}
			if err := json.Unmarshal(after, p.Post); err != nil {
				return p, err
			}
			p.Target = "#" + p.Post.Channel
			if len(applied) > 0 && string(applied) != "null" {
				p.Posted = &bot.PostOutcome{}
				if err := json.Unmarshal(applied, p.Posted); err != nil {
					return p, err
				}
			}
			return p, nil
		}
		if workflow.IsRoutineOperation(p.Operation) || workflow.IsSettingsOperation(p.Operation) {
			p.IsBot = workflow.IsRoutineOperation(p.Operation)
			var was, will map[string]any
			if err := errors.Join(json.Unmarshal(before, &was), json.Unmarshal(after, &will)); err != nil {
				return p, err
			}
			p.RawBefore, p.RawAfter = prettyProposal(was), prettyProposal(will)
			if p.Target = p.BotName; p.Target == "" { // a model group's or a provider's: the state's own
				p.Target, _ = will["name"].(string)
			} else if p.IsBot {
				p.Target += ": " + routineName(was, will)
			}
			p.Changes = settingChanges(p.BotEffects)
			return p, nil
		}
		if workflow.IsBotOperation(p.Operation) {
			p.IsBot = true
			for _, pair := range []struct {
				data   []byte
				target **bot.BotSnapshot
			}{{before, &p.BeforeBot}, {after, &p.AfterBot}, {applied, &p.AppliedBot}, {undo, &p.UndoBot}} {
				if len(pair.data) > 0 && string(pair.data) != "null" {
					if err := json.Unmarshal(pair.data, pair.target); err != nil {
						return p, err
					}
				}
			}
			p.RawBefore = prettyProposal(p.BeforeBot)
			p.RawAfter = prettyProposal(p.AfterBot)
			p.Target = p.BotName
			if p.Target == "" {
				p.Target = p.BotSlug
			}
			p.Changes = botProposalChanges(p.BeforeBot, p.AfterBot)
			p.Applied = p.Applied && !bot.ChangesRoutine(p.BeforeBot, p.AfterBot)
			return p, nil
		}
		if p.IsSeveral() {
			p.RawBefore, p.RawAfter = prettyProposal(json.RawMessage(before)), prettyProposal(json.RawMessage(after))
			p.Target, p.Items, err = groupProposalItems(p.Operation, before, after)
			return p, err
		}
		for _, pair := range []struct {
			data   []byte
			target **workflow.WorkflowState
		}{{before, &p.BeforeState}, {after, &p.AfterState}, {applied, &p.AppliedState}, {undo, &p.UndoState}} {
			if len(pair.data) > 0 {
				if err := json.Unmarshal(pair.data, pair.target); err != nil {
					return p, err
				}
			}
		}
		p.RawBefore = prettyProposal(p.BeforeState)
		p.RawAfter = prettyProposal(p.AfterState)
		if p.BeforeState != nil {
			p.Target = p.BeforeState.Name
			p.BaseVersion = p.BeforeState.Version
		} else if p.AfterState != nil {
			p.Target = p.AfterState.Name
		}
		if p.AppliedState != nil && p.Operation != "run" {
			p.ResultVersion = p.AppliedState.Version
		}
		if p.UndoState != nil {
			p.ResultVersion = p.UndoState.Version
		}
		p.Changes = proposalChanges(p.BeforeState, p.AfterState)
		return p, nil
	})
}

// proposalEventsSQL is what became of proposal $1, oldest first. Why it was rejected is on the proposal, and on its
// reopening once it was reopened.
const proposalEventsSQL = `SELECT k.kind, coalesce(e.data->>'actor', ''), e.agent_id, coalesce(e.grant_id::text, ''), coalesce((e.data->>'revision')::int, 0),
		coalesce(CASE k.kind
			WHEN 'rejected' THEN coalesce((SELECT o.reject_reason FROM workflow_proposal_reopens o WHERE o.proposal_id = p.id AND o.rejected_at = e.at LIMIT 1), p.reject_reason)
			WHEN 'withdrawn' THEN p.withdraw_reason
			WHEN 'approved' THEN CASE WHEN p.pre_approval = 'own_routine' THEN 'Approved in advance: a bot may change its own routines' END END, ''),
		(e.data->>'on_behalf_of')::boolean, e.at, CASE WHEN k.kind = 'approved' THEN p.auto_approved_action ELSE '' END
	FROM workflow_proposals p JOIN audit e ON e.account_id = $2 AND e.object_kind = 'workflow_proposal' AND e.object_id = $1::uuid::text
		AND e.action IN ('request.decided', 'request.edited', 'request.undone', 'request.reopened')
	CROSS JOIN LATERAL (SELECT coalesce(e.data->>'decision', substr(e.action, 9)) AS kind) k
	WHERE p.id = $1 ORDER BY e.id`

func proposalPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !workflowIDRe.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		ps, err := readProposalViews(r.Context(), v, id, "")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if len(ps) == 0 {
			http.NotFound(w, r)
			return
		}
		rows, err := v.pool.Query(r.Context(), `SELECT c.id,c.author,c.text,c.created_at,coalesce(q.state,''),coalesce(q.host,''),coalesce(q.agent_id,''),coalesce(q.error,''),coalesce(h.online,false),coalesce(q.answer_location,'')
 FROM workflow_proposal_comments c LEFT JOIN workflow_proposal_question_status q ON q.question_id=c.id
 LEFT JOIN host_status h ON h.name=q.host WHERE c.proposal_id=$1 ORDER BY c.id`, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		ps[0].Comments, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (proposalComment, error) {
			var c proposalComment
			err := row.Scan(&c.ID, &c.Author, &c.Text, &c.Created, &c.State, &c.AnswerHost, &c.AnswerAgent, &c.AnswerError, &c.AnswerOnline, &c.AnswerLocation)
			return c, err
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		rows, err = v.pool.Query(r.Context(), `SELECT actor,rejected_at,reopened_at FROM workflow_proposal_reopens WHERE proposal_id=$1 ORDER BY id`, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		ps[0].Reopens, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (proposalReopen, error) {
			var r proposalReopen
			err := row.Scan(&r.Actor, &r.Rejected, &r.Reopened)
			return r, err
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		rows, err = v.pool.Query(r.Context(), proposalEventsSQL, id, v.acct.ID)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		ps[0].Events, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (proposalEventView, error) {
			var ev proposalEventView
			err := row.Scan(&ev.Kind, &ev.Actor, &ev.ActorAgentID, &ev.AgentTokenID, &ev.Revision, &ev.Reason, &ev.OnBehalfOf, &ev.At, &ev.Grant)
			return ev, err
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		ps[0].Dependencies, ps[0].Dependents, err = readProposalDependencies(r.Context(), v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if ps[0].Pending {
			if ps[0].Prefill, err = readActivePrefill(r.Context(), v.pool, "proposal", id); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			if ps[0].Operation == "bot_update" && ps[0].GroupKey != "" {
				groups, err := readBotUpdateGroupsByKey(r.Context(), v.pool, []string{ps[0].GroupKey})
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				ps[0].setGroup(groups[ps[0].GroupKey])
			}
		}
		ps[0].Dictation = dictationPath(cfg)
		ps[0].SecretsConfigured = cfg.SecretBox != nil
		ps[0].Embed = embedded(w, r)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = proposalTmpl.ExecuteTemplate(w, "proposal", ps[0])
	}
}

// readProposalListViews loads only the scalar columns and lightweight JSON extracts rendered by
// /workflow-proposals, avoiding fetching, unmarshaling, pretty-printing, or diffing the four full
// state JSONB blobs on every row.
func readProposalListViews(ctx context.Context, v viewer, wid string) ([]proposalView, error) {
	rows, err := v.pool.Query(ctx, `SELECT p.id::text,coalesce(p.workflow_id::text,''),p.bot_slug,p.bot_name,
 p.summary,p.operation,p.proposer,p.proposed_by,p.run_id,p.effective_status,
 p.created_at,p.expires_at,p.decided_at,p.undone_at,
 (SELECT t.created_at FROM credentials t WHERE t.kind = 'mcp' AND 'mcp:' || t.id::text = p.proposer) AS token_created_at,
 coalesce(p.started_run_id::text,''),
 CASE WHEN p.operation = 'channel_post' THEN '#' || coalesce(p.proposed_state->>'channel', '')
      WHEN jsonb_typeof(p.before_state) = 'object' THEN coalesce(p.before_state->>'name', '')
      WHEN jsonb_typeof(p.proposed_state) = 'object' THEN coalesce(p.proposed_state->>'name', '')
      ELSE '' END,
 CASE WHEN jsonb_typeof(p.before_state) = 'object' THEN coalesce((p.before_state->>'version')::int, 0) ELSE 0 END,
 CASE WHEN jsonb_typeof(p.undo_state) = 'object' THEN coalesce((p.undo_state->>'version')::int, 0)
      WHEN jsonb_typeof(p.after_state) = 'object' AND p.operation <> 'run' THEN coalesce((p.after_state->>'version')::int, 0)
      ELSE 0 END,`+proposalAdviceSQL+proposalOrderSQL, "", wid)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (proposalView, error) {
		var p proposalView
		var wfTarget string
		var baseVer, resultVer int
		var effects []byte
		err := row.Scan(&p.ID, &p.WorkflowID, &p.BotSlug, &p.BotName,
			&p.Summary, &p.Operation, &p.Proposer, &p.ProposedBy, &p.RunID, &p.Status,
			&p.Created, &p.Expiry, &p.Decided, &p.Undone,
			&p.TokenCreated, &p.StartedRunID,
			&wfTarget, &baseVer, &resultVer,
			&p.AdviceBotName, &p.AdviceVerdict, &p.AdviceReason, &p.AdviceAboutSelf, &p.FromPrimaryBot,
			&p.Why, &p.AskerKind, &p.AskerName, &p.AskerVerified, &p.AskerRunID, &p.AskerHost, &p.AskerClaimed, &effects, &p.GroupKey, &p.GroupCount)
		if err != nil {
			return p, err
		}
		if err := p.setBotEffects(effects); err != nil {
			return p, err
		}
		p.Pending = p.Status == "pending"
		if workflow.IsBotOperation(p.Operation) {
			p.IsBot = true
			p.Target = p.BotName
			if p.Target == "" {
				p.Target = p.BotSlug
			}
			return p, nil
		}
		p.Target = wfTarget
		p.BaseVersion = baseVer
		p.ResultVersion = resultVer
		return p, nil
	})
}

func proposalsPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		wid := r.URL.Query().Get("workflow")
		if wid != "" && !workflowIDRe.MatchString(wid) {
			http.NotFound(w, r)
			return
		}
		ps, err := readProposalListViews(r.Context(), v, wid)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if len(ps) > 0 {
			// Collapse pending bot_update proposals sharing a group_key into one row on the list page.
			var groupKeys []string
			seenGroup := map[string]bool{}
			collapsed := make([]proposalView, 0, len(ps))
			for _, p := range ps {
				if p.Pending && p.Operation == "bot_update" && p.GroupKey != "" {
					if seenGroup[p.GroupKey] {
						continue
					}
					seenGroup[p.GroupKey] = true
					groupKeys = append(groupKeys, p.GroupKey)
				}
				collapsed = append(collapsed, p)
			}
			ps = collapsed
			if len(groupKeys) > 0 {
				// without its members a collapsed row would hide the other bots' requests
				groups, err := readBotUpdateGroupsByKey(r.Context(), v.pool, groupKeys)
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				for i := range ps {
					ps[i].setGroup(groups[ps[i].GroupKey])
				}
			}
			ids := make([]string, len(ps))
			for i := range ps {
				ids[i] = ps[i].ID
			}
			up, down, derr := readProposalDependencyCounts(r.Context(), v.pool, ids)
			if derr == nil {
				for i := range ps {
					ps[i].Dependencies = up[ps[i].ID]
					ps[i].Dependents = down[ps[i].ID]
				}
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = proposalTmpl.ExecuteTemplate(w, "proposals", ps)
	}
}

// Version links read the immutable saved definition, including soft-deleted workflows.
func workflowVersionPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		n, err := strconv.Atoi(r.PathValue("version"))
		if err != nil || n < 1 || !workflowIDRe.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		var s workflow.WorkflowState
		var def []byte
		err = v.pool.QueryRow(r.Context(), `SELECT w.name,v.version,v.definition FROM workflows w JOIN workflow_versions v ON v.workflow_id=w.id WHERE w.id=$1 AND v.version=$2`, id, n).Scan(&s.Name, &s.Version, &def)
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err = json.Unmarshal(def, &s.Definition); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = proposalTmpl.ExecuteTemplate(w, "workflow-version", s)
	}
}

//go:embed proposals.html
var proposalsHTML string
var proposalTmpl = template.Must(template.New("proposals").Funcs(localFuncs).Funcs(template.FuncMap{"markdown": markdown, "inlineDiff": proposalInlineDiff, "short": short}).Parse(proposalsHTML + layoutHTML))
