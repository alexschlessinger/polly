package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
)

// /sandbox-init sets up the workspace's sandbox with the model's help. It
// starts a turn with the builtin sandbox-setup skill, and while the run lasts
// the session's model has three tools. sandbox_prepare saves managed
// allocations and path bindings without granting host access. sandbox_trial
// runs a command as a sandbox trial, adding at most env items that point into
// the workspace's own directories, since those reach nothing of the user's.
// sandbox_propose opens a review of the items the model suggests, in the
// /sandbox try dialog, which only the user answers: the model learns what the
// user allowed. Subagents and swarm members never get the tools.

const (
	SandboxInitIterations = 20
	SandboxSetupSkill     = "sandbox-setup"
	SandboxTrialTool      = turnui.SandboxTrialTool
	SandboxProposeTool    = turnui.SandboxProposeTool
	SandboxPrepareTool    = "sandbox_prepare"
	// sandboxInitCancels is how many proposals the user can cancel before
	// the run ends, and the tools refuse until the next /sandbox-init.
	sandboxInitCancels = 2
	// sandboxInitItems bounds the items one call names.
	sandboxInitItems = 20
	// sandboxInitOutputLines and sandboxInitOutputBytes bound the output a
	// trial returns to the model; its end is kept.
	sandboxInitOutputLines = 200
	sandboxInitOutputBytes = 16 << 10
	// sandboxInitListed bounds the denials and items a report lists.
	sandboxInitListed = 50
	// sandboxInitReason bounds the reason the model gives for an item: two
	// rows of the dialog.
	sandboxInitReason = 200
)

// The codes the tools' errors carry.
const (
	SandboxInitInactive     = "INIT_NOT_ACTIVE"
	SandboxInitBadItem      = "INVALID_ITEM"
	sandboxInitProposalOpen = "PROPOSAL_OPEN"
	sandboxInitTrialFailed  = "TRIAL_FAILED"
	SandboxInitNoUser       = "USER_UNREACHABLE"
)

// sandboxInit is a session's /sandbox-init: whether a run is live, and how
// many of its proposals the user cancelled.
type SandboxInit struct {
	State *ConversationState
	mu    sync.Mutex
	Live  bool
	// ended says why the last run ended.
	ended     string
	cancelled int
	proposing bool
	// trial runs the tools' trials one at a time.
	Trial sync.Mutex
}

// startSandboxInit starts a /sandbox-init run in the session state holds. The
// first adds the tools to the session's registry; they stay, and refuse
// between runs.
func StartSandboxInit(state *ConversationState) {
	if state.SandboxInit == nil {
		state.SandboxInit = &SandboxInit{State: state}
		state.SandboxInit.Register(state.ToolRegistry)
	}
	s := state.SandboxInit
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Live, s.ended, s.cancelled = true, "", 0
}

func (s *SandboxInit) Register(registry *tools.ToolRegistry) {
	s.registerPrepare(registry)
	registry.Register(&tools.Func{
		Name:        SandboxTrialTool,
		LongRunning: true,
		ParentOnly:  true,
		Desc: "Run a command as a sandbox trial during /sandbox-init: in the workspace, under the sandbox this session's commands get, " +
			"and report what the sandbox denied it. Returns the exit code, the end of the output, each denial, and the " +
			"profile items polly would propose for them. items adds env items for this trial only, and only ones whose " +
			"value is under @cache or @workspace; every other item needs the user, through " + SandboxProposeTool + ".",
		Params: schema.Params{
			"command": schema.S("The command to run with bash -c in the workspace."),
			"items":   schema.Strings("Env items to add for this trial, in /sandbox allow syntax: \"env NAME=@cache/<dir>\" or \"env NAME=@workspace/<dir>\"."),
		},
		Required: []string{"command"},
		Run:      s.runTrial,
	})
	registry.Register(&tools.Func{
		Name:        SandboxProposeTool,
		LongRunning: true,
		Exclusive:   true,
		ParentOnly:  true,
		Desc: "Propose workspace profile items for the user to review during /sandbox-init. Opens a review polly draws, where every " +
			"item starts unticked: the user ticks what to allow, can run the command again with the ticked items, and saves " +
			"them to the workspace profile, keeps them for this session only, or cancels. Returns what the user allowed and " +
			"where, what they left unticked, and what polly refused and why. Each item is in /sandbox allow syntax: " +
			"\"read <path>\", \"write <path>\", \"env NAME=@cache/<dir>\", \"passenv NAME\" or \"passenv NAME --members\".",
		Params: schema.Params{
			"command": schema.S("The command the user's Try again runs: the one whose failure the items fix."),
			"items": schema.Array("The items, each with the reason the user reads next to it.", map[string]any{
				"type": "object",
				"properties": map[string]any{
					"item":   schema.S("The item, in /sandbox allow syntax."),
					"reason": schema.S("One short sentence: what failed, and why this item fixes it."),
				},
				"required":             []string{"item", "reason"},
				"additionalProperties": false,
			}),
		},
		Required: []string{"command", "items"},
		Run:      s.RunPropose,
	})
	registry.MarkAlwaysAllowed(SandboxTrialTool)
	registry.MarkAlwaysAllowed(SandboxProposeTool)
}

// active returns nil while a run is live, else the error the tools answer.
func (s *SandboxInit) Active() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Live {
		return nil
	}
	return tools.NewToolError(s.ended+"; the user can run /sandbox-init to start again", SandboxInitInactive)
}

func (s *SandboxInit) Finish() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Live {
		s.Live, s.ended = false, "the /sandbox-init turn ended"
	}
}

// openProposal claims the one proposal a run has open at a time.
func (s *SandboxInit) OpenProposal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proposing {
		return false
	}
	s.proposing = true
	return true
}

// closeProposal releases the proposal after the user's answer, counting a
// cancel, and reports whether it ended the run.
func (s *SandboxInit) CloseProposal(cancelled bool) (ended bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proposing = false
	if !cancelled || !s.Live {
		return false
	}
	s.cancelled++
	if s.cancelled < sandboxInitCancels {
		return false
	}
	s.Live = false
	s.ended = fmt.Sprintf("the user cancelled %d proposals, which ended the sandbox setup", s.cancelled)
	return true
}

// runTrial is sandbox_trial.
func (s *SandboxInit) runTrial(ctx context.Context, args tools.Args) (string, error) {
	if err := s.Active(); err != nil {
		return "", err
	}
	command := strings.TrimSpace(args.String("command"))
	if command == "" {
		return "", tools.NewToolError("command is empty", SandboxInitBadItem)
	}
	items := args.StringSlice("items")
	if len(items) > sandboxInitItems {
		return "", tools.NewToolError(fmt.Sprintf("a trial takes at most %d items", sandboxInitItems), SandboxInitBadItem)
	}
	try, err := NewSandboxTry(s.State, command)
	if err != nil {
		return "", tools.NewToolError(err.Error(), sandboxInitTrialFailed)
	}
	for _, text := range items {
		p, err := try.Suggested(text, "")
		switch {
		case err != nil:
			return "", tools.NewToolError(fmt.Sprintf("%s: %v", text, err), SandboxInitBadItem)
		case p.Kind != sandboxprofile.KindEnv:
			return "", tools.NewToolError(fmt.Sprintf("%s: a trial takes only env items; propose the others with %s, where the user can try them", text, SandboxProposeTool), SandboxInitBadItem)
		case p.Refused != "":
			return "", tools.NewToolError(fmt.Sprintf("%s is refused: %s", text, p.Refused), SandboxInitBadItem)
		}
		if try.findItem(p) == nil {
			p.Ticked = true
			try.Rows = append(try.Rows, p)
		}
	}
	with := len(try.Rows)
	s.Trial.Lock()
	defer s.Trial.Unlock()
	dropped, err := try.Trial(ctx)
	if err != nil {
		return "", tools.NewToolError("the trial did not run: "+err.Error(), sandboxInitTrialFailed)
	}
	return sandboxTrialReportJSON(try, with, dropped)
}

// runPropose is sandbox_propose.
func (s *SandboxInit) RunPropose(ctx context.Context, args tools.Args) (string, error) {
	if err := s.Active(); err != nil {
		return "", err
	}
	command := strings.TrimSpace(args.String("command"))
	if command == "" {
		return "", tools.NewToolError("command is empty", SandboxInitBadItem)
	}
	suggestions, err := proposedItems(args["items"])
	if err != nil {
		return "", tools.NewToolError(err.Error(), SandboxInitBadItem)
	}
	try, err := NewSandboxTry(s.State, command)
	if err != nil {
		return "", tools.NewToolError(err.Error(), sandboxInitTrialFailed)
	}
	try.Proposed = true
	for _, suggestion := range suggestions {
		p, err := try.Suggested(suggestion.item, suggestion.Reason)
		if err != nil {
			return "", tools.NewToolError(fmt.Sprintf("%s: %v", suggestion.item, err), SandboxInitBadItem)
		}
		if try.findItem(p) == nil {
			try.Rows = append(try.Rows, p)
		}
	}
	if !s.OpenProposal() {
		return "", tools.NewToolError("another proposal is open; wait for the user's answer", sandboxInitProposalOpen)
	}
	closed := false
	defer func() {
		if !closed {
			s.CloseProposal(false)
		}
	}()
	if !slices.ContainsFunc(try.Rows, func(p *SandboxProposal) bool { return p.Refused == "" }) {
		closed = true
		s.CloseProposal(false)
		return sandboxProposalReportJSON(try, SandboxReview{Outcome: SandboxReviewRefused}, false)
	}
	reviewer, ok := ParentTurnUIFrom(ctx).(sandboxReviewer)
	if !ok {
		closed = true
		s.CloseProposal(false)
		return "", tools.NewToolError("the user cannot be asked from here", SandboxInitNoUser)
	}
	review := reviewer.ReviewSandboxProposal(ctx, try)
	closed = true
	ended := s.CloseProposal(review.Outcome == SandboxReviewCancelled)
	return sandboxProposalReportJSON(try, review, ended)
}

// sandboxSuggestion is an item the model proposes, with its reason.
type sandboxSuggestion struct{ item, Reason string }

// proposedItems reads sandbox_propose's items argument.
func proposedItems(raw any) ([]sandboxSuggestion, error) {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, errors.New("items must list at least one item")
	}
	if len(list) > sandboxInitItems {
		return nil, fmt.Errorf("a proposal takes at most %d items", sandboxInitItems)
	}
	suggestions := make([]sandboxSuggestion, 0, len(list))
	for i, entry := range list {
		fields, _ := entry.(map[string]any)
		item, _ := fields["item"].(string)
		reason, _ := fields["reason"].(string)
		item, reason = strings.TrimSpace(item), strings.Join(strings.Fields(reason), " ")
		if item == "" || reason == "" {
			return nil, fmt.Errorf("item %d needs both item and reason", i+1)
		}
		if len(reason) > sandboxInitReason {
			return nil, fmt.Errorf("item %d: keep the reason to one short sentence, at most %d bytes", i+1, sandboxInitReason)
		}
		suggestions = append(suggestions, sandboxSuggestion{item: item, Reason: reason})
	}
	return suggestions, nil
}

// suggested is the row for an item the model names in /sandbox allow's
// syntax, judged like a row a trial proposes, and unticked. A path may start
// with ~, and a relative one is taken from the workspace; unlike /sandbox
// allow, a write's directory need not exist, since polly creates a missing
// one in the home directory as it does for a trial's rows. Like a trial's
// rows, no item names the home directory or one of its shared directories
// whole. An item that cannot be read is an error; one the rules refuse is a
// refused row, which the review lists.
func (t *SandboxTry) Suggested(text, reason string) (*SandboxProposal, error) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return nil, errors.New(`an item is a kind and what it names, such as "read ~/.config/tool/config.toml"`)
	}
	p := &SandboxProposal{Kind: fields[0], Reason: reason}
	switch p.Kind {
	case sandboxprofile.KindRead, sandboxprofile.KindWrite:
		path := sandboxprofile.ExpandHome(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), p.Kind)))
		if !filepath.IsAbs(path) {
			path = filepath.Join(t.Profile.WS.Dir, path)
		}
		p.Path = filepath.Clean(path)
	case sandboxprofile.KindEnv, sandboxprofile.KindPassEnv:
		item, err := sandboxprofile.ParseItem(t.Profile.WS, fields)
		if err != nil {
			return nil, err
		}
		p.Name, p.value, p.members = item.Name, item.Value, item.Members
	default:
		return nil, fmt.Errorf("unknown kind %q: an item is read, write, env or passenv", p.Kind)
	}
	judge, base := t.judge()
	switch p.Kind {
	case sandboxprofile.KindRead, sandboxprofile.KindWrite:
		if _, _, why := t.programDir(sandboxprofile.CanonicalPath(p.Path)); why != "" {
			p.Refused = why
			return p, nil
		}
	case sandboxprofile.KindEnv:
		if path, err := judge.EnvValuePath(p.value); err == nil {
			p.Path = path
		}
	}
	t.judgeRow(p, judge, base, sandbox.Denial{})
	return p, nil
}

// findItem returns the row granting what p's item does, nil when none.
func (t *SandboxTry) findItem(p *SandboxProposal) *SandboxProposal {
	for _, row := range t.Rows {
		if row.Kind == p.Kind && row.Label() == p.Label() {
			return row
		}
	}
	return nil
}

// sandboxTrialReport is what sandbox_trial tells the model.
type SandboxTrialReport struct {
	Command  string   `json:"command"`
	ExitCode int      `json:"exit_code"`
	Seconds  float64  `json:"seconds"`
	With     []string `json:"with_items,omitempty"`
	Output   string   `json:"output"`
	// OutputShown says how much of the output Output is, when not all.
	OutputShown string              `json:"output_shown,omitempty"`
	Denials     []sandboxInitDenial `json:"denials"`
	// Proposals are the items polly would propose for the denials, and the
	// denials it cannot propose anything for, with why.
	Proposals []SandboxInitRow `json:"proposals,omitempty"`
	Notes     []string         `json:"notes,omitempty"`
}

type sandboxInitDenial struct {
	Access  string `json:"access"`
	Path    string `json:"path"`
	Process string `json:"process,omitempty"`
	Count   int    `json:"count,omitempty"`
	Cause   string `json:"cause,omitempty"`
	// Discarded marks writes into the private home directory of a Linux
	// sandbox, which succeeded and were thrown away with it.
	Discarded bool `json:"discarded,omitempty"`
	Directory bool `json:"directory,omitempty"`
}

type SandboxInitRow struct {
	Item       string `json:"item"`
	Refused    string `json:"refused,omitempty"`
	Credential bool   `json:"credential,omitempty"`
	NewDir     bool   `json:"creates_directory,omitempty"`
}

// sandboxTrialReportJSON reports the trial try just ran, whose first with
// rows are the items the model added, less those dropped because the rules
// refused them by the time it ran.
func sandboxTrialReportJSON(try *SandboxTry, with int, dropped []*SandboxProposal) (string, error) {
	trial := try.Trials[len(try.Trials)-1]
	report := SandboxTrialReport{
		Command:  try.Command,
		ExitCode: trial.Result.ExitCode,
		Seconds:  trial.elapsed.Round(100 * time.Millisecond).Seconds(),
		Denials:  []sandboxInitDenial{},
		Notes:    try.Notes(),
	}
	report.Output, report.OutputShown = sandboxInitOutput(trial.Result.Output)
	for _, p := range try.Rows[:with] {
		if p.Ticked {
			report.With = append(report.With, p.Label())
		}
	}
	for _, p := range dropped {
		report.Notes = append(report.Notes, fmt.Sprintf("%s was refused, so the trial ran without it: %s.", p.Label(), p.Refused))
	}
	denials := trial.Result.Observation.Denials
	for _, d := range denials[:min(len(denials), sandboxInitListed)] {
		path := d.Path
		if d.Access != sandbox.AccessNetwork {
			path = sandboxprofile.HomeRelativePath(path)
		}
		report.Denials = append(report.Denials, sandboxInitDenial{
			Access: string(d.Access), Path: path, Process: d.Process, Count: d.Count,
			Cause: string(d.Cause), Discarded: d.Discarded, Directory: d.Directory,
		})
	}
	if len(denials) > sandboxInitListed {
		report.Notes = append(report.Notes, fmt.Sprintf("%d more denials are not listed.", len(denials)-sandboxInitListed))
	}
	for _, p := range try.Rows[with:] {
		if len(report.Proposals) == sandboxInitListed {
			report.Notes = append(report.Notes, "More proposals are not listed.")
			break
		}
		report.Proposals = append(report.Proposals, sandboxInitRowOf(p))
	}
	return marshalSandboxInitReport(report)
}

func sandboxInitRowOf(p *SandboxProposal) SandboxInitRow {
	return SandboxInitRow{Item: p.Label(), Refused: p.Refused, Credential: p.Credential, NewDir: p.create}
}

// sandboxInitOutput is the end of a trial's output: at most
// sandboxInitOutputLines lines and sandboxInitOutputBytes bytes, and when
// that is not all of it, how much it is.
func sandboxInitOutput(output string) (tail, shown string) {
	if output == "" {
		return "", ""
	}
	lines := strings.Split(output, "\n")
	total := len(lines)
	lines = lines[max(0, total-sandboxInitOutputLines):]
	tail = strings.Join(lines, "\n")
	if len(tail) > sandboxInitOutputBytes {
		tail = tail[len(tail)-sandboxInitOutputBytes:]
		if i := strings.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		}
		tail = strings.ToValidUTF8(tail, "")
	}
	if kept := strings.Count(tail, "\n") + 1; kept < total {
		shown = fmt.Sprintf("the last %d of %d lines", kept, total)
	}
	return tail, shown
}

// The outcomes of a proposal's review.
const (
	SandboxReviewSaved     = "saved"
	SandboxReviewSession   = "session"
	SandboxReviewCancelled = "cancelled"
	// sandboxReviewClosed: the review ended without the user's answer.
	SandboxReviewClosed = "closed"
	// sandboxReviewRefused: the rules refuse every item, so nobody was asked.
	SandboxReviewRefused = "refused"
)

// sandboxReview is how a proposal's review ended: its outcome, and why when
// it closed without the user's answer.
type SandboxReview struct {
	Outcome string
	Why     string
}

// sandboxReviewer is the TurnUI capability sandbox_propose needs: a review
// of the model's proposal that only the user answers. It returns once the
// user allows or cancels, or when ctx ends.
type sandboxReviewer interface {
	ReviewSandboxProposal(ctx context.Context, try *SandboxTry) SandboxReview
}

// sandboxProposalReport is what sandbox_propose tells the model: never the
// output of a trial the user ran, which may hold what a ticked credential
// let the command read.
type SandboxProposalReport struct {
	Outcome  string           `json:"outcome"`
	Allowed  []string         `json:"allowed,omitempty"`
	Unticked []string         `json:"left_unticked,omitempty"`
	Refused  []SandboxInitRow `json:"refused,omitempty"`
	Trials   []string         `json:"user_trials,omitempty"`
	Note     string           `json:"note,omitempty"`
}

func sandboxProposalReportJSON(try *SandboxTry, review SandboxReview, ended bool) (string, error) {
	report := SandboxProposalReport{Outcome: review.Outcome}
	allowed := review.Outcome == SandboxReviewSaved || review.Outcome == SandboxReviewSession
	for _, p := range try.Rows {
		switch {
		case p.Refused != "":
			if len(report.Refused) < sandboxInitListed {
				report.Refused = append(report.Refused, sandboxInitRowOf(p))
			}
		case allowed && p.Ticked:
			report.Allowed = append(report.Allowed, p.Label())
		case len(report.Unticked) < sandboxInitListed:
			report.Unticked = append(report.Unticked, p.Label())
		}
	}
	for i := range try.Trials {
		report.Trials = append(report.Trials, try.Trials[i].Summary(i+1))
	}
	switch review.Outcome {
	case SandboxReviewSaved:
		report.Note = "The user allowed these and saved them to the workspace profile; they apply to every sandboxed command now, your bash included."
	case SandboxReviewSession:
		report.Note = "The user allowed these for this session only; they apply to every sandboxed command now, your bash included, and end with the session."
	case SandboxReviewCancelled:
		report.Note = "The user cancelled, and nothing was allowed. Do not propose these items again; ask the user what they want."
		if ended {
			report.Note += " That was the second cancelled proposal, so the sandbox setup tools stop until the user runs /sandbox-init again."
		}
	case SandboxReviewClosed:
		report.Note = "The review closed without the user's answer, and nothing was allowed"
		if review.Why != "" {
			report.Note += ": " + review.Why
		}
		report.Note += "."
	case SandboxReviewRefused:
		report.Note = "Polly refuses every item, so the user was not asked."
	}
	return marshalSandboxInitReport(report)
}

func marshalSandboxInitReport(report any) (string, error) {
	data, err := json.Marshal(report)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
