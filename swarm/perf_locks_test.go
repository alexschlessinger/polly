package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	swarmstate "github.com/alexschlessinger/pollytool/swarm/internal/state"
	"github.com/alexschlessinger/pollytool/tools"
)

// TestFastRequestCheckpointObservabilityFencingAndNotify exercises the
// transcript-only steady-state checkpoint.Request fast path on a real disk
// store: live State() counts, quiet r.notify on steady-state iterations,
// exact LiveTranscript, accurate usage flush into JournalToolBatch and Final,
// and execution fencing.
func TestFastRequestCheckpointObservabilityFencingAndNotify(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var r *Runtime
	var calls atomic.Int32
	var notifyDuringReadOnly atomic.Int32
	var notifyCh chan struct{}
	var chMu sync.Mutex

	resetNotify := func() {
		r.mu.Lock()
		ch := r.notify
		r.mu.Unlock()
		chMu.Lock()
		notifyCh = ch
		chMu.Unlock()
	}
	checkNotifyFired := func() bool {
		chMu.Lock()
		ch := notifyCh
		chMu.Unlock()
		if ch == nil {
			return false
		}
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	model := modelFunc(func(callCtx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		n := int(calls.Add(1))
		// Starting at call 2, steady-state read-only checkpoints run via
		// fastRequestCheckpoint (no r.editing.Lock() and no r.changed()).
		if n >= 3 && n <= 5 {
			if checkNotifyFired() {
				notifyDuringReadOnly.Add(1)
			}
		}
		s, err := r.State(callCtx)
		if err != nil {
			t.Errorf("call %d State: %v", n, err)
			return answer("err")
		}
		var execID, memberID string
		for id, e := range s.Executions {
			execID, memberID = id, e.Member
			if e.Iterations != n-1 || e.Usage.Samples != n-1 {
				t.Errorf("call %d live State counts = (%d iters, %d samples), want (%d, %d)",
					n, e.Iterations, e.Usage.Samples, n-1, n-1)
			}
			wantIn := (n - 1) * 10
			wantOut := (n - 1) * 3
			if n > 1 && (e.Usage.InputTokens == nil || *e.Usage.InputTokens != wantIn || e.Usage.OutputTokens == nil || *e.Usage.OutputTokens != wantOut) {
				t.Errorf("call %d live Usage = %+v, want in=%d out=%d", n, e.Usage, wantIn, wantOut)
			}
		}
		if execID != "" && memberID != "" && n > 1 {
			tr, ok := r.LiveTranscript(memberID)
			wantSeq := int64(2 + (n-1)*2)
			if !ok || !tr.Ready || tr.BaseSequence != wantSeq {
				t.Errorf("call %d LiveTranscript = ok:%v ready:%v baseSeq:%d, want baseSeq=%d", n, ok, tr.Ready, tr.BaseSequence, wantSeq)
			}
		}
		// Arm notify detector after call 1 (whose initial Request transitions queued -> running).
		if n >= 2 && n <= 4 {
			resetNotify()
		}
		var reply messages.ChatMessage
		switch {
		case n <= 4:
			// Read-only tool batch: stays on fastRequestCheckpoint.
			reply = iterationTool(fmt.Sprintf("ro-%d", n), "swarm_help", `{}`)
		case n == 5:
			// Journaled write tool batch after fast-path iterations: must flush
			// accumulated unflushedUsage cleanly into JournalToolBatch without
			// double-counting or dropping usage.
			reply = iterationTool("pub-5", "swarm_publish", `{"text":"mid-run fact"}`)
		case n == 6:
			// Another read-only iteration after JournalToolBatch.
			reply = iterationTool("ro-6", "swarm_help", `{}`)
		default:
			reply = answer("complete")
		}
		reply.SetTokenUsage(10, 3)
		return reply
	})

	r = runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")}, model, 1, 1, nil)
	r.UpdateDefaults(llm.CompletionRequest{}, llm.AgentConfig{MaxIterations: 12}, nil)

	res, err := r.Agent(ctx, "", AgentRequest{Label: "fast-worker", Task: "run iterations", ReadOnly: true})
	if err != nil {
		t.Fatalf("Agent: %v", err)
	}
	if calls.Load() != 7 {
		t.Fatalf("calls = %d, want 7", calls.Load())
	}
	if fired := notifyDuringReadOnly.Load(); fired != 0 {
		t.Fatalf("r.notify fired %d times during steady-state read-only checkpoints, want 0", fired)
	}
	if r.liveCountActive.Load() != 0 {
		t.Fatalf("liveCountActive = %d after completion, want 0", r.liveCountActive.Load())
	}

	s := sameAsStored(t, r)
	e := s.Executions[res.Execution]
	if e == nil || e.Status != "completed" {
		t.Fatalf("execution = %+v, want completed", e)
	}
	if e.Iterations != 7 || e.Usage.Samples != 7 || e.Usage.InputTokens == nil || *e.Usage.InputTokens != 70 || e.Usage.OutputTokens == nil || *e.Usage.OutputTokens != 21 {
		t.Fatalf("persisted execution counts/usage = iters:%d usage:%+v, want iters=7 samples=7 in=70 out=21", e.Iterations, e.Usage)
	}
	if res.Usage.Samples != 7 || res.Usage.InputTokens == nil || *res.Usage.InputTokens != 70 || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 21 {
		t.Fatalf("result usage = %+v, want samples=7 in=70 out=21", res.Usage)
	}
	// Verify full transcript persisted cleanly: 2 initial + 6*(assistant+tool) + 1 final = 15.
	hist, err := r.config.Store.(interface {
		Acquire(context.Context, string, sessions.AcquireOptions) (sessions.Session, error)
	}).Acquire(ctx, s.Members[res.Session].Name, sessions.AcquireOptions{ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := hist.GetHistory(ctx)
	_ = hist.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 15 {
		t.Fatalf("persisted transcript len = %d, want 15", len(msgs))
	}
}

// TestFastRequestCheckpointFencesPausedExecution verifies that pausing an
// execution causes the next fastRequestCheckpoint to fail as fenced.
func TestFastRequestCheckpointFencesPausedExecution(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var r *Runtime
	var calls atomic.Int32
	model := modelFunc(func(callCtx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
		n := calls.Add(1)
		if n == 2 {
			// Fence the execution directly in state before call 3's fastRequestCheckpoint.
			if err := r.edit(callCtx, func(s *State) error {
				for id := range s.Executions {
					e := ownExecution(s, id)
					e.Generation++
				}
				return nil
			}); err != nil {
				t.Errorf("fence edit: %v", err)
			}
		}
		if n <= 3 {
			return iterationTool(fmt.Sprintf("ro-%d", n), "swarm_help", `{}`)
		}
		return answer("should not reach")
	})

	r = runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")}, model, 1, 1, nil)
	r.UpdateDefaults(llm.CompletionRequest{}, llm.AgentConfig{MaxIterations: 6}, nil)

	_, err := r.Agent(ctx, "", AgentRequest{Label: "fenced", Task: "run", ReadOnly: true})
	if err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("fenced execution err = %v, want fenced error", err)
	}
}

type failCommitAndReadParent struct {
	sessions.CoordinationSession
	failEdit atomic.Bool
	failRead atomic.Bool
	editErr  error
	readErr  error
}

func (f *failCommitAndReadParent) CoordinationRevision(ctx context.Context) (uint64, error) {
	if f.failRead.Load() {
		return 0, f.readErr
	}
	return f.CoordinationSession.(sessions.CoordinationRevisionSession).CoordinationRevision(ctx)
}

func (f *failCommitAndReadParent) ReadCoordination(ctx context.Context) (*sessions.CoordinationState, error) {
	if f.failRead.Load() {
		return nil, f.readErr
	}
	return f.CoordinationSession.ReadCoordination(ctx)
}

func (f *failCommitAndReadParent) UpdateCoordinationFrom(ctx context.Context, known uint64, fn func(*sessions.CoordinationState) error) error {
	if f.failEdit.Load() {
		// Fail the commit AND simulate a simultaneous storage outage so the
		// follow-up confirmation read also fails.
		f.failRead.Store(true)
		return f.editErr
	}
	return f.CoordinationSession.(sessions.CoordinationDeltaSession).UpdateCoordinationFrom(ctx, known, fn)
}

// TestSharedReadOnlyContextAmbiguousCommitPreservesCheckout verifies that when
// persisting a newly created shared read-only checkout fails AND the follow-up
// confirmation read also fails (readErr != nil), rollback treats the commit as
// ambiguous and does not eagerly delete the shared checkout directory.
func TestSharedReadOnlyContextAmbiguousCommitPreservesCheckout(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX Git fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	r := runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeMemory}, doneModel(), 2, 2, nil)
	suspendAutoRelease(t, r)
	localCommitGit(t, r.config.Root, "init", "-q")
	if err := os.WriteFile(filepath.Join(r.config.Root, "a.txt"), []byte("hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	localCommitGit(t, r.config.Root, "add", ".")
	localCommitGit(t, r.config.Root, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")

	// Prepare runtime before injecting the outage wrapper.
	if err := r.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	wrapper := &failCommitAndReadParent{
		CoordinationSession: r.parent,
		editErr:             errors.New("ambiguous commit failure"),
		readErr:             errors.New("storage outage on confirm read"),
	}
	setParent(r, wrapper)
	wrapper.failEdit.Store(true)

	_, err := r.makeContext(ctx, r.ID, AgentRequest{ReadOnly: true})
	if !errors.Is(err, wrapper.editErr) {
		t.Fatalf("makeContext err = %v, want %v", err, wrapper.editErr)
	}

	// The shared checkout slot must NOT have been eagerly deleted because the
	// confirmation read failed and commit status was ambiguous.
	slots := occupiedWorktreeSlots(t, r.config.Directory)
	if len(slots) != 1 {
		t.Fatalf("occupied worktree slots = %v, want 1 preserved checkout on ambiguous commit + read error", slots)
	}
}

// TestConcurrentBatchSpawnStressAndInvariants exercises concurrent brand-new
// member spawns across 200-worker shared checkouts, budget exhaustion races,
// duplicate CallID races, duplicate TaskName races, and concurrent Close.
func TestConcurrentBatchSpawnStressAndInvariants(t *testing.T) {
	t.Parallel()

	t.Run("batch_concurrent_open_peak", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX Git fixture")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		// Exceeds both editBatch (32) and sessions createBatchLimit (64) while
		// staying fast under -race with FailOnSharedChange enabled.
		const workers = 80
		release := make(chan struct{})
		allOpen := make(chan struct{})
		var allOpenOnce sync.Once
		var active, peak atomic.Int32
		model := modelFunc(func(callCtx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			if cur == workers {
				allOpenOnce.Do(func() { close(allOpen) })
			}
			select {
			case <-release:
			case <-callCtx.Done():
			}
			active.Add(-1)
			return answer("ok")
		})
		r := runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")}, model, workers, workers, nil)
		sandboxRuntime(t, r)
		suspendAutoRelease(t, r)
		localCommitGit(t, r.config.Root, "init", "-q")
		if err := os.WriteFile(filepath.Join(r.config.Root, "f.txt"), []byte("v1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		localCommitGit(t, r.config.Root, "add", ".")
		localCommitGit(t, r.config.Root, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")

		done := make([]<-chan struct{}, workers)
		errs := make([]error, workers)
		// One batch, as a parent's parallel spawn calls are: its spawns share a
		// capture, where unrelated concurrent spawns may each take their own.
		batch := withCaptureBatch(ctx, newCaptureBatch())
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				res, err := r.Spawn(batch, subagent.Request{
					Label:      fmt.Sprintf("w-%d", idx),
					Task:       "inspect",
					ReadOnly:   true,
					Background: true,
				})
				errs[idx] = err
				done[idx] = res.Done
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("spawn %d: %v", i, err)
			}
		}
		// Wait until all workers are simultaneously in flight, then release.
		select {
		case <-allOpen:
		case <-ctx.Done():
		}
		gotPeak := peak.Load()
		close(release)
		for _, ch := range done {
			<-ch
		}
		if gotPeak != workers {
			t.Fatalf("open_peak = %d, want %d", gotPeak, workers)
		}
		if slots := occupiedWorktreeSlots(t, r.config.Directory); len(slots) != 1 {
			t.Fatalf("worktree slots = %d, want 1 shared read-only checkout", len(slots))
		}
		s := sameAsStored(t, r)
		if len(s.Members) != workers || len(s.Contexts) != workers || len(s.Executions) != workers {
			t.Fatalf("counts members=%d contexts=%d executions=%d, want %d", len(s.Members), len(s.Contexts), len(s.Executions), workers)
		}
		scratches := map[string]bool{}
		for _, c := range s.Contexts {
			if c.Scratch == "" || scratches[c.Scratch] {
				t.Fatalf("duplicate or empty scratch: %q", c.Scratch)
			}
			scratches[c.Scratch] = true
		}
	})

	t.Run("budget_race", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const limit = 10
		const attempts = 32
		r := runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")}, doneModel(), limit, limit, nil)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var okCount, budgetCount atomic.Int32
		doneChs := make(chan (<-chan struct{}), attempts)
		for i := range attempts {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				res, err := r.Spawn(ctx, subagent.Request{
					Label:      fmt.Sprintf("b-%d", idx),
					Task:       "work",
					ReadOnly:   true,
					Background: true,
				})
				if err == nil {
					okCount.Add(1)
					doneChs <- res.Done
				} else if errors.Is(err, ErrBudget) {
					budgetCount.Add(1)
				} else {
					t.Errorf("spawn %d unexpected err: %v", idx, err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(doneChs)
		for ch := range doneChs {
			<-ch
		}

		if okCount.Load() != limit || budgetCount.Load() != attempts-limit {
			t.Fatalf("ok=%d budget=%d, want %d and %d", okCount.Load(), budgetCount.Load(), limit, attempts-limit)
		}
		names, err := r.config.Store.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// 1 parent + limit members: no orphaned sessions leaked by refused spawns.
		if len(names) != 1+limit {
			t.Fatalf("stored sessions = %d, want %d (no leaked sessions)", len(names), 1+limit)
		}
	})

	t.Run("duplicate_call_id", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const callers = 16
		r := runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")}, doneModel(), callers, callers, nil)

		start := make(chan struct{})
		var wg sync.WaitGroup
		sessionsSeen := make([]string, callers)
		for i := range callers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				res, err := r.Spawn(ctx, subagent.Request{
					Label:    "dup-call",
					Task:     "same work",
					ReadOnly: true,
					CallID:   "call-id-1",
				})
				if err != nil {
					t.Errorf("caller %d err: %v", idx, err)
					return
				}
				sessionsSeen[idx] = res.Session
			}(i)
		}
		close(start)
		wg.Wait()

		first := sessionsSeen[0]
		if first == "" {
			t.Fatal("empty session returned")
		}
		for i, id := range sessionsSeen {
			if id != first {
				t.Fatalf("caller %d got session %q, want %q", i, id, first)
			}
		}
		s, err := r.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Members) != 1 || len(s.Executions) != 1 {
			t.Fatalf("members=%d executions=%d, want 1 and 1", len(s.Members), len(s.Executions))
		}
		names, err := r.config.Store.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) != 2 {
			t.Fatalf("stored sessions = %d, want 2 (parent + 1 member)", len(names))
		}
	})

	t.Run("duplicate_task_name", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const callers = 16
		r := runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeMemory}, doneModel(), callers, callers, nil)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var okCount, errCount atomic.Int32
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := r.Agent(ctx, "", AgentRequest{
					Label:    "named",
					Task:     "unique task",
					TaskName: "planner",
					ReadOnly: true,
				})
				if err == nil {
					okCount.Add(1)
				} else {
					errCount.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if okCount.Load() != 1 || errCount.Load() != callers-1 {
			t.Fatalf("ok=%d err=%d, want 1 and %d", okCount.Load(), errCount.Load(), callers-1)
		}
		names, err := r.config.Store.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) != 2 {
			t.Fatalf("stored sessions = %d, want 2", len(names))
		}
	})

	t.Run("race_close", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const callers = 32
		r := runtimeTestOn(t, sessions.StoreConfig{Mode: sessions.ModeMemory}, doneModel(), callers, callers, nil)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, _ = r.Spawn(ctx, subagent.Request{
					Label:      fmt.Sprintf("c-%d", idx),
					Task:       "work",
					ReadOnly:   true,
					Background: true,
				})
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(2 * time.Millisecond)
			_ = r.Close()
		}()
		close(start)
		wg.Wait()
	})
}

// BenchmarkConcurrentBatchSpawn isolates 200-worker parallel spawn throughput
// and open_peak concurrency on a shared read-only Git checkout (workers wait
// behind a barrier until all 200 spawns have returned, separating spawn time
// from tool/model execution).
func BenchmarkConcurrentBatchSpawn(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("POSIX Git fixture")
	}
	swarmstate.FailOnSharedChange = false
	b.Cleanup(func() { swarmstate.FailOnSharedChange = true })
	const workers = 200

	for b.Loop() {
		b.StopTimer()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		store, err := sessions.OpenStore(sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(b.TempDir(), "polly.db")})
		if err != nil {
			b.Fatal(err)
		}
		parent, err := store.Acquire(ctx, "parent", sessions.AcquireOptions{})
		if err != nil {
			b.Fatal(err)
		}
		registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
		root := b.TempDir()
		for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "base"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				b.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		gate := make(chan struct{})
		model := modelFunc(func(callCtx context.Context, _ *llm.CompletionRequest) messages.ChatMessage {
			select {
			case <-gate:
			case <-callCtx.Done():
			}
			return answer("done")
		})
		r, err := New(Config{
			Store: store, Parent: parent, Registry: registry,
			OpenTools: tools.NativeOpenTools(registry), OpenWorktrees: testOpenWorktrees(registry),
			Client: model, Root: root, Directory: filepath.Join(b.TempDir(), "runtime"),
			MaxConcurrent: workers, MaxExecutions: workers,
		})
		if err != nil {
			b.Fatal(err)
		}
		// Warm one-time prepare and Git manager outside the measured batch.
		if err := r.prepare(ctx); err != nil {
			b.Fatal(err)
		}
		if _, err := r.manager(ctx); err != nil {
			b.Fatal(err)
		}

		b.StartTimer()
		spawning := time.Now()
		done := make([]<-chan struct{}, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				res, err := r.Spawn(ctx, subagent.Request{
					Label:      fmt.Sprintf("worker %d", i),
					Task:       "inspect",
					ReadOnly:   true,
					Background: true,
				})
				errs[i] = err
				done[i] = res.Done
			})
		}
		wg.Wait()
		spawnElapsed := time.Since(spawning)
		b.StopTimer()

		for i, err := range errs {
			if err != nil {
				b.Fatalf("spawn %d: %v", i, err)
			}
		}
		close(gate)
		for _, ch := range done {
			<-ch
		}
		b.ReportMetric(float64(spawnElapsed.Microseconds())/1000.0, "spawn-ms")
		b.ReportMetric(float64(spawnElapsed.Microseconds())/float64(workers), "spawn-µs/agent")
		_ = r.Close()
		registry.Close()
		_ = parent.Close()
		_ = store.Close()
		cancel()
		b.StartTimer()
	}
}

// BenchmarkSteadyStateReadOnlyCheckpoints measures concurrent steady-state
// read-only tool loop throughput and mutex contention (100 workers x 40
// iterations on disk SQLite), exercising fastRequestCheckpoint.
func BenchmarkSteadyStateReadOnlyCheckpoints(b *testing.B) {
	swarmstate.FailOnSharedChange = false
	b.Cleanup(func() { swarmstate.FailOnSharedChange = true })
	const workers = 100
	const iters = 40

	for b.Loop() {
		b.StopTimer()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		store, err := sessions.OpenStore(sessions.StoreConfig{Mode: sessions.ModeDisk, Path: filepath.Join(b.TempDir(), "polly.db")})
		if err != nil {
			b.Fatal(err)
		}
		parent, err := store.Acquire(ctx, "parent", sessions.AcquireOptions{})
		if err != nil {
			b.Fatal(err)
		}
		registry := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
		var active, peak, totalCalls atomic.Int64
		model := modelFunc(func(_ context.Context, req *llm.CompletionRequest) messages.ChatMessage {
			totalCalls.Add(1)
			// Count assistant messages already in this worker's transcript.
			step := 0
			for _, m := range req.Messages {
				if m.Role == messages.MessageRoleAssistant {
					step++
				}
			}
			if step == 0 {
				cur := active.Add(1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
			}
			if step < iters-1 {
				reply := iterationTool(fmt.Sprintf("h-%d", step), "swarm_help", `{}`)
				reply.SetTokenUsage(100, 10)
				return reply
			}
			active.Add(-1)
			reply := answer("done")
			reply.SetTokenUsage(100, 10)
			return reply
		})
		r, err := New(Config{
			Store: store, Parent: parent, Registry: registry,
			OpenTools: tools.NativeOpenTools(registry), OpenWorktrees: testOpenWorktrees(registry),
			Client: model, Root: b.TempDir(), Directory: filepath.Join(b.TempDir(), "runtime"),
			MaxConcurrent: workers, MaxExecutions: workers,
			Agent: llm.AgentConfig{MaxIterations: iters + 2},
		})
		if err != nil {
			b.Fatal(err)
		}
		if err := r.prepare(ctx); err != nil {
			b.Fatal(err)
		}

		b.StartTimer()
		started := time.Now()
		done := make([]<-chan struct{}, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				res, err := r.Spawn(ctx, subagent.Request{
					Label:      fmt.Sprintf("w-%d", i),
					Task:       "loop",
					ReadOnly:   true,
					Background: true,
				})
				errs[i] = err
				done[i] = res.Done
			})
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				b.Fatalf("spawn %d: %v", i, err)
			}
		}
		for _, ch := range done {
			<-ch
		}
		elapsed := time.Since(started)
		b.StopTimer()

		calls := totalCalls.Load()
		b.ReportMetric(float64(calls)/elapsed.Seconds(), "model-calls/s")
		b.ReportMetric(float64(peak.Load()), "open-peak")
		_ = r.Close()
		registry.Close()
		_ = parent.Close()
		_ = store.Close()
		cancel()
		b.StartTimer()
	}
}
