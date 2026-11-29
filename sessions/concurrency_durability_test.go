package sessions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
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
