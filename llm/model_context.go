package llm

import (
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
)

// WithModelContext adds the request model's identity to a request-local copy
// of history. Agent uses it before every projection, never on durable history.
// Hosts inspecting the request can use the same composition after resolving
// skills. The caller's messages and nested content are left untouched.
func WithModelContext(history []messages.ChatMessage, model string) []messages.ChatMessage {
	return appendSystemContext(history, modelContextBlock(model))
}

// withModelContextInPlace adds the model identity block to an already-owned
// request slice without cloning the whole slice.
func withModelContextInPlace(out []messages.ChatMessage, model string) []messages.ChatMessage {
	return appendSystemContextInPlace(out, modelContextBlock(model))
}

func modelContextBlock(model string) string {
	model = modelContextName(BareModelName(model))
	if model == "" {
		return ""
	}
	return "<model_context>\nCurrent model: " + model + "\n</model_context>"
}

// appendSystemContext adds block to a fresh copy of history, leaving the
// caller's slice and nested Parts untouched.
func appendSystemContext(history []messages.ChatMessage, block string) []messages.ChatMessage {
	if block == "" {
		return history
	}
	if len(history) > 0 && history[0].Role == messages.MessageRoleSystem {
		return appendSystemContextInPlace(slices.Clone(history), block)
	}
	out := make([]messages.ChatMessage, len(history)+1)
	out[0] = messages.ChatMessage{Role: messages.MessageRoleSystem, Content: block}
	copy(out[1:], history)
	return out
}

// appendSystemContextInPlace appends block to an already-owned request slice,
// mutating out[0] (or shifting into spare capacity) instead of cloning the full
// slice. Nested Parts on out[0] are still cloned before mutation so durable
// history is untouched.
func appendSystemContextInPlace(out []messages.ChatMessage, block string) []messages.ChatMessage {
	if block == "" {
		return out
	}
	if len(out) > 0 && out[0].Role == messages.MessageRoleSystem {
		if len(out[0].Parts) > 0 {
			out[0].Parts = slices.Clone(out[0].Parts)
			promoteMessageContentToTextPart(&out[0])
			out[0].Parts = append(out[0].Parts, messages.ContentPart{Type: "text", Text: "\n\n" + block})
		} else {
			if out[0].Content != "" {
				out[0].Content += "\n\n"
			}
			out[0].Content += block
		}
		return out
	}
	out = append(out, messages.ChatMessage{})
	copy(out[1:], out[:len(out)-1])
	out[0] = messages.ChatMessage{Role: messages.MessageRoleSystem, Content: block}
	return out
}

// modelContextName keeps the model id on one line and out of the block's
// delimiters: the id can come from a flag or the setup form.
func modelContextName(model string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' {
			return -1
		}
		return r
	}, model)
}
