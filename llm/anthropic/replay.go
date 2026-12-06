package anthropic

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
)

// ReplayThinkingBlocks restores the signed or redacted thinking blocks that
// requests replay from an assistant message. A signed block is replayed
// whatever its text: the API returns blocks that have a signature and no
// text, and each later block's signature records the one before it, so
// leaving one out invalidates the rest. Unsigned thinking is not replayable.
// A request also leaves out the blocks the API has refused (see
// thinkingResetKey) or left out itself (see thinkingDroppedKey), which later
// replies in the transcript record, not msg.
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

// ReplayThinkingBytes sizes the thinking blocks ReplayThinkingBlocks would
// rebuild without allocating ContentBlock structs.
func ReplayThinkingBytes(msg messages.ChatMessage) int {
	if msg.Role != messages.MessageRoleAssistant || msg.Metadata == nil {
		return 0
	}
	n := 0
	contract.ForEachMetadataMap(msg.Metadata[ThinkingBlocksKey], func(block map[string]any) {
		blockType, _ := block["type"].(string)
		switch blockType {
		case "thinking":
			signature, _ := block["signature"].(string)
			if signature != "" {
				thinking, _ := block["thinking"].(string)
				n += len(thinking) + len(signature) + 48
			}
		case "redacted_thinking":
			if data, _ := block["data"].(string); data != "" {
				n += len(data) + 48
			}
		}
	})
	return n
}

// thinkingBlockID names a signed or redacted thinking block by a digest of
// the opaque payload the API issued it with. Unlike the block's place in a
// request, it is the same in every view of the transcript.
func thinkingBlockID(block *ContentBlock) string {
	if block.Type == "redacted_thinking" {
		return shortDigest([]byte(block.Data))
	}
	return shortDigest([]byte(block.Signature))
}

// systemAndToolsID is a digest of the system prompt and tools that params
// carries. With the messages before it, they are what the API checks a
// replayed thinking block against. Unlike those messages, a conversation can
// carry others for a while and then these again, as it does when its model
// changes and changes back: the system prompt names the model.
func systemAndToolsID(params *MessageRequest) string {
	system := make([]string, len(params.System))
	for i, block := range params.System {
		system[i] = block.Text
	}
	// The API takes the tools as a set, whatever their order.
	tools := make([]string, len(params.Tools))
	for i, tool := range params.Tools {
		encoded, _ := json.Marshal(tool)
		tools[i] = string(encoded)
	}
	slices.Sort(tools)
	encoded, _ := json.Marshal([][]string{system, tools})
	return shortDigest(encoded)
}

// shortDigest names value in the 16 characters a transcript can afford to
// store for every block it lists.
func shortDigest(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:8])
}

// The fields of the record a reply carries under thinkingDroppedKey.
const (
	// droppedUnderField is the systemAndToolsID of the request that the
	// blocks were left out of.
	droppedUnderField = "system_and_tools"
	// droppedBlocksField lists those blocks, each by its thinkingBlockID.
	droppedBlocksField = "blocks"
)

// droppedThinking returns the IDs of the thinking blocks that the replies in
// msgs record the API left out of a request with the system prompt and tools
// of params, or nil when they record none. A request for params leaves those
// blocks out. A record made under another system prompt or other tools says
// nothing about it: a block that did not match those can match these.
func droppedThinking(msgs []messages.ChatMessage, params *MessageRequest) map[string]bool {
	var dropped map[string]bool
	under := ""
	for _, msg := range msgs {
		record, _ := msg.Metadata[thinkingDroppedKey].(map[string]any)
		if record == nil || msg.Role != messages.MessageRoleAssistant {
			continue
		}
		if under == "" {
			// Only a transcript that holds a record pays for the digest.
			under = systemAndToolsID(params)
		}
		if record[droppedUnderField] != under {
			continue
		}
		for _, id := range metadataStrings(record[droppedBlocksField]) {
			if dropped == nil {
				dropped = make(map[string]bool)
			}
			dropped[id] = true
		}
	}
	return dropped
}

// metadataStrings decodes a metadata value that holds a list of strings: the
// provider stores []string in-process, and a JSON session reload brings the
// same value back as []any.
func metadataStrings(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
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
