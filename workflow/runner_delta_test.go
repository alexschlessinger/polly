package workflow

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

type panicSaveHost struct {
	saves int
}

func (h *panicSaveHost) Call(context.Context, Operation) (any, error) {
	return map[string]any{"ok": true}, nil
}

func (h *panicSaveHost) SaveWorkflow(_ context.Context, _ Report) error {
	h.saves++
	if h.saves == 2 {
		// Second save is the step-intent checkpoint inside __host while budgetPaused is true.
		panic("simulated recorder panic while budget paused")
	}
	return nil
}

func TestRunSavePanicWhileBudgetPausedDoesNotDeadlock(t *testing.T) {
	host := &panicSaveHost{}
	runner := &Runner{Host: host, Config: Config{JSBudget: time.Second}}
	source := `polly.workflow("panic-save", polly.schema.object({}), async () => {
		return await polly.log("boom");
	});`

	panicked := make(chan any, 1)
	go func() {
		defer func() {
			panicked <- recover()
		}()
		_, _ = runner.Run(context.Background(), source, map[string]any{})
	}()

	select {
	case v := <-panicked:
		if v == nil {
			t.Fatalf("expected panic to propagate from SaveWorkflow")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Run deadlocked waiting on budget timer after SaveWorkflow panic while paused")
	}
}

type deltaRecord struct {
	status       string
	steps        int
	changedSteps []int
}

type stepRecorderHost struct {
	records []deltaRecord
}

func (h *stepRecorderHost) Call(_ context.Context, op Operation) (any, error) {
	return map[string]any{"msg": op.Args["message"]}, nil
}

func (h *stepRecorderHost) SaveWorkflowDelta(_ context.Context, report Report, changedSteps []int) error {
	h.records = append(h.records, deltaRecord{
		status:       report.Status,
		steps:        len(report.Steps),
		changedSteps: slices.Clone(changedSteps),
	})
	return nil
}

func TestRunStepRecorderReceivesIncrementalDeltas(t *testing.T) {
	host := &stepRecorderHost{}
	runner := &Runner{Host: host}
	source := `polly.workflow("delta-steps", polly.schema.object({}), async () => {
		for (let i = 0; i < 5; i++) {
			await polly.log("step-" + i);
		}
		return { count: 5 };
	});`

	report, err := runner.Run(context.Background(), source, map[string]any{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Status != "completed" || len(report.Steps) != 5 {
		t.Fatalf("unexpected report: status=%s steps=%d", report.Status, len(report.Steps))
	}
	// Expect: initial save + (intent + completion) * 5 + terminal save = 12 saves.
	if len(host.records) != 12 {
		t.Fatalf("expected 12 delta saves, got %d: %+v", len(host.records), host.records)
	}
	if len(host.records[0].changedSteps) != 0 {
		t.Fatalf("expected initial save to have 0 changed steps, got %v", host.records[0].changedSteps)
	}
	for i := range 5 {
		intent := host.records[1+2*i]
		done := host.records[2+2*i]
		if !slices.Equal(intent.changedSteps, []int{i}) {
			t.Fatalf("step %d intent changedSteps = %v, want [%d]", i, intent.changedSteps, i)
		}
		if !slices.Equal(done.changedSteps, []int{i}) {
			t.Fatalf("step %d completion changedSteps = %v, want [%d]", i, done.changedSteps, i)
		}
	}
	final := host.records[len(host.records)-1]
	if final.status != "completed" || len(final.changedSteps) != 0 {
		t.Fatalf("unexpected terminal delta record: %+v", final)
	}
}

type failingCompletionDeltaHost struct {
	cancelOnFail    context.CancelFunc
	failErr         error
	failedOnce      bool
	storedHeader    Report
	storedSteps     map[int]Step
	terminalChanged []int
}

func (h *failingCompletionDeltaHost) Call(ctx context.Context, op Operation) (any, error) {
	if op.Args["message"] == "first" {
		return map[string]any{"done": "first"}, nil
	}
	// Hold the second step open until Run cancels it during cleanup.
	<-ctx.Done()
	return nil, ctx.Err()
}

func (h *failingCompletionDeltaHost) SaveWorkflowDelta(_ context.Context, report Report, changedSteps []int) error {
	// Fail the completion checkpoint for step 0 while step 1 is still running.
	if !h.failedOnce && report.Status == "running" && len(report.Steps) >= 1 && report.Steps[0].Status == "completed" {
		h.failedOnce = true
		if h.cancelOnFail != nil {
			h.cancelOnFail()
		}
		return h.failErr
	}
	if h.storedSteps == nil {
		h.storedSteps = map[int]Step{}
	}
	h.storedHeader = report
	// Mirror incremental StepRecorder semantics: persist only changedSteps.
	for _, idx := range changedSteps {
		h.storedSteps[idx] = report.Steps[idx]
	}
	if report.Status != "running" {
		h.terminalChanged = slices.Clone(changedSteps)
	}
	return nil
}

func TestRunFailedCompletionSaveFlushedByCancelCleanup(t *testing.T) {
	cases := []struct {
		name      string
		doCancel  bool
		failErr   error
		wantState string
	}{
		{
			name:      "canceled-on-completion-save",
			doCancel:  true,
			failErr:   context.Canceled,
			wantState: "interrupted",
		},
		{
			name:      "storage-error-on-completion-save",
			doCancel:  false,
			failErr:   errors.New("transient checkpoint failure"),
			wantState: "failed",
		},
	}

	source := `polly.workflow("failed-completion-delta", polly.schema.object({}), async () => {
		return await Promise.all([polly.log("first"), polly.log("second")]);
	});`

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			host := &failingCompletionDeltaHost{failErr: tc.failErr}
			if tc.doCancel {
				host.cancelOnFail = cancel
			}
			runner := &Runner{Host: host}
			report, err := runner.Run(ctx, source, map[string]any{})
			if err == nil {
				t.Fatalf("expected Run to fail after failed completion save, got report=%+v", report)
			}
			if !host.failedOnce {
				t.Fatalf("expected completion save failure to be injected")
			}
			if host.storedHeader.Status != tc.wantState {
				t.Fatalf("stored terminal status = %q, want %q", host.storedHeader.Status, tc.wantState)
			}
			if !slices.Equal(host.terminalChanged, []int{0, 1}) {
				t.Fatalf("terminal changedSteps = %v, want [0 1]", host.terminalChanged)
			}
			step0, ok := host.storedSteps[0]
			if !ok || step0.Status != "completed" {
				t.Fatalf("step 0 not flushed as completed during cleanup: ok=%v step=%+v", ok, step0)
			}
			if m, _ := step0.Value.(map[string]any); m["done"] != "first" {
				t.Fatalf("step 0 value = %+v, want done=first", step0.Value)
			}
			step1, ok := host.storedSteps[1]
			if !ok || step1.Status == "running" {
				t.Fatalf("step 1 remained running after cleanup: ok=%v step=%+v", ok, step1)
			}
		})
	}
}
