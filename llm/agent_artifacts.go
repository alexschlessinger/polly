package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

func (a *Agent) toolOutputMessage(ctx context.Context, tc messages.ChatMessageToolCall, output tools.ToolOutput, inline int) (messages.ChatMessage, error) {
	msg := toolResultMessage(tc, output.Text)
	if output.Data != nil {
		// Keep typed data durable without feeding a second copy into model
		// text. JSON round-tripping severs caller-owned mutable containers.
		data, err := json.Marshal(output.Data)
		if err != nil {
			return messages.ChatMessage{}, fmt.Errorf("encode structured tool data: %w", err)
		}
		var value any
		if err = json.Unmarshal(data, &value); err != nil {
			return messages.ChatMessage{}, err
		}
		msg.Metadata = map[string]any{"tool_data": value}
		setDisplayID(&msg, tc.DisplayID)
	}
	var textArtifact *artifacts.Ref
	var textBytes []byte
	if a.artifactStore != nil && output.Text != "" && estimatedStringTokens(output.Text) > inline && !a.isRecallTool(tc.Name) {
		textBytes = []byte(output.Text)
		ref, err := a.artifactStore.Put(ctx, artifacts.Blob{Kind: artifacts.KindText, MIMEType: "text/plain", Name: toolArtifactName(msg), Data: textBytes})
		if err != nil {
			return messages.ChatMessage{}, fmt.Errorf("store text artifact for tool %q: %w", tc.Name, err)
		}
		msg.Parts = append(msg.Parts, messages.ContentPart{Type: "artifact", Artifact: &ref})
		textArtifact = &ref
	}
	var mediaNotes strings.Builder
	appendNote := func(note string) {
		if mediaNotes.Len() == 0 {
			mediaNotes.WriteString(strings.TrimSpace(msg.Content))
		}
		if mediaNotes.Len() > 0 {
			mediaNotes.WriteByte('\n')
		}
		mediaNotes.WriteString(note)
	}
	for _, media := range output.Media {
		kind := artifacts.KindBinary
		partType := "artifact"
		mimeLower := strings.ToLower(media.MIMEType)
		if strings.HasPrefix(mimeLower, "image/") {
			kind = artifacts.KindImage
			partType = "image_artifact"
		} else if (strings.HasPrefix(mimeLower, "text/") || mimeLower == "application/json") && utf8.Valid(media.Data) {
			kind = artifacts.KindText
		}
		if a.artifactStore != nil {
			ref, err := a.artifactStore.Put(ctx, artifacts.Blob{Kind: kind, MIMEType: media.MIMEType, Name: media.Name, Reference: media.Reference, Data: media.Data})
			if err != nil {
				return messages.ChatMessage{}, fmt.Errorf("store %s artifact %q for tool %q: %w", kind, media.Name, tc.Name, err)
			}
			msg.Parts = append(msg.Parts, messages.ContentPart{Type: partType, Artifact: &ref, MimeType: ref.MIMEType, FileName: ref.Name, Reference: ref.ImageToken})
			if textArtifact == nil {
				descriptor := artifactMediaDescriptor(ref)
				if kind == artifacts.KindText {
					descriptor = artifactReceipt(ref)
				}
				appendNote(descriptor)
			}
			continue
		}
		if kind == artifacts.KindImage {
			msg.Parts = append(msg.Parts, messages.ContentPart{Type: "image_base64", ImageData: base64.StdEncoding.EncodeToString(media.Data), MimeType: media.MIMEType, FileName: media.Name})
		} else {
			msg.Parts = append(msg.Parts, messages.ContentPart{Type: "file", Text: base64.StdEncoding.EncodeToString(media.Data), MimeType: media.MIMEType, FileName: media.Name})
			appendNote(fmt.Sprintf("[binary media %s (%s), %d bytes; payload retained outside model text]", media.Name, media.MIMEType, len(media.Data)))
		}
	}
	if textArtifact != nil {
		head, tail := previewWindows(textBytes)
		msg.Content = artifactPreviewWithDescriptors(*textArtifact, head, tail, msg)
	} else if mediaNotes.Len() > 0 {
		msg.Content = strings.TrimSpace(mediaNotes.String())
	}
	return msg, nil
}

func (a *Agent) indexArtifactMessages(history []messages.ChatMessage) {
	a.artifactMu.Lock()
	defer a.artifactMu.Unlock()
	a.indexArtifactMessagesLocked(history)
}

func (a *Agent) indexArtifactMessagesLocked(history []messages.ChatMessage) {
	for _, msg := range history {
		if msg.Role == messages.MessageRoleInternal {
			continue
		}
		for _, part := range msg.Parts {
			if part.Artifact != nil {
				a.indexArtifactLocked(*part.Artifact)
			}
		}
	}
}

// resetArtifactIndex scopes read_artifact authorization to the transcript
// supplied for this run. An Agent can outlive /reset, but references from the
// cleared conversation must not remain authorized merely because a prior run
// indexed them.
func (a *Agent) resetArtifactIndex(history []messages.ChatMessage) {
	a.artifactMu.Lock()
	defer a.artifactMu.Unlock()
	a.artifactRefs = make(map[string]artifacts.Ref)
	a.artifactOrder = nil
	a.indexArtifactMessagesLocked(history)
}

func (a *Agent) indexArtifact(ref artifacts.Ref) {
	a.artifactMu.Lock()
	defer a.artifactMu.Unlock()
	a.indexArtifactLocked(ref)
}

func (a *Agent) indexArtifactLocked(ref artifacts.Ref) {
	if !artifacts.ValidID(ref.ID) {
		return
	}
	current, exists := a.artifactRefs[ref.ID]
	if !exists {
		a.artifactOrder = append(a.artifactOrder, ref.ID)
	}
	if !exists || artifactKindPriority(ref.Kind) > artifactKindPriority(current.Kind) {
		a.artifactRefs[ref.ID] = ref
	}
}

// listArtifactPage copies only the requested refs in first-reference order.
// The total and page share a read lock so discovery/upgrades cannot split them.
func (a *Agent) listArtifactPage(offset, limit int) ([]artifacts.Ref, int) {
	a.artifactMu.RLock()
	defer a.artifactMu.RUnlock()
	total := len(a.artifactOrder)
	if offset < 1 || offset > total || limit <= 0 {
		return nil, total
	}
	start := offset - 1
	end := start + min(limit, total-start)
	refs := make([]artifacts.Ref, 0, end-start)
	for _, id := range a.artifactOrder[start:end] {
		refs = append(refs, a.artifactRefs[id])
	}
	return refs, total
}

func artifactKindPriority(kind artifacts.Kind) int {
	switch kind {
	case artifacts.KindText:
		return 3
	case artifacts.KindImage:
		return 2
	case artifacts.KindBinary:
		return 1
	default:
		return 0
	}
}

func (a *Agent) lookupArtifact(id string) (artifacts.Ref, bool) {
	a.artifactMu.RLock()
	ref, ok := a.artifactRefs[id]
	a.artifactMu.RUnlock()
	return ref, ok
}

// previewWindows bounds the head and tail slices fed to artifactPreview, which
// trims them to the token budget on UTF-8-safe boundaries.
func previewWindows(data []byte) ([]byte, []byte) {
	window := min(len(data), toolPreviewTokenLimit*4)
	return data[:window], data[len(data)-window:]
}

func textArtifactRef(msg messages.ChatMessage) *artifacts.Ref {
	for _, part := range msg.Parts {
		if part.Artifact != nil && part.Artifact.Kind == artifacts.KindText {
			return new(*part.Artifact)
		}
	}
	return nil
}

// artifactReceipt stands for tool output stored as an artifact: its id and
// counts, and where to read it.
func artifactReceipt(ref artifacts.Ref) string {
	return fmt.Sprintf("[tool output stored as artifact %s; %d bytes; %d lines. Use read_artifact to inspect it.]", ref.ID, ref.Bytes, ref.Lines)
}

func artifactMediaDescriptor(ref artifacts.Ref) string {
	switch ref.Kind {
	case artifacts.KindImage:
		if token := sanitizeArtifactDescriptor(ref.ImageToken); token != "" {
			return fmt.Sprintf("[image artifact %s; reference %s; %d bytes]", ref.ID, token, ref.Bytes)
		}
		return fmt.Sprintf("[image artifact %s; %d bytes]", ref.ID, ref.Bytes)
	case artifacts.KindBinary:
		return fmt.Sprintf("[binary artifact %s; %s; %d bytes; payload not inserted]", ref.ID, sanitizeArtifactDescriptor(ref.MIMEType), ref.Bytes)
	default:
		return ""
	}
}

func sanitizeArtifactDescriptor(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	return sliceUTF8Head(value, 256)
}

// appendArtifactDescriptors appends msg's media descriptors to content,
// space-separated, leaving out the text artifact excludedID.
func appendArtifactDescriptors(content string, msg messages.ChatMessage, excludedID string) string {
	descriptors := artifactDescriptors(msg, excludedID)
	if len(descriptors) == 0 {
		return content
	}
	return strings.TrimSpace(content + " " + strings.Join(descriptors, " "))
}

func artifactDescriptors(msg messages.ChatMessage, excludedID string) []string {
	if len(msg.Parts) == 0 {
		return nil
	}
	var descriptors []string
	var seen map[string]bool
	for _, part := range msg.Parts {
		if part.Artifact == nil || (part.Artifact.Kind == artifacts.KindText && part.Artifact.ID == excludedID) {
			continue
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		key := string(part.Artifact.Kind) + "\x00" + part.Artifact.ID + "\x00" + part.Artifact.ImageToken
		if seen[key] {
			continue
		}
		seen[key] = true
		if descriptor := artifactMediaDescriptor(*part.Artifact); descriptor != "" {
			descriptors = append(descriptors, descriptor)
		}
	}
	return descriptors
}

func artifactPreviewWithDescriptors(ref artifacts.Ref, headData, tailData []byte, msg messages.ChatMessage) string {
	const maxBytes = toolPreviewTokenLimit * 4
	descriptorText := boundedArtifactDescriptors(artifactDescriptors(msg, ref.ID), maxBytes/3)
	previewBudget := maxBytes
	if descriptorText != "" {
		previewBudget -= len(descriptorText) + 1
	}
	preview := artifactPreview(ref, headData, tailData, previewBudget)
	if descriptorText == "" {
		return preview
	}
	return preview + "\n" + descriptorText
}

func boundedArtifactDescriptors(descriptors []string, limit int) string {
	const marker = "[additional media descriptors omitted]"
	var out strings.Builder
	for i, descriptor := range descriptors {
		separator := 0
		if out.Len() > 0 {
			separator = 1
		}
		if out.Len()+separator+len(descriptor) > limit {
			if out.Len() > 0 && out.Len()+1+len(marker) <= limit {
				out.WriteByte('\n')
			}
			if out.Len()+len(marker) <= limit {
				out.WriteString(marker)
			}
			break
		}
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(descriptor)
	}
	return out.String()
}

func artifactPreview(ref artifacts.Ref, headData, tailData []byte, maxBytes int) string {
	// The first line must be self-framing: a model that has never seen the
	// receipt convention should still read this as its tool's real output,
	// stored whole, deliberately previewed, not as truncated or corrupt data.
	header := fmt.Sprintf("[tool output stored as artifact %s; %d bytes; %d lines. Head/tail preview follows.]\n", ref.ID, ref.Bytes, ref.Lines)
	gap := "\n\n[... middle omitted; use read_artifact (offset/limit/query) to read the rest ...]\n\n"
	available := maxBytes - len(header) - len(gap)
	if available <= 0 {
		return header[:min(len(header), maxBytes)]
	}
	headerBudget := available / 2
	tailBudget := available - headerBudget
	head := strings.ToValidUTF8(string(headData), "\ufffd")
	tail := strings.ToValidUTF8(string(tailData), "\ufffd")
	head = sliceUTF8Head(head, headerBudget)
	tail = sliceUTF8Tail(tail, tailBudget)
	return header + head + gap + tail
}

func toolArtifactName(msg messages.ChatMessage) string {
	if msg.ToolName == "" {
		return "tool-output.txt"
	}
	return msg.ToolName + ".txt"
}
