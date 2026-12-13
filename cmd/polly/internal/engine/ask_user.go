package engine

// ask_user: the TUI-only tool that stops a turn to ask the user a question
// with enumerated choices, and continues with the answer in context.
//
// It is the model-facing half of the question dialog (repl_ask_dialog.go) and
// follows set_theme's availability rule: the dialog needs the managed TUI's
// event loop, so a line, one-shot or raw run never sees the tool. The tool
// reaches the screen through a TurnUI capability resolved from the context,
// the way set_theme resolves themeUI and sandbox_propose resolves
// sandboxReviewer; nothing in llm/ knows about it.
//
// Two rules shape the contract:
//
//   - A dismissed question is a successful result, not an error. The user
//     declined to decide, and the description tells the model to stop and
//     report what it needs rather than pick an option for them.
//   - The answer is not reproducible information, so the tool is not a recall
//     tool and never claims ReadsOnly: a journaled batch that asked the user
//     must not be replayed as if re-asking cost nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

const AskUserToolName = turnui.AskUserToolName

// The limits one call may name. They bound the dialog, not the model: a
// question longer than the window would be unreadable, and a description
// longer than a sentence would push the choices off the screen.
const (
	AskQuestionBytes    = 8 << 10
	askMinOptions       = 2
	askMaxOptions       = 6
	AskLabelRunes       = 60
	AskDescriptionBytes = 240
	AskHeaderRunes      = 48
)

// The error codes the tool's failures carry.
const (
	askCodeInvalidQuestion = "INVALID_QUESTION"
	AskCodeUnreachable     = "USER_UNREACHABLE"
	AskCodeBusy            = "ASK_BUSY"
)

// The outcomes an answer reports. answered and dismissed are results;
// busy and unreachable are failures the tool turns into ToolErrors.
const (
	AskOutcomeAnswered    = turnui.AskOutcomeAnswered
	AskOutcomeDismissed   = turnui.AskOutcomeDismissed
	AskOutcomeBusy        = "busy"
	AskOutcomeUnreachable = "unreachable"
)

// askOtherLabel is the free-text row's label and the choice an answer that
// used it reports.
const AskOtherLabel = "Other…"

// askOption is one choice: a short label and the sentence that explains what
// picking it means.
type AskOption struct {
	Label       string
	Description string
}

// askRequest is one question as the dialog shows it.
type AskRequest struct {
	Question string
	Header   string
	Options  []AskOption
	// Other adds a free-text row. Defaults to true in parseAskRequest.
	Other bool
	// Requester names the swarm member asking, or is "" for the tab's own
	// turn. The dialog titles itself with it so a member's question is not
	// mistaken for the turn's.
	Requester string
	// Title overrides the default "Question" panel heading (e.g. "Plan review").
	Title string
	// MaxBodyRows caps the Markdown body height; 0 uses askBodyMaxRows, and a
	// negative value uses all available frame budget.
	MaxBodyRows int
	// OtherLabel and OtherPlaceholder customize the free-text row.
	OtherLabel       string
	OtherPlaceholder string
	// ReadOnly renders only the scrollable Markdown body without choices.
	ReadOnly bool
}

// askAnswer is how a question ended. Index is the chosen option's position,
// or len(Options) when the free-text row was used; Text is what was typed
// there.
type AskAnswer struct {
	Outcome string
	Index   int
	Choice  string
	Text    string
	Why     string
}

// askUI is the TurnUI capability ask_user needs: a question only the user
// answers, returning once they answer, dismiss it, or ctx ends.
type askUI interface {
	AskUser(ctx context.Context, req AskRequest) AskAnswer
}

// askUserTool is ask_user's tool value. It declares itself context-independent
// because the dialog lives on the parent tab, not in the caller's workspace:
// without the declaration a member's bound registry would omit it as a local
// tool it cannot rebind, and a member could never ask.
type askUserTool struct {
	tools.Func
}

func (*askUserTool) ContextIndependent() bool { return true }

// registerAskUserTool installs ask_user for a managed-TUI session and marks it
// built-in, so no tool view or allow-list can hide the affordance the surface
// itself provides: a skill that needs a decision, and a member whose bound
// registry restricts its tools, must keep the tool they ask with. The surface
// gate is the whole availability rule.
func RegisterAskUserTool(state *ConversationState) {
	if state == nil || state.ToolRegistry == nil || state.OutputCapabilities.Surface != turnui.OutputSurfaceManagedTUI {
		return
	}
	state.ToolRegistry.Register(&askUserTool{Func: tools.Func{
		Name: AskUserToolName,
		Desc: "Ask the user a question with enumerated choices and wait for the answer. Use it when a decision is " +
			"genuinely the user's and cannot be resolved from the workspace: which of two designs to take, which " +
			"environment to target, whether to keep a change. question is Markdown shown above the choices; each " +
			"option's description is one short sentence explaining its consequence. The user answers in one " +
			"keystroke and the turn continues with the answer. Do not use it for open-ended questions, or for " +
			"anything you can check yourself: end the turn and ask in prose instead. An outcome of \"dismissed\" " +
			"means the user declined to decide: stop and report what you need, and never pick an option for them. " +
			"Images in question are not shown in the dialog.",
		Params: schema.Params{
			"question": schema.S("Markdown shown above the choices. Keep it short; the dialog shows it in a scrolling window."),
			"header":   schema.S("Optional one-line title for the dialog, at most 48 characters."),
			"options": map[string]any{
				"type":        "array",
				"description": "Two to six choices, in the order they should appear.",
				"minItems":    askMinOptions,
				"maxItems":    askMaxOptions,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"label":       schema.S("The choice as the user sees it, at most 60 characters."),
						"description": schema.S("One sentence explaining what picking this means, at most 240 bytes."),
					},
					"required":             []any{"label", "description"},
					"additionalProperties": false,
				},
			},
			"other": map[string]any{
				"type":        "boolean",
				"description": "Add an \"Other…\" row that takes a typed answer. Defaults to true.",
				"default":     true,
			},
		},
		Required:    []string{"question", "options"},
		Strict:      true,
		LongRunning: true,
		Exclusive:   true,
		Run:         RunAskUser,
	}})
	state.ToolRegistry.MarkBuiltin(AskUserToolName)
}

// runAskUser is ask_user: validate the call, then wait for the user.
func RunAskUser(ctx context.Context, args tools.Args) (string, error) {
	req, err := ParseAskRequest(args)
	if err != nil {
		return "", tools.NewToolError(err.Error(), askCodeInvalidQuestion)
	}
	req.Requester = AskingMemberFrom(ctx)
	asker, ok := ParentTurnUIFrom(ctx).(askUI)
	if !ok {
		return "", tools.NewToolError("the user cannot be asked from here: this run has no question dialog (ask_user is available in the TUI only)", AskCodeUnreachable)
	}
	if err := ctx.Err(); err != nil {
		return askDismissedJSON(AskAnswer{Why: "the turn ended"})
	}
	answer := asker.AskUser(ctx, req)
	switch answer.Outcome {
	case AskOutcomeAnswered:
		return askAnsweredJSON(answer)
	case AskOutcomeBusy:
		return "", tools.NewToolError("a dialog is already open on this tab; ask again once it closes", AskCodeBusy)
	case AskOutcomeUnreachable:
		why := answer.Why
		if why == "" {
			why = "the user cannot be asked from here"
		}
		return "", tools.NewToolError(why, AskCodeUnreachable)
	default:
		return askDismissedJSON(answer)
	}
}

// parseAskRequest validates one call. Every failure names the argument to
// correct, since the model reads it and retries.
func ParseAskRequest(args tools.Args) (AskRequest, error) {
	req := AskRequest{
		Question: strings.TrimSpace(args.String("question")),
		Header:   strings.TrimSpace(args.String("header")),
		Other:    true,
	}
	if raw, ok := args["other"]; ok {
		if other, ok := raw.(bool); ok {
			req.Other = other
		}
	}
	switch {
	case req.Question == "":
		return AskRequest{}, fmt.Errorf("question is required")
	case len(req.Question) > AskQuestionBytes:
		return AskRequest{}, fmt.Errorf("question is at most %d bytes; this one is %d", AskQuestionBytes, len(req.Question))
	case utf8.RuneCountInString(req.Header) > AskHeaderRunes:
		return AskRequest{}, fmt.Errorf("header is at most %d characters", AskHeaderRunes)
	}
	list, ok := args["options"].([]any)
	if !ok || len(list) < askMinOptions || len(list) > askMaxOptions {
		return AskRequest{}, fmt.Errorf("options must list %d to %d choices", askMinOptions, askMaxOptions)
	}
	seen := make(map[string]bool, len(list))
	for i, entry := range list {
		fields, _ := entry.(map[string]any)
		label := strings.TrimSpace(stringOf(fields["label"]))
		description := strings.TrimSpace(stringOf(fields["description"]))
		switch {
		case label == "":
			return AskRequest{}, fmt.Errorf("option %d needs a label", i+1)
		case utf8.RuneCountInString(label) > AskLabelRunes:
			return AskRequest{}, fmt.Errorf("option %d: label is at most %d characters", i+1, AskLabelRunes)
		case len(description) > AskDescriptionBytes:
			return AskRequest{}, fmt.Errorf("option %d: description is at most %d bytes", i+1, AskDescriptionBytes)
		case seen[label]:
			return AskRequest{}, fmt.Errorf("option %d repeats the label %q; labels must be distinct", i+1, label)
		}
		seen[label] = true
		req.Options = append(req.Options, AskOption{Label: label, Description: description})
	}
	return req, nil
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

// askAnsweredResult and askDismissedResult are the durable shapes the model
// reads back. Index is always present so the model can refer to the choice by
// position as well as by label.
type askAnsweredResult struct {
	Outcome string `json:"outcome"`
	Choice  string `json:"choice"`
	Index   int    `json:"index"`
	Text    string `json:"text,omitempty"`
}

type askDismissedResult struct {
	Outcome string `json:"outcome"`
	Why     string `json:"why,omitempty"`
}

func askAnsweredJSON(answer AskAnswer) (string, error) {
	encoded, err := json.Marshal(askAnsweredResult{Outcome: AskOutcomeAnswered, Choice: answer.Choice, Index: answer.Index, Text: answer.Text})
	if err != nil {
		return "", tools.NewToolError("the answer could not be encoded: "+err.Error(), "ANSWER_ENCODE_FAILED")
	}
	return string(encoded), nil
}

func askDismissedJSON(answer AskAnswer) (string, error) {
	why := answer.Why
	if why == "" {
		why = "the user closed the question"
	}
	encoded, err := json.Marshal(askDismissedResult{Outcome: AskOutcomeDismissed, Why: why})
	if err != nil {
		return "", tools.NewToolError("the answer could not be encoded: "+err.Error(), "ANSWER_ENCODE_FAILED")
	}
	return string(encoded), nil
}
