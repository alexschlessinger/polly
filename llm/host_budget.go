package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	// DefaultInlineToolResultTokens is the default threshold above which an
	// Agent stores a tool result as an artifact and shows a bounded preview.
	DefaultInlineToolResultTokens = toolInlineTokenLimit
	// MinToolPageTokens is the minimum token room needed for a tool result
	// page (two preview windows).
	MinToolPageTokens = 2 * toolPreviewTokenLimit
)

type noopArtifactStore struct{}

func (noopArtifactStore) Put(context.Context, artifacts.Blob) (artifacts.Ref, error) {
	return artifacts.Ref{}, errors.New("artifact store disabled")
}

func (noopArtifactStore) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("artifact store disabled")
}

func (noopArtifactStore) RemoveAll(context.Context) error { return nil }

// ContextFloorOptions describes a turn's fixed request overhead: its tool
// registry (and sandbox context), private built-ins, model identity block,
// and system prompt.
type ContextFloorOptions struct {
	Registry      *tools.ToolRegistry
	Builtins      []string
	WithArtifacts bool
	DisableTools  bool
	Model         string
	SystemPrompt  string
}

// EstimateContextFloor computes the exact fixed token overhead an Agent charges
// for a turn with opts (system prompt, model context, sandbox context, offered
// tools, and private built-ins) using the same estimator Agent.Run uses.
func EstimateContextFloor(opts ContextFloorOptions) (int, error) {
	agentCfg := AgentConfig{
		Builtins:     opts.Builtins,
		DisableTools: opts.DisableTools,
	}
	if opts.WithArtifacts {
		agentCfg.ArtifactStore = noopArtifactStore{}
	}
	agent := NewAgent(nil, opts.Registry, agentCfg)
	defer agent.Close()

	var sandboxCtx string
	if agent.tools != nil {
		var err error
		sandboxCtx, err = agent.tools.SandboxContext()
		if err != nil {
			return 0, err
		}
	}

	var toolList []tools.Tool
	if !opts.DisableTools && agent.tools != nil {
		toolList = agent.tools.All()
	}

	var msgs []messages.ChatMessage
	if sys := strings.TrimSpace(opts.SystemPrompt); sys != "" {
		msgs = append(msgs, messages.ChatMessage{Role: messages.MessageRoleSystem, Content: sys})
	}
	msgs = withModelContextInPlace(msgs, opts.Model)
	msgs = withSandboxContextInPlace(msgs, sandboxCtx)

	req := CompletionRequest{
		Model:    opts.Model,
		Messages: msgs,
		Tools:    toolList,
	}
	estimate := messageEstimator(&req)
	total := estimateRequestToolSchemaTokens(&req, nil)
	for i := range msgs {
		total += estimate(msgs[i])
	}
	return total, nil
}

// BoundMessage replaces a message whose estimated token size exceeds maxTokens
// with a UTF-8-safe head/tail preview backed by an artifact stored in store.
// When readable is true, the receipt tells the model how to inspect the full
// content with read_artifact; when false (for turns without recall tools), it
// omits the tool instruction while still attaching the artifact reference for
// later tool-enabled turns.
func BoundMessage(ctx context.Context, store artifacts.Store, msg messages.ChatMessage, maxTokens int, readable bool) (messages.ChatMessage, error) {
	if store == nil || maxTokens <= 0 || EstimateMessageTokens(msg) <= maxTokens {
		return msg, nil
	}
	text := msg.GetContent()
	if text == "" {
		return msg, nil
	}
	ref, err := store.Put(ctx, artifacts.Blob{
		Kind:     artifacts.KindText,
		MIMEType: "text/plain",
		Name:     "message.txt",
		Data:     []byte(text),
	})
	if err != nil {
		return msg, err
	}
	var receipt string
	if readable {
		receipt = fmt.Sprintf("[Full message stored as artifact %s (%d bytes). Use %s with id=%q to read the omitted middle.]",
			ref.ID, ref.Bytes, BuiltinReadArtifact, ref.ID)
	} else {
		receipt = fmt.Sprintf("[Full message stored as artifact %s (%d bytes). Only the start and end are shown here.]",
			ref.ID, ref.Bytes)
	}
	const sep = "\n...\n"
	msg.Parts = append(append([]messages.ContentPart(nil), msg.Parts...), messages.ContentPart{
		Type:     "artifact",
		Artifact: &ref,
		MimeType: ref.MIMEType,
		FileName: ref.Name,
	})
	// Account for per-message framing and the receipt/separator so
	// EstimateMessageTokens(bounded) stays strictly within maxTokens.
	base := msg
	base.Content = sep + "\n" + receipt
	remainingTokens := maxTokens - EstimateMessageTokens(base)
	budgetBytes := remainingTokens * 4
	if budgetBytes <= 0 {
		msg.Content = receipt
	} else {
		head := sliceUTF8Head(text, budgetBytes/2)
		tail := sliceUTF8Tail(text, budgetBytes-len(head))
		msg.Content = head + sep + tail + "\n" + receipt
	}
	return msg, nil
}

func sliceUTF8Head(s string, maxBytes int) string {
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
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// FlattenToolHistory rewrites tool-call and tool-result messages into plain
// text using polly's standard flattenToolExchange format, for requests that
// offer no tools (such as AgentConfig.DisableTools). Flattened tool results
// are marked synthetic so compaction never counts them as real user turns.
// Caller messages are not mutated.
func FlattenToolHistory(msgs []messages.ChatMessage) []messages.ChatMessage {
	needsFlatten := false
	for _, msg := range msgs {
		if len(msg.ToolCalls) > 0 || msg.Role == messages.MessageRoleTool {
			needsFlatten = true
			break
		}
	}
	if !needsFlatten {
		return msgs
	}
	out := cloneMessages(msgs)
	for i := range out {
		flattenToolExchange(&out[i])
	}
	return out
}
