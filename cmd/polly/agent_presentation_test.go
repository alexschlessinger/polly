package main

import (
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
)

func TestAgentActivityLineGlyphsByLifecycle(t *testing.T) {
	local := func(word string, busy bool) *agentActivity {
		a := &agentActivity{}
		a.setLocal(word, busy)
		return a
	}
	for _, tc := range []struct {
		name  string
		row   *agentActivity
		glyph string
	}{
		{"approval outranks everything", &agentActivity{approval: true, state: swarm.AgentPresentation{Lifecycle: swarm.LifecycleActive, Busy: true}}, "!"},
		{"busy member", &agentActivity{state: swarm.AgentPresentation{Lifecycle: swarm.LifecycleWaiting, Busy: true}}, " "},
		{"failed member", &agentActivity{state: swarm.AgentPresentation{Lifecycle: swarm.LifecyclePaused, Outcome: "failed"}}, "✗"},
		{"interrupted member", &agentActivity{state: swarm.AgentPresentation{Lifecycle: swarm.LifecyclePaused, Outcome: "paused"}}, "·"},
		{"accepted member", &agentActivity{state: swarm.AgentPresentation{Lifecycle: swarm.LifecycleIdle, TaskStatus: "done"}}, "✓"},
		{"submitted member", &agentActivity{state: swarm.AgentPresentation{Lifecycle: swarm.LifecycleIdle, TaskStatus: "awaiting review"}}, "·"},
		{"launch starting", local("starting", true), " "},
		{"launch done", local("done", false), "✓"},
		{"launch denied", local("denied", false), "✗"},
		{"launch canceled", local("canceled", false), "·"},
	} {
		if glyph, _ := agentGlyph(tc.row); glyph != tc.glyph {
			t.Errorf("%s: glyph %q, want %q", tc.name, glyph, tc.glyph)
		}
	}
}

func TestSpawnOutcomeStateUsesLifecycleVocabulary(t *testing.T) {
	for outcome, want := range map[sessions.ReportStatus]struct {
		lifecycle swarm.Lifecycle
		display   string
	}{
		sessions.ReportFinished: {swarm.LifecycleIdle, "idle · done"},
		sessions.ReportFailed:   {swarm.LifecyclePaused, "paused · failed"},
		sessions.ReportCanceled: {swarm.LifecyclePaused, "paused · interrupted"},
		sessions.ReportPaused:   {swarm.LifecyclePaused, "paused · iteration limit"},
		"":                      {swarm.LifecycleIdle, "unknown"},
	} {
		p := spawnOutcomeState(outcome)
		if p.Lifecycle != want.lifecycle || p.Display != want.display || p.Busy || spawnOutcomeStatus(outcome) != want.display {
			t.Errorf("%q: %+v", outcome, p)
		}
	}
}

func TestActivityAgentCountsByLifecycle(t *testing.T) {
	var counts turnfmt.AgentCounts
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecycleActive, Busy: true})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecycleWaiting, Busy: true})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecyclePaused, Outcome: "failed"})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecyclePaused, Outcome: "paused"})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecyclePaused, Control: swarm.MemberControlStopped, Outcome: "completed"})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecycleIdle, TaskStatus: "done"})
	counts.Add(swarm.AgentPresentation{Lifecycle: swarm.LifecycleIdle, TaskStatus: "awaiting review", Deferred: true})
	if counts != (turnfmt.AgentCounts{Total: 7, Running: 2, Failed: 1, Paused: 2, Deferred: 1}) {
		t.Fatalf("typed buckets: %+v", counts)
	}
	var local turnfmt.AgentCounts
	local.AddOutcome("starting", true)
	local.AddOutcome("canceled", false)
	local.AddOutcome("denied", false)
	local.AddOutcome("paused · iteration limit", false)
	local.AddOutcome("unknown", false)
	if local != (turnfmt.AgentCounts{Total: 5, Running: 1, Canceled: 1, Failed: 1, Paused: 1}) {
		t.Fatalf("launch buckets: %+v", local)
	}
}
