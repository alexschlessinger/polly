package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
)

func TestPromoteSettlesPendingUpdatesBeforeReturning(t *testing.T) {
	oldDelay := checkpointDelay
	checkpointDelay = 10 * time.Second
	t.Cleanup(func() { checkpointDelay = oldDelay })

	ctx := context.Background()
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatalf("OpenStore memory: %v", err)
	}
	defer store.Close()

	parent, err := store.Acquire(ctx, "root", AcquireOptions{})
	if err != nil {
		t.Fatalf("Acquire parent: %v", err)
	}
	defer parent.Close()

	coord := parent.(CoordinationSession)
	delta := parent.(CoordinationDeltaSession)
	initial, err := coord.ReadCoordination(ctx)
	if err != nil {
		t.Fatalf("ReadCoordination: %v", err)
	}
	if err := delta.UpdateCoordinationFrom(ctx, initial.Revision, func(s *CoordinationState) error {
		s.Changes = map[string]map[string]json.RawMessage{
			"task": {"t1": json.RawMessage(`{"status":"pending"}`)},
		}
		s.Append = append(s.Append, userMessage("before promote"))
		return nil
	}); err != nil {
		t.Fatalf("UpdateCoordinationFrom: %v", err)
	}

	// Verify the update is still un-checkpointed before Promote.
	store.writer.mu.Lock()
	acceptedBefore := store.writer.accepted
	appliedBefore := store.writer.applied
	store.writer.mu.Unlock()
	if acceptedBefore == 0 || appliedBefore >= acceptedBefore {
		t.Fatalf("expected pending update before Promote, got accepted=%d applied=%d", acceptedBefore, appliedBefore)
	}

	diskPath := filepath.Join(t.TempDir(), "promoted.db")
	if err := store.Promote(ctx, diskPath); err != nil {
		t.Fatalf("Promote: %v", err)
	}

	// Immediately inspect the disk database from an independent store (without
	// closing the promoted store) to confirm pre-promotion updates are already
	// durable on disk when Promote returns nil.
	observer, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: diskPath})
	if err != nil {
		t.Fatalf("OpenStore observer: %v", err)
	}
	defer observer.Close()

	view, err := observer.ReadView(ctx, ViewTarget{ID: coord.ViewID()}, "")
	if err != nil {
		t.Fatalf("observer ReadView: %v", err)
	}
	if len(view.History) != 1 || view.History[0].Content != "before promote" {
		t.Fatalf("expected promoted history to contain pending message, got %+v", view.History)
	}
	coordView, err := observer.ReadCoordinationView(ctx, coord.ViewID())
	if err != nil {
		t.Fatalf("observer ReadCoordinationView: %v", err)
	}
	if string(coordView.Records["task"]["t1"]) != `{"status":"pending"}` {
		t.Fatalf("expected promoted swarm record on disk, got %q", string(coordView.Records["task"]["t1"]))
	}
}

func TestPromoteFailsBeforeSwapWhenUpdateLogFails(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatalf("OpenStore memory: %v", err)
	}
	defer store.Close()

	session, err := store.Acquire(ctx, "root", AcquireOptions{})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer session.Close()
	if err := session.AddMessage(ctx, userMessage("hello")); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	diskPath := filepath.Join(t.TempDir(), "blocked.db")
	// Block creation of the -log directory with a regular file.
	if err := os.WriteFile(diskPath+"-log", []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if err := store.Promote(ctx, diskPath); err == nil {
		t.Fatalf("expected Promote to fail when update log directory cannot be created")
	}
	mode, _ := store.Location()
	if mode != ModeMemory {
		t.Fatalf("expected store to remain in ModeMemory after failed Promote, got %v", mode)
	}
	history, err := session.GetHistory(ctx)
	if err != nil || len(history) != 1 || history[0].Content != "hello" {
		t.Fatalf("expected existing session to remain usable after failed Promote, got len=%d err=%v", len(history), err)
	}
}

func TestReadViewUsesReaderPoolWithoutSettlingWriter(t *testing.T) {
	oldDelay := checkpointDelay
	checkpointDelay = 10 * time.Second
	t.Cleanup(func() { checkpointDelay = oldDelay })

	ctx := context.Background()
	diskPath := filepath.Join(t.TempDir(), "readview.db")
	store, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: diskPath})
	if err != nil {
		t.Fatalf("OpenStore disk: %v", err)
	}
	defer store.Close()

	parent, err := store.Acquire(ctx, "root", AcquireOptions{})
	if err != nil {
		t.Fatalf("Acquire parent: %v", err)
	}
	defer parent.Close()

	coord := parent.(CoordinationSession)
	delta := parent.(CoordinationDeltaSession)
	initial, err := coord.ReadCoordination(ctx)
	if err != nil {
		t.Fatalf("ReadCoordination: %v", err)
	}
	if err := delta.UpdateCoordinationFrom(ctx, initial.Revision, func(s *CoordinationState) error {
		s.Changes = map[string]map[string]json.RawMessage{
			"task": {"t1": json.RawMessage(`{"n":1}`)},
		}
		s.Append = append(s.Append, userMessage("pending view msg"))
		s.Transcript = &TranscriptIdentity{Execution: "exec-1", Generation: 1}
		return nil
	}); err != nil {
		t.Fatalf("UpdateCoordinationFrom: %v", err)
	}

	// Hold s.turn to prove ReadView runs on s.readers without contending on the
	// sole writer connection or forcing a checkpoint settle.
	store.turn <- struct{}{}
	defer func() { <-store.turn }()

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	view, err := store.ReadView(readCtx, ViewTarget{ID: coord.ViewID()}, "")
	if err != nil {
		t.Fatalf("ReadView while writer turn held: %v", err)
	}
	if view.Sequence != 1 || len(view.History) != 1 || view.History[0].Content != "pending view msg" {
		t.Fatalf("unexpected ReadView history: seq=%d history=%+v", view.Sequence, view.History)
	}
	if view.Metadata.Transcript == nil || view.Metadata.Transcript.Execution != "exec-1" || view.Metadata.Transcript.Sequence != 1 {
		t.Fatalf("unexpected ReadView transcript: %+v", view.Metadata.Transcript)
	}

	// A repeat poll with the returned revision reports Unchanged without reading history.
	unchanged, err := store.ReadView(readCtx, ViewTarget{ID: coord.ViewID()}, view.Revision)
	if err != nil {
		t.Fatalf("ReadView unchanged: %v", err)
	}
	if !unchanged.Unchanged || len(unchanged.History) != 0 || unchanged.Sequence != 1 {
		t.Fatalf("expected Unchanged view with seq=1, got unchanged=%v len=%d seq=%d", unchanged.Unchanged, len(unchanged.History), unchanged.Sequence)
	}

	// Verify coordinationWriter was NOT settled by ReadView.
	store.writer.mu.Lock()
	applied := store.writer.applied
	store.writer.mu.Unlock()
	if applied != 0 {
		t.Fatalf("expected ReadView not to force a checkpoint settle, got applied=%d", applied)
	}
}

func TestCoordinationCachePerFamilyConcurrency(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: filepath.Join(t.TempDir(), "families.db")})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	famA, err := store.Acquire(ctx, "family-a", AcquireOptions{})
	if err != nil {
		t.Fatalf("Acquire A: %v", err)
	}
	defer famA.Close()
	famB, err := store.Acquire(ctx, "family-b", AcquireOptions{})
	if err != nil {
		t.Fatalf("Acquire B: %v", err)
	}
	defer famB.Close()
	standalone, err := store.Acquire(ctx, "standalone", AcquireOptions{})
	if err != nil {
		t.Fatalf("Acquire standalone: %v", err)
	}
	defer standalone.Close()

	// Prime family B so it uses the coordination cache.
	coordB := famB.(CoordinationSession)
	deltaB := famB.(CoordinationDeltaSession)
	stateB, err := coordB.ReadCoordination(ctx)
	if err != nil {
		t.Fatalf("ReadCoordination B: %v", err)
	}

	// Hold Family A's lock exclusively.
	rootA, err := famA.(*sqliteSession).familyRoot(ctx)
	if err != nil {
		t.Fatalf("familyRoot A: %v", err)
	}
	releaseA, err := store.coordination.holdFamily(ctx, string(rootA))
	if err != nil {
		t.Fatalf("holdFamily A: %v", err)
	}

	opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// Family B coordination update and read must not block on Family A's lock.
	if err := deltaB.UpdateCoordinationFrom(opCtx, stateB.Revision, func(s *CoordinationState) error {
		s.Changes = map[string]map[string]json.RawMessage{
			"task": {"b1": json.RawMessage(`{"ok":true}`)},
		}
		return nil
	}); err != nil {
		releaseA()
		t.Fatalf("Family B update blocked on Family A: %v", err)
	}
	if _, err := coordB.ReadCoordination(opCtx); err != nil {
		releaseA()
		t.Fatalf("Family B read blocked on Family A: %v", err)
	}

	// Standalone session write must not block on Family A's lock.
	if err := standalone.AddMessage(opCtx, userMessage("independent")); err != nil {
		releaseA()
		t.Fatalf("standalone AddMessage blocked on Family A: %v", err)
	}

	releaseA()

	// Once idle, per-family lock entries must be cleaned up.
	store.coordination.locksMu.Lock()
	remaining := len(store.coordination.locks)
	store.coordination.locksMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected coordination family locks to be evicted when idle, got %d", remaining)
	}
}

func TestReadViewDoesNotResurrectPendingTailAcrossClearAndReset(t *testing.T) {
	oldDelay := checkpointDelay
	checkpointDelay = 10 * time.Second
	t.Cleanup(func() { checkpointDelay = oldDelay })

	cases := []struct {
		name         string
		systemPrompt string
		useReset     bool
		postAppend   string
		wantContents []string
	}{
		{
			name:         "clear/start-0",
			systemPrompt: "",
			useReset:     false,
			wantContents: nil,
		},
		{
			name:         "clear/start-1-system-prompt",
			systemPrompt: "sys",
			useReset:     false,
			wantContents: []string{"sys"},
		},
		{
			name:         "reset/start-0-post-append",
			systemPrompt: "",
			useReset:     true,
			postAppend:   "fresh-after-reset",
			wantContents: []string{"fresh-after-reset"},
		},
		{
			name:         "reset/start-1-system-prompt-post-append",
			systemPrompt: "sys",
			useReset:     true,
			postAppend:   "fresh-after-reset",
			wantContents: []string{"sys", "fresh-after-reset"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var defaults *Metadata
			if tc.systemPrompt != "" {
				defaults = &Metadata{SystemPrompt: tc.systemPrompt}
			}
			store, err := OpenStore(StoreConfig{
				Mode:            ModeDisk,
				Path:            filepath.Join(t.TempDir(), "reset-race.db"),
				DefaultMetadata: defaults,
			})
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			defer store.Close()

			parent, err := store.Acquire(ctx, "root", AcquireOptions{})
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}
			defer parent.Close()

			coord := parent.(CoordinationSession)
			delta := parent.(CoordinationDeltaSession)
			initial, err := coord.ReadCoordination(ctx)
			if err != nil {
				t.Fatalf("ReadCoordination: %v", err)
			}
			if err := delta.UpdateCoordinationFrom(ctx, initial.Revision, func(s *CoordinationState) error {
				s.Changes = map[string]map[string]json.RawMessage{
					"task": {"t1": json.RawMessage(`{"step":1}`)},
				}
				s.Append = append(s.Append, userMessage("stale-0"), userMessage("stale-1"))
				s.Transcript = &TranscriptIdentity{Execution: "exec-stale", Generation: 1}
				return nil
			}); err != nil {
				t.Fatalf("UpdateCoordinationFrom: %v", err)
			}

			// Confirm the pre-reset tail is still pending in memory at the expected start sequence.
			wantStart := int64(0)
			if tc.systemPrompt != "" {
				wantStart = 1
			}
			pending, hasPending := store.writer.pendingView(parent.(*sqliteSession).id)
			if !hasPending || pending.start != wantStart || len(pending.tail) != 2 {
				t.Fatalf("unexpected pending view before reset: has=%v start=%d tail=%d", hasPending, pending.start, len(pending.tail))
			}

			// Read metadata before holding the reader pool so Reset does not wait on s.readers.
			var resetMD *Metadata
			if tc.useReset {
				resetMD, err = parent.GetMetadata(ctx)
				if err != nil {
					t.Fatalf("GetMetadata: %v", err)
				}
			}

			// Exhaust the WAL reader pool so ReadView captures pendingView(id)
			// and then pauses deterministically before entering withReadTransaction.
			held := make([]*sql.Conn, 0, readConnections)
			for range readConnections {
				conn, err := store.readers.Conn(ctx)
				if err != nil {
					t.Fatalf("checkout reader conn: %v", err)
				}
				held = append(held, conn)
			}
			releaseReaders := func() {
				for _, conn := range held {
					_ = conn.Close()
				}
				held = nil
			}
			defer releaseReaders()

			waitBefore := store.readers.Stats().WaitCount
			type viewResult struct {
				view *SessionView
				err  error
			}
			resCh := make(chan viewResult, 1)
			go func() {
				v, err := store.ReadView(ctx, ViewTarget{ID: coord.ViewID()}, "")
				resCh <- viewResult{v, err}
			}()

			deadline := time.Now().Add(2 * time.Second)
			for store.readers.Stats().WaitCount == waitBefore {
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for ReadView to block on reader pool")
				}
				time.Sleep(time.Millisecond)
			}

			// Execute Clear or Reset while ReadView is holding the stale pre-reset pendingView.
			if tc.useReset {
				if err := parent.Reset(ctx, resetMD); err != nil {
					t.Fatalf("Reset: %v", err)
				}
			} else {
				if err := parent.Clear(ctx); err != nil {
					t.Fatalf("Clear: %v", err)
				}
			}
			if tc.postAppend != "" {
				if err := parent.AddMessage(ctx, userMessage(tc.postAppend)); err != nil {
					t.Fatalf("AddMessage post-reset: %v", err)
				}
			}

			// Let ReadView proceed into its WAL read transaction.
			releaseReaders()

			res := <-resCh
			if res.err != nil {
				t.Fatalf("ReadView: %v", res.err)
			}
			if res.view.Metadata.Transcript != nil {
				t.Fatalf("expected stale pre-reset transcript to be cleared, got %+v", res.view.Metadata.Transcript)
			}
			if res.view.Sequence != int64(len(tc.wantContents)) {
				t.Fatalf("ReadView sequence = %d, want %d (history=%+v)", res.view.Sequence, len(tc.wantContents), res.view.History)
			}
			got := make([]string, len(res.view.History))
			for i, msg := range res.view.History {
				got[i] = msg.Content
			}
			if len(got) != len(tc.wantContents) {
				t.Fatalf("ReadView history = %q, want %q", got, tc.wantContents)
			}
			for i := range got {
				if got[i] != tc.wantContents[i] {
					t.Fatalf("ReadView history[%d] = %q, want %q (full=%q)", i, got[i], tc.wantContents[i], got)
				}
			}
		})
	}
}

func TestReadViewConcurrentClearResetAndAppends(t *testing.T) {
	oldDelay := checkpointDelay
	checkpointDelay = 5 * time.Millisecond
	t.Cleanup(func() { checkpointDelay = oldDelay })

	for _, systemPrompt := range []string{"", "sys-prompt"} {
		name := "no-system-prompt"
		if systemPrompt != "" {
			name = "with-system-prompt"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var defaults *Metadata
			if systemPrompt != "" {
				defaults = &Metadata{SystemPrompt: systemPrompt}
			}
			store, err := OpenStore(StoreConfig{
				Mode:            ModeDisk,
				Path:            filepath.Join(t.TempDir(), "concurrent-reset.db"),
				DefaultMetadata: defaults,
			})
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			defer store.Close()

			parent, err := store.Acquire(ctx, "root", AcquireOptions{})
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}
			defer parent.Close()

			coord := parent.(CoordinationSession)
			delta := parent.(CoordinationDeltaSession)
			viewID := coord.ViewID()

			// clearedEpoch is the highest epoch whose Clear/Reset has already returned.
			var clearedEpoch atomic.Int64
			done := make(chan struct{})
			errCh := make(chan error, 8)
			var wg sync.WaitGroup

			parseEpoch := func(content string) (int64, bool) {
				if !strings.HasPrefix(content, "epoch:") {
					return 0, false
				}
				rest := strings.TrimPrefix(content, "epoch:")
				num, _, _ := strings.Cut(rest, ":")
				v, err := strconv.ParseInt(num, 10, 64)
				return v, err == nil
			}

			for range 3 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-done:
							return
						default:
						}
						minCleared := clearedEpoch.Load()
						view, err := store.ReadView(ctx, ViewTarget{ID: viewID}, "")
						if err != nil {
							select {
							case errCh <- fmt.Errorf("ReadView failed: %w", err):
							default:
							}
							return
						}
						if view.Sequence != int64(len(view.History)) {
							select {
							case errCh <- fmt.Errorf("ReadView sequence %d != len(history) %d", view.Sequence, len(view.History)):
							default:
							}
							return
						}
						var seenEpoch int64
						for i, msg := range view.History {
							if i == 0 && systemPrompt != "" {
								if msg.Role != messages.MessageRoleSystem || msg.Content != systemPrompt {
									select {
									case errCh <- fmt.Errorf("history[0] = %+v, want system prompt %q", msg, systemPrompt):
									default:
									}
									return
								}
								continue
							}
							ep, ok := parseEpoch(msg.Content)
							if !ok {
								select {
								case errCh <- fmt.Errorf("unexpected message %q", msg.Content):
								default:
								}
								return
							}
							if ep <= minCleared {
								select {
								case errCh <- fmt.Errorf("resurrected cleared epoch %d after clear of %d (history=%+v)", ep, minCleared, view.History):
								default:
								}
								return
							}
							if seenEpoch == 0 {
								seenEpoch = ep
							} else if ep != seenEpoch {
								select {
								case errCh <- fmt.Errorf("spliced epochs %d and %d in history %+v", seenEpoch, ep, view.History):
								default:
								}
								return
							}
						}
					}
				}()
			}

			for epoch := int64(1); epoch <= 25; epoch++ {
				state, err := coord.ReadCoordination(ctx)
				if err != nil {
					close(done)
					wg.Wait()
					t.Fatalf("ReadCoordination epoch %d: %v", epoch, err)
				}
				if err := delta.UpdateCoordinationFrom(ctx, state.Revision, func(s *CoordinationState) error {
					s.Changes = map[string]map[string]json.RawMessage{
						"task": {"t": json.RawMessage(fmt.Sprintf(`{"epoch":%d}`, epoch))},
					}
					s.Append = append(s.Append,
						userMessage(fmt.Sprintf("epoch:%d:pending-0", epoch)),
						userMessage(fmt.Sprintf("epoch:%d:pending-1", epoch)),
					)
					return nil
				}); err != nil {
					close(done)
					wg.Wait()
					t.Fatalf("UpdateCoordinationFrom epoch %d: %v", epoch, err)
				}
				if epoch%2 == 0 {
					if err := parent.Clear(ctx); err != nil {
						close(done)
						wg.Wait()
						t.Fatalf("Clear epoch %d: %v", epoch, err)
					}
				} else {
					md, err := parent.GetMetadata(ctx)
					if err != nil {
						close(done)
						wg.Wait()
						t.Fatalf("GetMetadata epoch %d: %v", epoch, err)
					}
					if err := parent.Reset(ctx, md); err != nil {
						close(done)
						wg.Wait()
						t.Fatalf("Reset epoch %d: %v", epoch, err)
					}
				}
				clearedEpoch.Store(epoch)
				if epoch%2 == 1 {
					if err := parent.AddMessage(ctx, userMessage(fmt.Sprintf("epoch:%d:post", epoch+1))); err != nil {
						close(done)
						wg.Wait()
						t.Fatalf("AddMessage post-reset epoch %d: %v", epoch, err)
					}
				}
			}

			close(done)
			wg.Wait()
			select {
			case err := <-errCh:
				t.Fatal(err)
			default:
			}
		})
	}
}
