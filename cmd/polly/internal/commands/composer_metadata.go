package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

const composerMetadataKey = "polly_composer_v1"

type ComposerFileBinding struct {
	Reference string `json:"reference"`
	Part      int    `json:"part"`
}
type ComposerMetadata struct {
	Version   int                   `json:"version"`
	Draft     string                `json:"draft"`
	Skills    []string              `json:"skills,omitempty"`
	Activated bool                  `json:"activated,omitempty"`
	Files     []ComposerFileBinding `json:"files,omitempty"`
}

func ReadComposerMetadata(msg messages.ChatMessage) (ComposerMetadata, bool) {
	var md ComposerMetadata
	v, ok := msg.Metadata[composerMetadataKey]
	if !ok {
		return md, false
	}
	data, err := json.Marshal(v)
	if err != nil || json.Unmarshal(data, &md) != nil || md.Version != 1 {
		return ComposerMetadata{}, false
	}
	return md, true
}
func WriteComposerMetadata(msg *messages.ChatMessage, md ComposerMetadata) {
	if msg.Metadata == nil {
		msg.Metadata = map[string]any{}
	}
	msg.Metadata[composerMetadataKey] = md
}

// Activation belongs to execution, never acceptance/queueing. Keep each
// successful activation even if a later one fails, matching runtime semantics.
func ActivateComposerSkills(ctx context.Context, state *engine.ConversationState, msg messages.ChatMessage) (messages.ChatMessage, error) {
	md, ok := ReadComposerMetadata(msg)
	if !ok || len(md.Skills) == 0 {
		return msg, nil
	}
	if state == nil || state.SkillRuntime == nil {
		return msg, fmt.Errorf("skill runtime is unavailable")
	}
	// Activating a skill may start tool loaders or widen the registry before
	// the shared turn dispatcher runs. Never activate one in a planning turn.
	plan, err := engine.CurrentPlan(ctx, state)
	if err != nil {
		return msg, err
	}
	if plan != nil && plan.Mode == sessions.PlanDraft {
		return msg, fmt.Errorf("skills cannot be activated in plan mode")
	}
	var guidance []messages.ContentPart
	for _, name := range md.Skills {
		if err := ctx.Err(); err != nil {
			return msg, err
		}
		result, err := state.SkillRuntime.Activate(name)
		persistErr := engine.PersistActiveSkills(ctx, state.Session, state.SkillRuntime, state.SkillSources)
		if err != nil {
			return msg, fmt.Errorf("activate skill %s (earlier activations remain active): %w", name, err)
		}
		if persistErr != nil {
			return msg, persistErr
		}
		guidance = append(guidance, messages.ContentPart{Type: "text", FileName: "skill:" + name, Text: "\n\nExplicitly requested skill instructions (activated by Polly):\n" + result + "\n"})
	}
	if !md.Activated {
		msg.Parts = append(msg.Parts, guidance...)
		md.Activated = true
		WriteComposerMetadata(&msg, md)
	}
	return msg, nil
}

// splitDroppedPaths splits text into the path tokens a terminal drag-drop
// produces: plain, single- or double-quoted, or backslash-escaped-space paths,
// separated by whitespace. It returns nil when the text has quoting problems;
// whether the tokens are actually image paths is the caller's question.
func SplitDroppedPaths(text string) []string {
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
