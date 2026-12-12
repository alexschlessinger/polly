package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"github.com/urfave/cli/v3"
)

type passthroughSandbox = testutil.PassthroughSandbox

func skipIfWindows(t *testing.T) { t.Helper(); testutil.SkipIfWindows(t) }
func testOpenMemoryStore(t *testing.T, metadata *sessions.Metadata) sessions.SessionStore {
	t.Helper()
	return testutil.OpenMemoryStore(t, metadata)
}
func testAcquireSession(t *testing.T, store sessions.SessionStore, name string) sessions.Session {
	t.Helper()
	return testutil.AcquireSession(t, store, name)
}
func testSessionHistory(t *testing.T, session sessions.Session) []messages.ChatMessage {
	t.Helper()
	return testutil.SessionHistory(t, session)
}
func testAddMessage(t *testing.T, session sessions.Session, msg messages.ChatMessage) {
	t.Helper()
	testutil.AddMessage(t, session, msg)
}
func portablePNGBase64Size(t *testing.T, encodedSize int) string {
	t.Helper()
	return testutil.PortablePNGBase64Size(t, encodedSize)
}
func spawnTestReply(text string) messages.ChatMessage { return testutil.SpawnTestReply(text) }

type captureCompletionLLM struct {
	request  []messages.ChatMessage
	response messages.ChatMessage
}

func (c *captureCompletionLLM) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	c.request = make([]messages.ChatMessage, len(req.Messages))
	for i, msg := range req.Messages {
		c.request[i] = msg.Clone()
	}
	input := make(chan messages.ChatMessage, 1)
	input <- c.response
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

type compactTestLLM struct {
	reply func(context.Context, *llm.CompletionRequest) (messages.ChatMessage, error)
}

func (m *compactTestLLM) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	response, err := m.reply(ctx, req)
	if err != nil {
		events := make(chan *messages.StreamEvent, 1)
		events <- &messages.StreamEvent{Type: messages.EventTypeError, Error: err}
		close(events)
		return events
	}
	input := make(chan messages.ChatMessage, 1)
	input <- response
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

type scriptedStreamLLM struct {
	responses []messages.ChatMessage
	failErr   error
	calls     int
}

func (s *scriptedStreamLLM) ChatCompletionStream(ctx context.Context, _ *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	idx := s.calls
	s.calls++
	if idx < len(s.responses) {
		input := make(chan messages.ChatMessage, 1)
		input <- s.responses[idx]
		close(input)
		return processor.ProcessMessagesToEvents(ctx, input)
	}
	events := make(chan *messages.StreamEvent, 1)
	events <- &messages.StreamEvent{Type: messages.EventTypeError, Error: s.failErr}
	close(events)
	return events
}

type integrationModel = testutil.IntegrationModel

type collectingTurnUI struct {
	ChildTurnUI
	mu   sync.Mutex
	text strings.Builder
}

func (u *collectingTurnUI) AppendAssistantText(content string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.text.WriteString(content)
}

func (u *collectingTurnUI) AppendToolStart([]messages.ChatMessageToolCall) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.text.Reset()
}

func (u *collectingTurnUI) result() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.text.String()
}

type denyingTurnUI struct {
	ChildTurnUI
	approvals int
}

func (d *denyingTurnUI) ApproveToolCalls(_ context.Context, _ string, calls []messages.ChatMessageToolCall) []bool {
	d.approvals++
	return make([]bool, len(calls))
}

func callSandboxTool(t *testing.T, ctx context.Context, state *ConversationState, name string, args map[string]any) (string, string) {
	t.Helper()
	tool, ok := state.ToolRegistry.Get(name)
	if !ok {
		t.Fatalf("%s is not registered", name)
	}
	out, err := tool.Execute(ctx, args)
	if err != nil {
		var toolErr *tools.ToolError
		if !errors.As(err, &toolErr) {
			t.Fatalf("%s failed without a tool error: %v", name, err)
		}
		return toolErr.Message, toolErr.Code
	}
	return out, ""
}

func newInterruptedTurnState(t *testing.T, model llm.LLM, tool tools.Tool) (*ConversationState, sessions.Session) {
	t.Helper()
	session := testAcquireSession(t, testOpenMemoryStore(t, nil), "interrupted-turn")
	var toolList []tools.Tool
	if tool != nil {
		toolList = append(toolList, tool)
	}
	registry := tools.NewToolRegistry(toolList)
	artifactStore := session.ArtifactStore()
	return &ConversationState{
		Session: session, ArtifactStore: artifactStore, ToolRegistry: registry,
		Agent:    llm.NewAgent(model, registry, llm.AgentConfig{ArtifactStore: artifactStore}),
		Settings: appconfig.Settings{Model: "test/model", MaxTokens: 128},
	}, session
}

func captureSandboxConfig(t *testing.T) *sandbox.Config {
	t.Helper()
	captured := &sandbox.Config{}
	originalNewSandbox := NewSandbox
	NewSandbox = func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		*captured = cfg
		return passthroughSandbox{}, nil
	}
	t.Cleanup(func() { NewSandbox = originalNewSandbox })
	return captured
}

func parseEnvTestConfig(t *testing.T, args ...string) (*appconfig.Config, *cli.Command) {
	t.Helper()
	var config *appconfig.Config
	var parsed *cli.Command
	cmd := appconfig.NewRootCommand(nil)
	cmd.Action = func(_ context.Context, cmd *cli.Command) error {
		config, parsed = appconfig.ParseConfig(cmd), cmd
		return nil
	}
	if err := cmd.Run(context.Background(), append([]string{"polly"}, args...)); err != nil {
		t.Fatal(err)
	}
	return config, parsed
}

func sandboxTryState(t *testing.T) (home string, state *ConversationState) {
	t.Helper()
	home, _ = profileTestHome(t)
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return passthroughSandbox{}, nil
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithSandboxFactory(factory, sandbox.Config{}))
	t.Cleanup(func() { _ = registry.Close() })
	state = &ConversationState{
		Session:        testAcquireSession(t, testOpenMemoryStore(t, nil), "ctx"),
		ToolRegistry:   registry,
		SandboxProfile: sandboxprofile.Open(false),
	}
	if _, err := state.ToolRegistry.LoadToolAuto("bash"); err != nil {
		t.Fatal(err)
	}
	return home, state
}
