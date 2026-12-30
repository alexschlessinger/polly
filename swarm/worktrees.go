package swarm

import (
	"context"
	"errors"
	"fmt"

	swarmcapture "github.com/alexschlessinger/pollytool/swarm/internal/capture"
	"github.com/alexschlessinger/pollytool/worktree"
)

// ErrWorktreesUnavailable means the host did not configure Git workspace
// construction. It is distinct from worktree.ErrNotRepository: a missing
// constructor cannot silently turn an isolated checkout into a live workspace.
var ErrWorktreesUnavailable = errors.New("swarm requires OpenWorktrees for Git workspaces")

func needsWorktrees(s *State) bool {
	if len(s.Snapshots) != 0 || len(s.Applies) != 0 {
		return true
	}
	for _, c := range s.Contexts {
		if c.Checkout != nil {
			return true
		}
	}
	return false
}

func (r *Runtime) manager(ctx context.Context) (*worktree.Manager, error) {
	if m := r.worktreesReady.Load(); m != nil {
		return m, nil
	}
	r.worktreeMu.Lock()
	defer r.worktreeMu.Unlock()
	if r.worktrees != nil {
		return r.worktrees, nil
	}
	if r.config.OpenWorktrees == nil {
		return nil, ErrWorktreesUnavailable
	}
	c := worktree.Config{
		Root: r.config.Root, Directory: r.config.Directory,
		MaxWorktrees: r.config.MaxWorktrees,
		PrivatePaths: append([]string(nil), r.config.PrivatePaths...),
	}
	m, err := r.config.OpenWorktrees(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("open swarm worktrees: %w", err)
	}
	if m == nil {
		return nil, errors.New("OpenWorktrees returned a nil manager")
	}
	if m.PrivateStoreID() != "" {
		// A process policy may mask files inside the source. A raw draft
		// capture must never silently bypass those restrictions.
		if _, active, err := r.config.Registry.BaseSandboxPolicy(); err != nil {
			return nil, err
		} else if active {
			return nil, errors.New("private Go Git requires a host-managed source without a native sandbox policy")
		}
	}
	r.worktrees = m
	r.worktreesReady.Store(m)
	return m, nil
}

type (
	roCheckoutKey    = swarmcapture.ROCheckoutKey
	roCheckoutFlight = swarmcapture.ROCheckoutFlight
	captureBatch     = swarmcapture.Batch
)

func newCaptureBatch() *captureBatch { return swarmcapture.NewBatch() }
func withCaptureBatch(ctx context.Context, batch *captureBatch) context.Context {
	return swarmcapture.WithBatch(ctx, batch)
}

// captureSource captures source through m, coalescing both within an active
// non-mutating parent tool batch and across concurrent callers targeting the
// same canonical source. Sequential calls outside a batch always run a fresh
// capture (zero TTL / zero staleness).
func (r *Runtime) captureSource(ctx context.Context, m *worktree.Manager, source string) (worktree.Snapshot, error) {
	return r.captures.Capture(ctx, r.ctx, r.snapshotGen.Load(), source, m.Capture)
}
