package swarm

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/worktree"
)

type captureFlight struct {
	done     chan struct{}
	snapshot worktree.Snapshot
	err      error
}

type roCheckoutKey struct {
	source string
	commit string
	tree   string
}

type roCheckoutFlight struct {
	done chan struct{}
	err  error
}

type captureBatchKey struct {
	source string
	gen    uint64
}

type captureBatchEntry struct {
	done     chan struct{}
	snapshot worktree.Snapshot
	err      error
}

// captureBatch memoizes source snapshots for a single non-mutating parent tool
// batch (for example, a batch of parallel spawn_agent calls). It lives only for
// that batch and is discarded as soon as the batch ends, so subsequent turns or
// sequential spawns always capture fresh files from disk.
type captureBatch struct {
	mu      sync.Mutex
	entries map[captureBatchKey]*captureBatchEntry
}

type captureBatchContextKey struct{}

func newCaptureBatch() *captureBatch {
	return &captureBatch{entries: map[captureBatchKey]*captureBatchEntry{}}
}

func withCaptureBatch(ctx context.Context, batch *captureBatch) context.Context {
	if batch == nil {
		return ctx
	}
	return context.WithValue(ctx, captureBatchContextKey{}, batch)
}

func captureBatchFrom(ctx context.Context) *captureBatch {
	batch, _ := ctx.Value(captureBatchContextKey{}).(*captureBatch)
	return batch
}

// batchAllowsCaptureMemo reports whether a parent tool batch may share source
// snapshots across its spawn_agent calls without risking staleness from a
// file-mutating tool in the same batch.
func batchAllowsCaptureMemo(calls []messages.ChatMessageToolCall) bool {
	spawns := 0
	for _, call := range calls {
		switch call.Name {
		case "spawn_agent":
			spawns++
		case "wait_agent", "list_agents", "swarm_read", "swarm_help":
		default:
			return false
		}
	}
	return spawns >= 2
}

// canonicalCaptureSource returns the canonical key for coalescing captures of
// the same checkout, falling back to source on error so Manager.Capture reports
// its own diagnostic.
func canonicalCaptureSource(source string) string {
	abs, err := filepath.Abs(source)
	if err != nil {
		return source
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// captureSource captures source through m, coalescing both within an active
// non-mutating parent tool batch and across concurrent callers targeting the
// same canonical source. Sequential calls outside a batch always run a fresh
// capture (zero TTL / zero staleness).
func (r *Runtime) captureSource(ctx context.Context, m *worktree.Manager, source string) (worktree.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return worktree.Snapshot{}, err
	}
	if err := r.ctx.Err(); err != nil {
		return worktree.Snapshot{}, err
	}
	key := canonicalCaptureSource(source)
	if batch := captureBatchFrom(ctx); batch != nil {
		return batch.getOrCapture(ctx, captureBatchKey{source: key, gen: r.snapshotGen.Load()}, func(ctx context.Context) (worktree.Snapshot, error) {
			return r.captureCoalesced(ctx, m, key, source)
		})
	}
	return r.captureCoalesced(ctx, m, key, source)
}

func (b *captureBatch) getOrCapture(ctx context.Context, key captureBatchKey, fn func(context.Context) (worktree.Snapshot, error)) (worktree.Snapshot, error) {
	for {
		if err := ctx.Err(); err != nil {
			return worktree.Snapshot{}, err
		}
		b.mu.Lock()
		entry, ok := b.entries[key]
		if !ok {
			entry = &captureBatchEntry{done: make(chan struct{})}
			b.entries[key] = entry
			b.mu.Unlock()

			snap, err := fn(ctx)
			entry.snapshot, entry.err = snap, err
			if err != nil {
				b.mu.Lock()
				if b.entries[key] == entry {
					delete(b.entries, key)
				}
				b.mu.Unlock()
			}
			close(entry.done)
			return snap, err
		}
		b.mu.Unlock()

		select {
		case <-entry.done:
			if entry.err != nil && ctx.Err() == nil && (errors.Is(entry.err, context.Canceled) || errors.Is(entry.err, context.DeadlineExceeded)) {
				continue
			}
			return entry.snapshot, entry.err
		case <-ctx.Done():
			return worktree.Snapshot{}, ctx.Err()
		}
	}
}

func (r *Runtime) captureCoalesced(ctx context.Context, m *worktree.Manager, key, source string) (worktree.Snapshot, error) {
	// A flight already under way began before this caller asked, and may have
	// read files the caller has written since: the caller waits it out and
	// shares only a flight that started after it arrived.
	arrived := true
	for {
		if err := ctx.Err(); err != nil {
			return worktree.Snapshot{}, err
		}
		if err := r.ctx.Err(); err != nil {
			return worktree.Snapshot{}, err
		}
		r.captureMu.Lock()
		if r.captureFlights == nil {
			r.captureFlights = map[string]*captureFlight{}
		}
		flight, ok := r.captureFlights[key]
		if !ok {
			flight = &captureFlight{done: make(chan struct{})}
			r.captureFlights[key] = flight
			r.captureMu.Unlock()

			capCtx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(r.ctx, cancel)
			snap, err := m.Capture(capCtx, source)
			stop()
			cancel()

			flight.snapshot, flight.err = snap, err
			r.captureMu.Lock()
			if r.captureFlights[key] == flight {
				delete(r.captureFlights, key)
			}
			r.captureMu.Unlock()
			close(flight.done)
			return snap, err
		}
		r.captureMu.Unlock()

		late := arrived
		arrived = false
		select {
		case <-flight.done:
			if late {
				continue
			}
			if flight.err != nil && ctx.Err() == nil && r.ctx.Err() == nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) {
				continue
			}
			return flight.snapshot, flight.err
		case <-ctx.Done():
			return worktree.Snapshot{}, ctx.Err()
		case <-r.ctx.Done():
			return worktree.Snapshot{}, r.ctx.Err()
		}
	}
}
