package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
	"golang.org/x/sync/errgroup"
)

// ToolDeniedContent is the tool-result content recorded when the caller
// denies a tool call via AgentCallbacks.ApproveToolCalls. Callers can match
// on this exact string to detect denials (e.g. to filter denied exchanges
// out of persisted history).
const ToolDeniedContent = "Tool call denied by user."

const toolSkippedAfterDecision = "Tool call skipped. Read the preceding interactive decision before requesting more work."

// ToolInterruptedContent is the tool-result content recorded for a call whose
// batch aborted (cancellation or artifact-store failure) before a real result
// was captured. The tool may or may not have run. The stub keeps every tool
// call answered, so a partial run's messages stay valid provider history.
const ToolInterruptedContent = "Tool execution was interrupted; no result was recorded and the tool may or may not have run."

// dispatch runs the reply's tool batch or applies the response-tool policy,
// then lets the caller reopen a provisional final. It reports whether the run
// is complete; an error ends the run with this reply as its result.
func (r *agentRun) dispatch(ctx context.Context, response *messages.ChatMessage, iteration int) (bool, error) {
	a := r.agent
	// Classify the provider response before dispatch. All successful terminal
	// paths below converge on continuation, receipt validation, and OnComplete.
	runTools, err := responseNeedsTools(response)
	if !runTools && len(response.ToolCalls) > 0 {
		// A reply that ended for another reason, cut off at its output
		// limit or blocked, keeps calls that will not run. Each is answered
		// as interrupted, so the transcript stays one a provider accepts.
		r.append(completeAbortedToolBatch(response.ToolCalls, nil)...)
	}
	if err != nil {
		r.onError(err)
		return false, err
	}
	if runTools {
		toolMsgs, toolErr := a.executeToolBatch(ctx, response.ToolCalls, r.generated, iteration+1, r.cb, r.inlineLimit())
		r.append(toolMsgs...)
		if toolErr != nil {
			return false, toolErr
		}
		if r.cb != nil && r.cb.AfterToolBatch != nil {
			if err := r.cb.AfterToolBatch(ctx); err != nil {
				return false, err
			}
		}

		// A denied batch ends without a model denial replay. A response tool
		// ends with its structured result instead of an extra plain-text reply.
		denied := allDenied(toolMsgs)
		responseDenied := false
		for _, result := range toolMsgs {
			if a.config.ResponseTool == "" || result.ToolName != a.config.ResponseTool {
				continue
			}
			success, known := result.ToolSucceeded()
			if !known && result.Content == ToolDeniedContent {
				responseDenied = true
				continue
			}
			if !success && result.Content == toolSkippedAfterDecision {
				continue
			}
			r.responseToolCalled = true
			if known && success {
				r.responseToolSucceeded = true
			}
		}
		if a.config.RequireResponseToolSuccess && (denied || (responseDenied && !r.responseToolCalled)) {
			return false, errors.New("tool batch denied before required response")
		}
		if !denied && !responseDenied && !r.responseToolCalled {
			return false, nil
		}
	} else if response.StopReason != messages.StopReasonMaxTokens && a.config.ResponseTool != "" && !a.config.RequireResponseToolSuccess && !r.responseToolCalled && !r.nudgedResponseTool {
		// The legacy response-tool reminder is sent once, only after a
		// normal text completion. Receipt-based callers own their correction.
		r.nudgedResponseTool = true
		r.append(syntheticUserMessage("Respond using the " + a.config.ResponseTool + " tool."))
		return false, nil
	}

	// Outstanding coordination can reopen any provisional final, including
	// a denied batch or an unsuccessful response-tool receipt.
	if r.cb != nil && r.cb.ContinueAfterFinal != nil {
		input, err := r.cb.ContinueAfterFinal(ctx, response)
		if err != nil {
			return false, err
		}
		for _, msg := range input {
			if msg.Role != messages.MessageRoleUser || len(msg.ToolCalls) != 0 {
				return false, errors.New("continuation input must be user text")
			}
		}
		if len(input) > 0 {
			if iteration+1 >= r.maxIterations {
				// Keep the answer intact instead of appending input that no
				// remaining model call can answer.
				r.stampMaxIterations()
				response.StopReason = messages.StopReasonMaxIterations
				r.onError(ErrMaxIterations)
				return false, ErrMaxIterations
			}
			r.append(input...)
			a.indexArtifactMessages(input)
			r.responseToolCalled = false
			return false, nil
		}
	}
	if a.config.RequireResponseToolSuccess && !r.responseToolSucceeded {
		return false, fmt.Errorf("missing successful %s result", a.config.ResponseTool)
	}
	if response.StopReason == messages.StopReasonMaxTokens {
		slog.Debug("response_truncated", "reason", "max_tokens")
	}
	if r.cb != nil && r.cb.OnComplete != nil {
		r.cb.OnComplete(response)
	}
	return true, nil
}

// responseNeedsTools distinguishes provider failures, tool batches, and finals.
// Explicit end_turn/max_tokens remain final even if they carry tool calls;
// receipt-based response tools normalize compatible end_turn responses first.
func responseNeedsTools(response *messages.ChatMessage) (bool, error) {
	switch response.StopReason {
	case messages.StopReasonEndTurn, messages.StopReasonMaxTokens:
		return false, nil
	case messages.StopReasonContentFilter:
		return false, errors.New("response blocked by content filter")
	case messages.StopReasonError:
		return false, errors.New("model produced malformed output")
	case messages.StopReasonToolUse:
		if len(response.ToolCalls) == 0 {
			return false, errors.New("model requested tool use without any tool calls")
		}
	}
	return len(response.ToolCalls) > 0, nil
}

// executeToolBatch validates the whole batch before starting any tool. Every
// failure returns a complete set of receipts, retaining results already earned.
func (a *Agent) executeToolBatch(ctx context.Context, calls []messages.ChatMessageToolCall, generated []messages.ChatMessage, iterations int, cb *AgentCallbacks, inline int) ([]messages.ChatMessage, error) {
	abort := func(err error) ([]messages.ChatMessage, error) {
		return completeAbortedToolBatch(calls, nil), err
	}
	// Providers can return calls even when no schemas were sent. DisableTools
	// is an execution bound and must be checked before callbacks or dispatch.
	if a.config.DisableTools {
		return abort(errors.New("tool execution is disabled"))
	}
	if cb != nil && cb.BeforeToolBatch != nil {
		if err := cb.BeforeToolBatch(ctx, calls); err != nil {
			return abort(err)
		}
	}
	// Resolve every handle before the journal and approval: the journal is
	// decided on, and the approved arguments run against, the tools the batch
	// was resolved with, never a replacement.
	handles := a.resolveTools(calls)
	if cb != nil && cb.JournalToolBatch != nil && !readsOnly(handles) {
		if err := cb.JournalToolBatch(ctx, AgentCheckpoint{Generated: generated, Iterations: iterations}); err != nil {
			return abort(err)
		}
	}
	// Fire callback once with all tools before parallel execution.
	if cb != nil && cb.OnToolStart != nil {
		cb.OnToolStart(calls)
	}
	results, err := a.executeToolsParallel(ctx, calls, handles, cb, inline)
	if err != nil {
		results = completeAbortedToolBatch(calls, results)
	}
	a.commitToolChanges()
	a.indexArtifactMessages(results)
	return results, err
}

// resolvedTool is a tool handle looked up before approval, so the approved
// call runs exactly the tool the caller resolved; the registry rejects a
// handle replaced or disallowed in the meantime rather than substituting.
type resolvedTool struct {
	tool    tools.Tool
	exists  bool
	allowed bool
}

// resolveTool looks a call's handle up once, before approval.
func (a *Agent) resolveTool(name string) resolvedTool {
	if a.tools == nil || a.config.DisableTools {
		return resolvedTool{}
	}
	var handle resolvedTool
	handle.tool, handle.exists, handle.allowed = a.tools.GetIfAllowed(name)
	return handle
}

// readsOnly reports whether every handle is a tool that only reads. A call to
// a tool that does not exist is not one.
func readsOnly(handles []resolvedTool) bool {
	for _, handle := range handles {
		if !handle.exists || !tools.ReadsOnly(handle.tool) {
			return false
		}
	}
	return true
}

func (a *Agent) resolveTools(calls []messages.ChatMessageToolCall) []resolvedTool {
	handles := make([]resolvedTool, len(calls))
	for i, tc := range calls {
		handles[i] = a.resolveTool(tc.Name)
	}
	return handles
}

func toolResultMessage(tc messages.ChatMessageToolCall, content string) messages.ChatMessage {
	msg := messages.ChatMessage{
		Role:       messages.MessageRoleTool,
		Content:    content,
		ToolCallID: tc.ID,
		ToolName:   tc.Name,
	}
	setDisplayID(&msg, tc.DisplayID)
	return msg
}

// executeTool executes a single tool call and returns the result message. Tool
// execution failures remain durable tool outcomes, while artifact persistence
// failures abort the turn because a configured store is authoritative.
func (a *Agent) executeTool(ctx context.Context, tc messages.ChatMessageToolCall, handle resolvedTool, cb *AgentCallbacks, inline int) (messages.ChatMessage, error) {
	// Parse args early so we can pass them to BeforeToolExecute
	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		args = nil // Will be handled in executeToolCall
	}

	// Allow callback to modify context (e.g., inject IRC context)
	execCtx := ctx
	if cb != nil && cb.BeforeToolExecute != nil {
		execCtx = cb.BeforeToolExecute(ctx, tc, args)
	}

	start := time.Now()
	output, err := a.executeToolCall(pageCap(execCtx, inline), tc, args, handle)
	duration := time.Since(start)

	// Once the tool has finished executing, persist its real output with a
	// bounded non-canceled context so a late cancellation does not discard
	// completed work as ToolInterruptedContent.
	storeCtx, cancelStore := detachedPersistContext(execCtx)
	defer cancelStore()
	msg, artifactErr := a.toolOutputMessage(storeCtx, tc, output, inline)
	if cb != nil && cb.OnToolEnd != nil {
		result := output.Text
		if len(output.Media) > 0 {
			var b strings.Builder
			b.WriteString(result)
			for _, media := range output.Media {
				fmt.Fprintf(&b, "\n[%s media: %s, %d bytes]", media.MIMEType, media.Name, len(media.Data))
			}
			result = b.String()
		}
		cb.OnToolEnd(tc, result, duration, errors.Join(err, artifactErr))
	}
	if artifactErr != nil {
		return messages.ChatMessage{}, artifactErr
	}
	// Record an explicit ordinary tool outcome so transcript hydration can
	// distinguish it from older tool messages whose outcome is unknown. Tool
	// failures must not use the terminal stream-error metadata.
	msg.SetToolSucceeded(err == nil)
	msg.SetToolDuration(duration)
	if cb != nil && cb.OnToolResult != nil {
		cb.OnToolResult(tc, msg.Clone())
	}
	return msg, nil
}

// executeToolCall performs the actual tool execution with the handle
// resolved before approval.
func (a *Agent) executeToolCall(ctx context.Context, tc messages.ChatMessageToolCall, args map[string]any, handle resolvedTool) (tools.ToolOutput, error) {
	if a.config.DisableTools {
		err := errors.New("tool execution is disabled")
		return tools.ToolOutput{Text: err.Error()}, err
	}
	// Parse args if not already parsed
	if args == nil {
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			// Name the fault's position: some providers replay a failed
			// call's arguments as an empty object, so the message is all
			// the model gets to see where its JSON broke.
			err = schema.LocateJSONError(tc.Arguments, err)
			errMsg := fmt.Sprintf("Error parsing arguments: %v", err)
			return tools.ToolOutput{Text: errMsg}, err
		}
	}

	// Get tool from registry
	if a.tools == nil {
		errMsg := fmt.Sprintf("Tool not found: %s (no registry)", tc.Name)
		return tools.ToolOutput{Text: errMsg}, errors.New("no tool registry")
	}

	if !handle.exists {
		errMsg := fmt.Sprintf("Tool not found: %s", tc.Name)
		return tools.ToolOutput{Text: errMsg}, errors.New("tool not found: " + tc.Name)
	}
	if !handle.allowed {
		errMsg := fmt.Sprintf("Tool not allowed by active skill policy: %s", tc.Name)
		return tools.ToolOutput{Text: errMsg}, errors.New("tool not allowed: " + tc.Name)
	}

	execution, err := a.tools.ExecuteTool(ctx, handle.tool, args, a.config.ToolTimeout)
	output := execution.Output
	if !execution.Invoked {
		output.Text = err.Error()
		return output, err
	}
	if err != nil {
		if msg, ok := tools.FormatToolError(err); ok {
			output.Text = mergeToolErrorText(msg, output.Text)
			return output, err
		}
		if execution.ContextErr == context.DeadlineExceeded && ctx.Err() == nil && a.config.ToolTimeout > 0 && !tools.Untimed(handle.tool) {
			output.Text = mergeToolErrorText(fmt.Sprintf("Error: tool execution timed out after %v", a.config.ToolTimeout), output.Text)
			return output, err
		}
		output.Text = mergeToolErrorText(fmt.Sprintf("Error: %v", err), output.Text)
		return output, err
	}

	return output, nil
}

func mergeToolErrorText(errorText, resultText string) string {
	resultText = strings.TrimSpace(resultText)
	if resultText == "" || strings.Contains(errorText, resultText) {
		return errorText
	}
	return errorText + "\n" + resultText
}

// executeToolsParallel schedules approved calls and returns results in request order.
// If context is cancelled, all running tools are notified via their context.
func (a *Agent) executeToolsParallel(ctx context.Context, toolCalls []messages.ChatMessageToolCall, handles []resolvedTool, cb *AgentCallbacks, inline int) (results []messages.ChatMessage, retErr error) {
	if len(toolCalls) == 0 {
		return nil, nil
	}
	results = make([]messages.ChatMessage, len(toolCalls))
	// OnToolStart has already announced every call in toolCalls; ensure every
	// call that did not execute or settle on denial still fires OnToolEnd when
	// the batch aborts (e.g. ApproveToolCalls error or cancellation).
	settled := make([]atomic.Bool, len(toolCalls))
	defer func() {
		if retErr == nil || cb == nil || cb.OnToolEnd == nil {
			return
		}
		for i, tc := range toolCalls {
			if !settled[i].Load() {
				cb.OnToolEnd(tc, "", 0, retErr)
			}
		}
	}()
	// execute indexes handles by call, so a batch resolved for other calls
	// is refused here instead of panicking in a worker.
	if len(handles) != len(toolCalls) {
		return results, fmt.Errorf("execute tool calls: %d handles resolved for %d calls", len(handles), len(toolCalls))
	}

	// Determine which tools are approved
	var approved []bool
	if cb != nil && cb.ApproveToolCalls != nil {
		var err error
		approved, err = cb.ApproveToolCalls(ctx, toolCalls)
		if err != nil {
			return results, fmt.Errorf("approve tool calls: %w", err)
		}
		if len(approved) != len(toolCalls) {
			return results, fmt.Errorf("%w: got %d decisions for %d calls", ErrInvalidToolApproval, len(approved), len(toolCalls))
		}
	}

	if err := ctx.Err(); err != nil {
		return results, err
	}

	// Even a denied prompt must stop queued edits. Preserve explicit denials
	// and report other skipped calls after the preceding work has settled.
	decision := len(toolCalls)
	approvedIndices := make([]int, 0, len(toolCalls))
	for i, tc := range toolCalls {
		if i < decision && tools.EndsBatch(handles[i].tool) {
			decision = i
		}
		if approved != nil && !approved[i] {
			results[i] = toolResultMessage(tc, ToolDeniedContent)
			settled[i].Store(true)
			if cb != nil && cb.OnToolEnd != nil {
				cb.OnToolEnd(tc, results[i].Content, 0, nil)
			}
		} else if i <= decision {
			approvedIndices = append(approvedIndices, i)
		}
	}

	execute := func(ctx context.Context, idx int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// executeTool always invokes OnToolEnd once it runs, even on artifact error.
		settled[idx].Store(true)
		result, err := a.executeTool(ctx, toolCalls[idx], handles[idx], cb, inline)
		if err == nil {
			results[idx] = result
		}
		return err
	}

	runGroup := func(indices []int) error {
		if len(indices) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if cb != nil && cb.BeforeToolGroup != nil {
			calls := make([]messages.ChatMessageToolCall, len(indices))
			for i, idx := range indices {
				calls[i] = toolCalls[idx]
			}
			if err := cb.BeforeToolGroup(ctx, calls); err != nil {
				return err
			}
		}
		return a.runToolGroup(ctx, indices, execute)
	}

	// An exclusive call is a barrier in request order. Keep approval,
	// journaling and result slots scoped to the original model batch.
	start := 0
	for pos, idx := range approvedIndices {
		if idx != decision && !tools.ExclusiveBatch(handles[idx].tool) {
			continue
		}
		if err := runGroup(approvedIndices[start:pos]); err != nil {
			return results, err
		}
		if err := runGroup(approvedIndices[pos : pos+1]); err != nil {
			return results, err
		}
		start = pos + 1
	}
	if err := runGroup(approvedIndices[start:]); err != nil {
		return results, err
	}
	for i := decision + 1; i < len(toolCalls); i++ {
		if settled[i].Load() {
			continue
		}
		tc := toolCalls[i]
		results[i] = toolResultMessage(tc, toolSkippedAfterDecision)
		results[i].SetToolSucceeded(false)
		settled[i].Store(true)
		if cb != nil && cb.OnToolEnd != nil {
			cb.OnToolEnd(tc, toolSkippedAfterDecision, 0, errors.New(toolSkippedAfterDecision))
		}
		if cb != nil && cb.OnToolResult != nil {
			cb.OnToolResult(tc, results[i].Clone())
		}
	}
	return results, nil
}

func (a *Agent) runToolGroup(ctx context.Context, indices []int, execute func(context.Context, int) error) error {
	// A single worker executes in request order, preserving dependencies
	// between calls without launching competing goroutines.
	parallelism := a.effectiveParallelism(len(indices))
	if parallelism <= 1 {
		for _, idx := range indices {
			if err := execute(ctx, idx); err != nil {
				return err
			}
		}
		return nil
	}

	// Queue positions, not goroutines. The batch already owns the calls,
	// handles and ordered result slots; only active workers need stacks. With
	// no limit there is a worker per call in this group, so every call starts at once.
	g, ctx := errgroup.WithContext(ctx)
	var next atomic.Int64
	for range parallelism {
		g.Go(func() error {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(indices) {
					return nil
				}
				if err := execute(ctx, indices[i]); err != nil {
					return err
				}
			}
		})
	}

	return g.Wait()
}

// effectiveParallelism returns the concurrency limit based on config and number of tools.
func (a *Agent) effectiveParallelism(n int) int {
	if a.config.MaxParallelTools <= 0 || a.config.MaxParallelTools > n {
		return n
	}
	return a.config.MaxParallelTools
}

// completeAbortedToolBatch fills the holes an aborted parallel batch left
// behind. Results from tools that finished (including denial stubs) are kept
// verbatim — their side effects are real — and every unanswered call gets an
// interrupted stub so the assistant message's tool calls all stay answered.
func completeAbortedToolBatch(calls []messages.ChatMessageToolCall, results []messages.ChatMessage) []messages.ChatMessage {
	completed := make([]messages.ChatMessage, len(calls))
	for i, tc := range calls {
		if i < len(results) && results[i].Role == messages.MessageRoleTool {
			completed[i] = results[i]
			continue
		}
		stub := toolResultMessage(tc, ToolInterruptedContent)
		stub.SetToolSucceeded(false)
		completed[i] = stub
	}
	return completed
}

// The scheduler can issue a denial or skip without invoking the tool.
// A successful tool that happens to return the same text still ran.
func unexecutedToolResult(m *messages.ChatMessage) bool {
	success, known := m.ToolSucceeded()
	return (!known && m.Content == ToolDeniedContent) ||
		(known && !success && m.Content == toolSkippedAfterDecision)
}

// allDenied ignores work skipped behind a denied decision.
func allDenied(toolMsgs []messages.ChatMessage) bool {
	if len(toolMsgs) == 0 {
		return false
	}
	for _, m := range toolMsgs {
		if !unexecutedToolResult(&m) {
			return false
		}
	}
	return true
}

// StripDeniedExchanges removes denied and skipped calls from saved history.
// It drops the tool results and strips matching tool_calls from the assistant
// messages that proposed them. An assistant message left with no content and
// no remaining tool_calls becomes an internal usage record, preserving reported
// counts (or their absence) without retaining any provider replay state.
func StripDeniedExchanges(msgs []messages.ChatMessage) []messages.ChatMessage {
	// Provider IDs may repeat in later batches. New transcripts identify the
	// exact call/result pair; old transcripts retain provider-ID matching.
	key := func(displayID, providerID string) string {
		if displayID != "" {
			return "display:" + displayID
		}
		return "provider:" + providerID
	}
	deniedIDs := map[string]bool{}
	for _, m := range msgs {
		if m.Role == messages.MessageRoleTool && unexecutedToolResult(&m) {
			deniedIDs[key(m.DisplayID(), m.ToolCallID)] = true
		}
	}
	if len(deniedIDs) == 0 {
		return msgs
	}

	out := make([]messages.ChatMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == messages.MessageRoleTool && deniedIDs[key(m.DisplayID(), m.ToolCallID)] {
			continue
		}
		if m.Role == messages.MessageRoleAssistant && len(m.ToolCalls) > 0 {
			remaining := make([]messages.ChatMessageToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				if !deniedIDs[key(tc.DisplayID, tc.ID)] {
					remaining = append(remaining, tc)
				}
			}
			m.ToolCalls = remaining
			if len(remaining) == 0 && m.ModelText() == "" {
				m = m.UsageRecord()
			}
		}
		out = append(out, m)
	}
	return out
}
