package llm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	toolInlineTokenLimit  = 10_000
	toolPreviewTokenLimit = 500
)

// ProjectionStats describes a request as it was sent, without changing the
// complete durable transcript returned by Agent.Run.
type ProjectionStats struct {
	EstimatedTokens int
	// RequestEstimatedTokens includes tool-schema overhead and therefore
	// estimates the complete provider input, not just projected messages.
	RequestEstimatedTokens int
	// CountedTokens is the request's size in the provider's count where one
	// covers it: the input the last response reported, moved by how far this
	// request's estimate is from the estimate of the request that response
	// answered. Compaction retires the removed input's share of calibration;
	// a mismatch with its recorded model, endpoint or projection settings
	// invalidates it. It is RequestEstimatedTokens when no reported count
	// covers the request.
	// Compaction is triggered by it. The agent sets it, and Counted, which
	// reports whether a provider's count covers it.
	CountedTokens  int
	Counted        bool
	HydratedImages int
	// Budget and MaxTokens are the input budget the request was sized
	// against, 0 for unlimited, and the output limit it asked for, 0 for the
	// provider's default, as the agent applied them: clamped to the model's
	// window (Window, 0 when unknown) and to what a provider's rejection
	// showed, which Learned reports.
	Budget, MaxTokens int
	Window            int
	Learned           bool
}

// ContextLimitError means a request does not fit its context budget even
// after compaction: its system prompt, tool schemas and the turn compaction
// keeps are too large.
type ContextLimitError struct {
	EstimatedTokens int
	Limit           int
}

func (e *ContextLimitError) Error() string {
	return fmt.Sprintf("request needs about %d tokens, exceeding the %d-token context budget", e.EstimatedTokens, e.Limit)
}

// projectionTools is what requests need to know about the agent's tools:
// whether the transcript can be read back, and which tools' results are
// recall results whose cleared form is a stub telling the model to re-call.
type projectionTools struct {
	transcriptReadable bool
	recall             recallStubs
	// notes keeps cleared notes as they are made, for a run's later
	// requests; nil keeps none (see clearedNote).
	notes map[clearedKey]string
}

// clearedKey is what a cleared note, less its media descriptors, depends
// on: the result's content, and whether the note may recommend
// read_transcript.
type clearedKey struct {
	content  string
	readable bool
}

func projectionToolsFor(list []tools.Tool) projectionTools {
	return projectionTools{
		recall: recallStubsFor(list),
		transcriptReadable: slices.ContainsFunc(list, func(tool tools.Tool) bool {
			return tool.GetName() == BuiltinReadTranscript
		}),
	}
}

// recallStubs maps a recall tool's name to the stub its cleared result
// becomes. A nil map marks no tool as recall.
type recallStubs map[string]string

func (r recallStubs) stub(name string) (string, bool) {
	stub, ok := r[name]
	return stub, ok
}

// recallStubsFor collects the recall stubs of the tools that declare one.
func recallStubsFor(list []tools.Tool) recallStubs {
	var stubs recallStubs
	for _, tool := range list {
		if stub, ok := tools.RecallStub(tool); ok {
			if stubs == nil {
				stubs = make(recallStubs)
			}
			stubs[tool.GetName()] = stub
		}
	}
	return stubs
}

// projectCompletionRequest resolves req's history into what one provider
// call carries: skills resolved, internal messages dropped, the images the
// latest exchange selects hydrated from the store, and artifact references
// stripped. It shrinks nothing; compaction keeps requests within budget. A
// nil state projects once without cross-request reuse.
func projectCompletionRequest(ctx context.Context, req *CompletionRequest, store artifacts.Store, state *runState) ([]messages.ChatMessage, ProjectionStats, error) {
	return projectCompletionRequestOwned(ctx, req, store, state, false)
}

// validateImageProjection runs the deterministic image-selection phase of the
// provider projection over the given history without reading any artifact
// bytes. It reports the errors a subsequent Agent.Run would hit regardless of
// store state — unresolvable or ambiguous image references and the aggregate
// request caps — so callers can reject a prompt before durably persisting it.
func validateImageProjection(history []messages.ChatMessage) error {
	return imgproj.Validate(history)
}

func projectCompletionRequestOwned(ctx context.Context, req *CompletionRequest, store artifacts.Store, state *runState, owned bool) ([]messages.ChatMessage, ProjectionStats, error) {
	images := &imgproj.Cache{}
	var shape *requestShapeCache
	var scope projectionScope
	if state != nil {
		images, shape, scope = state.images, state.shape, state.scope
	}
	history := req.Messages
	if req.HasSkills() {
		history = req.ResolvedMessages()
		owned = true
	}
	visible := messages.ModelVisible(history)
	if isFreshSlice(history, visible) {
		owned = true
	}
	// Own the message slice on first mutation; transformations copy nested
	// slices only when changing them. Durable strings and untouched containers
	// are shared. Image selection reports what validateImageProjection would.
	projected, hydrated, owned, err := imgproj.Project(ctx, visible, store, images, owned)
	if err != nil {
		return nil, ProjectionStats{}, err
	}
	stats := ProjectionStats{HydratedImages: hydrated}
	estimate := scope.messageEstimator(req)
	stats.EstimatedTokens = estimateMessagesTokens(estimate, projected)
	stats.RequestEstimatedTokens = stats.EstimatedTokens + estimateRequestToolSchemaTokens(req, shape)
	return stripArtifactParts(projected, owned), stats, nil
}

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

func isFreshSlice[T any](before, after []T) bool {
	return len(after) > 0 && (len(before) == 0 || &after[0] != &before[0])
}

func estimateMessagesTokens(estimate func(messages.ChatMessage) int, msgs []messages.ChatMessage) int {
	total := 0
	for i := range msgs {
		total += estimate(msgs[i])
	}
	return total
}

func syntheticUserMessage(content string, parts ...messages.ContentPart) messages.ChatMessage {
	return messages.ChatMessage{
		Role:     messages.MessageRoleUser,
		Content:  content,
		Parts:    parts,
		Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true},
	}
}

// lastIndex returns the index of the last message satisfying pred, or -1.
func lastIndex(history []messages.ChatMessage, pred func(messages.ChatMessage) bool) int {
	for i := len(history) - 1; i >= 0; i-- {
		if pred(history[i]) {
			return i
		}
	}
	return -1
}

func isAssistant(msg messages.ChatMessage) bool { return msg.Role == messages.MessageRoleAssistant }

func isRealUser(msg messages.ChatMessage) bool {
	if msg.Role != messages.MessageRoleUser {
		return false
	}
	synthetic, _ := msg.Metadata[messages.MetadataKeyAgentSynthetic].(bool)
	return !synthetic
}

func isArtifactPart(part messages.ContentPart) bool {
	return part.Artifact != nil || part.Type == "artifact" || part.Type == "image_artifact" || part.Type == "file"
}

// stripArtifactParts drops artifact-backed parts, giving only the messages it
// changes their own part slice and copying history first when not already owned.
func stripArtifactParts(history []messages.ChatMessage, owned bool) []messages.ChatMessage {
	for i := range history {
		if len(history[i].Parts) == 0 {
			continue
		}
		if slices.ContainsFunc(history[i].Parts, isArtifactPart) {
			if !owned {
				history = slices.Clone(history)
				owned = true
			}
			history[i].Parts = slices.DeleteFunc(slices.Clone(history[i].Parts), isArtifactPart)
		}
	}
	return history
}

func cloneMessages(history []messages.ChatMessage) []messages.ChatMessage {
	out := make([]messages.ChatMessage, len(history))
	for i, msg := range history {
		out[i] = msg.Clone()
	}
	return out
}

func promoteMessageContentToTextPart(msg *messages.ChatMessage) {
	if msg == nil || msg.Content == "" {
		return
	}
	msg.Parts = append([]messages.ContentPart{{Type: "text", Text: msg.Content}}, msg.Parts...)
	msg.Content = ""
}

func sliceUTF8Head(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func sliceUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
