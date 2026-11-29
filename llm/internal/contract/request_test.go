package contract

import (
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/messages"
)

type stubSkillCatalog struct {
	empty bool
	block string
}

func (s *stubSkillCatalog) IsEmpty() bool {
	if s == nil {
		panic("IsEmpty called on typed-nil SkillCatalog")
	}
	return s.empty
}

func (s *stubSkillCatalog) RuntimeSystemPrompt(base string) string {
	if base == "" {
		return s.block
	}
	return base + "\n\n" + s.block
}

func TestResolvedMessagesNilSkills(t *testing.T) {
	req := &CompletionRequest{
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "hello"},
		},
	}
	if req.HasSkills() {
		t.Fatal("HasSkills() = true, want false")
	}
	got := req.ResolvedMessages()
	if len(got) != 1 || got[0].Content != "hello" {
		t.Fatalf("expected unchanged copy, got %v", got)
	}
}

func TestResolvedMessagesTypedNilSkills(t *testing.T) {
	var nilCatalog *stubSkillCatalog
	req := &CompletionRequest{
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "hello"},
		},
		Skills: nilCatalog,
	}
	if req.HasSkills() {
		t.Fatal("HasSkills() = true for typed nil, want false")
	}
	got := req.ResolvedMessages()
	if len(got) != 1 || got[0].Content != "hello" {
		t.Fatalf("expected unchanged copy, got %v", got)
	}
}

func TestResolvedMessagesEmptySkills(t *testing.T) {
	req := &CompletionRequest{
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "hello"},
		},
		Skills: &stubSkillCatalog{empty: true},
	}
	if req.HasSkills() {
		t.Fatal("HasSkills() = true for empty catalog, want false")
	}
	got := req.ResolvedMessages()
	if len(got) != 1 || got[0].Content != "hello" {
		t.Fatalf("expected unchanged copy, got %v", got)
	}
}

func TestResolvedMessagesReplacesSystemMessage(t *testing.T) {
	catalog := createTestCatalog()
	req := &CompletionRequest{
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "Base prompt"},
			{Role: messages.MessageRoleUser, Content: "hello"},
		},
		Skills: catalog,
	}
	got := req.ResolvedMessages()
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if !strings.Contains(got[0].Content, "<available_skills>") {
		t.Fatalf("system prompt missing skill block: %s", got[0].Content)
	}
	if !strings.Contains(got[0].Content, "Base prompt") {
		t.Fatalf("system prompt missing base prompt: %s", got[0].Content)
	}
}

func TestResolvedMessagesPrependsSystemMessage(t *testing.T) {
	catalog := createTestCatalog()
	req := &CompletionRequest{
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "hello"},
		},
		Skills: catalog,
	}
	got := req.ResolvedMessages()
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].Role != messages.MessageRoleSystem {
		t.Fatalf("first role = %s, want system", got[0].Role)
	}
	if !strings.Contains(got[0].Content, "activate_skill") {
		t.Fatalf("system prompt missing runtime guidance: %s", got[0].Content)
	}
	if got[1].Content != "hello" {
		t.Fatalf("user message shifted: %s", got[1].Content)
	}
}

func TestResolvedMessagesDoesNotMutateInput(t *testing.T) {
	catalog := createTestCatalog()
	original := []messages.ChatMessage{
		{Role: messages.MessageRoleSystem, Content: "Base prompt"},
		{Role: messages.MessageRoleUser, Content: "hello"},
	}
	req := &CompletionRequest{
		Messages: original,
		Skills:   catalog,
	}
	_ = req.ResolvedMessages()
	if original[0].Content != "Base prompt" {
		t.Fatalf("input mutated: %s", original[0].Content)
	}
}

func createTestCatalog() *stubSkillCatalog {
	return &stubSkillCatalog{
		block: "Use activate_skill to load skills.\n<available_skills><skill name=\"test-skill\"/></available_skills>",
	}
}
