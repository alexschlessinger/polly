package imgproj

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestSelectDisambiguatedAndBoundaryFilename(t *testing.T) {
	ref1 := &artifacts.Ref{ID: "sha256:" + strings.Repeat("1", 64), Kind: artifacts.KindImage, Name: "shot.png", ImageToken: "[image #1]", Bytes: 12}
	ref2 := &artifacts.Ref{ID: "sha256:" + strings.Repeat("2", 64), Kind: artifacts.KindImage, Name: "shot.png", ImageToken: "[image #2]", Bytes: 12}
	base := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "first", Parts: []messages.ContentPart{{Type: "image_artifact", Artifact: ref1}}},
		{Role: messages.MessageRoleAssistant, Content: "ok"},
		{Role: messages.MessageRoleUser, Content: "second", Parts: []messages.ContentPart{{Type: "image_artifact", Artifact: ref2}}},
		{Role: messages.MessageRoleAssistant, Content: "ok"},
	}

	// Token disambiguates even when the filename is also mentioned.
	sel, err := Select(append(append([]messages.ChatMessage(nil), base...), messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: "Inspect [image #2] (shot.png).",
	}))
	if err != nil {
		t.Fatalf("disambiguated selection failed: %v", err)
	}
	if !sel.Selected[[2]int{2, 0}] || sel.Selected[[2]int{0, 0}] {
		t.Fatalf("unexpected selection = %#v", sel.Selected)
	}

	// Substring filename (shot.png.bak) must not trigger false match/ambiguity.
	sel, err = Select(append(append([]messages.ChatMessage(nil), base...), messages.ChatMessage{
		Role:    messages.MessageRoleUser,
		Content: "Check shot.png.bak please",
	}))
	if err != nil {
		t.Fatalf("substring filename should not match: %v", err)
	}
	if len(sel.Selected) != 0 {
		t.Fatalf("expected no selected images, got %#v", sel.Selected)
	}
}

func TestContainsFilenameMentionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"check chart.png", true},
		{"check chart.png.", true},
		{"what's wrong in chart.png...", true},
		{"what's wrong in chart.png...)", true},
		{"chart.png...and why", true},
		{"check chart.png.. ", true},
		{"check `chart.png` and *chart.png*", true},
		{"see dir/chart.png", true},
		{"ignore new_chart.png, check chart.png...", true},
		{"check chart.png.bak", false},
		{"check chart.png..bak", false},
		{"check new_chart.png", false},
		{"check old-chart.png", false},
		{"check chart.png_v2", false},
		{"check _chart.png_", false}, // deliberately unmatched: '_' stays an identifier byte
	} {
		if got := containsFilenameMention(tc.text, "chart.png"); got != tc.want {
			t.Errorf("containsFilenameMention(%q, %q) = %v, want %v", tc.text, "chart.png", got, tc.want)
		}
	}
}

func TestReadArtifactDataSizeValidation(t *testing.T) {
	got, err := ReadArtifactData(bytes.NewReader([]byte("hello")), 5)
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadArtifactData exact = %q, %v", got, err)
	}
	if _, err := ReadArtifactData(bytes.NewReader([]byte("hell")), 5); err == nil {
		t.Fatal("expected short read error")
	}
	if _, err := ReadArtifactData(bytes.NewReader([]byte("hello!")), 5); err == nil {
		t.Fatal("expected trailing byte error")
	}
	if _, err := ReadArtifactData(bytes.NewReader(nil), -1); err == nil {
		t.Fatal("expected negative size error")
	}
	if _, err := ReadArtifactBytes(context.Background(), nil, "id", MaxHydratedArtifact+1); err == nil {
		t.Fatal("expected oversized artifact error")
	}
}
