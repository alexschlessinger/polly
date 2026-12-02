package swarm

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	swarmresult "github.com/alexschlessinger/pollytool/swarm/internal/result"
	"github.com/alexschlessinger/pollytool/tools"
)

var ErrEmptyResult = swarmresult.ErrEmptyResult

// EmptyResultError identifies incomplete work without a meaningful final
// answer. Saved findings remain available.
type EmptyResultError = swarmresult.EmptyResultError

const memberFinalNudge = swarmresult.MemberFinalNudge

func meaningfulMemberFinal(message *messages.ChatMessage) bool {
	return swarmresult.MeaningfulFinal(message)
}

func memberFinalValue(message *messages.ChatMessage, session, responseTool string) string {
	return swarmresult.FinalValue(message, session, responseTool)
}

// bindMemberFinal preserves host continuations while bounding this runtime's
// repair to one nudge per logical execution, including yield and restore.
func (r *Runtime) bindMemberFinal(session sessions.CoordinationSession, execution string, generation, remaining int, responseTool string, cb *llm.AgentCallbacks) {
	prior := cb.ContinueAfterFinal
	priorUsage := cb.OnIterationUsage
	priorResult := cb.OnToolResult
	var responseToolSucceeded atomic.Bool
	used := 0
	cb.OnIterationUsage = func(iteration, input, output int) {
		used = iteration + 1
		responseToolSucceeded.Store(false)
		if priorUsage != nil {
			priorUsage(iteration, input, output)
		}
	}
	cb.OnToolResult = func(call messages.ChatMessageToolCall, result messages.ChatMessage) {
		if succeeded, known := result.ToolSucceeded(); known && succeeded && responseTool != "" && call.Name == responseTool {
			responseToolSucceeded.Store(true)
		}
		if priorResult != nil {
			priorResult(call, result)
		}
	}
	cb.ContinueAfterFinal = func(ctx context.Context, response *messages.ChatMessage) ([]messages.ChatMessage, error) {
		if prior != nil {
			input, err := prior(ctx, response)
			if err != nil || len(input) != 0 {
				return input, err
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if meaningfulMemberFinal(response) || responseToolSucceeded.Load() {
			return nil, nil
		}
		err := r.editOn(ctx, session, func(raw *sessions.CoordinationState, s *State) error {
			e := ownExecution(s, execution)
			if e == nil || e.Member != raw.ActorID || e.Generation != generation || e.Status != "running" {
				return errors.New("member final response was fenced")
			}
			if response != nil && len(response.ToolCalls) != 0 {
				// Preserve the agent's terminal denial/response-tool behavior:
				// another turn could repeat an approval the user just denied.
				return &EmptyResultError{Session: e.Member, Execution: e.ID, Reason: "tool calls ended without a successful final response"}
			}
			if e.EmptyFinalRetried {
				return &EmptyResultError{Session: e.Member, Execution: e.ID}
			}
			if used >= remaining {
				// Let the agent's normal continuation limit stamp and pause the
				// final. No retry was issued, so a later grant can still use it.
				return nil
			}
			// Reserve before returning the nudge. A canceled or crashed slice
			// cannot issue another repair after it is restored.
			e.EmptyFinalRetried = true
			return nil
		})
		if err != nil {
			return nil, err
		}
		return swarmresult.MemberFinalInput(), nil
	}
}

type outputCapture struct {
	read func(context.Context, *tools.ToolRegistry, string, int64) (artifacts.Blob, error)
}

func (o outputCapture) run(ctx context.Context, registry *tools.ToolRegistry, store artifacts.Store, scratch string) ([]artifacts.Ref, error) {
	return swarmresult.OutputCapture{Read: o.read}.Run(ctx, registry, store, scratch)
}

func captureOutputs(ctx context.Context, registry *tools.ToolRegistry, store artifacts.Store, scratch string) ([]artifacts.Ref, error) {
	return swarmresult.CaptureOutputs(ctx, registry, store, scratch)
}

func clearOutputs(scratch string) error       { return swarmresult.ClearOutputs(scratch) }
func outputsText(refs []artifacts.Ref) string { return swarmresult.OutputsText(refs) }

// pinOutputs publishes a member's captured outputs to the family, so the
// parent and the workers it shares them with open them like published
// artifacts. The member can pin only bytes its own session stored.
func (r *Runtime) pinOutputs(ctx context.Context, actor string, refs []artifacts.Ref) error {
	if len(refs) == 0 {
		return nil
	}
	if err := r.prepare(ctx); err != nil {
		return err
	}
	return r.editOn(ctx, r.parent, func(raw *sessions.CoordinationState, _ *State) error {
		raw.PinOwner = actor
		for _, ref := range refs {
			raw.Pins = append(raw.Pins, ref.ID)
		}
		return nil
	})
}
