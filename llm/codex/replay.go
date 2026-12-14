package codex

import (
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/messages"
)

// replayScope is the name a reply's reasoning items are recorded under.
// The signed-in route supplies registration/model so encrypted content
// cannot cross account switches, legacy sessions or the API-key route.
func replayScope(model string) string { return "codex/" + model }

// ReplayReasoningItems rebuilds the reasoning items a reply recorded for model
// through this provider, fenced from the same model reached through OpenAI.
func ReplayReasoningItems(msg messages.ChatMessage, model string) []openai.ResponseInputItem {
	return openai.ReplayReasoningItems(msg, replayScope(model))
}

// ReplayReasoningBytes sizes the reasoning items ReplayReasoningItems would
// replay without allocating wire structs.
func ReplayReasoningBytes(msg messages.ChatMessage, model string) int {
	return openai.ReplayReasoningBytes(msg, replayScope(model))
}
