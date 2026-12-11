package tui

import (
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestRegisterSwarmChildOnlySandbox(t *testing.T) {
	if os.Getenv("POLLYTOOL_REQUIRE_SANDBOX_TESTS") == "" || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires opt-in native sandbox tests on macOS or Linux")
	}
	root := t.TempDir()
	skipInsideRepository(t, root)
	t.Chdir(root)
	var system atomic.Pointer[string]
	model := integrationModel(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		var content strings.Builder
		for _, message := range req.Messages {
			if message.Role == messages.MessageRoleSystem {
				content.WriteString(message.Content)
			}
		}
		text := content.String()
		system.Store(&text)
		return spawnTestReply("done")
	})
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "sandbox-parent")
	r.config.SwarmDirectory = filepath.Join(t.TempDir(), "runtime")
	r.config.AgentSandbox = "workspace+private-home"
	state := r.state
	state.Settings = appconfig.Settings{Model: "test/model", MaxTokens: 128, MaxIterations: 10}
	state.ToolRegistry = tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	for _, name := range []string{"bash", "read_file"} {
		if _, err := state.ToolRegistry.LoadToolAuto(name); err != nil {
			t.Fatal(err)
		}
	}
	storage, err := engine.NewSessionStorage(state.SessionStore)
	if err != nil {
		t.Fatal(err)
	}
	state.Storage = storage
	if err := engine.RegisterSwarm(state, r.config, model); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := state.Swarm.Spawn(ctx, subagent.Request{Label: "Sandboxed reviewer", Task: "answer", ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	got := system.Load()
	if got == nil {
		t.Fatal("member made no model request")
	}
	if !strings.Contains(*got, "Process network: blocked") || !strings.Contains(*got, "Home: private") {
		t.Fatalf("child-only policy missing from model request: %s", *got)
	}
	if !state.ToolRegistry.UnsafeNoSandbox() || state.ToolRegistry.HasSandbox() {
		t.Fatal("child sandbox changed parent execution mode")
	}
}

// registerSwarm opens member tools natively over the parent's registry; the
// repository instructions a member receives are read by its own binding
// from its root, after the persona and coding contract.
func TestRegisterSwarmMembersReadRepositoryInstructionsThroughTheirBinding(t *testing.T) {
	root := t.TempDir()
	skipInsideRepository(t, root)
	// registerSwarm promotes the memory store into $HOME/.pollytool/polly.db
	// on the first spawn; keep that out of the real home.
	t.Setenv("HOME", t.TempDir())
	writeRepositoryTestFile(t, filepath.Join(root, "AGENTS.md"), "MEMBER ROOT GUIDANCE\n")
	t.Chdir(root)
	var system atomic.Pointer[string]
	model := integrationModel(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		if len(req.Messages) > 0 && req.Messages[0].Role == messages.MessageRoleSystem {
			content := req.Messages[0].Content
			system.Store(&content)
		}
		return spawnTestReply("done")
	})
	r := newTabTestREPL(t, testOpenMemoryStore(t, nil), "parent-work")
	r.config.SwarmDirectory = filepath.Join(t.TempDir(), "runtime")
	state := r.state
	state.Settings = appconfig.Settings{Model: "test/model", MaxTokens: 128, MaxIterations: 10, SystemPrompt: "PARENT PERSONA"}
	state.ToolRegistry = tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	storage, err := engine.NewSessionStorage(state.SessionStore)
	if err != nil {
		t.Fatal(err)
	}
	state.Storage = storage
	if err := engine.RegisterSwarm(state, r.config, model); err != nil {
		t.Fatal(err)
	}
	if state.Swarm == nil {
		t.Fatal("swarm not registered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := state.Swarm.Spawn(ctx, subagent.Request{Label: "Test agent", Task: "answer", ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	got := system.Load()
	if got == nil {
		t.Fatal("member made no model request")
	}
	persona, contract, guidance := strings.Index(*got, "PARENT PERSONA"), strings.Index(*got, engine.CodingContract), strings.Index(*got, "MEMBER ROOT GUIDANCE")
	if persona < 0 || contract < 0 || guidance < 0 || !(persona < contract && contract < guidance) {
		t.Fatalf("member system prompt order persona=%d contract=%d guidance=%d:\n%s", persona, contract, guidance, *got)
	}
	if strings.Count(*got, "MEMBER ROOT GUIDANCE") != 1 {
		t.Fatalf("repository guidance inserted more than once:\n%s", *got)
	}
}
