package llm

import (
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// WithSandboxContext adds current registry permissions to a request-local copy
// of history. Agent uses it before every projection, never on durable history.
// Hosts inspecting the request can use the same composition after resolving
// skills. The caller's messages and nested content are left untouched.
func WithSandboxContext(history []messages.ChatMessage, registry *tools.ToolRegistry) ([]messages.ChatMessage, error) {
	context, err := registry.SandboxContext()
	if err != nil {
		return history, err
	}
	return withSandboxContext(history, context), nil
}

// withSandboxContext is WithSandboxContext with the permissions resolved.
func withSandboxContext(history []messages.ChatMessage, context string) []messages.ChatMessage {
	return appendSystemContext(history, context)
}

// withSandboxContextInPlace adds resolved sandbox permissions to an
// already-owned request slice without cloning the whole slice.
func withSandboxContextInPlace(out []messages.ChatMessage, context string) []messages.ChatMessage {
	return appendSystemContextInPlace(out, context)
}
