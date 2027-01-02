package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

func completion(value string) messages.ChatMessage {
	return iterationTool("complete", completionToolName, `{"value":`+value+`}`)
}

var boolResultSchema = map[string]any{"type": "boolean"}

func TestStructuredCompletionPreservesSchemaReferences(t *testing.T) {
	t.Parallel()
	shape := map[string]any{
		"type": "object", "properties": map[string]any{"name": map[string]any{"$ref": "#/$defs/name"}},
		"required": []string{"name"}, "$defs": map[string]any{"name": map[string]any{"type": "string", "minLength": 1}},
		"default": map[string]any{"$ref": "#/literal-data"},
	}
	state, err := newStructuredResult(&Execution{Request: AgentRequest{Schema: shape}}, "task", true)
	if err != nil {
		t.Fatal(err)
	}
	registry := tools.NewToolRegistry(nil, tools.WithNativeTools())
	defer registry.Close()
	state.register(registry)
	tool, _ := registry.Get(completionToolName)
	wrapped := &schema.Schema{Raw: tool.GetSchema().Raw}
	if err = wrapped.Validate(`{"value":{"name":"ok"}}`); err != nil {
		t.Fatal(err)
	}
	if err = wrapped.Validate(`{"value":{"name":""}}`); err == nil {
		t.Fatal("nested schema lost constraint")
	}
	if shape["properties"].(map[string]any)["name"].(map[string]any)["$ref"] != "#/$defs/name" {
		t.Fatal("mutated caller's schema")
	}
	if state.toolValueSchema["default"].(map[string]any)["$ref"] != "#/literal-data" {
		t.Fatal("rewrote literal JSON")
	}
}

// A key that differs from the schema only by case trips additionalProperties
// before required, so the correction names the schema's spelling, including
// for a property declared under $defs and for a value sent as a JSON string.
// A key the schema does not declare in any spelling gets no hint.
func TestStructuredCorrectionNamesMiscasedKeys(t *testing.T) {
	t.Parallel()
	shape := map[string]any{"type": "object",
		"properties": map[string]any{"findings": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/finding"}}},
		"required":   []any{"findings"}, "additionalProperties": false,
		"$defs": map[string]any{"finding": map[string]any{"type": "object",
			"properties": map[string]any{"topic": map[string]any{"type": "string"}, "detail": map[string]any{"type": "string"}},
			"required":   []any{"topic", "detail"}, "additionalProperties": false}}}
	state, err := newStructuredResult(&Execution{Request: AgentRequest{Schema: shape}}, "task", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value string
		want        []string
		absent      string
	}{
		{"definition key", `{"findings":[{"topic":"t","Detail":"d"}]}`, []string{`unexpected additional properties ["Detail"] (did you mean "detail"?)`}, ""},
		{"several keys", `{"findings":[{"Topic":"t","Detail":"d"}]}`, []string{`(did you mean "detail", "topic"?)`}, ""},
		{"json string", `"{\"findings\":[{\"topic\":\"t\",\"Detail\":\"d\"}]}"`, []string{"value is a JSON string; decoding it gives a value that is also invalid: ", `(did you mean "detail"?)`}, ""},
		{"unknown key", `{"findings":[{"topic":"t","detail":"d","extra":1}]}`, []string{`unexpected additional properties ["extra"]`}, "did you mean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := state.decode(`{"value":`+tc.value+`}`, true)
			if err == nil {
				t.Fatal("invalid value accepted")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want %q", err, want)
				}
			}
			if tc.absent != "" && strings.Contains(err.Error(), tc.absent) {
				t.Fatalf("error = %v, must not contain %q", err, tc.absent)
			}
		})
	}
}

func TestStructuredWorkflowReadsThenCompletes(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		if req.ResponseSchema != nil {
			t.Error("investigation was constrained by response_format")
		}
		found := false
		for _, tool := range req.Tools {
			if tool.GetName() == "swarm_submit" {
				t.Error("ambiguous final submission tool")
			}
			if tool.GetName() == completionToolName {
				found = true
			}
		}
		if !found {
			t.Error("missing completion tool")
		}
		if calls.Add(1) == 1 {
			return iterationTool("read", "read_file", `{"path":"evidence.txt"}`)
		}
		if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "verified fixture") {
			t.Error("read result missing")
		}
		return completion(`{"answer":"verified fixture"}`)
	}), 1, 1)
	if err := os.WriteFile(filepath.Join(r.config.Root, "evidence.txt"), []byte("verified fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.config.Registry.LoadToolAuto("read_file"); err != nil {
		t.Fatal(err)
	}
	source := `polly.defineWorkflow({name:"typed",inputSchema:polly.schema.object({}),async run(){return await polly.agent({label:"Test agent",task:"Read evidence.txt and report",readOnly:true,schema:polly.schema.object({answer:polly.schema.string()})});}});`
	report, err := r.RunWorkflow(context.Background(), source, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	value := report.Output.(map[string]any)["value"]
	s, _ := r.State(context.Background())
	for _, e := range s.Executions {
		if e.Status != "completed" || e.Completion == nil || e.Iterations != 2 || e.ResultCorrections != 0 {
			t.Fatalf("execution=%+v", e)
		}
		if !reflect.DeepEqual(e.Result.Value, value) || !reflect.DeepEqual(s.Tasks[e.Result.Task].Result, value) || s.Tasks[e.Result.Task].Status != "done" {
			t.Fatal("workflow and task results differ")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("extra call: %d", calls.Load())
	}
}

func TestStructuredResultCorrections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		responses   []messages.ChatMessage
		wantErr     bool
		corrections int
	}{
		{"prose", []messages.ChatMessage{answer("done"), completion("true")}, false, 1},
		{"published prose", []messages.ChatMessage{iterationTool("publish", "swarm_publish", `{"text":"finding"}`), answer("see publication"), completion("true")}, false, 1},
		{"invalid then valid", []messages.ChatMessage{completion(`"wrong"`), completion("true")}, false, 1},
		{"two corrections", []messages.ChatMessage{answer("done"), completion(`"wrong"`), completion("true")}, false, 2},
		{"three corrections", []messages.ChatMessage{answer("done"), completion(`"wrong"`), answer("still done"), completion("true")}, false, 3},
		{"fourth failure", []messages.ChatMessage{answer("done"), completion(`"wrong"`), answer("still done"), completion(`"wrong again"`)}, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var lasts []string
			r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
				lasts = append(lasts, req.Messages[len(req.Messages)-1].Content)
				if calls >= len(tc.responses) {
					t.Error("unexpected model call")
					return answer("")
				}
				msg := tc.responses[calls]
				calls++
				msg.SetTokenUsage(10, 2)
				return msg
			}), 1, 1)
			result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema})
			if (err != nil) != tc.wantErr {
				t.Fatalf("result=%+v error=%v", result, err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "after three corrections") {
				t.Fatal(err)
			}
			// Each correction tells the model how many attempts remain.
			seen := strings.Join(lasts, "\n")
			if tc.corrections >= 1 && !strings.Contains(seen, "Correction 1 of 3; 2 more corrections remain after this one, then an invalid result fails the task.") {
				t.Fatalf("first correction lacks its countdown: %q", lasts)
			}
			if tc.corrections >= 2 && !strings.Contains(seen, "Correction 2 of 3; 1 more correction remains after this one, then an invalid result fails the task.") {
				t.Fatalf("second correction lacks its countdown: %q", lasts)
			}
			if tc.corrections >= 3 && !strings.Contains(seen, "Correction 3 of 3; the next invalid result fails the task.") {
				t.Fatalf("third correction lacks its countdown: %q", lasts)
			}
			if !tc.wantErr && result.Value != true {
				t.Fatalf("value=%#v", result.Value)
			}
			s, _ := r.State(context.Background())
			for _, e := range s.Executions {
				if e.ResultCorrections != tc.corrections || e.Iterations != calls || e.Usage.Samples != calls || *e.Usage.InputTokens != calls*10 {
					t.Fatalf("accounting=%+v", e)
				}
				if tc.wantErr && (e.Completion != nil || s.Tasks[result.Task].Status != "blocked") {
					t.Fatal("invalid result was submitted")
				}
			}
			if calls != len(tc.responses) {
				t.Fatalf("calls=%d", calls)
			}
		})
	}
}

func TestStructuredValuesAndStrictArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw string
		want      any
		invalid   bool
		// located marks a malformed argument string whose correction must
		// name the byte where the JSON broke.
		located bool
	}{
		{"object", `{"value":{"a":1}}`, map[string]any{"a": float64(1)}, false, false},
		{"array", `{"value":[1,"two"]}`, []any{float64(1), "two"}, false, false},
		{"string", `{"value":"text"}`, "text", false, false},
		{"number", `{"value":42}`, float64(42), false, false},
		{"null", `{"value":null}`, nil, false, false},
		{"duplicate", `{"value":1,"value":2}`, nil, true, false},
		{"nested duplicate", `{"value":{"a":1,"a":2}}`, nil, true, false},
		{"trailing", `{"value":1} {}`, nil, true, true},
		{"missing", `{}`, nil, true, false},
		{"extra", `{"value":1,"extra":2}`, nil, true, false},
		{"malformed", `{`, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var correction string
			r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
				calls++
				if calls == 1 {
					return iterationTool("finish", completionToolName, tc.raw)
				}
				correction = req.Messages[len(req.Messages)-1].Content
				return completion(`null`)
			}), 1, 1)
			result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "transform", ReadOnly: true, Schema: map[string]any{}})
			if err != nil || !reflect.DeepEqual(result.Value, tc.want) {
				t.Fatalf("value=%#v err=%v", result.Value, err)
			}
			if tc.located && (!strings.Contains(correction, "Error parsing arguments:") || !strings.Contains(correction, "at byte ")) {
				t.Fatalf("correction does not locate the fault: %q", correction)
			}
			wantCalls := 1
			if tc.invalid {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Fatalf("calls=%d want=%d", calls, wantCalls)
			}
			s, _ := r.State(context.Background())
			for _, e := range s.Executions {
				if e.Completion == nil {
					t.Fatal("null lost acceptance marker")
				}
			}
		})
	}
}

func TestStructuredToolsDisabled(t *testing.T) {
	t.Parallel()
	for _, inherited := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "inherited"}[inherited], func(t *testing.T) {
			calls := 0
			r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
				if len(req.Tools) != 0 || req.ResponseSchema == nil {
					t.Error("changed disabled-tool authority")
				}
				calls++
				if calls == 1 {
					return answer("not json")
				}
				return answer("true")
			}), 1, 1)
			req := AgentRequest{Label: "Test agent", Task: "transform", ReadOnly: true, Schema: boolResultSchema}
			if inherited {
				r.UpdateDefaults(r.config.Request, llm.AgentConfig{MaxIterations: 5, DisableTools: true}, nil)
			} else {
				req.Tools = []string{}
			}
			result, err := r.Agent(context.Background(), "", req)
			if err != nil || result.Value != true || calls != 2 {
				t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
			}
		})
	}
}

func TestStructuredBudgetAndDenial(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"budget", "denied", "mixed denial"} {
		t.Run(kind, func(t *testing.T) {
			r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
				if kind == "budget" {
					return answer("premature")
				}
				msg := completion("true")
				if kind == "mixed denial" {
					msg.ToolCalls = append(msg.ToolCalls, messages.ChatMessageToolCall{ID: "list", Name: "list_agents", Arguments: `{}`})
				}
				return msg
			}), 1, 1)
			if kind != "budget" {
				r.config.Callbacks = func(context.Context, Member) *llm.AgentCallbacks {
					return &llm.AgentCallbacks{ApproveToolCalls: func(ctx context.Context, c []messages.ChatMessageToolCall) ([]bool, error) {
						approved := make([]bool, len(c))
						for i, call := range c {
							approved[i] = call.Name != completionToolName
						}
						return approved, nil
					}}
				}
			}
			result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 1})
			if err == nil {
				t.Fatalf("unexpected completion: %+v", result)
			}
			if kind == "budget" && !llm.IsIterationLimit(err) {
				t.Fatal(err)
			}
			s, _ := r.State(context.Background())
			for _, e := range s.Executions {
				wantCorrections := 0
				if kind == "budget" {
					wantCorrections = 1
					if e.PendingResultCorrection == "" {
						t.Fatal("lost correction at budget boundary")
					}
				}
				if e.Completion != nil || e.ResultCorrections != wantCorrections {
					t.Fatalf("unearned completion/correction: %+v", e)
				}
			}
		})
	}
}

func TestStructuredCompletionWinsOverWait(t *testing.T) {
	t.Parallel()
	for _, waitFirst := range []bool{false, true} {
		r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
			msg := completion("true")
			msg.ToolCalls = append(msg.ToolCalls, messages.ChatMessageToolCall{ID: "wait", Name: "wait_agent", Arguments: `{}`})
			if waitFirst {
				msg.ToolCalls[0], msg.ToolCalls[1] = msg.ToolCalls[1], msg.ToolCalls[0]
			}
			return msg
		}), 1, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		result, err := r.Agent(ctx, "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 1})
		cancel()
		if err != nil || result.Value != true {
			t.Errorf("waitFirst=%v result=%+v err=%v", waitFirst, result, err)
		}
		s, err := r.State(t.Context())
		if err != nil || len(s.Executions) != 1 {
			t.Fatalf("state=%+v err=%v", s, err)
		}
		for _, e := range s.Executions {
			if e.Status != "completed" || e.Completion == nil || e.ResultCorrections != 0 {
				t.Errorf("waitFirst=%v status=%s completion=%v corrections=%d", waitFirst, e.Status, e.Completion, e.ResultCorrections)
			}
		}
	}
}

func TestStructuredResultInMixedBatch(t *testing.T) {
	t.Parallel()
	var reports atomic.Int32
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		msg := completion("true")
		msg.ToolCalls = append(msg.ToolCalls,
			messages.ChatMessageToolCall{ID: "list", Name: "list_agents", Arguments: `{}`},
			messages.ChatMessageToolCall{ID: "duplicate", Name: completionToolName, Arguments: `{"value":false}`},
		)
		return msg
	}), 1, 1)
	r.config.Callbacks = func(context.Context, Member) *llm.AgentCallbacks {
		return &llm.AgentCallbacks{OnToolResult: func(call messages.ChatMessageToolCall, receipt messages.ChatMessage) {
			if ok, known := receipt.ToolSucceeded(); !known || ok != (call.ID != "duplicate") {
				t.Errorf("unexpected result for %s: %s", call.ID, receipt.Content)
			}
			reports.Add(1)
		}}
	}
	result, err := r.Agent(t.Context(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 1})
	if err != nil || result.Value != true || reports.Load() != 3 {
		t.Fatalf("result=%+v err=%v receipts=%d", result, err, reports.Load())
	}
	s, _ := r.State(context.Background())
	for _, e := range s.Executions {
		if e.Completion == nil || e.ResultCorrections != 0 {
			t.Fatalf("completion after a mixed batch: %+v", e)
		}
	}
}

func waitStructuredExecution(t *testing.T, r *Runtime, member string) {
	t.Helper()
	r.mu.Lock()
	i := r.active[member]
	r.mu.Unlock()
	if i != nil {
		select {
		case <-i.done:
		case <-time.After(10 * time.Second):
			t.Fatal("resume stalled")
		}
	}
}

func TestStructuredAcceptedRecoveryWithoutModelCall(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		calls.Add(1)
		return completion("true")
	}), 1, 1)
	result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the final receipt checkpoint but before finish.
	if err = r.update(context.Background(), func(s *State) error {
		m := s.Members[result.Session]
		e := s.Executions[m.Execution]
		e.Status = "paused"
		e.Result = nil
		task := s.Tasks[result.Task]
		task.Status = "running"
		task.Result = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = r.Resume(context.Background(), result.Session, 0); err != nil {
		t.Fatal(err)
	}
	waitStructuredExecution(t, r, result.Session)
	s, _ := r.State(context.Background())
	e := s.Executions[s.Members[result.Session].Execution]
	if calls.Load() != 1 || e.Status != "completed" || e.Result.Value != true || e.Iterations != 1 {
		t.Fatalf("calls=%d execution=%+v", calls.Load(), e)
	}
}

func TestStructuredCorrectionsPersistAcrossResume(t *testing.T) {
	t.Parallel()
	calls := 0
	r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		calls++
		if calls > 1 && !strings.Contains(req.Messages[len(req.Messages)-1].Content, "Invalid final result:") {
			t.Error("model retry did not receive corrective feedback")
		}
		return answer("premature")
	}), 1, 1)
	result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 2})
	if !llm.IsIterationLimit(err) {
		t.Fatal(err)
	}
	if err = r.ResumeWithIterations(context.Background(), result.Session, 3); err != nil {
		t.Fatal(err)
	}
	waitStructuredExecution(t, r, result.Session)
	s, _ := r.State(context.Background())
	e := s.Executions[s.Members[result.Session].Execution]
	if e.Status != "failed" || e.ResultCorrections != 3 || calls != 4 || e.PendingResultCorrection != "" || !strings.Contains(e.Error, "after three corrections") {
		t.Fatalf("calls=%d execution=%+v", calls, e)
	}
}

func TestStructuredCorrectionsSurviveSingleCallGrants(t *testing.T) {
	t.Parallel()
	for _, toolFree := range []bool{false, true} {
		t.Run(map[bool]string{false: "completion tool", true: "direct JSON"}[toolFree], func(t *testing.T) {
			var calls atomic.Int32
			r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
				if last := req.Messages[len(req.Messages)-1].Content; calls.Add(1) > 1 && !strings.Contains(last, "Invalid final result:") {
					t.Error("lost pending corrective input")
				} else if calls.Load() > 1 && !strings.Contains(last, resultIsFinal) {
					// A correction that does not say so invites a probe
					// value, which validates and becomes the result.
					t.Errorf("correction does not say acceptance is final: %q", last)
				}
				return answer("premature")
			}), 1, 1)
			req := AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 1}
			if toolFree {
				req.Tools = []string{}
			}
			result, err := r.Agent(context.Background(), "", req)
			if !llm.IsIterationLimit(err) {
				t.Fatal(err)
			}
			for attempt := 2; attempt <= maxResultCorrections+1; attempt++ {
				if err = r.ResumeWithIterations(context.Background(), result.Session, 1); err != nil {
					t.Fatal(err)
				}
				waitStructuredExecution(t, r, result.Session)
				s, _ := r.State(context.Background())
				e := s.Executions[s.Members[result.Session].Execution]
				if int(calls.Load()) != attempt || e.ResultCorrections != min(attempt, maxResultCorrections) {
					t.Fatalf("calls=%d execution=%+v", calls.Load(), e)
				}
				if attempt <= maxResultCorrections && (e.Status != "paused" || e.PendingResultCorrection == "") {
					t.Fatalf("lost pending correction: %+v", e)
				}
				if attempt == maxResultCorrections+1 && (e.Status != "failed" || !strings.Contains(e.Error, "after three corrections")) {
					t.Fatalf("last invalid final did not fail: %+v", e)
				}
			}
		})
	}
}

func TestStructuredContinuationDoesNotReuseCompletion(t *testing.T) {
	t.Parallel()
	calls := 0
	r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		calls++
		if calls == 1 {
			return completion("true")
		}
		if calls == 3 {
			for _, tool := range req.Tools {
				if tool.GetName() == completionToolName {
					t.Error("direct continuation inherited a completion tool")
				}
			}
			if req.ResponseSchema != nil {
				t.Error("direct continuation inherited a result schema")
			}
			return answer("plain result")
		}
		return completion(`"new"`)
	}), 1, 3)
	first, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "first", ReadOnly: true, Schema: boolResultSchema})
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Agent(context.Background(), "", AgentRequest{Task: "second", Session: first.Session, Schema: map[string]any{"type": "string"}})
	if err != nil || second.Value != "new" || calls != 2 {
		t.Fatalf("result=%+v err=%v calls=%d", second, err, calls)
	}
	third, err := r.Agent(context.Background(), "", AgentRequest{Task: "third", Session: first.Session})
	if err != nil || third.Value != "plain result" || calls != 3 {
		t.Fatalf("result=%+v err=%v calls=%d", third, err, calls)
	}
}

func TestStructuredCancellationNeverCorrects(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		cancel()
		return answer("premature")
	}), 1, 1)
	_, err := r.Agent(ctx, "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestStructuredParallelLargeResults(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("evidence ", 65536)
	r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
		value := "second"
		if strings.Contains(req.Messages[len(req.Messages)-1].Content, "first") {
			value = large
		}
		return completion(tools.Result(value))
	}), 2, 2)
	report, err := r.RunWorkflow(context.Background(), `polly.defineWorkflow({name:"parallel",inputSchema:polly.schema.object({}),run(){return polly.parallel(["first","second"],task=>polly.agent({label:task,task,readOnly:true,schema:polly.schema.string()}),{errors:"throw_after_all"})}})`, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	rows := report.Output.([]any)
	if rows[0].(map[string]any)["value"].(map[string]any)["value"] != large || rows[1].(map[string]any)["value"].(map[string]any)["value"] != "second" {
		t.Fatal("parallel values truncated or crossed")
	}
	s, _ := r.State(context.Background())
	if len(s.Executions) != 2 {
		t.Fatal("wrong executions")
	}
	for _, e := range s.Executions {
		if e.Completion == nil || !reflect.DeepEqual(e.Completion.Value, e.Result.Value) {
			t.Fatal("durable value changed")
		}
	}
}

func TestStructuredCheckpointFencesAcceptance(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"generation", "owner", "missing receipt"} {
		t.Run(kind, func(t *testing.T) {
			r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage { return completion("true") }), 1, 1)
			if kind == "missing receipt" {
				r.config.DurableMessages = func(input []messages.ChatMessage) []messages.ChatMessage {
					var output []messages.ChatMessage
					for _, message := range input {
						if message.Role != messages.MessageRoleTool || message.ToolName != completionToolName {
							output = append(output, message)
						}
					}
					return output
				}
			}
			r.config.Callbacks = func(_ context.Context, m Member) *llm.AgentCallbacks {
				return &llm.AgentCallbacks{OnToolResult: func(call messages.ChatMessageToolCall, receipt messages.ChatMessage) {
					if call.Name != completionToolName || kind == "missing receipt" {
						return
					}
					if err := r.update(context.Background(), func(s *State) error {
						e := s.Executions[s.Members[m.ID].Execution]
						if kind == "generation" {
							e.Generation++
						} else {
							s.Tasks[s.Members[m.ID].Task].Owner = "new-owner"
						}
						return nil
					}); err != nil {
						t.Error(err)
					}
				}}
			}
			_, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema})
			if err == nil {
				t.Fatal("stale completion succeeded")
			}
			s, _ := r.State(context.Background())
			for _, e := range s.Executions {
				if e.Completion != nil || e.Status == "completed" {
					t.Fatalf("stale completion persisted: %+v", e)
				}
			}
		})
	}
}

func TestStructuredUncertainCompletionIsNotAccepted(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		calls.Add(1)
		return completion("true")
	}), 1, 1)
	result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: boolResultSchema, MaxIterations: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.update(context.Background(), func(s *State) error {
		m := s.Members[result.Session]
		e := s.Executions[m.Execution]
		e.Completion = nil
		e.Result = nil
		e.Status = "paused"
		s.Tasks[m.Task].Status = "running"
		s.Tasks[m.Task].Result = nil
		e.Intent = []messages.ChatMessage{iterationTool("uncertain", completionToolName, `{"value":false}`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = r.Resume(context.Background(), result.Session, 0); err != nil {
		t.Fatal(err)
	}
	waitStructuredExecution(t, r, result.Session)
	s, _ := r.State(context.Background())
	e := s.Executions[s.Members[result.Session].Execution]
	if calls.Load() != 2 || e.Status != "completed" || e.Result.Value != true || e.Completion.CallID == "uncertain" {
		t.Fatalf("uncertain result accepted: calls=%d execution=%+v", calls.Load(), e)
	}
}

var answerObjectSchema = map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}, "required": []any{"answer"}, "additionalProperties": false}

// A value sent as a JSON string is decoded once and accepted when the decoded
// value validates; a string a schema accepts is never touched, and a wrapped
// value that is still invalid reports the inner error.
func TestStructuredCompletionDecodesStringWrappedValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		schema      map[string]any
		responses   []string
		want        any
		corrections int
		correction  string
	}{
		{"wrapped object", answerObjectSchema, []string{`"{\"answer\":\"ok\"}"`}, map[string]any{"answer": "ok"}, 0, ""},
		{"any schema keeps the string", map[string]any{}, []string{`"{\"a\":1}"`}, `{"a":1}`, 0, ""},
		{"wrapped invalid then valid", answerObjectSchema, []string{`"{\"answer\":1}"`, `{"answer":"ok"}`}, map[string]any{"answer": "ok"}, 1, "decoding it gives a value that is also invalid"},
		{"wrapped boolean", boolResultSchema, []string{`"true"`}, true, 0, ""},
		{"wrapped mis-cased key", answerObjectSchema, []string{`"{\"Answer\":\"ok\"}"`, `{"answer":"ok"}`}, map[string]any{"answer": "ok"}, 1, `(did you mean "answer"?)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var lasts []string
			r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
				lasts = append(lasts, req.Messages[len(req.Messages)-1].Content)
				if calls >= len(tc.responses) {
					t.Error("unexpected model call")
					return answer("")
				}
				msg := completion(tc.responses[calls])
				calls++
				return msg
			}), 1, 1)
			result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "transform", ReadOnly: true, Schema: tc.schema})
			if err != nil || !reflect.DeepEqual(result.Value, tc.want) {
				t.Fatalf("value=%#v err=%v", result.Value, err)
			}
			if calls != len(tc.responses) {
				t.Fatalf("calls=%d", calls)
			}
			s, _ := r.State(context.Background())
			for _, e := range s.Executions {
				if e.ResultCorrections != tc.corrections || e.Completion == nil || !reflect.DeepEqual(e.Completion.Value, tc.want) {
					t.Fatalf("execution=%+v", e)
				}
			}
			if tc.correction != "" && (len(lasts) < 2 || !strings.Contains(lasts[1], tc.correction)) {
				t.Fatalf("correction = %q, want %q", lasts, tc.correction)
			}
		})
	}
}

// The decoded value is what the checkpoint keeps, so a resume re-validates
// it without another model call.
func TestStructuredStringWrappedValueSurvivesResume(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		calls.Add(1)
		return completion(`"{\"answer\":\"ok\"}"`)
	}), 1, 1)
	result, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "check", ReadOnly: true, Schema: answerObjectSchema, MaxIterations: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.update(context.Background(), func(s *State) error {
		m := s.Members[result.Session]
		e := s.Executions[m.Execution]
		e.Status = "paused"
		e.Result = nil
		task := s.Tasks[result.Task]
		task.Status = "running"
		task.Result = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = r.Resume(context.Background(), result.Session, 0); err != nil {
		t.Fatal(err)
	}
	waitStructuredExecution(t, r, result.Session)
	s, _ := r.State(context.Background())
	e := s.Executions[s.Members[result.Session].Execution]
	if want := map[string]any{"answer": "ok"}; calls.Load() != 1 || e.Status != "completed" || !reflect.DeepEqual(e.Result.Value, want) {
		t.Fatalf("calls=%d execution=%+v", calls.Load(), e)
	}
}

// A correction never quotes a large value back: a root type mismatch is
// reported by type alone, and any other library message is elided, with the
// key hint appended after the cut so the double elision keeps it.
func TestStructuredCorrectionOmitsLargeValues(t *testing.T) {
	t.Parallel()
	enumSchema := map[string]any{"type": "object", "properties": map[string]any{"kind": map[string]any{"enum": []any{"a"}}}, "required": []any{"kind"}}
	for _, tc := range []struct {
		name   string
		schema map[string]any
		first  string
		valid  string
		want   []string
		absent string
		limit  int
	}{
		{"string for object", answerObjectSchema, `"` + strings.Repeat("x", 40000) + `"`, `{"answer":"ok"}`,
			[]string{"value has type string, want object (send the object itself, not a JSON string)", "Correction 1 of 3"}, "xxxxxxxxxx", 1024},
		{"nested enum", enumSchema, `{"kind":"` + strings.Repeat("y", 5000) + `"}`, `{"kind":"a"}`,
			[]string{"bytes elided] ...", "enum"}, strings.Repeat("y", 600), 2*resultErrorBytes + 256},
		{"mis-cased key", answerObjectSchema, `{"Answer":"` + strings.Repeat("x", 40000) + `"}`, `{"answer":"ok"}`,
			[]string{`unexpected additional properties ["Answer"] (did you mean "answer"?)`, "Correction 1 of 3"}, "xxxxxxxxxx", 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var correction string
			r := runtimeTest(t, modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
				calls++
				if calls == 1 {
					return completion(tc.first)
				}
				correction = req.Messages[len(req.Messages)-1].Content
				return completion(tc.valid)
			}), 1, 1)
			if _, err := r.Agent(context.Background(), "", AgentRequest{Label: "Test agent", Task: "transform", ReadOnly: true, Schema: tc.schema}); err != nil {
				t.Fatal(err)
			}
			if calls != 2 {
				t.Fatalf("calls=%d", calls)
			}
			for _, want := range tc.want {
				if !strings.Contains(correction, want) {
					t.Fatalf("correction lacks %q: %q", want, correction)
				}
			}
			if strings.Contains(correction, tc.absent) || len(correction) > tc.limit {
				t.Fatalf("correction quotes the value (%d bytes): %q", len(correction), correction)
			}
		})
	}
}

func TestElideMiddleKeepsUTF8(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 600)
	got := elideMiddle(long, 100)
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "éé") || !strings.HasSuffix(got, "éé") || !strings.Contains(got, "bytes elided") || len(got) > 140 {
		t.Fatalf("elided = %q", got)
	}
	if short := "short"; elideMiddle(short, 100) != short {
		t.Fatal("short text was elided")
	}
}
