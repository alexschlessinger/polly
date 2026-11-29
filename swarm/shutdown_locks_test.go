package swarm

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/workflow"
)

func TestSharedChangeCheckEnabledInTests(t *testing.T) {
	t.Parallel()
	if !swarmstate.FailOnSharedChange {
		t.Fatalf("expected failOnSharedChange to be enabled in package tests")
	}
}

func TestContextLocksEvictedAfterRelease(t *testing.T) {
	t.Parallel()
	r := &Runtime{contextLocks: map[string]*contextLock{}}

	unlock := r.lockContext("ctx-1")
	if _, ok := r.tryLockContext("ctx-1"); ok {
		t.Fatalf("tryLockContext succeeded while lockContext was held")
	}

	// Queue a second waiter while the first holds ctx-1.
	acquired := make(chan func())
	go func() {
		acquired <- r.lockContext("ctx-1")
	}()

	unlock()
	unlock2 := <-acquired
	if _, ok := r.tryLockContext("ctx-1"); ok {
		t.Fatalf("tryLockContext succeeded while second holder held ctx-1")
	}
	unlock2()

	r.mu.Lock()
	remaining := len(r.contextLocks)
	r.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected contextLocks to be empty after release, got %d", remaining)
	}

	// tryLockContext on an uncontested key must also evict on unlock.
	unlock3, ok := r.tryLockContext("ctx-2")
	if !ok {
		t.Fatalf("expected tryLockContext to succeed for ctx-2")
	}
	unlock3()

	r.mu.Lock()
	remaining = len(r.contextLocks)
	r.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected contextLocks to be empty after tryLockContext release, got %d", remaining)
	}
}

func TestWakeTrackedByClose(t *testing.T) {
	t.Parallel()
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return answer("ok")
	}), 1, 2)

	// Hold launchMu so wakeIdleMember blocks inside its tracked goroutine,
	// then call Close in another goroutine and verify Close waits until
	// launchMu is released and wakeIdleMember finishes regardless of which
	// goroutine acquires launchMu first.
	r.launchMu.Lock()
	r.wake("member-1")

	closeDone := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		r.launchMu.Unlock()
		t.Fatalf("Close returned while launchMu was held")
	default:
	}

	r.launchMu.Unlock()
	<-closeDone

	// Calling wake after Close must be a safe no-op (no wg.Add race/panic).
	r.wake("member-2")

	// Concurrent wakes racing with Close must never race r.wg.Add against r.wg.Wait.
	r2 := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return answer("ok")
	}), 1, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			r2.wake(fmt.Sprintf("member-%d", idx))
		}(i)
	}
	close(start)
	if err := r2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()
	r2.wake("member-after-close")
}

func TestStructuredResultConcurrentOnToolResult(t *testing.T) {
	t.Parallel()
	state, err := newStructuredResult(&Execution{
		Request: AgentRequest{
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":   []any{"ok"},
			},
		},
	}, "task-1", true)
	if err != nil {
		t.Fatalf("newStructuredResult: %v", err)
	}
	cb := &llm.AgentCallbacks{}
	state.bind(cb)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				receipt := messages.ChatMessage{Role: messages.MessageRoleTool, ToolName: completionToolName}
				receipt.SetToolSucceeded(true)
				cb.OnToolResult(
					messages.ChatMessageToolCall{ID: "call-ok", Name: completionToolName, Arguments: `{"value":{"ok":true}}`},
					receipt,
				)
			} else {
				cb.OnToolResult(
					messages.ChatMessageToolCall{ID: "call-bad", Name: completionToolName, Arguments: `{"value":{}}`},
					messages.ChatMessage{Role: messages.MessageRoleTool, ToolName: completionToolName, Content: "invalid"},
				)
			}
		}(i)
	}
	wg.Wait()
}

func TestWorkflowDeltaAdvancePreservesUntouchedWorkflows(t *testing.T) {
	t.Parallel()
	r := runtimeTest(t, idleModel(), 1, 1)
	ctx := context.Background()

	// Seed an untouched completed workflow to verify advanceWorkflows keeps it intact.
	other := workflow.Report{
		ID:     "wf-other",
		Name:   "other",
		Status: "completed",
		Steps: []workflow.Step{
			{Operation: workflow.Operation{ID: "wf-other/1", Kind: "log"}, Status: "completed", Value: "kept"},
		},
	}
	if err := r.SaveWorkflow(ctx, other); err != nil {
		t.Fatalf("SaveWorkflow other: %v", err)
	}

	// Incrementally append and settle multiple steps via SaveWorkflowDelta.
	active := workflow.Report{ID: "wf-active", Name: "active", Status: "running", Steps: []workflow.Step{}}
	if err := r.SaveWorkflowDelta(ctx, active, []int{}); err != nil {
		t.Fatalf("SaveWorkflowDelta initial: %v", err)
	}
	for i := range 5 {
		active.Steps = append(active.Steps, workflow.Step{
			Operation: workflow.Operation{ID: "wf-active/" + string(rune('1'+i)), Kind: "log"},
			Status:    "running",
		})
		if err := r.SaveWorkflowDelta(ctx, active, []int{i}); err != nil {
			t.Fatalf("SaveWorkflowDelta intent %d: %v", i, err)
		}
		active.Steps[i].Status = "completed"
		active.Steps[i].Value = map[string]any{"step": float64(i)}
		if err := r.SaveWorkflowDelta(ctx, active, []int{i}); err != nil {
			t.Fatalf("SaveWorkflowDelta complete %d: %v", i, err)
		}
	}
	active.Status = "completed"
	if err := r.SaveWorkflowDelta(ctx, active, []int{}); err != nil {
		t.Fatalf("SaveWorkflowDelta terminal: %v", err)
	}

	// failOnSharedChange verifies full-decode parity on every read/edit; also assert state directly.
	state, err := r.State(ctx)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if got := state.Workflows["wf-other"]; got == nil || len(got.Steps) != 1 || got.Steps[0].Value != "kept" {
		t.Fatalf("untouched workflow corrupted: %+v", got)
	}
	if got := state.Workflows["wf-active"]; got == nil || got.Status != "completed" || len(got.Steps) != 5 {
		t.Fatalf("active workflow mismatch: %+v", got)
	}
}
