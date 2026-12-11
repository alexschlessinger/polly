package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	readAcceptedPlanToolName = "read_accepted_plan"
	// System guidance cannot be compacted away. Larger snapshots belong in
	// on-demand tool results, not in every request for the session.
	acceptedPlanInlineBytes = 2 << 10
)

func acceptedPlanPrompt(p *sessions.Plan) string {
	if len(p.Snapshot) <= acceptedPlanInlineBytes {
		return "\n\nAccepted Markdown:\n" + p.Snapshot
	}
	return fmt.Sprintf("\n\nAccepted Markdown (%d bytes, revision %s) is not inlined. Use %s with no arguments to start reading it, and follow next byte_offset for subsequent pages. Read the approved requirements and verification details for the work before acting.", len(p.Snapshot), p.Revision, readAcceptedPlanToolName)
}

type acceptedPlanReader struct {
	tools.NativeTool
	Done <-chan struct{} // also identifies this specific turn
}

type acceptedPlanReadKey struct{}

type acceptedPlanRead struct {
	Done           <-chan struct{}
	revision, Text string
}

// Only the parent turn's dispatch for this reader gets a capability. Do not
// attach it to the run context or worker launches; the copy has no session or
// draft handle and expires when the turn ends.
func (t *TurnExecution) BindAcceptedPlanRead(ctx context.Context, call messages.ChatMessageToolCall) context.Context {
	if call.Name != readAcceptedPlanToolName || t.Plan == nil || t.Plan.Mode != sessions.PlanAccepted || t.RunAgent == nil || AskingMemberFrom(ctx) != "" {
		return ctx
	}
	registry := t.RunAgent.ToolRegistry()
	if registry == nil {
		return ctx
	}
	tool, _ := registry.Get(readAcceptedPlanToolName)
	reader, ok := tool.(*acceptedPlanReader)
	if !ok || reader.Done != t.Ctx.Done() {
		return ctx
	}
	return context.WithValue(ctx, acceptedPlanReadKey{}, acceptedPlanRead{
		Done: reader.Done, revision: t.Plan.Revision, Text: t.Plan.Snapshot,
	})
}

func (*acceptedPlanReader) GetName() string { return readAcceptedPlanToolName }
func (*acceptedPlanReader) ReadsOnly() bool { return true }
func (*acceptedPlanReader) RecallStub() string {
	return "[Accepted plan page elided; call read_accepted_plan again with the page's byte_offset.]"
}

func (*acceptedPlanReader) GetSchema() *schema.ToolSchema {
	return schema.Tool(readAcceptedPlanToolName,
		"Read a bounded raw Markdown page from this turn's immutable accepted plan, not the editable draft. Follow the reported next byte_offset to continue.",
		schema.Params{"byte_offset": schema.Int("0-based byte position at a UTF-8 boundary (default 0); use the returned next byte_offset to continue")})
}

func (r *acceptedPlanReader) Execute(ctx context.Context, raw map[string]any) (string, error) {
	read, ok := ctx.Value(acceptedPlanReadKey{}).(acceptedPlanRead)
	if !ok || read.Done == nil || read.Done != r.Done || AskingMemberFrom(ctx) != "" {
		return "", tools.NewToolError("No accepted plan read capability for this turn", "PLAN_READ_UNAVAILABLE")
	}
	select {
	case <-read.Done:
		return "", tools.NewToolError("The accepted plan turn has ended", "PLAN_READ_UNAVAILABLE")
	default:
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	offset := 0
	if len(raw) != 0 {
		value, ok := raw["byte_offset"]
		if !ok || len(raw) != 1 {
			return "", tools.NewToolError("Only byte_offset may be supplied", "PLAN_READ_ARGUMENTS")
		}
		offset = tools.Args(raw).Int("byte_offset", -1)
		switch value := value.(type) {
		case float64:
			if value != float64(offset) {
				offset = -1
			}
		case int64:
			if value != int64(offset) {
				offset = -1
			}
		}
	}
	if offset < 0 || offset > len(read.Text) {
		return "", tools.NewToolError(fmt.Sprintf("byte_offset must be a whole number from 0 to %d", len(read.Text)), "PLAN_READ_ARGUMENTS")
	}
	if offset < len(read.Text) && !utf8.RuneStart(read.Text[offset]) {
		return "", tools.NewToolError("byte_offset splits a UTF-8 character; use a page's reported next byte_offset", "PLAN_READ_ARGUMENTS")
	}
	// A too-small cap could pinch the header, continuation, or the first
	// rune and repeat the same offset. Real agent page caps are larger; 256
	// bytes fits the metadata for a 64-digit revision and a MaxPlanBytes plan.
	if tools.PageBytes(ctx) < 256 {
		return "", tools.NewToolError("Page budget is too small to read the accepted plan", "PLAN_READ_BUDGET")
	}
	return tools.PageByteWindow(ctx, strings.NewReader(read.Text), "accepted plan", read.revision, int64(len(read.Text)), int64(offset))
}

// readChecklist is inspection only. An accepted snapshot and a materialized
// checklist are different things; never infer rows from the Markdown here.
func ReadChecklist(ctx context.Context, state *ConversationState) (*sessions.Plan, []sessions.PlanTodo, error) {
	plan, err := CurrentPlan(ctx, state)
	if err != nil || state == nil {
		return nil, nil, err
	}
	store, ok := state.Session.(sessions.TodoSession)
	if !ok {
		return plan, nil, nil
	}
	todos, err := store.GetTodos(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read session todos: %w", err)
	}
	return plan, todos, nil
}

type PlanProgress struct {
	Mode           sessions.PlanMode
	Path           string
	Todos          []sessions.PlanTodo
	Count, Current string
	Done, Linked   int
}

func ProjectChecklist(plan *sessions.Plan, todos []sessions.PlanTodo) *PlanProgress {
	p := &PlanProgress{Todos: slices.Clone(todos)}
	if plan != nil {
		p.Mode, p.Path = plan.Mode, plan.Path
	}
	priority := 0
	for _, step := range todos {
		_, label, _, rank := TodoAppearance(step.State)
		if step.State == sessions.TodoDone {
			p.Done++
		}
		if step.PlanStep > 0 {
			p.Linked++
		}
		if rank > priority {
			priority = rank
			p.Current = label + ": " + PlanLabel(step.Text)
			if step.State == sessions.TodoBlocked && step.Reason != "" {
				p.Current = label + ": " + PlanLabel(step.Reason) + " — " + PlanLabel(step.Text)
			}
		}
	}
	p.Count = fmt.Sprintf("%d/%d done", p.Done, len(todos))
	if p.Done == len(todos) && p.Done > 0 {
		p.Current = "Complete"
		if p.Mode == sessions.PlanAccepted && p.Linked == 0 {
			p.Current = "Plan checklist not started"
		}
	}
	return p
}

func PlanLabel(s string) string { return PlanDisplayText(strings.Join(strings.Fields(s), " ")) }

func TodoAppearance(s sessions.TodoState) (mark, label, role string, priority int) {
	switch s {
	case sessions.TodoBlocked:
		return "!", "Blocked", "err", 4
	case sessions.TodoActive:
		return "▶", "Active", "accent", 3
	case sessions.TodoPending:
		return "○", "Pending", "muted", 2
	case sessions.TodoDone:
		return "✓", "Done", "ok", 0
	default:
		return "?", "Unknown", "muted", 1
	}
}

func PlanDraftNotice(path string) string {
	return "PLAN · Draft: " + PlanDisplayText(path) + " · /plan review"
}

// Display control characters explicitly rather than letting user-edited Markdown
// move the terminal cursor or hide text at the approval boundary.
func PlanDisplayText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return '\uFFFD'
		}
		return r
	}, s)
}

// A session can be reopened from another directory. Viewing it there is fine;
// approval for one workspace is not approval to implement in a different one.
func PlanWorkspace() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(wd)
}

func VerifyPlanWorkspace(base string) error {
	wd, err := PlanWorkspace()
	if err != nil {
		return err
	}
	if wd != base {
		return fmt.Errorf("reopen this session from its plan workspace %q to work on the plan", base)
	}
	return nil
}
