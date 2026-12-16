package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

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
	estimate := projectionScope{}.messageEstimator(&req)
	return estimateRequestToolSchemaTokens(&req, nil) + estimateMessagesTokens(estimate, msgs), nil
}

// BoundMessage replaces a message whose estimated token size exceeds maxTokens
// with a UTF-8-safe head/tail preview backed by an artifact stored in store.
// Original text parts are replaced while non-text parts (images, files, prior
// artifacts) are preserved. When readable is true, the receipt tells the model
// how to inspect the full content with read_artifact; when false (for turns
// without recall tools), it omits the tool instruction while still attaching
// the artifact reference for later tool-enabled turns. Returns an error without
// writing to store if maxTokens is too small to hold even the artifact receipt.
func BoundMessage(ctx context.Context, store artifacts.Store, msg messages.ChatMessage, maxTokens int, readable bool) (messages.ChatMessage, error) {
	if store == nil || maxTokens <= 0 || EstimateMessageTokens(msg) <= maxTokens {
		return msg, nil
	}
	bounded := msg
	bounded.FlattenAssistantText()

	var textBuf strings.Builder
	if bounded.Content != "" {
		textBuf.WriteString(bounded.Content)
	}
	hadTextPart := false
	hasNonArtifactPart := false
	nonTextParts := make([]messages.ContentPart, 0, len(bounded.Parts))
	for _, part := range bounded.Parts {
		if part.Type == "text" {
			hadTextPart = true
			if part.Text != "" {
				if textBuf.Len() > 0 {
					textBuf.WriteByte('\n')
				}
				textBuf.WriteString(part.Text)
			}
			continue
		}
		if part.Type != "artifact" {
			hasNonArtifactPart = true
		}
		nonTextParts = append(nonTextParts, part)
	}
	text := textBuf.String()
	if text == "" {
		return msg, nil
	}

	blob := artifacts.Blob{
		Kind:     artifacts.KindText,
		MIMEType: "text/plain",
		Name:     "message.txt",
		Data:     []byte(text),
	}
	useTextPart := hadTextPart || hasNonArtifactPart
	buildBounded := func(ref artifacts.Ref) (messages.ChatMessage, error) {
		var receipt string
		if readable {
			receipt = fmt.Sprintf("[Full message stored as artifact %s (%d bytes). Use %s with id=%q to read the omitted middle.]",
				ref.ID, ref.Bytes, BuiltinReadArtifact, ref.ID)
		} else {
			receipt = fmt.Sprintf("[Full message stored as artifact %s (%d bytes). Only the start and end are shown here.]",
				ref.ID, ref.Bytes)
		}
		artifactPart := messages.ContentPart{
			Type:     "artifact",
			Artifact: &ref,
			MimeType: ref.MIMEType,
			FileName: ref.Name,
		}
		withText := func(s string) messages.ChatMessage {
			out := bounded
			if useTextPart {
				out.Content = ""
				parts := make([]messages.ContentPart, 0, len(nonTextParts)+2)
				parts = append(parts, messages.ContentPart{Type: "text", Text: s})
				parts = append(parts, nonTextParts...)
				parts = append(parts, artifactPart)
				out.Parts = parts
			} else {
				out.Content = s
				parts := make([]messages.ContentPart, 0, len(nonTextParts)+1)
				parts = append(parts, nonTextParts...)
				parts = append(parts, artifactPart)
				out.Parts = parts
			}
			return out
		}

		receiptOnly := withText(receipt)
		if receiptTokens := EstimateMessageTokens(receiptOnly); receiptTokens > maxTokens {
			return msg, fmt.Errorf("message budget %d tokens cannot fit artifact receipt (%d tokens)", maxTokens, receiptTokens)
		}

		const sep = "\n...\n"
		baseTokens := EstimateMessageTokens(withText(sep + "\n" + receipt))
		budgetBytes := (maxTokens - baseTokens) * 4
		if budgetBytes <= 0 {
			return receiptOnly, nil
		}
		// Many tiny text parts can inflate per-part ceiling estimates even when
		// the joined text fits whole alongside the receipt; never slice when
		// head and tail would overlap and duplicate middle bytes.
		if budgetBytes >= len(text) {
			if whole := withText(text + "\n" + receipt); EstimateMessageTokens(whole) <= maxTokens {
				return whole, nil
			}
			budgetBytes = max(0, len(text)-1)
			if budgetBytes == 0 {
				return receiptOnly, nil
			}
		}
		head := sliceUTF8Head(text, budgetBytes/2)
		tail := sliceUTF8Tail(text, budgetBytes-len(head))
		candidate := withText(head + sep + tail + "\n" + receipt)
		// Guard against rounding up by 1 token at boundary byte counts.
		for EstimateMessageTokens(candidate) > maxTokens && budgetBytes > 0 {
			budgetBytes = max(0, budgetBytes-4)
			if budgetBytes == 0 {
				return receiptOnly, nil
			}
			head = sliceUTF8Head(text, budgetBytes/2)
			tail = sliceUTF8Tail(text, budgetBytes-len(head))
			candidate = withText(head + sep + tail + "\n" + receipt)
		}
		return candidate, nil
	}

	// Pre-flight with deterministic RefForBlob so an impossibly tight budget
	// fails cleanly without leaving an orphaned blob in store.
	preflightRef := artifacts.RefForBlob(blob)
	preflightMsg, err := buildBounded(preflightRef)
	if err != nil {
		return msg, err
	}
	ref, err := store.Put(ctx, blob)
	if err != nil {
		return msg, err
	}
	if ref == preflightRef {
		return preflightMsg, nil
	}
	return buildBounded(ref)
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
