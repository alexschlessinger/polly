package anthropic

import (
	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
)

// ReplayThinkingBlocks restores the signed or redacted thinking blocks that
// requests replay from an assistant message. A signed block is replayed
// whatever its text: the API returns blocks that have a signature and no
// text, and each later block's signature records the one before it, so
// leaving one out invalidates the rest. Unsigned thinking is not replayable.
// A request also leaves out a message's blocks once the API has refused them
// (see thinkingResetKey), which the transcript records, not msg.
func ReplayThinkingBlocks(msg messages.ChatMessage) []*ContentBlock {
	if msg.Role != messages.MessageRoleAssistant {
		return nil
	}
	var blocks []*ContentBlock
	for _, block := range contract.MetadataMapList(msg.Metadata[ThinkingBlocksKey]) {
		blockType, _ := block["type"].(string)
		switch blockType {
		case "thinking":
			thinking, _ := block["thinking"].(string)
			signature, _ := block["signature"].(string)
			if signature != "" {
				blocks = append(blocks, &ContentBlock{
					Type: "thinking", Thinking: &thinking, Signature: signature,
				})
			}
		case "redacted_thinking":
			if data, _ := block["data"].(string); data != "" {
				blocks = append(blocks, &ContentBlock{Type: "redacted_thinking", Data: data})
			}
		}
	}
	return blocks
}

// thinkingResetIndex returns the index of the latest reply in msgs that
// carries thinkingResetKey, or 0 when none does. Requests replay thinking
// from that message on.
func thinkingResetIndex(msgs []messages.ChatMessage) int {
	for i := len(msgs) - 1; i > 0; i-- {
		if reset, _ := msgs[i].Metadata[thinkingResetKey].(bool); reset && msgs[i].Role == messages.MessageRoleAssistant {
			return i
		}
	}
	return 0
}
