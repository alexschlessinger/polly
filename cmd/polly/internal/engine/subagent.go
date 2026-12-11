package engine

import (
	"context"
	"encoding/json"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
)

type parentTurnUIKey struct{}

// withParentTurnUI hands a turn's UI to the tools it runs.
func WithParentTurnUI(ctx context.Context, turnUI turnui.TurnUI) context.Context {
	return context.WithValue(ctx, parentTurnUIKey{}, turnUI)
}

func ParentTurnUIFrom(ctx context.Context) turnui.TurnUI {
	turnUI, _ := ctx.Value(parentTurnUIKey{}).(turnui.TurnUI)
	return turnUI
}

type turnAggregateKey struct{}

func withTurnAggregate(ctx context.Context, agg *turnfmt.Aggregate) context.Context {
	if agg == nil {
		return ctx
	}
	return context.WithValue(ctx, turnAggregateKey{}, agg)
}

func turnAggregateFrom(ctx context.Context) *turnfmt.Aggregate {
	agg, _ := ctx.Value(turnAggregateKey{}).(*turnfmt.Aggregate)
	return agg
}

type askingMemberKey struct{}

// withAskingMember names the swarm member whose tools are about to run, so a
// question it asks is labeled with its name rather than passed off as the
// tab's own turn. The parent's own turn carries no member.
func WithAskingMember(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, askingMemberKey{}, id)
}

func AskingMemberFrom(ctx context.Context) string {
	id, _ := ctx.Value(askingMemberKey{}).(string)
	return id
}

type toolCallKey struct{}

// withToolCall hands a tool the call it is answering, so a spawned child can
// attach itself to that call's disclosure row.
func WithToolCall(ctx context.Context, call messages.ChatMessageToolCall) context.Context {
	return context.WithValue(swarm.WithWorkflowCallID(ctx, call.ID), toolCallKey{}, call)
}

func toolCallFrom(ctx context.Context) messages.ChatMessageToolCall {
	call, _ := ctx.Value(toolCallKey{}).(messages.ChatMessageToolCall)
	return call
}

// childTurnUI reports child activity and routes approvals to the parent.
// The swarm runtime owns the child's reply and usage.
type ChildTurnUI struct {
	turnui.Base
	Parent   turnui.TurnUI
	Activity turnui.ChildActivity
}

// Child text is private: these callbacks display activity phases, not model
// bytes. Resetting the phase is therefore a safe replay boundary.
func (u *ChildTurnUI) ModelAttemptAborted(_, _ int, _ error) {
	if u.Activity != nil {
		u.Activity.Phase(turnfmt.StateWaiting)
	}
}

func (u *ChildTurnUI) ModelRetry(event llm.RetryEvent) {
	if u.Activity != nil {
		u.Activity.Retry(event)
	}
}

func (u *ChildTurnUI) ShowThinking(chunk string) {
	if u.Activity != nil && chunk != "" {
		u.Activity.Phase(turnfmt.StateThinking)
	}
}
func (u *ChildTurnUI) AppendWarning(text string) {
	if u.Activity != nil {
		u.Activity.Warning(text)
	}
}
func (u *ChildTurnUI) AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	if u.Activity != nil {
		u.Activity.ToolEnd(call, result, duration, err)
	}
}
func (u *ChildTurnUI) AppendToolMedia(_ messages.ChatMessageToolCall, images []style.Image) {
	if u.Activity != nil {
		u.Activity.Media(images)
	}
}

func (u *ChildTurnUI) ChildActivity(call messages.ChatMessageToolCall) turnui.ChildActivity {
	if u.Activity == nil {
		return nil
	}
	return u.Activity.ChildActivity(call)
}

func (u *ChildTurnUI) AppendAssistantText(content string) {
	if u.Activity != nil && content != "" {
		u.Activity.Phase(turnfmt.StateStreaming)
	}
}

func (u *ChildTurnUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	if u.Activity != nil {
		u.Activity.Tools(calls)
	}
}

func (u *ChildTurnUI) ApproveToolCalls(ctx context.Context, requester string, calls []messages.ChatMessageToolCall) []bool {
	if u.Parent != nil {
		return u.Parent.ApproveToolCalls(ctx, requester, calls)
	}
	return turnui.ApproveAllToolCalls(calls)
}

// RecordTurnTokens folds a child's measured totals into its launch row;
// estimates for a response still streaming are left out.
func (u *ChildTurnUI) RecordTurnTokens(in, out int, estimated bool) {
	if u.Activity != nil && !estimated {
		u.Activity.Usage(in, out)
	}
}

func (u *ChildTurnUI) CompleteTurn(completion turnfmt.Completion) {
	if u.Activity != nil {
		u.Activity.Complete(completion)
	}
}

// spawnCallLabel extracts the sanitized display label and background flag from
// a spawn_agent tool call's JSON arguments.
func SpawnCallLabel(call messages.ChatMessageToolCall) (label string, background bool) {
	var args struct {
		Label      string `json:"label"`
		Task       string `json:"task"`
		TaskName   string `json:"task_name"`
		Message    string `json:"message"`
		Background bool   `json:"background"`
	}
	_ = json.Unmarshal([]byte(call.Arguments), &args)
	if args.TaskName != "" {
		args.Background = true
		if args.Label == "" {
			args.Label = args.TaskName
		}
		args.Task = args.Message
	}
	label = style.SanitizeImageText(turnui.SpawnLabel(args.Label, args.Task))
	if label == "" {
		label = "agent"
	}
	return label, args.Background
}
