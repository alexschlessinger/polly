package swarm

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/workflow"
	"github.com/alexschlessinger/pollytool/worktree"
)

type coordHookSession struct {
	sessions.Session
	coord  sessions.CoordinationSession
	onRead func(context.Context)
	onEdit func(context.Context)
}

func (s *coordHookSession) ViewID() string { return s.coord.ViewID() }

func (s *coordHookSession) ReadCoordination(ctx context.Context) (*sessions.CoordinationState, error) {
	if s.onRead != nil {
		s.onRead(ctx)
	}
	return s.coord.ReadCoordination(ctx)
}

func (s *coordHookSession) UpdateCoordination(ctx context.Context, fn func(*sessions.CoordinationState) error) error {
	if s.onEdit != nil {
		s.onEdit(ctx)
	}
	return s.coord.UpdateCoordination(ctx, fn)
}

func (s *coordHookSession) OpenPublishedArtifact(ctx context.Context, id string) (artifacts.Ref, io.ReadCloser, error) {
	return s.coord.OpenPublishedArtifact(ctx, id)
}

func TestCallIDReplayDoesNotPanicOnConcurrentCancel(t *testing.T) {
	t.Parallel()
	var cancelOnRead atomic.Pointer[context.CancelFunc]
	r := runtimeTestWithParent(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return answer("done")
	}), 2, 4, func(s sessions.Session) sessions.Session {
		return &coordHookSession{
			Session: s,
			coord:   s.(sessions.CoordinationSession),
			onRead: func(context.Context) {
				if fn := cancelOnRead.Swap(nil); fn != nil {
					(*fn)()
				}
			},
		}
	})

	ctx := context.Background()
	first, err := r.Agent(ctx, "", AgentRequest{Label: "Worker", Task: "once", ReadOnly: true, CallID: "call-1"})
	if err != nil || first.Value != "done" {
		t.Fatalf("first = %+v, %v", first, err)
	}

	// Cancel the call context right after startLocked's initial ctx.Err() check
	// so both <-i.done and <-ctx.Done() are ready at the select in Agent/Spawn.
	for range 32 {
		cctx, cancel := context.WithCancel(ctx)
		cancelFn := cancel
		cancelOnRead.Store(&cancelFn)
		_, _ = r.Agent(cctx, "", AgentRequest{Label: "Worker", Task: "once", ReadOnly: true, CallID: "call-1"})
		cancel()

		sctx, scancel := context.WithCancel(ctx)
		scancelFn := scancel
		cancelOnRead.Store(&scancelFn)
		_, _ = r.Spawn(sctx, subagent.Request{Label: "Worker", Task: "once", ReadOnly: true, CallID: "call-1"})
		scancel()
	}
}

func TestCallIDReplayDoesNotHijackNewerActiveExecution(t *testing.T) {
	t.Parallel()
	enteredSecond := make(chan struct{})
	releaseSecond := make(chan struct{})
	var calls atomic.Int32
	r := runtimeTest(t, modelFunc(func(ctx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		if calls.Add(1) == 1 {
			return answer("first")
		}
		close(enteredSecond)
		select {
		case <-releaseSecond:
			return answer("second")
		case <-ctx.Done():
			return answer("canceled")
		}
	}), 2, 4)

	ctx := context.Background()
	first, err := r.Agent(ctx, "", AgentRequest{Label: "Worker", Task: "first", ReadOnly: true, CallID: "c1"})
	if err != nil || first.Value != "first" {
		t.Fatalf("first = %+v, %v", first, err)
	}

	secondDone := make(chan AgentResult, 1)
	secondErr := make(chan error, 1)
	go func() {
		res, err := r.Agent(ctx, "", AgentRequest{Session: first.Session, Label: "Worker", Task: "second", ReadOnly: true, CallID: "c2"})
		secondDone <- res
		secondErr <- err
	}()
	<-enteredSecond

	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	replay, err := r.Agent(shortCtx, "", AgentRequest{Label: "Worker", Task: "first", ReadOnly: true, CallID: "c1"})
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if replay.Execution != first.Execution || replay.Value != "first" {
		t.Fatalf("replay hijacked newer execution: got %+v, want execution %s value %q", replay, first.Execution, "first")
	}

	close(releaseSecond)
	if err := <-secondErr; err != nil {
		t.Fatalf("second execution failed: %v", err)
	}
	if second := <-secondDone; second.Value != "second" {
		t.Fatalf("second execution value = %v, want second", second.Value)
	}
}

func TestSaveWorkflowDeltaConsecutiveDoesNotAliasOrDivergeCache(t *testing.T) {
	t.Parallel()
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return answer("ok")
	}), 1, 2)
	ctx := context.Background()

	// First save populates c.state.Workflows["w1"] and marks c.cloned["workflow"] = true.
	if err := r.SaveWorkflowDelta(ctx, workflow.Report{
		ID:     "w1",
		Status: "running",
		Input:  map[string]any{"n": 1, "k": "v"},
		Steps: []workflow.Step{
			{Operation: workflow.Operation{ID: "s0", Kind: "log"}, Status: "completed", Value: "orig"},
		},
	}, []int{0}); err != nil {
		t.Fatalf("first SaveWorkflowDelta: %v", err)
	}

	// Second consecutive save without an intervening r.State() (CacheLend):
	// caller passes a mutable Input map with identical JSON (int 1 vs float64 1)
	// and a modified untouched step 0 while changedSteps only names step 1.
	input := map[string]any{"n": 1, "k": "v"}
	if err := r.SaveWorkflowDelta(ctx, workflow.Report{
		ID:     "w1",
		Status: "running",
		Input:  input,
		Steps: []workflow.Step{
			{Operation: workflow.Operation{ID: "s0", Kind: "log"}, Status: "completed", Value: "caller-modified-unpersisted"},
			{Operation: workflow.Operation{ID: "s1", Kind: "log"}, Status: "completed", Value: "second"},
		},
	}, []int{1}); err != nil {
		t.Fatalf("second SaveWorkflowDelta: %v", err)
	}

	// Mutating caller's map concurrently with r.State reads must not race or leak into cache.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 50 {
			input["k"] = "mutated"
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			s, err := r.State(ctx)
			if err != nil {
				t.Errorf("State: %v", err)
				return
			}
			w := s.Workflows["w1"]
			inMap, _ := w.Input.(map[string]any)
			if w == nil || inMap["k"] != "v" {
				t.Errorf("cached workflow Input aliased caller map: %+v", w)
				return
			}
			if len(w.Steps) != 2 || w.Steps[0].Value != "orig" || w.Steps[1].Value != "second" {
				t.Errorf("cached workflow steps diverged from SQLite: %+v", w.Steps)
				return
			}
		}
	}()
	wg.Wait()
}

func TestSettleWaitsDuringActiveWorkflowBetweenStepsAndMidLaunch(t *testing.T) {
	t.Parallel()

	t.Run("workflow between steps", func(t *testing.T) {
		t.Parallel()
		s := seedState().s
		s.Workflows["wf"] = &workflow.Report{
			ID:     "wf",
			Run:    "run",
			Status: "running",
			Steps: []workflow.Step{
				{Operation: workflow.Operation{ID: "wf/0", Kind: "log"}, Status: "completed"},
			},
		}
		if !workRunning(s) {
			t.Fatal("workRunning returned false for active workflow between steps")
		}
	})

	t.Run("launching step beside a parked one", func(t *testing.T) {
		t.Parallel()
		x := seedState()
		x.s.Workflows["wf"] = &workflow.Report{
			ID:     "wf",
			Run:    "run",
			Status: "running",
			Steps: []workflow.Step{
				{Operation: workflow.Operation{ID: "wf/0", Kind: "agent"}, Status: "running"},
				{Operation: workflow.Operation{ID: "wf/1", Kind: "agent"}, Status: "running"},
			},
		}
		// wf/0's member is parked awaiting the parent. wf/1 has not committed
		// its execution yet, and the parked one is not its own.
		x.exec("e0", "a", "waiting", "wf").Request.CallID = "wf/0"
		if !workRunning(x.s) {
			t.Fatal("workRunning returned false while a step launches beside a parked one")
		}
		// Once every running step has its own parked execution, nothing moves.
		x.exec("e1", "b", "waiting", "wf").Request.CallID = "wf/1"
		if workRunning(x.s) {
			t.Fatal("workRunning returned true with every running step parked")
		}
	})

	t.Run("mid-launch active invocation before edit commits", func(t *testing.T) {
		t.Parallel()
		enteredEdit := make(chan struct{})
		releaseEdit := make(chan struct{})
		var hooked atomic.Bool
		r := runtimeTestWithParent(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
			return answer("settled")
		}), 2, 4, func(s sessions.Session) sessions.Session {
			return &coordHookSession{
				Session: s,
				coord:   s.(sessions.CoordinationSession),
				onEdit: func(context.Context) {
					if hooked.Load() && hooked.CompareAndSwap(true, false) {
						close(enteredEdit)
						<-releaseEdit
					}
				},
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Prime runtime so initial prepare edit has finished, then hold the launch edit.
		if _, err := r.State(ctx); err != nil {
			t.Fatal(err)
		}
		hooked.Store(true)

		agentErr := make(chan error, 1)
		go func() {
			_, err := r.Agent(ctx, "", AgentRequest{Label: "Worker", Task: "go", ReadOnly: true})
			agentErr <- err
		}()
		<-enteredEdit

		settleErr := make(chan error, 1)
		go func() {
			settleErr <- r.Settle(ctx)
		}()
		time.Sleep(40 * time.Millisecond)
		close(releaseEdit)

		if err := <-agentErr; err != nil {
			t.Fatalf("Agent: %v", err)
		}
		if err := <-settleErr; err != nil {
			t.Fatalf("Settle spuriously failed mid-launch: %v", err)
		}
	})
}

func TestCleanupWorktreesNoRaceWithConcurrentManagerOpen(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	initSharedGitRepo(t, root, map[string]string{"a.txt": "hello\n"})
	inOpen := make(chan struct{})
	proceedOpen := make(chan struct{})
	var openOnce sync.Once
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return answer("ok")
	}), 2, 4)
	r = rebuildRuntime(t, r, func(c *Config) {
		c.Root = root
		origOpen := c.OpenWorktrees
		c.OpenWorktrees = func(ctx context.Context, cfg worktree.Config) (*worktree.Manager, error) {
			openOnce.Do(func() {
				close(inOpen)
				<-proceedOpen
			})
			return origOpen(ctx, cfg)
		}
	})
	ctx := context.Background()
	task, err := r.CreateTask(ctx, "inspect", "done", nil, "")
	if err != nil {
		t.Fatal(err)
	}

	agentDone := make(chan error, 1)
	go func() {
		_, err := r.Agent(ctx, "", AgentRequest{TaskID: task.ID, Label: "Worker", Task: "go", ReadOnly: true})
		agentDone <- err
	}()
	<-inOpen

	cleanDone := make(chan error, 1)
	go func() {
		cleanDone <- r.Cleanup(ctx, "")
	}()
	time.Sleep(10 * time.Millisecond)
	close(proceedOpen)

	if err := <-cleanDone; err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if err := <-agentDone; err != nil {
		t.Fatalf("Agent: %v", err)
	}
}

func TestContinueExecutionRollbackUnlocksBeforeSchedulingRelease(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	initSharedGitRepo(t, root, map[string]string{"a.txt": "hello\n"})
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return iterationTool("ls", "list_dir", `{}`)
	}), 2, 4)
	r = rebuildRuntime(t, r, func(c *Config) {
		c.Root = root
		c.Agent = llm.AgentConfig{MaxIterations: 1}
	})
	ctx := context.Background()
	suspendAutoRelease(t, r)

	res, err := r.Agent(ctx, "", AgentRequest{Label: "Worker", Task: "loop", ReadOnly: true, MaxIterations: 1})
	if err == nil {
		t.Fatalf("expected iteration limit pause, got %+v", res)
	}
	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var memberID, ctxID string
	for _, m := range s.Members {
		memberID, ctxID = m.ID, m.Context
	}
	if memberID == "" || ctxID == "" {
		t.Fatalf("missing member/context: %+v", s.Members)
	}
	// Simulate a released workspace (c == nil) so continueExecution must recreate
	// a fresh workspace, lock it, then fail r.edit at iterationLimitError and roll back.
	if err := r.edit(ctx, func(s *State) error {
		ownMember(s, memberID).Context = ""
		drop(s, "context", &s.Contexts, ctxID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.releaseMu.Lock()
	r.releaseStopped = false
	r.releaseMu.Unlock()

	if err := r.Resume(ctx, memberID, 0); err == nil {
		t.Fatal("expected Resume with 0 additional iterations to fail with iteration limit")
	}

	// Wait for the release worker to drain and verify no WorkspaceReleasing context is stranded.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, err = r.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Contexts) == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("rolled-back workspace stranded in state: %+v", s.Contexts)
}

func TestSteeredFollowupSurvivesActiveExecutionFailureAndBudgetRefusal(t *testing.T) {
	t.Parallel()

	t.Run("rebinds steer after failed execution", func(t *testing.T) {
		t.Parallel()
		s := seedState().s
		m := &Member{ID: "m1", Execution: "e1", Task: "t1", Control: MemberControlEnabled}
		s.Members["m1"] = m
		s.Executions["e1"] = &Execution{ID: "e1", Member: "m1", Status: "failed"}
		s.Tasks["t1"] = &Task{ID: "t1", Owner: "m1", Execution: "e1", Status: "blocked"}
		s.Messages["mail1"] = &Mail{ID: "mail1", From: "parent", To: "m1", Text: "try again", Start: true, Posted: time.Now()}
		s.Followups = map[string]*FollowupCall{
			"mail1": {Member: "m1", PreviousTask: "t1", Task: "t1", Execution: "e1", Phase: "launched", Operation: "steer"},
		}
		if !wakeEligible(s, m) {
			t.Fatal("wakeEligible returned false for undelivered steer on failed execution")
		}
		e2 := &Execution{ID: "e2", Member: "m1", Status: "queued"}
		bound := bindFollowups(s, m, s.Tasks["t1"], e2)
		if len(bound) != 1 || bound[0].ID != "mail1" {
			t.Fatalf("bindFollowups = %+v, want [mail1]", bound)
		}
		if f := s.Followups["mail1"]; f.Execution != "e2" || f.Operation != "resume" {
			t.Fatalf("rebound followup = %+v, want execution e2 operation resume", f)
		}
	})

	t.Run("recordFollowupFailure marks steered followup failed", func(t *testing.T) {
		t.Parallel()
		r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
			return answer("ok")
		}), 1, 2)
		ctx := context.Background()
		if err := r.edit(ctx, func(s *State) error {
			put(s, "mail", &s.Messages, "mail1", &Mail{ID: "mail1", From: r.ID, To: "m1", Text: "steer", Start: true, Posted: time.Now()})
			put(s, "followup", &s.Followups, "mail1", &FollowupCall{Member: "m1", Phase: "launched", Operation: "steer", Execution: "e1"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		r.recordFollowupFailure("m1", errors.New("budget exhausted"))
		s, err := r.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if f := s.Followups["mail1"]; f == nil || f.Phase != "failed" {
			t.Fatalf("steered followup phase = %+v, want failed", f)
		}
		if mail := s.Messages["mail1"]; mail == nil || mail.Start || !strings.Contains(mail.StartError, "budget exhausted") {
			t.Fatalf("steered mail = %+v, want Start=false with error", mail)
		}
	})
}

func TestWorkflowStepRunningTreatsFollowupAsParked(t *testing.T) {
	t.Parallel()
	x := seedState()
	x.s.Workflows["wf"] = &workflow.Report{
		ID:     "wf",
		Run:    "run",
		Status: "running",
		Steps:  []workflow.Step{{Operation: workflow.Operation{ID: "wf/f", Kind: "followup"}, Status: "running"}},
	}
	a := x.member("a", true, "ta", "ea")
	a.Controller = "wf"
	x.exec("ea", "a", "waiting", "wf")
	x.task("ta", "a", "ea", "running")
	if got := workingIDs(x.present()); got != "workflow:wf=parked" {
		t.Fatalf("working = %q, want workflow:wf=parked", got)
	}
}

func TestCancelTaskDuplicateDependenciesIncrementsRevisionOnce(t *testing.T) {
	t.Parallel()
	r := runtimeTest(t, modelFunc(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
		return answer("ok")
	}), 1, 2)
	ctx := context.Background()
	dep, err := r.CreateTask(ctx, "dep", "done", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := r.CreateTask(ctx, "child", "done", []string{dep.ID, dep.ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	beforeRev := child.Revision
	if err := r.CancelTask(ctx, dep.ID); err != nil {
		t.Fatal(err)
	}
	s, err := r.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := s.Tasks[child.ID]
	if got.Status != "blocked" || got.Revision != beforeRev+1 {
		t.Fatalf("child after cancel = status %q rev %d, want blocked rev %d", got.Status, got.Revision, beforeRev+1)
	}
}
