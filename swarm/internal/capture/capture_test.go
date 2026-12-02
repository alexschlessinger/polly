package capture

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/worktree"
)

func TestBatchAllowsMemo(t *testing.T) {
	t.Parallel()
	spawn := messages.ChatMessageToolCall{Name: "spawn_agent"}
	read := messages.ChatMessageToolCall{Name: "swarm_read"}
	bash := messages.ChatMessageToolCall{Name: "bash"}

	if BatchAllowsMemo([]messages.ChatMessageToolCall{spawn}) {
		t.Fatal("single spawn should not enable batch memo")
	}
	if !BatchAllowsMemo([]messages.ChatMessageToolCall{spawn, read, spawn}) {
		t.Fatal("parallel spawns with read-only tools should enable batch memo")
	}
	if BatchAllowsMemo([]messages.ChatMessageToolCall{spawn, bash, spawn}) {
		t.Fatal("mutating tool in batch must disable batch memo")
	}
}

func TestCoalescerLateArrivalIsolatesAndBatchMemoizes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var c Coalescer
	var calls atomic.Int32

	// In the bubble the late caller waiting on the flight under way is a state
	// the test can wait for: released any sooner, the two captures may simply
	// run one after the other and prove nothing.
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		fn := func(ctx context.Context, src string) (worktree.Snapshot, error) {
			n := calls.Add(1)
			if n == 1 {
				started <- struct{}{}
				<-release
			}
			return worktree.Snapshot{ID: "snap", Tree: string(rune('a' + n - 1))}, nil
		}

		var wg sync.WaitGroup
		var first, late worktree.Snapshot
		var firstErr, lateErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			first, firstErr = c.Capture(context.Background(), context.Background(), 0, dir, fn)
		}()
		<-started
		// A caller arriving after flight 1 started must wait it out and start a fresh flight.
		wg.Add(1)
		go func() {
			defer wg.Done()
			late, lateErr = c.Capture(context.Background(), context.Background(), 0, dir, fn)
		}()
		synctest.Wait() // flight 1 is held open and the late caller waits on it
		whileWaiting := calls.Load()
		close(release)
		wg.Wait()
		if firstErr != nil || lateErr != nil {
			t.Fatalf("unexpected errors: %v, %v", firstErr, lateErr)
		}
		if whileWaiting != 1 {
			t.Fatalf("late arrival did not wait out the flight under way: %d captures ran beside it", whileWaiting)
		}
		if calls.Load() != 2 || first.Tree == late.Tree {
			t.Fatalf("late arrival reused in-flight capture: calls=%d first=%+v late=%+v", calls.Load(), first, late)
		}
	})

	// Within one Batch and same gen, multiple calls share one capture.
	batchCtx := WithBatch(context.Background(), NewBatch())
	calls.Store(0)
	s1, err := c.Capture(batchCtx, context.Background(), 1, dir, func(ctx context.Context, src string) (worktree.Snapshot, error) {
		calls.Add(1)
		return worktree.Snapshot{ID: "memo"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := c.Capture(batchCtx, context.Background(), 1, dir, func(ctx context.Context, src string) (worktree.Snapshot, error) {
		calls.Add(1)
		return worktree.Snapshot{ID: "other"}, nil
	})
	if err != nil || s1.ID != "memo" || s2.ID != "memo" || calls.Load() != 1 {
		t.Fatalf("batch did not memoize: calls=%d s1=%+v s2=%+v err=%v", calls.Load(), s1, s2, err)
	}
}

func TestROCheckoutCoordinatorSerializesFollowers(t *testing.T) {
	t.Parallel()
	var coord ROCheckoutCoordinator
	key := ROCheckoutKey{Source: "/repo", Commit: "c1", Tree: "t1"}
	f1, leader1 := coord.Enter(key)
	if !leader1 {
		t.Fatal("first caller must be leader")
	}
	f2, leader2 := coord.Enter(key)
	if leader2 || f2 != f1 {
		t.Fatal("second caller must follow first flight")
	}
	wantErr := errors.New("boom")
	coord.Leave(key, f1, wantErr)
	<-f2.Done
	if !errors.Is(f2.Err, wantErr) {
		t.Fatalf("follower err = %v, want %v", f2.Err, wantErr)
	}
	f3, leader3 := coord.Enter(key)
	if !leader3 || f3 == f1 {
		t.Fatal("caller after Leave must become new leader")
	}
	coord.Leave(key, f3, nil)
}
