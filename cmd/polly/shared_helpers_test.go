package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/plandraft"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sandboxprofile"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/testutil"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/tools/sandbox"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// from sandbox_init_test.go
func callSandboxTool(t *testing.T, ctx context.Context, state *engine.ConversationState, name string, args map[string]any) (string, string) {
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

// from artifact_context_test.go
type captureCompletionLLM struct {
	request  []messages.ChatMessage
	response messages.ChatMessage
}

// from artifact_context_test.go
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

// from subagent_test.go
type collectingTurnUI struct {
	engine.ChildTurnUI
	mu   sync.Mutex
	text strings.Builder
}

// from subagent_test.go
func (u *collectingTurnUI) AppendAssistantText(content string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.text.WriteString(content)
}

// from subagent_test.go
func (u *collectingTurnUI) AppendToolStart([]messages.ChatMessageToolCall) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.text.Reset()
}

// from subagent_test.go
func (u *collectingTurnUI) result() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.text.String()
}

// from compact_test.go
type compactTestLLM struct {
	reply func(context.Context, *llm.CompletionRequest) (messages.ChatMessage, error)
}

// from compact_test.go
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

// from subagent_test.go
type denyingTurnUI struct {
	engine.ChildTurnUI
	approvals int
}

// from subagent_test.go
func (d *denyingTurnUI) ApproveToolCalls(_ context.Context, _ string, calls []messages.ChatMessageToolCall) []bool {
	d.approvals++
	return make([]bool, len(calls))
}

// from model_form_login_test.go
type fakeAccountLogin struct{ signedOut bool }

// from model_form_login_test.go
func (l *fakeAccountLogin) Credential(context.Context) (llm.Credential, error) {
	if l.signedOut {
		return llm.Credential{}, llm.ErrNotSignedIn
	}
	return llm.Credential{AccessToken: "tok", AccountID: "acct_1"}, nil
}

// from model_form_login_test.go
func (l *fakeAccountLogin) Refresh(ctx context.Context, _ string) (llm.Credential, error) {
	return l.Credential(ctx)
}

// from model_form_login_test.go
func (l *fakeAccountLogin) Account() (llm.Account, bool) {
	if l.signedOut {
		return llm.Account{}, false
	}
	return testAccount, true
}

// from integration_workflow_test.go
type integrationModel func(context.Context, *llm.CompletionRequest) messages.ChatMessage

// from integration_workflow_test.go
func (f integrationModel) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, p llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	ch := make(chan messages.ChatMessage, 1)
	ch <- f(ctx, req)
	close(ch)
	return p.ProcessMessagesToEvents(ctx, ch)
}

// from turn_persistence_test.go
func newInterruptedTurnState(t *testing.T, model llm.LLM, tool tools.Tool) (*engine.ConversationState, sessions.Session) {
	t.Helper()
	session := testAcquireSession(t, testOpenMemoryStore(t, nil), "interrupted-turn")
	var toolList []tools.Tool
	if tool != nil {
		toolList = append(toolList, tool)
	}
	registry := tools.NewToolRegistry(toolList)
	artifactStore := session.ArtifactStore()
	return &engine.ConversationState{
		Session: session, ArtifactStore: artifactStore, ToolRegistry: registry,
		Agent:    llm.NewAgent(model, registry, llm.AgentConfig{ArtifactStore: artifactStore}),
		Settings: appconfig.Settings{Model: "test/model", MaxTokens: 128},
	}, session
}

// from seams_test.go
func newLineTurnUI(config *appconfig.Config, inputReader *bufio.Reader) *lineui.LineTurnUI {
	return lineui.NewLineTurnUIWithCapabilities(
		config,
		inputReader,
		turnui.OutputCapabilities{Surface: turnui.OutputSurfaceLineRaw, Columns: 80},
	)
}

// from commands_test.go
type passthroughSandbox struct{}

// from commands_test.go
func (passthroughSandbox) Wrap(cmd *exec.Cmd) error {
	return nil
}

// from turn_persistence_test.go
func portablePNGBase64Size(t *testing.T, encodedSize int) string {
	t.Helper()
	if encodedSize%4 != 0 {
		t.Fatalf("encoded PNG fixture size %d is not a base64 quantum", encodedSize)
	}
	path := filepath.Join(t.TempDir(), "portable.png")
	writeImageFixture(t, path, 2, 2)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const chunkOverhead = 12
	rawSize := encodedSize / 4 * 3
	payloadSize := rawSize - len(original) - chunkOverhead
	if payloadSize < 0 || len(original) < 12 {
		t.Fatalf("encoded PNG fixture size %d is too small", encodedSize)
	}

	chunk := make([]byte, chunkOverhead+payloadSize)
	binary.BigEndian.PutUint32(chunk[:4], uint32(payloadSize))
	copy(chunk[4:8], "ppLy")
	binary.BigEndian.PutUint32(chunk[8+payloadSize:], crc32.ChecksumIEEE(chunk[4:8+payloadSize]))

	data := make([]byte, 0, rawSize)
	data = append(data, original[:len(original)-12]...)
	data = append(data, chunk...)
	data = append(data, original[len(original)-12:]...)
	encoded := base64.StdEncoding.EncodeToString(data)
	if len(encoded) != encodedSize {
		t.Fatalf("encoded PNG fixture length = %d, want %d", len(encoded), encodedSize)
	}
	return encoded
}

// from seams_test.go
func sandboxRegistryOptions(config *appconfig.Config) ([]tools.RegistryOption, error) {
	opts, probe, _, err := engine.SandboxRegistryOptionsWithWarnings(config, engine.NewBroadWritablePathWarner(), nil, nil)
	if err != nil {
		return nil, err
	}
	if err := probe.Wait(context.Background()); err != nil {
		return nil, err
	}
	return opts, nil
}

// from sandbox_try_test.go
func sandboxTryState(t *testing.T) (home string, state *engine.ConversationState) {
	t.Helper()
	home, _ = profileTestHome(t)
	state = &engine.ConversationState{
		Session:        testAcquireSession(t, testOpenMemoryStore(t, nil), "ctx"),
		ToolRegistry:   addDirRegistry(t),
		SandboxProfile: sandboxprofile.Open(false),
	}
	if _, err := state.ToolRegistry.LoadToolAuto("bash"); err != nil {
		t.Fatal(err)
	}
	return home, state
}

// from turn_persistence_test.go
type scriptedStreamLLM struct {
	responses []messages.ChatMessage
	failErr   error
	calls     int
}

// from turn_persistence_test.go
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

// from sandbox_try_test.go
func scriptedTry(t *testing.T, state *engine.ConversationState, results ...tools.TrialResult) (*engine.SandboxTry, *scriptedTrials) {
	t.Helper()
	try, err := engine.NewSandboxTry(state, "make")
	if err != nil {
		t.Fatal(err)
	}
	trials := &scriptedTrials{results: results}
	try.Run = trials.run
	return try, trials
}

// from seams_test.go
func signalExitCode(err error) (int, bool) {
	code, _, ok := host.SplitSignalError(err)
	return code, ok
}

// from subagent_test.go
func spawnTestReply(text string) messages.ChatMessage {
	return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: text, StopReason: messages.StopReasonEndTurn}
}

// from images_test.go
func writeImageFixture(t *testing.T, path string, width, height int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(20 * x), G: uint8(30 * y), B: 180, A: 255})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

type scriptedTrials struct {
	results    []tools.TrialResult
	candidates []sandbox.Config
}

func (s *scriptedTrials) run(_ context.Context, _ string, candidate sandbox.Config) (tools.TrialResult, error) {
	s.candidates = append(s.candidates, candidate)
	if len(s.results) == 0 {
		return tools.TrialResult{}, errors.New("no scripted trial left")
	}
	result := s.results[0]
	s.results = s.results[1:]
	return result, nil
}

func addDirRegistry(t *testing.T) *tools.ToolRegistry {
	t.Helper()
	factory := func(cfg sandbox.Config) (sandbox.Sandbox, error) {
		return passthroughSandbox{}, nil
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithSandboxFactory(factory, sandbox.Config{}))
	t.Cleanup(func() { _ = registry.Close() })
	return registry
}

type contextUsageRecorder struct {
	turnui.TurnUI
	used, limit, peakInput, output int
}

func (u *contextUsageRecorder) RecordContextUsage(used int, _ bool, budget turnfmt.BudgetDetails) {
	u.used, u.limit = used, budget.Input
}

func (u *contextUsageRecorder) RecordTurnTokens(input, output int, _ bool) {
	u.peakInput, u.output = input, output
}

var testAccount = llm.Account{ID: "acct_1", Email: "user@example.com", Plan: "plus"}

func themeTestUnsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

func testDraft(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path, err := plandraft.NewPath(engine.GenerateContextName)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func profileTestHome(t *testing.T) (home, ws string) {
	t.Helper()
	testutil.SkipIfWindows(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("PATH", filepath.Join(home, ".cargo", "bin")+string(os.PathListSeparator)+"/usr/bin")
	ws = filepath.Join(home, "src", "api")
	testutil.Mkdirs(t, filepath.Join(ws, ".git"), filepath.Join(home, ".cargo", "bin"))
	t.Chdir(ws)
	return home, ws
}
