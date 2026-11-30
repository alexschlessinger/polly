package messages

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	"github.com/alexschlessinger/pollytool/tools"
)

// StreamProcessor is a simple processor for message streams from LLMs
// It converts messages into a unified event stream
type StreamProcessor struct{}

// NewStreamProcessor creates a new stream processor
func NewStreamProcessor() *StreamProcessor {
	return &StreamProcessor{}
}

// ProcessMessagesToEvents converts message chunks into events. Cancel ctx when
// abandoning the stream; cancellation releases blocked reads and writes. The
// producer must also honor ctx and close its input when finished.
func (p *StreamProcessor) ProcessMessagesToEvents(ctx context.Context, msgChan <-chan ChatMessage) <-chan *StreamEvent {
	eventChan := make(chan *StreamEvent, 10)

	go func() {
		defer close(eventChan)

		var accumulatedContent strings.Builder
		var textBlocks []AssistantText
		var textBuilders []*strings.Builder
		textIndexes := map[string]int{}
		var accumulatedReasoning strings.Builder
		var toolCalls []ChatMessageToolCall
		var parts []ContentPart
		var lastMessageMetadata map[string]any
		var stopReason StopReason
		var lastUsage usageCounts

		send := func(event *StreamEvent) bool {
			select {
			case <-ctx.Done():
				return false
			case eventChan <- event:
				return true
			}
		}
		received := false
	read:
		for {
			var msg ChatMessage
			select {
			case <-ctx.Done():
				return
			case next, ok := <-msgChan:
				if !ok {
					break read
				}
				msg = next
				received = true
			}
			// Terminal error messages should emit an explicit error event and stop.
			if msg.IsError() {
				err := msg.GetError()
				if err == nil {
					err = fmt.Errorf("unknown stream error")
				}
				if !send(&StreamEvent{Type: EventTypeError, Error: err}) {
					return
				}
				return
			}

			// Capture stop reason if set (usually on the final message)
			if msg.StopReason != "" {
				stopReason = msg.StopReason
			}
			// If there's reasoning, accumulate it and emit as reasoning event
			if msg.Reasoning != "" {
				accumulatedReasoning.WriteString(msg.Reasoning)
				if !send(&StreamEvent{
					Type:    EventTypeReasoning,
					Content: msg.Reasoning,
				}) {
					return
				}
			}

			// If there's content, emit it as a content event
			// This ensures content is always available for streaming
			if msg.Content != "" {
				accumulatedContent.WriteString(msg.Content)
				if !send(&StreamEvent{
					Type:    EventTypeContent,
					Content: msg.Content,
				}) {
					return
				}
			}

			for _, block := range msg.TextBlocks {
				index, exists := textIndexes[block.ID]
				if !exists {
					index = len(textBlocks)
					textIndexes[block.ID] = index
					textBlocks = append(textBlocks, AssistantText{ID: block.ID, Phase: block.Phase})
					textBuilders = append(textBuilders, new(strings.Builder))
				}
				textBuilders[index].WriteString(block.Text)
				kind := EventTypeContent
				content := block.Text
				if block.Phase == PhaseCommentary {
					kind = EventTypeCommentary
				} else if content != "" {
					if !exists && accumulatedContent.Len() > 0 {
						content = "\n\n" + content
					}
					accumulatedContent.WriteString(content)
				}
				if !send(&StreamEvent{Type: kind, Content: content, Text: &block, TextStart: !exists}) {
					return
				}
			}

			parts = append(parts, msg.Parts...)

			// Merge metadata across chunks so earlier keys survive later updates.
			if len(msg.Metadata) > 0 {
				if lastMessageMetadata == nil {
					lastMessageMetadata = make(map[string]any, len(msg.Metadata))
				}
				maps.Copy(lastMessageMetadata, msg.Metadata)
				if usage, ok := messageUsage(&ChatMessage{Metadata: lastMessageMetadata}); ok && usage != lastUsage {
					lastUsage = usage
					if !send(&StreamEvent{
						Type:             EventTypeUsage,
						InputTokens:      usage.input,
						OutputTokens:     usage.output,
						CacheReadTokens:  usage.cacheRead,
						CacheWriteTokens: usage.cacheWrite,
						CostUSD:          usage.cost,
						CostReported:     usage.costReported,
					}) {
						return
					}
				}
			}

			// If this message has tool calls, keep them for the complete event
			if len(msg.ToolCalls) > 0 {
				toolCalls = msg.ToolCalls

				// Emit individual tool call events
				for _, toolCall := range msg.ToolCalls {
					var args map[string]any
					if err := json.Unmarshal([]byte(toolCall.Arguments), &args); err != nil {
						slog.Warn("processor_tool_call_parse_failed", "error", err)
						continue
					}
					if !send(&StreamEvent{
						Type: EventTypeToolCall,
						ToolCall: &tools.ToolCall{
							ID:   toolCall.ID,
							Name: toolCall.Name,
							Args: args,
						},
					}) {
						return
					}
				}
			}
		}

		if !received {
			return
		}

		for i := range textBlocks {
			textBlocks[i].Text = textBuilders[i].String()
		}

		// At the end, emit a complete event with the full message
		// For history purposes, we need the complete content, but streaming clients
		// should ignore this to avoid duplication
		slog.Debug("processor_event_type_complete_created",
			"accumulated_content_len", accumulatedContent.Len(),
			"accumulated_reasoning_len", accumulatedReasoning.Len(),
			"num_tools", len(toolCalls),
			"stop_reason", stopReason,
		)

		if !send(&StreamEvent{
			Type: EventTypeComplete,
			Message: &ChatMessage{
				Role:       MessageRoleAssistant,
				Content:    accumulatedContent.String(),
				TextBlocks: textBlocks,
				Reasoning:  accumulatedReasoning.String(),
				Parts:      parts,
				ToolCalls:  toolCalls,
				Metadata:   lastMessageMetadata,
				StopReason: stopReason,
			},
		}) {
			return
		}
	}()

	return eventChan
}

// usageCounts is one message's reported token usage.
type usageCounts struct {
	input, output, cacheRead, cacheWrite int
	cost                                 float64
	costReported                         bool
}

// messageUsage returns the usage a message reports, and whether it reports
// any token counts at all.
func messageUsage(msg *ChatMessage) (usageCounts, bool) {
	_, hasIn := msg.Metadata[MetadataKeyInputTokens]
	_, hasOut := msg.Metadata[MetadataKeyOutputTokens]
	if !hasIn && !hasOut {
		return usageCounts{}, false
	}
	cost, costReported := msg.GetReportedCost()
	return usageCounts{
		input:        msg.GetInputTokens(),
		output:       msg.GetOutputTokens(),
		cacheRead:    msg.GetCacheReadInputTokens(),
		cacheWrite:   msg.GetCacheWriteInputTokens(),
		cost:         cost,
		costReported: costReported,
	}, true
}
