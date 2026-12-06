package tui

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"reflect"
	"testing"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
)

func contextProjectionTestUsage(input, output, samples int) swarm.Usage {
	return swarm.Usage{InputTokens: &input, OutputTokens: &output, Samples: samples}
}

func contextProjectionTestTokens(input, output int) engine.ContextTokenUsage {
	return engine.ContextTokenUsage{Input: engine.ContextTokenTotal{Tokens: input}, Output: engine.ContextTokenTotal{Tokens: output}}
}

func TestContextSessionUsageProjection(t *testing.T) {
	state := &swarm.State{
		Members: map[string]*swarm.Member{
			"a-worker": {ID: "a-worker", Label: "  Zulu\treader\n\x00", Model: "provider/saved", Execution: "a-followup"},
			"b-worker": {ID: "b-worker", Task: "task-b"},
			"d-queued": {ID: "d-queued", Label: "\x00"},
			"unused":   {ID: "unused", Label: "No execution"},
		},
		Tasks: map[string]*swarm.Task{
			"task-b": {Description: " Alpha\n task\treader "},
		},
		Contexts: map[string]*swarm.ExecutionContext{
			"active":   {ID: "active"},
			"retiring": {ID: "retiring", Release: swarm.WorkspaceReleasing},
		},
		Executions: map[string]*swarm.Execution{
			"z-initial": {
				Member: "a-worker", Status: "completed", Workspace: "removed",
				Usage:  contextProjectionTestUsage(10_000, 100, 2),
				Result: &swarm.AgentResult{Usage: contextProjectionTestUsage(900_000, 9000, 20)},
				Intent: []messages.ChatMessage{turnUsageTestMessage(800_000, 8000)},
			},
			"a-followup": {
				Member: "a-worker", Status: "running", Workspace: "active", Generation: 3,
				Request: swarm.AgentRequest{Session: "a-worker", Model: "request/ignored"},
				Usage:   contextProjectionTestUsage(20_000, 200, 3),
			},
			"b-releasing": {
				Member: "b-worker", Status: "completed", Workspace: "retiring",
				Request: swarm.AgentRequest{Model: "request/b"},
				Usage:   contextProjectionTestUsage(4000, 40, 1),
			},
			"z-workflow": {
				Member: "b-worker", Status: "failed", Workflow: "report", Workspace: "removed",
				Request: swarm.AgentRequest{Model: "request/workflow"},
				Usage:   contextProjectionTestUsage(5000, 50, 2),
			},
			"c-failed": {
				Member: "c-orphan", Status: "failed",
				Request: swarm.AgentRequest{Model: "request/orphan"},
				Usage:   contextProjectionTestUsage(3000, 30, 1),
			},
			"d-queued": {Member: "d-queued", Status: "queued"},
		},
	}
	want := []engine.ContextAgentUsage{
		{Id: "a-worker", Label: "Zulu reader", Usage: contextProjectionTestTokens(30_000, 300)},
		{Id: "b-worker", Label: "Alpha", Usage: contextProjectionTestTokens(9000, 90)},
		{Id: "c-orphan", Label: "c-orphan", Usage: contextProjectionTestTokens(3000, 30)},
		{Id: "d-queued", Label: "d-queued"},
	}
	// Repeated projections must not inherit randomized map order, label order,
	// or the current execution pointer (the follow-up ID sorts before the first).
	for i := 0; i < 100; i++ {
		var usage engine.ContextSessionUsage
		usage.AddExecutions(state)
		if !reflect.DeepEqual(usage.Agents, want) {
			t.Fatalf("projection %d = %+v, want %+v", i, usage.Agents, want)
		}
		if got := usage.Subagents; got != contextProjectionTestTokens(42_000, 420) {
			t.Fatalf("subagents = %+v", got)
		}
		var sum engine.ContextTokenUsage
		for _, agent := range usage.Agents {
			sum = sum.Plus(agent.Usage)
		}
		if sum != usage.Subagents {
			t.Fatalf("agent sum = %+v, subagents = %+v", sum, usage.Subagents)
		}
	}
}

func TestContextSessionUsageProjectionLabels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		member *swarm.Member
		want   string
	}{
		{name: "explicit", member: &swarm.Member{Label: "  Display\tlabel\x00\nignored "}, want: "Display label"},
		// swarmMemberLabel already limits fallback briefs and names to one line.
		{name: "execution brief", member: &swarm.Member{Execution: "execution"}, want: "Execution"},
		{name: "task brief", member: &swarm.Member{Task: "task"}, want: "Task"},
		{name: "member name", member: &swarm.Member{Name: " Name\n fallback "}, want: "Name"},
		{name: "empty member", member: &swarm.Member{}, want: "member"},
		{name: "missing member", want: "member"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage engine.ContextSessionUsage
			usage.AddExecutions(&swarm.State{
				Members: map[string]*swarm.Member{"member": tc.member},
				Tasks:   map[string]*swarm.Task{"task": {Description: " Task\n brief "}},
				Executions: map[string]*swarm.Execution{
					"execution": {Member: "member", Request: swarm.AgentRequest{Task: " Execution\n brief "}},
				},
			})
			if got := usage.Agents[0].Label; got != tc.want {
				t.Fatalf("label = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContextSessionUsageProjectionUnknownAndZero(t *testing.T) {
	zero, input, output := 0, 1200, 30
	for _, tc := range []struct {
		name  string
		saved swarm.Usage
		want  engine.ContextTokenUsage
	}{
		{name: "no responses"},
		{name: "reported zero", saved: swarm.Usage{Samples: 1, InputTokens: &zero, OutputTokens: &zero}},
		{name: "unknown", saved: swarm.Usage{Samples: 2}, want: engine.ContextTokenUsage{
			Input: engine.ContextTokenTotal{Missing: true}, Output: engine.ContextTokenTotal{Missing: true},
		}},
		{name: "input only", saved: swarm.Usage{Samples: 1, InputTokens: &input}, want: engine.ContextTokenUsage{
			Input: engine.ContextTokenTotal{Tokens: 1200}, Output: engine.ContextTokenTotal{Missing: true},
		}},
		{name: "output only", saved: swarm.Usage{Samples: 1, OutputTokens: &output}, want: engine.ContextTokenUsage{
			Input: engine.ContextTokenTotal{Missing: true}, Output: engine.ContextTokenTotal{Tokens: 30},
		}},
		{name: "counts without samples", saved: swarm.Usage{InputTokens: &input, OutputTokens: &output}, want: contextProjectionTestTokens(1200, 30)},
		{name: "partial without samples", saved: swarm.Usage{InputTokens: &input}, want: engine.ContextTokenUsage{
			Input: engine.ContextTokenTotal{Tokens: 1200}, Output: engine.ContextTokenTotal{Missing: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage engine.ContextSessionUsage
			usage.AddExecutions(&swarm.State{Executions: map[string]*swarm.Execution{
				"execution": {Member: "member", Usage: tc.saved},
			}})
			if len(usage.Agents) != 1 {
				t.Fatalf("agent missing from projection: %+v", usage.Agents)
			}
			if usage.Agents[0].Usage != tc.want || usage.Subagents != tc.want {
				t.Fatalf("projection = %+v, want usage %+v", usage, tc.want)
			}
		})
	}

	var usage engine.ContextSessionUsage
	usage.AddExecutions(&swarm.State{Executions: map[string]*swarm.Execution{
		"known":   {Member: "partial", Usage: contextProjectionTestUsage(1200, 30, 1)},
		"unknown": {Member: "partial", Usage: swarm.Usage{Samples: 1}},
		"queued":  {Member: "empty"},
	}})
	partial := engine.ContextTokenUsage{Input: engine.ContextTokenTotal{Tokens: 1200, Missing: true}, Output: engine.ContextTokenTotal{Tokens: 30, Missing: true}}
	if usage.Agents[0].Usage != (engine.ContextTokenUsage{}) || usage.Agents[1].Usage != partial || usage.Subagents != partial {
		t.Fatalf("partial group totals = %+v", usage)
	}
	if usage.Subagents.Input.Text() != "≥1.2k" || usage.Subagents.Output.Text() != "≥30" {
		t.Fatalf("partial totals = %+v", usage.Subagents)
	}
}

func TestContextSessionUsageProjectionOwnsValues(t *testing.T) {
	state := &swarm.State{
		Members:  map[string]*swarm.Member{"member": {Label: "Reader", Model: "provider/model"}},
		Contexts: map[string]*swarm.ExecutionContext{"workspace": {ID: "workspace"}},
		Executions: map[string]*swarm.Execution{
			"execution": {
				Member: "member", Status: "running", Workspace: "workspace",
				Request: swarm.AgentRequest{Session: "member"},
				Usage:   contextProjectionTestUsage(1200, 30, 1),
			},
		},
	}
	var usage engine.ContextSessionUsage
	usage.AddExecutions(state)
	want := []engine.ContextAgentUsage{{Id: "member", Label: "Reader", Usage: contextProjectionTestTokens(1200, 30)}}
	member, execution := state.Members["member"], state.Executions["execution"]
	member.ID, member.Label, member.Model = "changed", "Changed", "provider/changed"
	execution.ID, execution.Member, execution.Status = "changed", "changed", "completed"
	execution.Request.Session, execution.Workflow = "", "workflow"
	*execution.Usage.InputTokens, *execution.Usage.OutputTokens = 9000, 90
	execution.Usage.Samples = 3
	delete(state.Contexts, "workspace")
	delete(state.Members, "member")
	state.Executions["new"] = &swarm.Execution{Member: "new"}
	if !reflect.DeepEqual(usage.Agents, want) || usage.Subagents != contextProjectionTestTokens(1200, 30) {
		t.Fatalf("snapshot changed with source state: %+v", usage)
	}

	var next engine.ContextSessionUsage
	next.AddExecutions(state)
	next.Agents[0].Label = "Other projection"
	next.Agents[0].Usage = engine.ContextTokenUsage{}
	if !reflect.DeepEqual(usage.Agents, want) {
		t.Fatalf("snapshots share projection slices: %+v", usage.Agents)
	}
	usage.Agents[0].Usage.Input.Tokens = 42
	if *execution.Usage.InputTokens != 9000 {
		t.Fatal("projection retained usage pointers into source state")
	}
}

func TestContextSessionUsageProjectionFollowupAndResume(t *testing.T) {
	state := &swarm.State{
		Members: map[string]*swarm.Member{"worker": {ID: "worker", Execution: "initial"}},
		Executions: map[string]*swarm.Execution{
			"initial": {Member: "worker", Status: "paused", Generation: 1, Usage: contextProjectionTestUsage(1200, 30, 1)},
		},
	}
	var before engine.ContextSessionUsage
	before.AddExecutions(state)

	// Resume keeps one logical execution with cumulative counts, even when
	// multiple generations and a result receipt record the same work.
	initial := state.Executions["initial"]
	initial.Generation, initial.Status = 3, "completed"
	initial.Usage = contextProjectionTestUsage(4000, 90, 3)
	initial.Result = &swarm.AgentResult{Usage: initial.Usage}
	var resumed engine.ContextSessionUsage
	resumed.AddExecutions(state)
	if got := resumed.Agents[0]; len(resumed.Agents) != 1 || got.Usage != contextProjectionTestTokens(4000, 90) {
		t.Fatalf("resumed projection = %+v", got)
	}

	state.Members["worker"].Execution = "followup"
	state.Executions["followup"] = &swarm.Execution{
		Member: "worker", Status: "running", Generation: 2,
		Request: swarm.AgentRequest{Session: "worker"},
		Usage:   contextProjectionTestUsage(5000, 100, 2),
	}
	var followed engine.ContextSessionUsage
	followed.AddExecutions(state)
	if len(followed.Agents) != 1 || followed.Agents[0].Usage != contextProjectionTestTokens(9000, 190) || followed.Subagents != contextProjectionTestTokens(9000, 190) {
		t.Fatalf("follow-up projection = %+v", followed)
	}
	if before.Subagents != contextProjectionTestTokens(1200, 30) || resumed.Subagents != contextProjectionTestTokens(4000, 90) {
		t.Fatalf("earlier snapshots changed: before %+v, resumed %+v", before, resumed)
	}
}
