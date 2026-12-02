package result

import (
	"errors"
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
)

// ErrEmptyResult reports a member turn that ended without a meaningful answer.
var ErrEmptyResult = errors.New("member returned an empty final result")

// EmptyResultError identifies incomplete work without a meaningful final
// answer. Saved findings remain available.
type EmptyResultError struct {
	Session   string
	Execution string
	Reason    string
}

func (e *EmptyResultError) Error() string {
	reason := e.Reason
	if reason == "" {
		reason = "final response is empty after one retry"
	}
	return fmt.Sprintf("member %s incomplete: %s; published findings and completed work are retained (execution %s)", e.Session, reason, e.Execution)
}

func (e *EmptyResultError) Unwrap() error { return ErrEmptyResult }

// MemberFinalNudge is the single synthetic repair prompt sent after a blank final.
const MemberFinalNudge = "Your final response was empty. Return a concise, meaningful final answer describing the result or blocker. If you already published the findings or submitted a task result, summarize it and cite its publication or task ID. Do not repeat completed tool work."

// MemberFinalInput builds the synthetic user message for a blank-final retry.
func MemberFinalInput() []messages.ChatMessage {
	return []messages.ChatMessage{{
		Role:     messages.MessageRoleUser,
		Content:  MemberFinalNudge,
		Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true},
	}}
}

// MeaningfulFinal reports whether message contains nonblank text or media.
func MeaningfulFinal(message *messages.ChatMessage) bool {
	if message == nil {
		return false
	}
	if strings.TrimSpace(FinalText(message)) != "" {
		return true
	}
	return len(FinalMedia(message)) != 0
}

// FinalText extracts the textual body of a final assistant message.
func FinalText(message *messages.ChatMessage) string {
	if strings.TrimSpace(message.Content) != "" {
		return message.Content
	}
	var text []string
	for _, part := range message.Parts {
		switch part.Type {
		case "text", "file":
			if strings.TrimSpace(part.Text) != "" {
				text = append(text, part.Text)
			}
		}
	}
	return strings.Join(text, "\n")
}

// FinalMedia summarizes non-text media parts present in message.
func FinalMedia(message *messages.ChatMessage) []string {
	var media []string
	for _, part := range message.Parts {
		present := false
		switch part.Type {
		case "image_url":
			present = strings.TrimSpace(part.ImageURL) != ""
		case "image_base64":
			present = strings.TrimSpace(part.ImageData) != ""
		case "image_artifact":
			present = part.Artifact != nil && part.Artifact.ID != ""
		}
		// Generic artifact refs only point at stored content; they do not
		// establish a current answer.
		if !present {
			continue
		}
		kind := part.MimeType
		if kind == "" && part.Artifact != nil {
			kind = part.Artifact.MIMEType
		}
		if kind == "" {
			kind = "image"
		}
		if part.Artifact != nil && part.Artifact.ID != "" {
			kind += " (artifact " + part.Artifact.ID + ")"
		}
		media = append(media, kind)
	}
	return media
}

// FinalValue keeps coordination text useful without copying binary data
// or treating an artifact ref as the current result.
func FinalValue(message *messages.ChatMessage, session, responseTool string) string {
	if text := FinalText(message); strings.TrimSpace(text) != "" {
		return text
	}
	if media := FinalMedia(message); len(media) != 0 {
		return fmt.Sprintf("Final media saved in member session %s: %s.", session, strings.Join(media, "; "))
	}
	for _, call := range message.ToolCalls {
		if responseTool != "" && call.Name == responseTool {
			return fmt.Sprintf("Final result delivered through %s; see member session %s.", responseTool, session)
		}
	}
	return message.Content
}
