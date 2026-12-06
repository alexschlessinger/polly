package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// answerBlocks returns every answer the run produced, in order: each
// assistant message without tool calls. Swarm settlement can reopen a
// provisional answer with a synthetic user message, so a turn may hold
// several; the coordination messages and tool exchanges between them are not
// answers. A response without a generated transcript falls back to Message.
func AnswerBlocks(resp *llm.AgentResponse) []string {
	if resp == nil {
		return nil
	}
	var blocks []string
	add := func(m messages.ChatMessage) {
		if m.Role == messages.MessageRoleAssistant && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "" {
			blocks = append(blocks, strings.Trim(m.Content, "\r\n"))
		}
	}
	for _, m := range resp.AllMessages {
		add(m)
	}
	if len(blocks) == 0 && resp.Message != nil {
		add(*resp.Message)
	}
	return blocks
}

// answerText joins the answer blocks with a blank line, mirroring the
// separator the streaming path prints between text bursts.
func answerText(resp *llm.AgentResponse) string { return strings.Join(AnswerBlocks(resp), "\n\n") }

// settledAnswer is what a failed one-shot run still prints on stdout: every
// answer the model produced, so a consumer keeps it and reads the failure from
// stderr, or a blocker report naming the session when there is no answer.
func SettledAnswer(resp *llm.AgentResponse, runErr error, session string) string {
	if text := answerText(resp); text != "" {
		return text
	}
	if turnfmt.RetryPauseError(runErr) {
		return "Paused: retry budget exhausted; continue explicitly when ready.\n\nSession: " + session + "\n"
	}
	return "Blocked: " + runErr.Error() + "\n\nSession: " + session + "\n"
}

// externalizeMessageImages replaces prepared base64 image parts with private
// content-addressed references. Artifact storage is authoritative, so a write
// failure is returned instead of silently persisting a second inline format.
func ExternalizeMessageImages(ctx context.Context, msg messages.ChatMessage, store artifacts.Store) (messages.ChatMessage, error) {
	msg = msg.Clone()
	for i, part := range msg.Parts {
		if part.Type != "image_base64" || part.ImageData == "" {
			continue
		}
		if store == nil {
			return messages.ChatMessage{}, fmt.Errorf("artifact store is unavailable")
		}
		// A nonportable part (legacy GIF/BMP bytes, mismatched MIME) must be
		// normalized before its bytes become an immutable artifact: once
		// externalized, the base64-only portability validation never sees it
		// again and hydration would replay the bad MIME to providers forever.
		part, err := messages.PortableImagePart(part)
		if err != nil {
			continue
		}
		if part.Type != "image_base64" {
			msg.Parts[i] = part
			continue
		}
		ref, err := turnui.StoreImagePart(ctx, store, part, part.Reference)
		if err != nil {
			return messages.ChatMessage{}, fmt.Errorf("store image artifact %d: %w", i+1, err)
		}
		msg.Parts[i] = messages.ContentPart{
			Type: "image_artifact", MimeType: ref.MIMEType, FileName: ref.Name, Reference: ref.ImageToken, Artifact: &ref,
		}
	}
	return msg, nil
}

// interruptedTurnMarker records why a partially persisted turn ended. The
// internal role never reaches a provider; hydration uses it to settle the
// turn and label it interrupted instead of leaving it looking abandoned.
func InterruptedTurnMarker(cause error) messages.ChatMessage {
	// StopReason is already persisted on ChatMessage. Keep an explicit cap
	// reason on this display-only marker so hydration need not parse errors.
	reason := messages.StopReason("")
	if llm.IsIterationLimit(cause) {
		reason = messages.StopReasonMaxIterations
	}
	metadata := map[string]any{
		messages.MetadataKeyTurnStatus: messages.TurnStatusInterrupted,
		messages.MetadataKeyError:      cause.Error(),
	}
	if turnfmt.RetryPauseError(cause) {
		metadata[turnfmt.RetryPauseMetadataKey] = true
	}
	return messages.ChatMessage{
		Role: messages.MessageRoleInternal, StopReason: reason, Metadata: metadata,
	}
}

// durableTurnMessages removes provider-protocol denial exchanges while
// retaining their safe display projection. The internal marker is never sent
// to a model; hydration uses it to restore disclosure order and to keep an
// all-denied turn from looking like an incomplete composer draft.
func DurableTurnMessages(generated []messages.ChatMessage) []messages.ChatMessage {
	stripped := llm.StripDeniedExchanges(generated)
	deniedIDs := deniedToolCallIDs(generated)
	allDenied := terminalToolBatchAllDenied(generated)
	displayToolCalls := deniedDisplayToolCalls(generated, deniedIDs)
	if allDenied || displayToolCalls != "" {
		metadata := make(map[string]any)
		if allDenied {
			metadata[messages.MetadataKeyTurnStatus] = messages.TurnStatusToolDenied
		}
		if reasoning, thinking, displayID := deniedDisplayReasoning(generated, deniedIDs); reasoning != "" {
			metadata[messages.MetadataKeyDisplayReasoning] = reasoning
			if displayID != "" {
				// This safe marker replaces the stripped assistant display item.
				metadata[messages.MetadataKeyDisplayID] = displayID
			}
			if thinking > 0 {
				metadata[messages.MetadataKeyThinkingMillis] = int(max(thinking.Milliseconds(), 1))
			}
		}
		if displayToolCalls != "" {
			metadata[messages.MetadataKeyDisplayToolCalls] = displayToolCalls
		}
		stripped = append(stripped, messages.ChatMessage{
			Role:     messages.MessageRoleInternal,
			Metadata: metadata,
		})
	}
	return stripped
}

// durableDisplayToolCall is the safe, UI-only subset needed to restore tool
// disclosure order after denied provider-protocol calls have been stripped.
// Arguments and result bodies are intentionally absent.
type DurableDisplayToolCall struct {
	ID        string `json:"id,omitempty"`
	DisplayID string `json:"display_id,omitempty"`
	Name      string `json:"name"`
	Denied    bool   `json:"denied,omitempty"`
	// Response is the 1-based assistant response containing this batch. It
	// keeps stripped denials in their actual step, without saving arguments.
	Response int `json:"response,omitempty"`
}

func DisplayToolIdentity(providerID, displayID string) string {
	if displayID != "" {
		return "display:" + displayID
	}
	return "provider:" + providerID
}

// deniedToolCallIDs collects the identities of the tool calls in generated whose
// results are user denials.
func deniedToolCallIDs(generated []messages.ChatMessage) map[string]struct{} {
	deniedIDs := make(map[string]struct{})
	for _, msg := range generated {
		if msg.Role == messages.MessageRoleTool && turnui.ToolWasDenied(msg.Content) {
			deniedIDs[DisplayToolIdentity(msg.ToolCallID, msg.DisplayID())] = struct{}{}
		}
	}
	return deniedIDs
}

func deniedDisplayToolCalls(generated []messages.ChatMessage, deniedIDs map[string]struct{}) string {
	if len(deniedIDs) == 0 {
		return ""
	}
	var calls []DurableDisplayToolCall
	response := 0
	for _, msg := range generated {
		if msg.Role != messages.MessageRoleAssistant {
			continue
		}
		response++
		for _, call := range msg.ToolCalls {
			_, denied := deniedIDs[DisplayToolIdentity(call.ID, call.DisplayID)]
			calls = append(calls, DurableDisplayToolCall{ID: call.ID, DisplayID: call.DisplayID, Name: turnui.ToolDisplayName(call.Name), Denied: denied, Response: response})
		}
	}
	if len(calls) == 0 {
		return ""
	}
	encoded, err := json.Marshal(calls)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func DecodeDisplayToolCalls(value any) []DurableDisplayToolCall {
	encoded, ok := value.(string)
	if !ok || encoded == "" {
		return nil
	}
	var calls []DurableDisplayToolCall
	if err := json.Unmarshal([]byte(encoded), &calls); err != nil {
		return nil
	}
	return calls
}

// deniedDisplayReasoning keeps the human-visible reasoning that
// StripDeniedExchanges necessarily drops with a reasoning-only assistant tool
// proposal. Storing it on the internal completion marker avoids both an orphan
// provider message and double-counting it as durable model reasoning. The
// summed thinking time of those stripped messages rides along so the resumed
// disclosure keeps its elapsed label.
func deniedDisplayReasoning(generated []messages.ChatMessage, deniedIDs map[string]struct{}) (string, time.Duration, string) {
	var segments []string
	var thinking time.Duration
	var displayID string
	for _, msg := range generated {
		if msg.Role != messages.MessageRoleAssistant || msg.ModelText() != "" || len(msg.ToolCalls) == 0 {
			continue
		}
		allDenied := true
		for _, call := range msg.ToolCalls {
			if _, denied := deniedIDs[DisplayToolIdentity(call.ID, call.DisplayID)]; !denied {
				allDenied = false
				break
			}
		}
		if allDenied && strings.TrimSpace(msg.Reasoning) != "" {
			if len(segments) == 0 {
				displayID = msg.DisplayID()
			}
			segments = append(segments, msg.Reasoning)
			thinking += msg.ThinkingDuration()
		}
	}
	return strings.Join(segments, "\n"), thinking, displayID
}

func terminalToolBatchAllDenied(generated []messages.ChatMessage) bool {
	proposal := -1
	for i, msg := range generated {
		if msg.Role == messages.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
			proposal = i
		}
	}
	if proposal < 0 {
		return false
	}
	seen := false
	for _, msg := range generated[proposal+1:] {
		if msg.Role != messages.MessageRoleTool {
			continue
		}
		seen = true
		if !turnui.ToolWasDenied(msg.Content) {
			return false
		}
	}
	return seen
}

// persistUserMessageForTurn appends the turn's user message unless a matching
// retry already persisted it.
func PersistUserMessageForTurn(ctx context.Context, session sessions.Session, userMsg messages.ChatMessage, reuseUser bool) error {
	if reuseUser {
		history, err := sessions.HistorySnapshot(ctx, session)
		if err != nil {
			return err
		}
		if HistoryEndsWithEquivalentUserMessage(history, userMsg) {
			return nil
		}
	}
	return session.AddMessage(ctx, userMsg)
}

func HistoryEndsWithEquivalentUserMessage(history []messages.ChatMessage, userMsg messages.ChatMessage) bool {
	for len(history) > 0 && isTurnInputBookkeeping(history[len(history)-1]) {
		history = history[:len(history)-1]
	}
	if len(history) == 0 {
		return false
	}
	return EquivalentUserMessage(history[len(history)-1], userMsg)
}

// isTurnInputBookkeeping identifies suffix records that do not constitute an
// accepted answer or tool progress. Keep them in history for accounting and
// audits, but do not let them duplicate an unchanged restored input. In
// particular, denied-tool display records and compaction markers are barriers.
func isTurnInputBookkeeping(msg messages.ChatMessage) bool {
	if IsTurnAuditOnly(msg) || msg.IsUsageRecord() {
		return true
	}
	if msg.Role != messages.MessageRoleInternal || msg.Content != "" || len(msg.Parts) != 0 || len(msg.ToolCalls) != 0 ||
		msg.Metadata[messages.MetadataKeyTurnStatus] != messages.TurnStatusInterrupted {
		return false
	}
	for key := range msg.Metadata {
		switch key {
		case messages.MetadataKeyTurnStatus, messages.MetadataKeyError, messages.MetadataKeyTurnAudit, turnfmt.RetryPauseMetadataKey:
		default:
			return false
		}
	}
	return true
}

func EquivalentUserMessage(left, right messages.ChatMessage) bool {
	return left.Role == messages.MessageRoleUser &&
		right.Role == messages.MessageRoleUser &&
		left.Content == right.Content &&
		equalContentParts(left.Parts, right.Parts)
}

func equalContentParts(left, right []messages.ContentPart) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		l, r := left[i], right[i]
		lRef, rRef := l.Artifact, r.Artifact
		l.Artifact, r.Artifact = nil, nil
		if l != r {
			return false
		}
		if (lRef == nil) != (rRef == nil) {
			return false
		}
		if lRef != nil && *lRef != *rRef {
			return false
		}
	}
	return true
}

// prepareSessionImageRequest projects the exact history that AddMessage will
// expose to llm.Agent, given the session's current history. Image hydration
// and compaction happen inside the agent, which needs the internal messages:
// the compaction markers decide what requests carry, and the agent leaves
// every internal message out of them. This boundary only avoids duplicating
// an unchanged persisted draft.
func PrepareSessionImageRequest(history []messages.ChatMessage, userMsg messages.ChatMessage, reuseUser bool) ([]messages.ChatMessage, error) {
	if err := messages.ValidateImageMessage(userMsg); err != nil {
		return nil, err
	}
	reusingTerminalUser := reuseUser && HistoryEndsWithEquivalentUserMessage(history, userMsg)
	if !reusingTerminalUser {
		out := make([]messages.ChatMessage, len(history)+1)
		copy(out, history)
		out[len(history)] = userMsg
		history = out
	}
	return messages.NormalizeImages(history), nil
}
