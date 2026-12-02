// Package capture coalesces concurrent Git snapshot captures and read-only
// checkout creations, and memoizes captures within a single non-mutating
// parent tool batch.
package capture

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/worktree"
)

type batchKey struct {
	source string
	gen    uint64
}

type batchEntry struct {
	done     chan struct{}
	snapshot worktree.Snapshot
	err      error
}

// Batch memoizes source snapshots for a single non-mutating parent tool batch
// (for example, a batch of parallel spawn_agent calls). It lives only for that
// batch and is discarded as soon as the batch ends, so subsequent turns or
// sequential spawns always capture fresh files from disk.
type Batch struct {
	mu      sync.Mutex
	entries map[batchKey]*batchEntry
}

type batchContextKey struct{}

// NewBatch constructs an empty Batch.
func NewBatch() *Batch {
	return &Batch{entries: map[batchKey]*batchEntry{}}
}

// WithBatch attaches batch to ctx when non-nil.
func WithBatch(ctx context.Context, batch *Batch) context.Context {
	if batch == nil {
		return ctx
	}
	return context.WithValue(ctx, batchContextKey{}, batch)
}

// BatchFrom extracts an attached Batch from ctx, if any.
func BatchFrom(ctx context.Context) *Batch {
	batch, _ := ctx.Value(batchContextKey{}).(*Batch)
	return batch
}

// BatchAllowsMemo reports whether a parent tool batch may share source
// snapshots across its spawn_agent calls without risking staleness from a
// file-mutating tool in the same batch.
func BatchAllowsMemo(calls []messages.ChatMessageToolCall) bool {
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

// GetOrCapture returns the memoized snapshot for (source, gen) or runs fn once.
// If the leader fails with cancellation or deadline while this caller's ctx is
// still live, the caller retries.
func (b *Batch) GetOrCapture(ctx context.Context, source string, gen uint64, fn func(context.Context) (worktree.Snapshot, error)) (worktree.Snapshot, error) {
	key := batchKey{source: source, gen: gen}
	for {
		if err := ctx.Err(); err != nil {
			return worktree.Snapshot{}, err
		}
		b.mu.Lock()
		entry, ok := b.entries[key]
		if !ok {
			entry = &batchEntry{done: make(chan struct{})}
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

// CanonicalSource returns the canonical key for coalescing captures of the
// same checkout, falling back to source on error so the underlying capture
// reports its own diagnostic.
func CanonicalSource(source string) string {
	abs, err := filepath.Abs(source)
	if err != nil {
		return source
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

type flight struct {
	done     chan struct{}
	snapshot worktree.Snapshot
	err      error
}

// Coalescer coalesces concurrent captures targeting the same canonical source
// while keeping sequential calls fresh (zero TTL) and isolating callers that
// arrive after a flight already began.
type Coalescer struct {
	mu      sync.Mutex
	flights map[string]*flight
}

// Capture runs captureFn for source, coalescing both within an active Batch on
// ctx and across concurrent callers targeting the same canonical source.
func (c *Coalescer) Capture(ctx, rootCtx context.Context, gen uint64, source string, captureFn func(context.Context, string) (worktree.Snapshot, error)) (worktree.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return worktree.Snapshot{}, err
	}
	if err := rootCtx.Err(); err != nil {
		return worktree.Snapshot{}, err
	}
	key := CanonicalSource(source)
	if batch := BatchFrom(ctx); batch != nil {
		return batch.GetOrCapture(ctx, key, gen, func(ctx context.Context) (worktree.Snapshot, error) {
			return c.coalesced(ctx, rootCtx, key, source, captureFn)
		})
	}
	return c.coalesced(ctx, rootCtx, key, source, captureFn)
}

func (c *Coalescer) coalesced(ctx, rootCtx context.Context, key, source string, captureFn func(context.Context, string) (worktree.Snapshot, error)) (worktree.Snapshot, error) {
	// A flight already under way began before this caller asked, and may have
	// read files the caller has written since: the caller waits it out and
	// shares only a flight that started after it arrived.
	arrived := true
	for {
		if err := ctx.Err(); err != nil {
			return worktree.Snapshot{}, err
		}
		if err := rootCtx.Err(); err != nil {
			return worktree.Snapshot{}, err
		}
		c.mu.Lock()
		if c.flights == nil {
			c.flights = map[string]*flight{}
		}
		f, ok := c.flights[key]
		if !ok {
			f = &flight{done: make(chan struct{})}
			c.flights[key] = f
			c.mu.Unlock()

			capCtx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(rootCtx, cancel)
			snap, err := captureFn(capCtx, source)
			stop()
			cancel()

			f.snapshot, f.err = snap, err
			c.mu.Lock()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			c.mu.Unlock()
			close(f.done)
			return snap, err
		}
		c.mu.Unlock()

		late := arrived
		arrived = false
		select {
		case <-f.done:
			if late {
				continue
			}
			if f.err != nil && ctx.Err() == nil && rootCtx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
				continue
			}
			return f.snapshot, f.err
		case <-ctx.Done():
			return worktree.Snapshot{}, ctx.Err()
		case <-rootCtx.Done():
			return worktree.Snapshot{}, rootCtx.Err()
		}
	}
}

// ROCheckoutKey identifies an immutable read-only Git snapshot checkout.
type ROCheckoutKey struct {
	Source string
	Commit string
	Tree   string
}

// ROCheckoutFlight represents an in-progress creation of a shared read-only
// checkout. Waiters select on Done and inspect Err after it closes.
type ROCheckoutFlight struct {
	Done chan struct{}
	Err  error
}

// ROCheckoutCoordinator serializes concurrent creations of the same shared
// read-only checkout key so only one leader calls CreateReadOnly at a time.
type ROCheckoutCoordinator struct {
	mu      sync.Mutex
	flights map[ROCheckoutKey]*ROCheckoutFlight
}

// Enter joins an existing flight for key or becomes its leader.
func (c *ROCheckoutCoordinator) Enter(key ROCheckoutKey) (*ROCheckoutFlight, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flights == nil {
		c.flights = map[ROCheckoutKey]*ROCheckoutFlight{}
	}
	if existing, ok := c.flights[key]; ok {
		return existing, false
	}
	f := &ROCheckoutFlight{Done: make(chan struct{})}
	c.flights[key] = f
	return f, true
}

// Leave completes a flight started by Enter and wakes any waiting followers.
func (c *ROCheckoutCoordinator) Leave(key ROCheckoutKey, f *ROCheckoutFlight, err error) {
	f.Err = err
	c.mu.Lock()
	if c.flights[key] == f {
		delete(c.flights, key)
	}
	c.mu.Unlock()
	close(f.Done)
}
