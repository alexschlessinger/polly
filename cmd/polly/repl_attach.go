package main

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
)

// Composer attachments follow the token-in-text model: attaching an image
// inserts a literal "[image #N]" token at the cursor and records N → path in a
// session-scoped registry. Accepting the prompt resolves those tokens into one
// durable message; queues and restored drafts carry that prepared payload, never the
// source path. Deleting a token from the composer drops the attachment.

// maxPromptAttachments bounds how many images one prompt can carry; token
// scans and paste conversion both honor it.
const maxPromptAttachments = messages.MaxImagesPerMessage

type composerAttachment struct {
	Path      string
	Label     string
	Reference string
	Artifact  *artifacts.Ref
}

var attachmentTokenPattern = regexp.MustCompile(`\[image #([0-9]+)\]`)

func attachmentToken(n int) string {
	return fmt.Sprintf("[image #%d]", n)
}

// registerAttachment records a validated image path and returns the composer
// token that now names it. Numbers are never reused within a session, so a
// token in history or the queue keeps meaning the same file. Caller must hold
// m.mu.
func (m *replModel) registerAttachment(path, label string) string {
	if m.attachments == nil {
		m.attachments = make(map[int]composerAttachment)
	}
	m.attachmentSeq++
	m.attachments[m.attachmentSeq] = composerAttachment{Path: path, Label: label}
	return attachmentToken(m.attachmentSeq)
}

// rememberArtifactAttachments rebuilds the session-stable token registry from
// durable message references. New token numbers therefore never collide after
// a restart, and an old token can attach the exact immutable bytes again.
func (m *replModel) rememberArtifactAttachments(msg messages.ChatMessage) {
	if m.attachments == nil {
		m.attachments = make(map[int]composerAttachment)
	}
	if m.ambiguousAttachments == nil {
		m.ambiguousAttachments = make(map[int]bool)
	}
	for _, part := range msg.Parts {
		var imageRef *artifacts.Ref
		if part.Artifact != nil && part.Artifact.Kind == artifacts.KindImage {
			ref := *part.Artifact
			imageRef = &ref
		} else if part.Type == "image_base64" && part.ImageData != "" && m.artifactStore != nil {
			if ref, err := turnui.StoreImagePart(context.Background(), m.artifactStore, part, part.Reference); err == nil {
				imageRef = &ref
			}
		}
		if imageRef == nil {
			continue
		}
		reference := strings.TrimSpace(part.Reference)
		if reference == "" {
			reference = strings.TrimSpace(imageRef.ImageToken)
		}
		if reference == "" {
			reference = strings.TrimSpace(imageRef.Reference)
		}
		match := attachmentTokenPattern.FindStringSubmatch(reference)
		if len(match) != 2 || match[0] != reference {
			continue
		}
		n, err := strconv.Atoi(match[1])
		if err != nil || n <= 0 {
			continue
		}
		if n > m.attachmentSeq {
			m.attachmentSeq = n
		}
		if m.ambiguousAttachments[n] {
			continue
		}
		ref := *imageRef
		ref.ImageToken = reference
		if previous, exists := m.attachments[n]; exists && previous.Artifact != nil && previous.Artifact.ID != ref.ID {
			// A legacy collision is ambiguous. Keep the number retired, but do
			// not silently point it at either payload.
			delete(m.attachments, n)
			m.ambiguousAttachments[n] = true
			continue
		}
		m.attachments[n] = composerAttachment{Label: ref.Name, Reference: reference, Artifact: &ref}
	}
}

func availableImageArtifact(store artifacts.Store, ref *artifacts.Ref) bool {
	_, err := turnui.ReadImageArtifact(context.Background(), store, ref)
	return err == nil
}

// promptAttachments resolves the "[image #N]" tokens a prompt references, in
// appearance order, through the session registry. Bare typed paths are not
// attachments: the model sees the path as text and calls the view_image tool
// itself, which keeps path sniffing out of the composer. A token that was
// never registered in this session is an error: silently sending its
// placeholder as text would drop an attachment the user explicitly asked to
// include. Caller must hold m.mu.
func (m *replModel) promptAttachments(prompt string) ([]composerAttachment, error) {
	if !strings.Contains(prompt, "[image #") {
		return nil, nil
	}
	var out []composerAttachment
	seen := make(map[string]struct{})
	for _, loc := range attachmentTokenPattern.FindAllStringSubmatchIndex(prompt, -1) {
		token := prompt[loc[0]:loc[1]]
		n, err := strconv.Atoi(prompt[loc[2]:loc[3]])
		if err != nil {
			return nil, fmt.Errorf("invalid attachment token %s", token)
		}
		att, ok := m.attachments[n]
		if !ok {
			if m.ambiguousAttachments[n] {
				return nil, fmt.Errorf("attachment token %s is ambiguous in this session", token)
			}
			return nil, fmt.Errorf("unknown attachment token %s", token)
		}
		att.Reference = token
		identity := att.Path
		if att.Artifact != nil {
			identity = att.Artifact.ID
		}
		if _, dup := seen[identity]; dup {
			continue
		}
		seen[identity] = struct{}{}
		out = append(out, att)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if len(out) > maxPromptAttachments {
		return nil, fmt.Errorf("prompt has %d unique image attachments; maximum is %d", len(out), maxPromptAttachments)
	}
	return out, nil
}

type promptWord struct {
	pos  int
	text string
}

func splitPromptWords(s string) []promptWord {
	var words []promptWord
	start := -1
	for i, r := range s {
		if unicode.IsSpace(r) {
			if start >= 0 {
				words = append(words, promptWord{pos: start, text: s[start:i]})
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		words = append(words, promptWord{pos: start, text: s[start:]})
	}
	return words
}

// trimPromptPathPunctuation peels the punctuation prose hangs on a mentioned
// path — "(.assets/polly.png)," — without touching the path's own characters.
func trimPromptPathPunctuation(word string) string {
	return strings.TrimLeft(strings.TrimRight(word, ".,;:!?)]}>\"'`"), "([{<\"'`")
}

// splitDroppedPaths splits text into the path tokens a terminal drag-drop
// produces: plain, single- or double-quoted, or backslash-escaped-space paths,
// separated by whitespace. It returns nil when the text has quoting problems;
// whether the tokens are actually image paths is the caller's question.
func splitDroppedPaths(text string) []string {
	var paths []string
	runes := []rune(text)
	i := 0
	for i < len(runes) {
		switch r := runes[i]; {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			i++
		case r == '\'' || r == '"':
			quote := r
			end := i + 1
			for end < len(runes) && runes[end] != quote {
				end++
			}
			if end >= len(runes) {
				return nil
			}
			paths = append(paths, string(runes[i+1:end]))
			i = end + 1
		default:
			var b strings.Builder
			for i < len(runes) {
				r := runes[i]
				if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
					break
				}
				// Only an escaped blank is unescaped: that is what terminals
				// emit for dropped paths with spaces. Any other backslash is
				// path data (Windows separators).
				if r == '\\' && i+1 < len(runes) && (runes[i+1] == ' ' || runes[i+1] == '\t') {
					b.WriteRune(runes[i+1])
					i += 2
					continue
				}
				b.WriteRune(r)
				i++
			}
			paths = append(paths, b.String())
		}
	}
	return paths
}

// pastedImageAttachments interprets a bracketed paste as a terminal drag-drop:
// it converts only when the entire paste is nothing but existing local image
// paths. Prose that merely contains a path stays text. Caller must hold m.mu.
func (m *replModel) pastedImageAttachments(text string) []style.Image {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	paths := splitDroppedPaths(text)
	if len(paths) == 0 || len(paths) > maxPromptAttachments {
		return nil
	}
	images := make([]style.Image, 0, len(paths))
	for _, path := range paths {
		img, ok := markdown.ResolveLocalImage(path, "", m.imageBaseDir)
		if !ok {
			return nil
		}
		images = append(images, img)
	}
	return images
}

// buildREPLUserMessage assembles the durable user message for a managed-REPL
// turn. Text-only prompts stay simple Content strings — the shape restored drafts and
// resumed-session summaries already understand — and attachments make the
// message multimodal with the prompt (tokens included) as its leading text
// part.
func buildREPLUserMessage(prompt string, attachments []composerAttachment) (messages.ChatMessage, error) {
	if len(attachments) == 0 {
		return messages.ChatMessage{Role: messages.MessageRoleUser, Content: prompt}, nil
	}
	parts := make([]messages.ContentPart, 0, len(attachments)+1)
	if prompt != "" {
		parts = append(parts, messages.ContentPart{Type: "text", Text: prompt})
	}
	for _, att := range attachments {
		if att.Artifact != nil {
			ref := *att.Artifact
			if att.Reference != "" {
				ref.ImageToken = att.Reference
			}
			parts = append(parts, messages.ContentPart{
				Type: "image_artifact", MimeType: ref.MIMEType, FileName: ref.Name, Reference: ref.ImageToken, Artifact: &ref,
			})
			continue
		}
		part, err := turnui.PrepareImageForUpload(att.Path)
		if err != nil {
			return messages.ChatMessage{}, err
		}
		part.Reference = att.Reference
		parts = append(parts, *part)
	}
	return messages.ChatMessage{Role: messages.MessageRoleUser, Parts: parts}, nil
}
