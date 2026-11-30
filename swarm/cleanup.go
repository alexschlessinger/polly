package swarm

import (
	"context"
	"errors"
	"fmt"

	"github.com/alexschlessinger/pollytool/worktree"
)

// Cleanup releases inactive execution contexts after proving their current
// files contain no unintegrated changes. An empty ID means the whole family.
// Snapshot references and task provenance survive cleanup; Forget ends their
// restoration lifetime. Findings and transcript history remain in SQLite.
func (r *Runtime) Cleanup(ctx context.Context, contextID string) error {
	unlock, err := r.lockMaintenance(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.cleanupLocked(ctx, contextID, false)
}

// Discard releases one inactive execution context without proving what its
// files hold, and removes them: anything the copy contains is lost. It is
// the user's answer to a copy cleanup cannot prove, such as one holding a
// build output too large to capture, so only the client command reaches it;
// no tool or workflow operation does. Cleanup's other refusals still apply.
func (r *Runtime) Discard(ctx context.Context, contextID string) error {
	if contextID == "" {
		return errors.New("discard requires a context ID")
	}
	unlock, err := r.lockMaintenance(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	return r.cleanupLocked(ctx, contextID, true)
}

func (r *Runtime) cleanupLocked(ctx context.Context, contextID string, discard bool) error {
	if r.closing {
		return context.Canceled
	}
	if r.HasActive() {
		return errors.New("stop active members and workflows before cleanup")
	}
	s, err := r.read(ctx)
	if err != nil {
		return err
	}
	for _, receipt := range s.Applies {
		if receipt.Status == "applying" || receipt.Status == "recovery_required" {
			return errors.New("reconcile or complete interrupted integrations before cleanup")
		}
	}

	if contextID != "" && s.Contexts[contextID] == nil {
		if releasedWorkspace(s, contextID) {
			return nil
		}
		return fmt.Errorf("unknown execution context %q; cleanup requires items[].context from list_agents({details:true})", contextID)
	}
	contexts := []*ExecutionContext{}
	acceptedTrees := map[string]string{}
	for _, c := range s.Contexts {
		if contextID != "" && c.ID != contextID {
			continue
		}
		contexts = append(contexts, c)
	}
	// Try every context before proving or removing any of them.
	var held []func()
	defer func() {
		for _, unlock := range held {
			unlock()
		}
	}()
	for _, c := range contexts {
		unlock, ok := r.tryLockContext(c.ID)
		if !ok {
			return errors.New("release in progress; retry")
		}
		held = append(held, unlock)
		if m := s.Members[c.Owner]; m != nil {
			if e := s.Executions[m.Execution]; e != nil && e.Status == "paused" {
				for _, t := range s.Tasks {
					if t.Owner == m.ID && t.Status != "done" && t.Status != "canceled" {
						return errors.New("paused execution has open work; resume or cancel before cleanup")
					}
				}
			}
		}
	}
	// Validate every requested context before removing any checkout. The
	// refusal names the context, since a capture error names only its root.
	proofMemo := map[cleanupProofKey]cleanupProofResult{}
	for i, c := range contexts {
		// A discarded copy is released as a disposable one, and markReleasing
		// records the flag so an interrupted finish discards on retry too.
		// The flag goes on a copy: the read's context is shared.
		if discard {
			disposable := *c
			disposable.Disposable = true
			c = &disposable
			contexts[i] = c
		}
		tree, err := r.contextCleanupTreeCached(ctx, s, c, proofMemo)
		if err != nil {
			return fmt.Errorf("context %s: %w; /swarm discard %s removes it and everything in it", c.ID, err, c.ID)
		}
		acceptedTrees[c.ID] = tree
	}
	if contextID == "" && (len(s.Previews) > 0 || len(s.Snapshots) > 0) {
		manager, err := r.manager(ctx)
		if err != nil {
			return err
		}
		for _, preview := range s.Previews {
			current, err := manager.Capture(ctx, preview.Checkout.Path)
			if err != nil {
				return err
			}
			if current.Tree != preview.Checkout.Base.Tree {
				return errors.New("cleanup refuses unintegrated preview edits in " + preview.ID)
			}
		}
	}
	// One transaction records every release before any file changes, and
	// one deletes the records after the files are gone.
	if len(contexts) > 0 {
		if err := r.markReleasing(ctx, contexts); err != nil {
			return err
		}
		if _, err := r.finishRelease(ctx, contexts, acceptedTrees); err != nil {
			return err
		}
	}
	if contextID == "" && r.worktrees != nil {
		// Preview checkouts contain the immutable merged result; they may have
		// deliberate conflict-resolution edits, which must be retained.
		for _, p := range s.Previews {
			if err := r.worktrees.Cleanup(ctx, p.Checkout, ""); err != nil {
				return err
			}
			if err := r.edit(ctx, func(s *State) error { drop(s, "preview", &s.Previews, p.ID); return nil }); err != nil {
				return err
			}
		}
	}
	return nil
}

// Forget removes idle workspaces and their pinned snapshot references. It
// preserves history, but restoring a forgotten snapshot requires an explicit
// new source. Integration obligations must be resolved before refs can go.
func (r *Runtime) Forget(ctx context.Context) error {
	unlock, err := r.lockMaintenance(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r.launchMu.Lock()
	defer r.launchMu.Unlock()
	r.parentTools.Lock()
	defer r.parentTools.Unlock()
	s, err := r.read(ctx)
	if err != nil {
		return err
	}
	for _, c := range s.Integrations {
		if validCandidate(s, c) == nil && !completedUnchangedCandidate(s, c) {
			return errors.New("complete or supersede integration candidates before forgetting snapshots")
		}
	}
	for _, t := range s.Tasks {
		if t.Status == "awaiting_review" && t.Snapshot != "" {
			return errors.New("resolve submitted task snapshots before forgetting them")
		}
	}
	if err := r.cleanupLocked(ctx, "", false); err != nil {
		return err
	}
	// A failed state write can leave a manifest-owned commit pin without a
	// snapshot record. Explicit forget must retire those pins too.
	m, err := r.manager(ctx)
	if err != nil {
		if len(s.Snapshots) == 0 && errors.Is(err, worktree.ErrNotRepository) {
			return nil
		}
		return err
	}
	cleanupErr := m.CleanupSnapshotRefs(ctx)
	r.snapshotGen.Add(1)
	if cleanupErr != nil {
		return cleanupErr
	}
	if len(s.Snapshots) == 0 {
		return nil
	}
	return r.edit(ctx, func(s *State) error {
		for id := range s.Snapshots {
			drop(s, "snapshot", &s.Snapshots, id)
		}
		return nil
	})
}
