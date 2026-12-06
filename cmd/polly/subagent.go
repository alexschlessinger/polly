package main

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
func withParentTurnUI(ctx context.Context, turnUI turnui.TurnUI) context.Context {
	return context.WithValue(ctx, parentTurnUIKey{}, turnUI)
}

func parentTurnUIFrom(ctx context.Context) turnui.TurnUI {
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
func withAskingMember(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, askingMemberKey{}, id)
}

func askingMemberFrom(ctx context.Context) string {
	id, _ := ctx.Value(askingMemberKey{}).(string)
	return id
}

type toolCallKey struct{}

// withToolCall hands a tool the call it is answering, so a spawned child can
// attach itself to that call's disclosure row.
func withToolCall(ctx context.Context, call messages.ChatMessageToolCall) context.Context {
	return context.WithValue(swarm.WithWorkflowCallID(ctx, call.ID), toolCallKey{}, call)
}

func toolCallFrom(ctx context.Context) messages.ChatMessageToolCall {
	call, _ := ctx.Value(toolCallKey{}).(messages.ChatMessageToolCall)
	return call
}

// childTurnUI reports child activity and routes approvals to the parent.
// The swarm runtime owns the child's reply and usage.
type childTurnUI struct {
	turnui.Base
	parent   turnui.TurnUI
	activity turnui.ChildActivity
}

// Child text is private: these callbacks display activity phases, not model
// bytes. Resetting the phase is therefore a safe replay boundary.
func (u *childTurnUI) ModelAttemptAborted(_, _ int, _ error) {
	if u.activity != nil {
		u.activity.Phase(turnfmt.StateWaiting)
	}
}

func (u *childTurnUI) ModelRetry(event llm.RetryEvent) {
	if u.activity != nil {
		u.activity.Retry(event)
	}
}

func (u *childTurnUI) ShowThinking(chunk string) {
	if u.activity != nil && chunk != "" {
		u.activity.Phase(turnfmt.StateThinking)
	}
}
func (u *childTurnUI) AppendWarning(text string) {
	if u.activity != nil {
		u.activity.Warning(text)
	}
}
func (u *childTurnUI) AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	if u.activity != nil {
		u.activity.ToolEnd(call, result, duration, err)
	}
}
func (u *childTurnUI) AppendToolMedia(_ messages.ChatMessageToolCall, images []style.Image) {
	if u.activity != nil {
		u.activity.Media(images)
	}
}

func (u *childTurnUI) ChildActivity(call messages.ChatMessageToolCall) turnui.ChildActivity {
	if u.activity == nil {
		return nil
	}
	return u.activity.ChildActivity(call)
}

func (u *childTurnUI) AppendAssistantText(content string) {
	if u.activity != nil && content != "" {
		u.activity.Phase(turnfmt.StateStreaming)
	}
}

func (u *childTurnUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	if u.activity != nil {
		u.activity.Tools(calls)
	}
}

func (u *childTurnUI) ApproveToolCalls(ctx context.Context, requester string, calls []messages.ChatMessageToolCall) []bool {
	if u.parent != nil {
		return u.parent.ApproveToolCalls(ctx, requester, calls)
	}
	return turnui.ApproveAllToolCalls(calls)
}

// RecordTurnTokens folds a child's measured totals into its launch row;
// estimates for a response still streaming are left out.
func (u *childTurnUI) RecordTurnTokens(in, out int, estimated bool) {
	if u.activity != nil && !estimated {
		u.activity.Usage(in, out)
	}
}

func (u *childTurnUI) CompleteTurn(completion turnfmt.Completion) {
	if u.activity != nil {
		u.activity.Complete(completion)
	}
}

// spawnCallLabel extracts the sanitized display label and background flag from
// a spawn_agent tool call's JSON arguments.
func spawnCallLabel(call messages.ChatMessageToolCall) (label string, background bool) {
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
