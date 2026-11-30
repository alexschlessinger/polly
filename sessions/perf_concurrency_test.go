package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
)

func TestFamilyLockSharedExclusiveAndWriterCancel(t *testing.T) {
	cache := newCoordinationCache()
	const root = "family-root"

	r1, err := cache.holdFamilyShared(context.Background(), root)
	if err != nil {
		t.Fatalf("r1 holdFamilyShared: %v", err)
	}
	r2, err := cache.holdFamilyShared(context.Background(), root)
	if err != nil {
		t.Fatalf("r2 holdFamilyShared: %v", err)
	}

	// A waiting writer blocks behind active shared readers, and blocks newly
	// arriving shared readers so writers do not starve.
	writerCtx, cancelWriter := context.WithCancel(context.Background())
	writerDone := make(chan error, 1)
	go func() {
		rel, err := cache.holdFamily(writerCtx, root)
		if err == nil {
			rel()
		}
		writerDone <- err
	}()
	// Wait until the writer registers itself in entry.waiting.
	deadline := time.Now().Add(2 * time.Second)
	for {
		cache.locksMu.Lock()
		waiting := cache.locks[root] != nil && cache.locks[root].waiting > 0
		cache.locksMu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer did not queue behind shared readers")
		}
		time.Sleep(time.Millisecond)
	}

	r3Done := make(chan func(), 1)
	go func() {
		rel, err := cache.holdFamilyShared(context.Background(), root)
		if err != nil {
			t.Errorf("r3 holdFamilyShared: %v", err)
			return
		}
		r3Done <- rel
	}()
	select {
	case rel := <-r3Done:
		rel()
		t.Fatal("new shared reader bypassed a waiting exclusive writer")
	case <-time.After(15 * time.Millisecond):
	}

	// Canceling the waiting writer must wake blocked shared readers.
	cancelWriter()
	if err := <-writerDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled writer err = %v, want context.Canceled", err)
	}
	var r3 func()
	select {
	case r3 = <-r3Done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked shared reader did not wake after writer cancellation")
	}

	// An uninterruptible exclusive writer acquires only after all shared readers release.
	exclAcquired := make(chan func(), 1)
	go func() {
		exclAcquired <- cache.holdFamilyUninterruptible(root)
	}()
	select {
	case rel := <-exclAcquired:
		rel()
		t.Fatal("exclusive writer acquired while shared readers held lock")
	case <-time.After(15 * time.Millisecond):
	}
	r1()
	r2()
	r3()

	var exclRelease func()
	select {
	case exclRelease = <-exclAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("exclusive writer did not acquire after shared readers released")
	}
	exclRelease()

	cache.locksMu.Lock()
	left := len(cache.locks)
	cache.locksMu.Unlock()
	if left != 0 {
		t.Fatalf("locks map retained %d entries after full release", left)
	}
}

func TestAppendTranscriptConcurrencyAndRecovery(t *testing.T) {
	for name, cfg := range map[string]StoreConfig{
		"memory": {Mode: ModeMemory},
		"disk":   {Mode: ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, err := OpenStore(cfg)
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			defer func() {
				if !closed {
					_ = store.Close()
				}
			}()

			parent, err := store.Acquire(ctx, "parent", AcquireOptions{Auto: true})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if !closed {
					_ = parent.Close()
				}
			}()
			coordParent := parent.(CoordinationSession)
			if err := coordParent.UpdateCoordination(ctx, func(s *CoordinationState) error {
				s.Records["meta"] = map[string]json.RawMessage{"v": json.RawMessage(`1`)}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			const workers = 12
			const appendsPerWorker = 10
			members := make([]Session, workers)
			for i := range workers {
				m, err := store.Create(ctx, fmt.Sprintf("member-%d", i), AcquireOptions{Auto: true, Parent: "parent", Member: true}, nil)
				if err != nil {
					t.Fatalf("create member %d: %v", i, err)
				}
				members[i] = m
				// Establish remembered sequence via one initial coordination update.
				mc := m.(CoordinationDeltaSession)
				rev, err := m.(CoordinationRevisionSession).CoordinationRevision(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := mc.UpdateCoordinationFrom(ctx, rev, func(s *CoordinationState) error {
					s.Append = []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: fmt.Sprintf("seed-%d", i)}}
					s.Transcript = &TranscriptIdentity{Execution: fmt.Sprintf("exec-%d", i), Generation: 1, Counts: `{"iterations":0}`}
					return nil
				}); err != nil {
					t.Fatalf("seed member %d: %v", i, err)
				}
			}

			var wg sync.WaitGroup
			for i := range workers {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					ts := members[idx].(CoordinationTranscriptSession)
					seq := int64(1)
					for step := range appendsPerWorker {
						// Verify stale ExpectedSequence is fenced without mutating sequence.
						if step == 3 {
							wrong := seq - 1
							if _, err := ts.AppendTranscript(ctx, TranscriptAppend{
								Append:           []messages.ChatMessage{{Role: messages.MessageRoleAssistant, Content: "stale"}},
								ExpectedSequence: &wrong,
							}); err == nil {
								t.Errorf("worker %d step %d: expected sequence mismatch error", idx, step)
								return
							}
						}
						expected := seq
						res, err := ts.AppendTranscript(ctx, TranscriptAppend{
							Append: []messages.ChatMessage{
								{Role: messages.MessageRoleAssistant, Content: fmt.Sprintf("w%d-a%d", idx, step)},
								{Role: messages.MessageRoleTool, ToolCallID: fmt.Sprintf("c%d", step), Content: "ok"},
							},
							ExpectedSequence: &expected,
							Transcript: &TranscriptIdentity{
								Execution:  fmt.Sprintf("exec-%d", idx),
								Generation: 1,
								Counts:     fmt.Sprintf(`{"iterations":%d}`, step+1),
							},
						})
						if err != nil {
							t.Errorf("worker %d step %d AppendTranscript: %v", idx, step, err)
							return
						}
						if res.Sequence != seq+2 {
							t.Errorf("worker %d step %d seq = %d, want %d", idx, step, res.Sequence, seq+2)
							return
						}
						seq = res.Sequence
						if step == appendsPerWorker-1 && res.Written != nil {
							if err := res.Written(ctx); err != nil {
								t.Errorf("worker %d final Written: %v", idx, err)
								return
							}
						}
					}
				}(i)
			}
			wg.Wait()

			wantLen := 1 + appendsPerWorker*2
			wantCounts := fmt.Sprintf(`{"iterations":%d}`, appendsPerWorker)
			for i, m := range members {
				hist, err := m.GetHistory(ctx)
				if err != nil {
					t.Fatalf("member %d GetHistory: %v", i, err)
				}
				if len(hist) != wantLen {
					t.Fatalf("member %d history len = %d, want %d", i, len(hist), wantLen)
				}
				meta, err := m.GetMetadata(ctx)
				if err != nil {
					t.Fatalf("member %d GetMetadata: %v", i, err)
				}
				if meta.Transcript == nil || meta.Transcript.Sequence != int64(wantLen) || meta.Transcript.Counts != wantCounts {
					t.Fatalf("member %d transcript metadata = %+v, want seq=%d counts=%s", i, meta.Transcript, wantLen, wantCounts)
				}
				_ = m.Close()
			}

			// Verify durability across reopen on disk store.
			if cfg.Mode == ModeDisk {
				_ = parent.Close()
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				closed = true

				reopened, err := OpenStore(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				for i := range workers {
					sess, err := reopened.Acquire(ctx, fmt.Sprintf("member-%d", i), AcquireOptions{})
					if err != nil {
						t.Fatalf("reopened member %d acquire: %v", i, err)
					}
					hist, err := sess.GetHistory(ctx)
					_ = sess.Close()
					if err != nil {
						t.Fatalf("reopened member %d history: %v", i, err)
					}
					if len(hist) != wantLen {
						t.Fatalf("reopened member %d history len = %d, want %d", i, len(hist), wantLen)
					}
				}
			}
		})
	}
}

func TestAppendTranscriptFallbackConditions(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	standalone, err := store.Acquire(ctx, "solo", AcquireOptions{Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	defer standalone.Close()

	// Before coordination initializes the family cache, AppendTranscript falls back.
	_, err = standalone.(CoordinationTranscriptSession).AppendTranscript(ctx, TranscriptAppend{
		Append: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
	})
	if !errors.Is(err, ErrTranscriptAppendFallback) {
		t.Fatalf("undriven AppendTranscript err = %v, want ErrTranscriptAppendFallback", err)
	}

	// Initialize family, then mutate via AddMessage (direct leasedWrite) and verify fallback.
	if err := standalone.(CoordinationSession).UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.Records["k"] = map[string]json.RawMessage{"a": json.RawMessage(`1`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := standalone.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "direct"}); err != nil {
		t.Fatal(err)
	}
	seq := int64(1)
	if _, err := standalone.(CoordinationTranscriptSession).AppendTranscript(ctx, TranscriptAppend{
		Append:           []messages.ChatMessage{{Role: messages.MessageRoleAssistant, Content: "ok"}},
		ExpectedSequence: &seq,
	}); !errors.Is(err, ErrTranscriptAppendFallback) {
		t.Fatalf("AppendTranscript after direct AddMessage err = %v, want ErrTranscriptAppendFallback", err)
	}
	// A coordination update re-learns sequence, restoring the fast path.
	rev, err := standalone.(CoordinationRevisionSession).CoordinationRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := standalone.(CoordinationDeltaSession).UpdateCoordinationFrom(ctx, rev, func(s *CoordinationState) error {
		if s.Sequence != 1 {
			t.Fatalf("sequence after AddMessage = %d, want 1", s.Sequence)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res, err := standalone.(CoordinationTranscriptSession).AppendTranscript(ctx, TranscriptAppend{
		Append:           []messages.ChatMessage{{Role: messages.MessageRoleAssistant, Content: "ok"}},
		ExpectedSequence: &seq,
	})
	if err != nil {
		t.Fatalf("AppendTranscript after re-learn: %v", err)
	}
	if res.Sequence != 2 {
		t.Fatalf("seq = %d, want 2", res.Sequence)
	}
}

func TestBatchedMemberCreateMixedAndParallel(t *testing.T) {
	for name, cfg := range map[string]StoreConfig{
		"memory": {Mode: ModeMemory},
		"disk":   {Mode: ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, err := OpenStore(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			parent, err := store.Acquire(ctx, "parent", AcquireOptions{Auto: true})
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()

			// Exceed createBatchLimit (64) and mix valid unique members,
			// colliding duplicate names, and missing parents in one wave.
			const uniqueCount = 80
			const dupRace = 8
			const badParentCount = 6

			start := make(chan struct{})
			var wg sync.WaitGroup
			var uniqueOK, dupOK, dupExist, badParentErr atomic.Int32

			for i := range uniqueCount {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					m, err := store.Create(ctx, fmt.Sprintf("u-%03d", idx), AcquireOptions{Auto: true, Parent: "parent", Member: true}, nil)
					if err != nil {
						t.Errorf("unique %d create: %v", idx, err)
						return
					}
					if err := m.Close(); err != nil {
						t.Errorf("unique %d close: %v", idx, err)
						return
					}
					uniqueOK.Add(1)
				}(i)
			}
			for range dupRace {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					m, err := store.Create(ctx, "shared-dup", AcquireOptions{Auto: true, Parent: "parent", Member: true}, nil)
					if err == nil {
						dupOK.Add(1)
						_ = m.Close()
					} else if errors.Is(err, ErrSessionExists) {
						dupExist.Add(1)
					} else {
						t.Errorf("dup create unexpected err: %v", err)
					}
				}()
			}
			for i := range badParentCount {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					m, err := store.Create(ctx, fmt.Sprintf("orphan-%d", idx), AcquireOptions{Auto: true, Parent: "missing-parent", Member: true}, nil)
					if err == nil {
						_ = m.Close()
						t.Errorf("bad parent %d unexpectedly succeeded", idx)
						return
					}
					badParentErr.Add(1)
				}(i)
			}

			close(start)
			wg.Wait()

			if uniqueOK.Load() != uniqueCount {
				t.Fatalf("uniqueOK = %d, want %d", uniqueOK.Load(), uniqueCount)
			}
			if dupOK.Load() != 1 || dupExist.Load() != dupRace-1 {
				t.Fatalf("dupOK = %d, dupExist = %d, want 1 and %d", dupOK.Load(), dupExist.Load(), dupRace-1)
			}
			if badParentErr.Load() != badParentCount {
				t.Fatalf("badParentErr = %d, want %d", badParentErr.Load(), badParentCount)
			}

			names, err := store.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if want := 1 + uniqueCount + 1; len(names) != want {
				t.Fatalf("stored sessions = %d, want %d", len(names), want)
			}
		})
	}
}

func TestHistoryCacheYieldWakeIsolationAndInvalidation(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: filepath.Join(t.TempDir(), "polly.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	parent, err := store.Acquire(ctx, "parent", AcquireOptions{Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := parent.(CoordinationSession).UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.Records["r"] = map[string]json.RawMessage{"k": json.RawMessage(`true`)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	m1, err := store.Create(ctx, "worker", AcquireOptions{Auto: true, Parent: "parent", Member: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Newly created member starts with empty cached history.
	h, err := m1.GetHistory(ctx)
	if err != nil || len(h) != 0 {
		t.Fatalf("initial GetHistory = %v, %v", h, err)
	}

	rev, err := m1.(CoordinationRevisionSession).CoordinationRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := m1.(CoordinationDeltaSession).UpdateCoordinationFrom(ctx, rev, func(s *CoordinationState) error {
		s.Append = []messages.ChatMessage{
			{
				Role:    messages.MessageRoleUser,
				Content: "hello",
				Metadata: map[string]any{
					"count": 42,
					"tags":  []string{"a", "b"},
				},
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seq := int64(1)
	if _, err := m1.(CoordinationTranscriptSession).AppendTranscript(ctx, TranscriptAppend{
		Append: []messages.ChatMessage{
			{
				Role:    messages.MessageRoleAssistant,
				Content: "calling",
				ToolCalls: []messages.ChatMessageToolCall{
					{ID: "tc1", Name: "read", Arguments: `{"x":1}`},
				},
			},
		},
		ExpectedSequence: &seq,
	}); err != nil {
		t.Fatal(err)
	}

	// Close and re-acquire to simulate yield/wake via keptLease.
	if err := m1.Close(); err != nil {
		t.Fatal(err)
	}
	m2, err := store.Acquire(ctx, "worker", AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()

	h1, err := m2.GetHistory(ctx)
	if err != nil || len(h1) != 2 {
		t.Fatalf("after retake GetHistory = %d, %v", len(h1), err)
	}
	// JSON round-trip normalizes numeric metadata to float64 and string slices to []any.
	if got, ok := h1[0].Metadata["count"].(float64); !ok || got != 42 {
		t.Fatalf("metadata count = %#v (%T), want float64(42)", h1[0].Metadata["count"], h1[0].Metadata["count"])
	}
	if got, ok := h1[0].Metadata["tags"].([]any); !ok || len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("metadata tags = %#v (%T), want []any{a, b}", h1[0].Metadata["tags"], h1[0].Metadata["tags"])
	}

	// Mutating the caller's slice/maps/ToolCalls must not affect cached history.
	h1[0].Content = "mutated"
	h1[0].Metadata["count"] = float64(999)
	h1[0].Metadata["tags"].([]any)[0] = "z"
	h1[1].ToolCalls[0].Arguments = "corrupted"

	h2, err := m2.GetHistory(ctx)
	if err != nil || len(h2) != 2 {
		t.Fatalf("second GetHistory = %d, %v", len(h2), err)
	}
	if h2[0].Content != "hello" || h2[0].Metadata["count"] != float64(42) || h2[0].Metadata["tags"].([]any)[0] != "a" || h2[1].ToolCalls[0].Arguments != `{"x":1}` {
		t.Fatalf("caller mutation leaked into cache: %+v", h2)
	}

	// Direct AddMessage / ClearHistory invalidate the cache and reflect DB state.
	if err := m2.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "tc1", Content: "result"}); err != nil {
		t.Fatal(err)
	}
	h3, err := m2.GetHistory(ctx)
	if err != nil || len(h3) != 3 || h3[2].Content != "result" {
		t.Fatalf("after AddMessage GetHistory = %+v, %v", h3, err)
	}
	if err := m2.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	h4, err := m2.GetHistory(ctx)
	if err != nil || len(h4) != 0 {
		t.Fatalf("after Clear GetHistory = %+v, %v", h4, err)
	}
}
