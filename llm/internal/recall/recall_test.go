package recall

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestRenderTranscriptStreamingMatchesBuffered(t *testing.T) {
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleInternal, Content: "hidden"},
		{Role: messages.MessageRoleUser, Content: "hello"},
		{Role: messages.MessageRoleAssistant, TextBlocks: []messages.AssistantText{{Text: "part1"}, {Text: "part2"}}},
		{Role: messages.MessageRoleTool, ToolName: ReadArtifact, Content: "RECALLED"},
	}
	stubs := map[string]string{ReadArtifact: "stub"}
	want := RenderTranscript(history, stubs)
	released := false
	r := NewTranscriptReader(context.Background(), history, stubs, func() { released = true })
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if !released {
		t.Fatal("release hook was not invoked on Close")
	}
	if string(got) != want {
		t.Fatalf("streamed transcript mismatch:\ngot:  %q\nwant: %q", string(got), want)
	}
	if strings.Contains(want, "hidden") || strings.Contains(want, "RECALLED") {
		t.Fatalf("internal or recall output leaked: %q", want)
	}
}

func TestStaticSchemasPresent(t *testing.T) {
	if got := StaticSchemas(); len(got) != 5 {
		t.Fatalf("StaticSchemas count = %d, want 5", len(got))
	}
}

func TestListArtifactsEmptyAndOffset(t *testing.T) {
	tool := NewListArtifactsTool(func(offset, limit int) ([]artifacts.Ref, int) { return nil, 0 })
	out, err := tool.Execute(context.Background(), nil)
	if err != nil || !strings.Contains(out, "No artifacts") {
		t.Fatalf("empty list = %q, %v", out, err)
	}
	if _, err := tool.Execute(context.Background(), map[string]any{"offset": 0}); err == nil {
		t.Fatal("expected error for offset 0")
	}
}

func TestTranscriptStreamingModelTextParity(t *testing.T) {
	for _, role := range []string{messages.MessageRoleUser, messages.MessageRoleAssistant, messages.MessageRoleTool} {
		for _, blocks := range [][]messages.AssistantText{
			nil, {{Text: ""}}, {{Phase: messages.PhaseCommentary, Text: "comment"}},
			{{Text: "a"}, {Phase: messages.PhaseCommentary, Text: "comment"}, {Text: "b\n"}},
		} {
			for _, content := range []string{"", "replacement", messages.AnswerText(blocks)} {
				for _, partType := range []string{"", "text", "image_url", "image_base64", "image_artifact", "artifact"} {
					msg := messages.ChatMessage{Role: role, Content: content, TextBlocks: blocks, Parts: []messages.ContentPart{{Type: partType, Text: "part"}, {Type: partType, Text: "suffix"}}}
					if got := strings.Join(appendModelText(nil, &msg), ""); got != msg.ModelText() {
						t.Fatalf("streamed model text differs for %+v: %q != %q", msg, got, msg.ModelText())
					}
				}
			}
		}
	}
}
