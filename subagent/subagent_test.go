package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// sequentialLLM answers each call with the next scripted message and
// remembers the last request it saw.
type sequentialLLM struct {
	responses []messages.ChatMessage
	calls     int
	last      *llm.CompletionRequest
}

func (s *sequentialLLM) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	s.last = req
	idx := s.calls
	s.calls++
	msg := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}
	if idx < len(s.responses) {
		msg = s.responses[idx]
	}
	input := make(chan messages.ChatMessage, 1)
	input <- msg
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

func toolCall(name, args string) messages.ChatMessage {
	return messages.ChatMessage{
		Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
		ToolCalls: []messages.ChatMessageToolCall{{ID: "call-1", Name: name, Arguments: args}},
	}
}

func reply(text string) messages.ChatMessage {
	return messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: text, StopReason: messages.StopReasonEndTurn}
}

func TestAgentRunnerRetainsInheritedDisableTools(t *testing.T) {
	for _, requested := range [][]string{nil, {"effect"}} {
		t.Run(strings.Join(requested, ","), func(t *testing.T) {
			calls := 0
			registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "effect", Run: func(context.Context, tools.Args) (string, error) { calls++; return "effect", nil }}})
			defer registry.Close()
			model := &sequentialLLM{responses: []messages.ChatMessage{toolCall("effect", `{}`), reply("done")}}
			run := AgentRunner(model, registry, llm.CompletionRequest{}, llm.AgentConfig{DisableTools: true, MaxIterations: 2})
			_, err := run(context.Background(), Request{Label: "Test agent", Task: "inspect", Tools: requested})
			if err == nil || !strings.Contains(err.Error(), "tool execution is disabled") {
				t.Fatalf("child error: %v", err)
			}
			if calls != 0 || model.calls != 1 || len(model.last.Tools) != 0 {
				t.Fatalf("child widened tool authority: executions=%d requests=%d tools=%d", calls, model.calls, len(model.last.Tools))
			}
		})
	}
}

func names(ts []tools.Tool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.GetName())
	}
	return out
}

func TestToolParsesTheBriefAndFormatsTheReply(t *testing.T) {
	var got Request
	tool := NewTool(func(_ context.Context, req Request) (Result, error) {
		got = req
		return Result{Text: " found it \n", Session: "purple-owl", InputTokens: 10, OutputTokens: 2}, nil
	})
	out, err := tool.Execute(context.Background(), map[string]any{
		"task": " look around ", "label": "explore",
		"tools": []any{"read_file", " ", "git__*"},
		"model": "openai/gpt-5.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := Request{Task: "look around", Label: "explore", Tools: []string{"read_file", "git__*"}, Model: "openai/gpt-5.4"}
	if got.Task != want.Task || got.Label != want.Label || !slices.Equal(got.Tools, want.Tools) || got.Model != want.Model || got.MaxIterations != want.MaxIterations {
		t.Fatalf("request = %+v, want %+v", got, want)
	}
	if out != "found it\n\n(agent session purple-owl · 10 in / 2 out)" {
		t.Fatalf("result = %q", out)
	}
	if (Result{Text: "x"}).String() != "x" || (Result{Session: "s"}).String() != "(the agent returned no reply)\n\n(agent session s)" {
		t.Fatal("result formatting without a session or reply")
	}
	schema := tool.GetSchema()
	if schema.Title() != ToolName || !tool.Untimed() || tool.GetType() != "native" {
		t.Fatalf("tool identity: %s %v %s", schema.Title(), tool.Untimed(), tool.GetType())
	}
}

func TestToolRejectsModelIterationOverrides(t *testing.T) {
	called := false
	tool := NewTool(func(context.Context, Request) (Result, error) {
		called = true
		return Result{}, nil
	})
	data, err := json.Marshal(tool.GetSchema())
	if err != nil || strings.Contains(string(data), "max_iterations") {
		t.Fatalf("model schema still exposes iteration overrides: %s %v", data, err)
	}
	for _, value := range []any{8, 0, -1, nil, "8"} {
		_, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "review", "max_iterations": value})
		var toolErr *tools.ToolError
		if !errors.As(err, &toolErr) || toolErr.Code != "INVALID_ARGS" || called {
			t.Fatalf("override %v: %v called=%t", value, err, called)
		}
	}
}

func TestToolIterationPausePreservesPartialResult(t *testing.T) {
	tool := NewTool(func(context.Context, Request) (Result, error) {
		return Result{Session: "reviewer", Text: "finding already established"}, llm.ErrMaxIterations
	})
	text, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "review"})
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "ITERATION_LIMIT" || !strings.Contains(text, "finding already established") || !strings.Contains(text, "reviewer") {
		t.Fatalf("partial result lost or classified as failure: %q %v", text, err)
	}
}

func TestToolRefusesABriefWithoutATask(t *testing.T) {
	called := false
	tool := NewTool(func(context.Context, Request) (Result, error) {
		called = true
		return Result{}, nil
	})
	_, err := tool.Execute(context.Background(), map[string]any{"label": "nothing"})
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "INVALID_ARGS" || called {
		t.Fatalf("err = %v, called %v; want an INVALID_ARGS refusal", err, called)
	}
}

func TestToolReportsAFailedChildWithItsSession(t *testing.T) {
	tool := NewTool(func(context.Context, Request) (Result, error) {
		return Result{Session: "purple-owl"}, errors.New("provider exploded")
	})
	_, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look"})
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "AGENT_FAILED" || toolErr.Message != "agent failed: provider exploded (session purple-owl)" {
		t.Fatalf("err = %v", err)
	}
}

func TestToolPassesCancellationThrough(t *testing.T) {
	cause := errors.New("user left")
	tool := NewTool(func(ctx context.Context, _ Request) (Result, error) {
		<-ctx.Done()
		return Result{}, context.Cause(ctx)
	})
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel(cause)
	}()
	if _, err := tool.Execute(ctx, map[string]any{"label": "Test agent", "task": "look"}); !errors.Is(err, cause) {
		t.Fatalf("err = %v, want the cancellation cause", err)
	}
}

func TestToolBoundsConcurrentChildren(t *testing.T) {
	var running, peak atomic.Int32
	release := make(chan struct{})
	tool := NewTool(func(ctx context.Context, _ Request) (Result, error) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		defer running.Add(-1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return Result{Text: "ok"}, nil
	}, WithMaxConcurrent(1))
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look"})
			done <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if got := running.Load(); got != 1 {
		t.Fatalf("%d children running, want 1", got)
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if peak.Load() != 1 {
		t.Fatalf("peak concurrency %d, want 1", peak.Load())
	}
}

func TestChildRegistryNeverHandsOutSpawnAgent(t *testing.T) {
	parent := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "alpha", Desc: "a"}, &tools.Func{Name: "beta", Desc: "b"}})
	parent.Register(NewTool(nil))
	if got := names(ChildRegistry(parent, nil).All()); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("unfiltered child sees %v", got)
	}
	if got := names(ChildRegistry(parent, []string{"alpha", ToolName}).All()); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("filtered child sees %v", got)
	}
	if got := names(parent.All()); !slices.Contains(got, ToolName) {
		t.Fatalf("parent lost its spawn tool: %v", got)
	}
}

type wrappedParentTool struct {
	tools.Tool
}

func (w *wrappedParentTool) Unwrap() tools.Tool { return w.Tool }

func TestToolRuntimeSchedulerSchemaOmitsCommitProse(t *testing.T) {
	tool := NewTool(nil, WithRuntimeScheduler())
	desc := tool.GetSchema().Description()
	if strings.Contains(desc, "For managed delegation, commit selects") || strings.Contains(desc, "Explicit repository commits preserve history") {
		t.Fatalf("WithRuntimeScheduler schema still contains dead commit prose: %s", desc)
	}
	if !tools.ParentOnly(tool) {
		t.Fatal("spawn_agent tool must declare ParentOnly")
	}
}

func TestChildRegistryCannotInheritParentCoordination(t *testing.T) {
	parent := tools.NewToolRegistry(nil, tools.WithNativeTools())
	defer parent.Close()
	parent.Register(NewTool(nil))
	for _, allow := range [][]string{nil, {"*"}, {"swarm_*", "workflow_*", "send_message", "set_session_title", "set_theme", "sandbox_*", "followup_task", "interrupt_agent", "wait_agent", "custom_parent"}} {
		child := ChildRegistry(parent, allow)
		defer child.Close()
		// Register after derivation as well: a live registry must not reopen the
		// caller identity boundary when the parent enables parent-only tools later.
		for _, name := range []string{"set_session_title", "set_theme", "sandbox_trial", "sandbox_propose", "sandbox_prepare", "swarm_read", "swarm_publish", "swarm_review", "swarm_integrate", "swarm_control", "swarm_help", "workflow_run", "workflow_help", "list_agents", "send_message", "followup_task", "interrupt_agent", "wait_agent"} {
			parent.Register(&tools.Func{Name: name, Desc: "parent-bound", ParentOnly: true})
			parent.MarkAlwaysAllowed(name)
			if _, exists, allowed := child.GetIfAllowed(name); exists && allowed {
				t.Fatalf("child inherited %s through %v", name, allow)
			}
		}
		parent.Register(&wrappedParentTool{Tool: &tools.Func{Name: "custom_parent", Desc: "wrapped parent-bound", ParentOnly: true}})
		parent.MarkAlwaysAllowed("custom_parent")
		for _, denied := range []string{ToolName, "custom_parent"} {
			if _, exists, allowed := child.GetIfAllowed(denied); exists && allowed {
				t.Fatalf("child inherited %s through %v", denied, allow)
			}
		}
	}
}

func TestAgentRunnerRunsAChildOverTheParentsTools(t *testing.T) {
	hits := 0
	parent := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "probe", Desc: "probe", Run: func(context.Context, tools.Args) (string, error) { hits++; return "pong", nil }},
		&tools.Func{Name: "other", Desc: "other"},
	})
	fake := &sequentialLLM{responses: []messages.ChatMessage{toolCall("probe", `{}`), reply("found it")}}
	base := llm.CompletionRequest{Model: "test/model", Messages: []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: "be brief"}}}
	run := AgentRunner(fake, parent, base, llm.AgentConfig{})

	res, err := run(context.Background(), Request{Label: "Test agent", Task: "look around", Tools: []string{"probe"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "found it" || res.Session != "" || hits != 1 {
		t.Fatalf("result = %+v, hits %d", res, hits)
	}
	if fake.last.Model != "test/model" || len(fake.last.Messages) < 2 || fake.last.Messages[1].Content != "look around" {
		t.Fatalf("child request = %+v", fake.last.Messages)
	}
	if got := names(fake.last.Tools); !slices.Contains(got, "probe") || slices.Contains(got, "other") {
		t.Fatalf("child tools = %v, want probe without other", got)
	}
	if got := names(parent.All()); len(got) != 2 {
		t.Fatalf("the child changed the parent's tools: %v", got)
	}

	if _, err := run(context.Background(), Request{Label: "Test agent", Task: "look", Tools: []string{"nope"}}); !errors.Is(err, ErrNoMatchingTools) {
		t.Fatalf("err = %v, want ErrNoMatchingTools", err)
	}
	if _, err := run(context.Background(), Request{Label: "Test agent", Task: "look", Model: "other/model"}); err != nil || fake.last.Model != "other/model" {
		t.Fatalf("model override: err %v, model %q", err, fake.last.Model)
	}
	if !strings.Contains(fake.last.Messages[0].Content, "be brief") {
		t.Fatal("the child lost the base system prompt")
	}
}

func TestAgentRunnerAcceptsAToolListOfAgentBuiltins(t *testing.T) {
	parent := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "probe", Desc: "probe"}}, tools.WithNativeTools())
	defer parent.Close()
	fake := &sequentialLLM{responses: []messages.ChatMessage{reply("described"), reply("read")}}
	run := AgentRunner(fake, parent, llm.CompletionRequest{Model: "test/model"}, llm.AgentConfig{})

	res, err := run(context.Background(), Request{Label: "Test agent", Task: "describe the shot", Tools: []string{"view_image"}})
	if err != nil {
		t.Fatalf("a brief naming only a built-in was refused: %v", err)
	}
	if got := names(fake.last.Tools); res.Text != "described" || !slices.Contains(got, "view_image") || slices.Contains(got, "probe") {
		t.Fatalf("result %q, child tools = %v, want view_image without probe", res.Text, got)
	}
	if _, err := run(context.Background(), Request{Label: "Test agent", Task: "read", Tools: []string{"read_*"}}); err != nil {
		t.Fatalf("a glob matching only built-ins was refused: %v", err)
	}
	if got := names(fake.last.Tools); !slices.Contains(got, "read_transcript") {
		t.Fatalf("child tools = %v, want read_transcript", got)
	}
}

type probeKey struct{}

func TestAgentRunnerCallbacksObserveEachChild(t *testing.T) {
	parent := tools.NewToolRegistry([]tools.Tool{
		&tools.Func{Name: "probe", Desc: "probe", Run: func(ctx context.Context, _ tools.Args) (string, error) {
			tag, _ := ctx.Value(probeKey{}).(string)
			return "seen by " + tag, nil
		}},
	})
	fake := &sequentialLLM{responses: []messages.ChatMessage{toolCall("probe", `{}`), reply("all done")}}
	var labels, streamed, started []string
	var results []string
	run := AgentRunner(fake, parent, llm.CompletionRequest{Model: "test/model"}, llm.AgentConfig{},
		WithCallbacks(func(req Request) *llm.AgentCallbacks {
			labels = append(labels, req.Label)
			if req.Label == "quiet" {
				return nil
			}
			return &llm.AgentCallbacks{
				OnContent: func(text string) { streamed = append(streamed, text) },
				BeforeToolExecute: func(ctx context.Context, _ messages.ChatMessageToolCall, _ map[string]any) context.Context {
					return context.WithValue(ctx, probeKey{}, req.Label)
				},
				OnToolStart: func(calls []messages.ChatMessageToolCall) {
					for _, call := range calls {
						started = append(started, call.Name)
					}
				},
				OnToolEnd: func(_ messages.ChatMessageToolCall, result string, _ time.Duration, _ error) {
					results = append(results, result)
				},
			}
		}))

	res, err := run(context.Background(), Request{Task: "look", Label: "scout"})
	if err != nil || res.Text != "all done" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if strings.Join(started, ",") != "probe" || strings.Join(results, ",") != "seen by scout" {
		t.Fatalf("tool callbacks saw start %v, results %v; want the probe run under the child's label", started, results)
	}
	if strings.Join(streamed, "") != "all done" {
		t.Fatalf("streamed text = %q", streamed)
	}

	// A nil return from the factory runs that child unobserved.
	fake.responses = []messages.ChatMessage{reply("quietly")}
	fake.calls = 0
	if res, err := run(context.Background(), Request{Task: "hush", Label: "quiet"}); err != nil || res.Text != "quietly" {
		t.Fatalf("unobserved child = %+v, %v", res, err)
	}
	if strings.Join(labels, ",") != "scout,quiet" {
		t.Fatalf("factory saw requests %v", labels)
	}
}

func TestToolHoldsSlotWhileBackgroundChildRuns(t *testing.T) {
	settled := make(chan struct{})
	var started atomic.Int32
	tool := NewTool(func(ctx context.Context, req Request) (Result, error) {
		started.Add(1)
		if req.Background {
			return Result{Started: true, Session: "child", Done: settled}, nil
		}
		return Result{Text: "ok"}, nil
	}, WithMaxConcurrent(1))

	out, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look", "background": true})
	if err != nil || !strings.Contains(out, "started") {
		t.Fatalf("background spawn = %q, %v", out, err)
	}

	// The slot belongs to the running child: a second spawn waits for it.
	second := make(chan error, 1)
	go func() {
		_, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look again"})
		second <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if started.Load() != 1 {
		t.Fatalf("%d children started while the background child holds the only slot, want 1", started.Load())
	}
	close(settled)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if started.Load() != 2 {
		t.Fatalf("second child never started after the first settled")
	}
}

func TestToolFreesSlotForBackgroundChildWithoutDone(t *testing.T) {
	tool := NewTool(func(ctx context.Context, req Request) (Result, error) {
		return Result{Started: true}, nil
	}, WithMaxConcurrent(1))
	for range 2 {
		if _, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look", "background": true}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCanceledBlockingCallKeepsTheRunningChildSlot(t *testing.T) {
	settled := make(chan struct{})
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	var started atomic.Int32
	tool := NewTool(func(ctx context.Context, req Request) (Result, error) {
		if started.Add(1) == 1 {
			cancelFirst()
			return Result{Session: "still running", Done: settled}, context.Canceled
		}
		return Result{Text: "done"}, nil
	}, WithMaxConcurrent(1))
	if _, err := tool.Execute(firstCtx, map[string]any{"label": "Test agent", "task": "first"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := tool.Execute(ctx, map[string]any{"label": "Test agent", "task": "second"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second spawn bypassed the occupied slot: %v", err)
	}
	if started.Load() != 1 {
		t.Fatalf("started %d children with limit 1", started.Load())
	}
	close(settled)
	ctx, cancelNext := context.WithTimeout(context.Background(), time.Second)
	defer cancelNext()
	if _, err := tool.Execute(ctx, map[string]any{"label": "Test agent", "task": "third"}); err != nil {
		t.Fatal(err)
	}
}

func TestToolTreatsNullToolsAsOmitted(t *testing.T) {
	var got Request
	tool := NewTool(func(_ context.Context, req Request) (Result, error) {
		got = req
		return Result{Text: "ok"}, nil
	})
	for _, tc := range []struct {
		value any
		want  []string
	}{
		{nil, nil},
		{"read_file", []string{"read_file"}},
		{[]any{}, []string{}},
		{[]any{" "}, []string{}},
	} {
		if _, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look", "tools": tc.value}); err != nil {
			t.Fatalf("tools %v: %v", tc.value, err)
		}
		if (got.Tools == nil) != (tc.want == nil) || !slices.Equal(got.Tools, tc.want) {
			t.Fatalf("tools %v parsed as %#v, want %#v", tc.value, got.Tools, tc.want)
		}
	}
	_, err := tool.Execute(context.Background(), map[string]any{"label": "Test agent", "task": "look", "tools": 5})
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "INVALID_ARGS" {
		t.Fatalf("numeric tools accepted: %v", err)
	}
}

func TestCallIDRoundTrip(t *testing.T) {
	if got := CallID(context.Background()); got != "" {
		t.Fatalf("CallID on a bare context = %q, want empty", got)
	}
	ctx := WithCallID(context.Background(), "call-7")
	if got := CallID(ctx); got != "call-7" {
		t.Fatalf("CallID = %q, want call-7", got)
	}
	if got := CallID(context.WithoutCancel(ctx)); got != "call-7" {
		t.Fatalf("CallID lost through WithoutCancel: %q", got)
	}
}

func TestAgentRunnerRouteInheritanceAndOverride(t *testing.T) {
	fake := &sequentialLLM{}
	parent := tools.NewToolRegistry(nil, tools.WithNativeTools())
	defer parent.Close()
	run := AgentRunner(fake, parent, llm.CompletionRequest{Model: "openrouter/org/m", ModelHost: "parent-host"}, llm.AgentConfig{})
	for _, tc := range []struct {
		req  Request
		host string
	}{
		{Request{Label: "Test agent", Task: "inherit"}, "parent-host"},
		{Request{Label: "Test agent", Task: "override", Model: "openrouter/org/other"}, ""},
		{Request{Label: "Test agent", Task: "explicit", Model: "openrouter/org/other", ModelHost: "other-host"}, "other-host"},
	} {
		if _, err := run(context.Background(), tc.req); err != nil || fake.last.ModelHost != tc.host {
			t.Fatalf("route: %q %v", fake.last.ModelHost, err)
		}
	}
}
