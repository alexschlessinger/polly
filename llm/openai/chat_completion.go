package openai

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
)

// StreamChat runs a streaming Chat Completions call and feeds the response
// into streamCore. OpenAI-compatible providers prepare their own requests,
// then share this response handling so reasoning, tool calls, usage, and
// terminal events stay consistent.
func StreamChat(ctx context.Context, client *Client, params ChatBody, streamCore *streaming.StreamingCore) error {
	streamErr, handleErr := client.streamChatChunks(ctx, params, func(chunk *ChatCompletionChunk) error {
		if err := streamCore.ProcessChunk(chunk); err != nil {
			return err
		}

		if len(chunk.Choices) == 0 {
			return nil
		}
		delta := chunk.Choices[0].Delta
		// Reasoning first: it precedes the answer it produced, and emitting it
		// after would invert that order for anything displaying the stream.
		if reasoning := delta.ReasoningText(); reasoning != "" {
			streamCore.EmitReasoning(reasoning)
		}
		if delta.Content != "" {
			streamCore.EmitContent(delta.Content)
		}
		return nil
	})
	if streamErr != nil {
		slog.Debug("chat_completion_stream_error", "error", streamErr)
		return fmt.Errorf("error during chat completions streaming: %w", streamErr)
	}
	if handleErr != nil {
		return handleErr
	}

	streamCore.CompleteStream()
	return nil
}

// CompleteChat runs a non-streaming Chat Completions call and feeds the
// response into streamCore. See StreamChat.
func CompleteChat(ctx context.Context, client *Client, params ChatBody, streamCore *streaming.StreamingCore) error {
	resp, err := client.CreateChatCompletion(ctx, params)
	if err != nil {
		slog.Debug("chat_completion_failed", "error", err)
		return fmt.Errorf("failed to create chat completion: %w", err)
	}
	// Gateway adapters observe the whole envelope for attribution; the
	// generic adapters ignore it.
	if err := streamCore.ProcessChunk(resp); err != nil {
		return err
	}

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if reasoning := choice.Message.ReasoningText(); reasoning != "" {
			streamCore.EmitReasoning(reasoning)
		}
		if choice.Message.Content != "" {
			streamCore.EmitContent(choice.Message.Content)
		}
		for _, toolCall := range choice.Message.ToolCalls {
			if toolCall.Type != "function" {
				continue
			}
			streamCore.GetState().AddToolCall(messages.ChatMessageToolCall{
				ID:        toolCall.ID,
				Name:      toolCall.Function.Name,
				Arguments: toolCall.Function.Arguments,
			})
		}
		streamCore.SetStopReason(mapChatFinishReason(choice.FinishReason))
	}

	if resp.Usage != nil {
		streamCore.SetTokenUsage(int(resp.Usage.PromptTokens), int(resp.Usage.CompletionTokens))
		streaming.ApplyPromptCacheUsage(streamCore, resp.Usage)
		applyReportedCost(streamCore, resp.Usage.Cost)
	}

	streamCore.Complete()
	return nil
}
