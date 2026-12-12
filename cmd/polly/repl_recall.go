package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	rw "github.com/mattn/go-runewidth"
)

// Recall and artifact display helpers: human-readable labels and provenance
// for read_artifact, restore_artifact, read_transcript, and list_artifacts.

const shortArtifactHexLen = 8

// shortArtifactID shortens a canonical sha256:<64-hex> artifact ID to its
// first 8 hex characters. Returns "" for anything that is not a valid ID.
func shortArtifactID(id string) string {
	id = strings.TrimSpace(id)
	if !artifacts.ValidID(id) {
		return ""
	}
	digest := strings.TrimPrefix(id, "sha256:")
	return digest[:shortArtifactHexLen]
}

// artifactOrigin remembers what a stored artifact ID represents in this
// conversation (producing tool call, filename, bounded message, or image),
// without touching disk on the UI thread.
type artifactOrigin struct {
	label    string
	kind     artifacts.Kind
	specific bool
}

// inlineRecallSummary captures parsed recall arguments and any resolved
// artifact provenance for a single toolDisclosureRow.
type inlineRecallSummary struct {
	tool       string
	id         string
	target     string
	kind       artifacts.Kind
	query      string
	offset     int
	limit      int
	hasByte    bool
	byteOffset int64
}

func recallSummaryOf(call messages.ChatMessageToolCall) *inlineRecallSummary {
	switch call.Name {
	case llm.BuiltinReadArtifact, llm.BuiltinReadTranscript, llm.BuiltinListArtifacts:
	default:
		return nil
	}
	s := &inlineRecallSummary{tool: call.Name}
	if call.Arguments == "" {
		return s
	}
	var args struct {
		ID         string `json:"id"`
		Query      string `json:"query"`
		Offset     int    `json:"offset"`
		Limit      int    `json:"limit"`
		ByteOffset *int64 `json:"byte_offset"`
	}
	if json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return s
	}
	s.id = strings.TrimSpace(args.ID)
	s.query = args.Query
	s.offset = args.Offset
	s.limit = args.Limit
	if args.ByteOffset != nil {
		s.hasByte = true
		s.byteOffset = *args.ByteOffset
	}
	return s
}

// artifactTarget names the artifact for a collapsed chunk header: its resolved
// origin label, else "artifact <8-hex>", else a truncated raw ID.
func (s *inlineRecallSummary) artifactTarget() string {
	if s == nil {
		return ""
	}
	if s.target != "" {
		return s.target
	}
	if short := shortArtifactID(s.id); short != "" {
		return "artifact " + short
	}
	if s.id != "" {
		return style.Truncate(turnfmt.BashSummaryLine(s.id), 24)
	}
	return ""
}

// inlineSubjectDetail formats the expanded tool row's subject and detail parts
// after compactToolName (e.g. "read artifact", "read transcript", "list artifacts").
func (s *inlineRecallSummary) inlineSubjectDetail() (subject, detail string) {
	if s == nil {
		return "", ""
	}
	switch s.tool {
	case llm.BuiltinReadArtifact:
		subject = s.target
		if subject == "" {
			if short := shortArtifactID(s.id); short != "" {
				subject = short
			} else if s.id != "" {
				subject = style.Truncate(turnfmt.BashSummaryLine(s.id), 24)
			}
		}
		detail = formatRecallInlineDetail(s, subject != "")
	case llm.BuiltinReadTranscript:
		detail = formatRecallInlineDetail(s, false)
	case llm.BuiltinListArtifacts:
		if s.offset > 1 {
			detail = fmt.Sprintf(" from #%d", s.offset)
		}
	}
	return subject, detail
}

func formatRecallInlineDetail(s *inlineRecallSummary, colonRange bool) string {
	if s.query != "" {
		return fmt.Sprintf(" (query %q)", rw.Truncate(turnfmt.BashSummaryLine(s.query), 30, "…"))
	}
	if s.hasByte && s.byteOffset > 0 {
		return fmt.Sprintf(" (from byte %d)", s.byteOffset)
	}
	if s.offset > 0 {
		if s.limit > 0 {
			if colonRange {
				return fmt.Sprintf(":%d–%d", s.offset, s.offset+s.limit-1)
			}
			return fmt.Sprintf(" (lines %d–%d)", s.offset, s.offset+s.limit-1)
		}
		if s.offset > 1 {
			if colonRange {
				return fmt.Sprintf(":%d…", s.offset)
			}
			return fmt.Sprintf(" (from line %d)", s.offset)
		}
	}
	return ""
}

func (row *toolDisclosureRow) resolveArtifactOrigin(origins map[string]artifactOrigin) bool {
	if row == nil || row.recall == nil || row.recall.tool != llm.BuiltinReadArtifact || row.recall.id == "" {
		return false
	}
	origin, ok := origins[row.recall.id]
	if !ok {
		return false
	}
	return row.applyArtifactOrigin(origin)
}

func (row *toolDisclosureRow) applyArtifactOrigin(origin artifactOrigin) bool {
	if row == nil || row.recall == nil || row.recall.tool != llm.BuiltinReadArtifact {
		return false
	}
	changed := false
	if origin.kind != "" && row.recall.kind == "" {
		row.recall.kind = origin.kind
		changed = true
	}
	if origin.label != "" && row.recall.target == "" {
		row.recall.target = origin.label
		changed = true
	}
	if row.recall.kind == artifacts.KindImage && row.imageSource == "" && row.recall.target != "" {
		row.imageSource = row.recall.target
		changed = true
	}
	return changed
}

func (m *replModel) recordArtifactOrigin(id string, origin artifactOrigin) {
	if !artifacts.ValidID(id) || (origin.label == "" && origin.kind == "") {
		return
	}
	if m.artifactOrigins == nil {
		m.artifactOrigins = make(map[string]artifactOrigin)
	}
	current, exists := m.artifactOrigins[id]
	if !exists {
		m.artifactOrigins[id] = origin
		return
	}
	if current.kind == "" && origin.kind != "" {
		current.kind = origin.kind
	}
	if origin.label != "" && (current.label == "" || (!current.specific && origin.specific)) {
		current.label = origin.label
		current.specific = origin.specific
	}
	m.artifactOrigins[id] = current
}

func (m *replModel) recordMessageArtifacts(msg messages.ChatMessage) {
	if msg.Role == messages.MessageRoleTool {
		m.recordToolResultArtifacts(messages.ChatMessageToolCall{ID: msg.ToolCallID, DisplayID: msg.DisplayID(), Name: msg.ToolName}, msg)
		return
	}
	for _, part := range msg.Parts {
		if part.Artifact == nil {
			continue
		}
		if origin, ok := artifactOriginFromRef(*part.Artifact); ok {
			m.recordArtifactOrigin(part.Artifact.ID, origin)
		}
	}
}

func (m *replModel) recordToolResultArtifacts(call messages.ChatMessageToolCall, result messages.ChatMessage) {
	if call.Name == "" {
		call.Name = result.ToolName
	}
	for _, part := range result.Parts {
		if part.Artifact == nil {
			continue
		}
		if origin, ok := artifactOriginFromToolResult(call, *part.Artifact); ok {
			m.recordArtifactOrigin(part.Artifact.ID, origin)
		}
	}
	if ref, ok := readArtifactRefFromResult(result); ok {
		if origin, ok := artifactOriginFromRef(ref); ok {
			m.recordArtifactOrigin(ref.ID, origin)
		}
	}
}

func (m *replModel) recordHistoryArtifacts(history []messages.ChatMessage) {
	byDisplay := make(map[string]messages.ChatMessageToolCall)
	byProvider := make(map[string]messages.ChatMessageToolCall)
	for _, msg := range history {
		if msg.Role == messages.MessageRoleInternal {
			continue
		}
		if msg.Role == messages.MessageRoleAssistant {
			for _, call := range msg.ToolCalls {
				if call.DisplayID != "" {
					byDisplay[call.DisplayID] = call
				}
				if call.ID != "" {
					byProvider[call.ID] = call
				}
			}
		}
		if msg.Role == messages.MessageRoleTool {
			var call messages.ChatMessageToolCall
			if id := msg.DisplayID(); id != "" {
				call = byDisplay[id]
			}
			if call.Name == "" && msg.ToolCallID != "" {
				call = byProvider[msg.ToolCallID]
			}
			if call.Name == "" {
				call = messages.ChatMessageToolCall{ID: msg.ToolCallID, DisplayID: msg.DisplayID(), Name: msg.ToolName}
			}
			m.recordToolResultArtifacts(call, msg)
			continue
		}
		m.recordMessageArtifacts(msg)
	}
}

func readArtifactRefFromResult(msg messages.ChatMessage) (artifacts.Ref, bool) {
	if msg.ToolName != llm.BuiltinReadArtifact {
		return artifacts.Ref{}, false
	}
	data, ok := msg.Metadata["tool_data"].(map[string]any)
	if !ok {
		return artifacts.Ref{}, false
	}
	id, _ := data["id"].(string)
	if !artifacts.ValidID(id) {
		return artifacts.Ref{}, false
	}
	kind, _ := data["kind"].(string)
	name, _ := data["name"].(string)
	mimeType, _ := data["mime_type"].(string)
	imageToken, _ := data["image_token"].(string)
	return artifacts.Ref{
		ID:         id,
		Kind:       artifacts.Kind(kind),
		Name:       name,
		MIMEType:   mimeType,
		ImageToken: imageToken,
		Bytes:      int64(jsonInt(data["bytes"])),
		Lines:      jsonInt(data["lines"]),
	}, true
}

func artifactOriginFromRef(ref artifacts.Ref) (artifactOrigin, bool) {
	if !artifacts.ValidID(ref.ID) {
		return artifactOrigin{}, false
	}
	switch ref.Kind {
	case artifacts.KindImage:
		label := cmp.Or(labelBasename(ref.Name), strings.TrimSpace(style.SanitizeImageText(ref.ImageToken)))
		return artifactOrigin{label: label, kind: artifacts.KindImage, specific: label != ""}, true
	case artifacts.KindText:
		name := strings.TrimSpace(ref.Name)
		switch name {
		case "message.txt":
			return artifactOrigin{label: "earlier message", kind: artifacts.KindText, specific: true}, true
		case "", "tool-output.txt":
			return artifactOrigin{kind: artifacts.KindText}, true
		default:
			label := labelBasename(name)
			return artifactOrigin{label: label, kind: artifacts.KindText, specific: label != ""}, true
		}
	case artifacts.KindBinary:
		label := labelBasename(ref.Name)
		return artifactOrigin{label: label, kind: artifacts.KindBinary, specific: label != ""}, true
	default:
		return artifactOrigin{}, false
	}
}

func artifactOriginFromToolResult(call messages.ChatMessageToolCall, ref artifacts.Ref) (artifactOrigin, bool) {
	if !artifacts.ValidID(ref.ID) {
		return artifactOrigin{}, false
	}
	if ref.Kind == artifacts.KindImage {
		label := cmp.Or(labelBasename(ref.Name), strings.TrimSpace(style.SanitizeImageText(ref.ImageToken)))
		if label == "" && call.Name == "view_image" && call.Arguments != "" {
			var args struct{ Source string }
			if json.Unmarshal([]byte(call.Arguments), &args) == nil {
				label = labelBasename(args.Source)
			}
		}
		return artifactOrigin{label: label, kind: artifacts.KindImage, specific: label != ""}, true
	}
	if ref.Kind != artifacts.KindText {
		return artifactOriginFromRef(ref)
	}
	name := strings.TrimSpace(ref.Name)
	generic := name == "" || name == "tool-output.txt" || (call.Name != "" && name == call.Name+".txt")
	if !generic {
		return artifactOriginFromRef(ref)
	}
	if label := originLabelForToolCall(call); label != "" {
		return artifactOrigin{label: label, kind: artifacts.KindText, specific: true}, true
	}
	return artifactOriginFromRef(ref)
}

func originLabelForToolCall(call messages.ChatMessageToolCall) string {
	switch call.Name {
	case "":
		return ""
	case "bash":
		if cmd, ok := bashCommandOf(call); ok {
			if fit := strings.TrimSpace(turnfmt.NewBashSummary(cmd).Fit(48)); fit != "" {
				return "output of " + fit
			}
		}
		return "bash output"
	case "read_file", "read":
		if f := fileSummaryOf(call); f != nil {
			if base := labelBasename(f.path); base != "" {
				return base
			}
		}
		return "file output"
	case "grep", "glob":
		var args struct {
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal([]byte(call.Arguments), &args) == nil && strings.TrimSpace(args.Pattern) != "" {
			return fmt.Sprintf("output of %s %q", call.Name, style.Truncate(turnfmt.BashSummaryLine(args.Pattern), 32))
		}
		return call.Name + " output"
	default:
		name := compactToolName(call.Name)
		if summary := strings.TrimSpace(summarizeToolArgs(call.Name, call.Arguments)); summary != "" {
			return "output of " + style.Truncate(turnfmt.BashSummaryLine(name+" "+summary), 48)
		}
		return name + " output"
	}
}
