package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
)

// maxCachedFamilies bounds the families whose records stay in memory. A
// process normally drives a handful; past the bound the cache starts over.
const maxCachedFamilies = 64

// familyLock coordinates exclusive and shared access on one family root without
// blocking unrelated families or non-coordination sessions. Exclusive holders
// mutate family records or close handles; shared holders append only their own
// session's transcript while the family is driven in memory. Waiting writers
// block new shared readers to prevent starvation.
type familyLock struct {
	readers int
	writer  bool
	waiting int
	notify  chan struct{}
	users   int
}

// coordinationCache holds each family's records in memory so a read or an
// update does not scan the table for them. For a family this store drives,
// one whose root session it holds, memory is ahead of the table between
// checkpoints and is what every read and update answers from;
// coordinationWriter writes the changes behind them. For any other family the
// table is the truth and memory only spares a scan while nothing was
// committed through another connection.
//
// Callers hold their family's lock across their whole transaction and the
// bookkeeping that follows its commit, so nobody sees that family between the
// two, while unrelated families proceed concurrently. A caller outside this
// package gets a copy: it may edit a payload's bytes in place.
type coordinationCache struct {
	locksMu sync.Mutex
	locks   map[string]*familyLock

	// mu guards conn, version, families and revisions.
	mu sync.RWMutex
	// conn and version identify the database content the families were read
	// from. SQLite's data_version moves when another connection, in this
	// process or another, commits; a different connection has a counter of
	// its own.
	conn     any
	version  int64
	families map[string]cachedFamily
	// revisions never repeats, so equal revisions mean equal records even
	// after a family was dropped and read again.
	revisions uint64
}

type cachedFamily struct {
	records  map[string]map[string]json.RawMessage
	revision uint64
}

func newCoordinationCache() *coordinationCache {
	return &coordinationCache{
		locks:    map[string]*familyLock{},
		families: map[string]cachedFamily{},
	}
}

func (c *coordinationCache) lockEntryLocked(root string) *familyLock {
	entry := c.locks[root]
	if entry == nil {
		entry = &familyLock{}
		c.locks[root] = entry
	}
	entry.users++
	return entry
}

func (c *coordinationCache) dropLockEntryLocked(root string, entry *familyLock) {
	entry.users--
	if entry.users == 0 && c.locks[root] == entry {
		delete(c.locks, root)
	}
}

func (l *familyLock) waitChanLocked() chan struct{} {
	if l.notify == nil {
		l.notify = make(chan struct{})
	}
	return l.notify
}

func (l *familyLock) wakeLocked() {
	if l.notify != nil {
		close(l.notify)
		l.notify = nil
	}
}

func (c *coordinationCache) releaseExclusive(root string, entry *familyLock) func() {
	return func() {
		c.locksMu.Lock()
		entry.writer = false
		entry.wakeLocked()
		c.dropLockEntryLocked(root, entry)
		c.locksMu.Unlock()
	}
}

// holdFamily waits for exclusive coordination access to the family rooted at
// root and returns its release function.
func (c *coordinationCache) holdFamily(ctx context.Context, root string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	c.locksMu.Lock()
	entry := c.lockEntryLocked(root)
	entry.waiting++
	for entry.writer || entry.readers > 0 {
		ch := entry.waitChanLocked()
		c.locksMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			c.locksMu.Lock()
			entry.waiting--
			if entry.waiting == 0 && !entry.writer {
				entry.wakeLocked()
			}
			c.dropLockEntryLocked(root, entry)
			c.locksMu.Unlock()
			return nil, context.Cause(ctx)
		}
		c.locksMu.Lock()
	}
	entry.waiting--
	entry.writer = true
	c.locksMu.Unlock()
	return c.releaseExclusive(root, entry), nil
}

// holdFamilyUninterruptible acquires exclusive coordination access to root
// without context cancellation, for close and acquire bookkeeping.
func (c *coordinationCache) holdFamilyUninterruptible(root string) func() {
	c.locksMu.Lock()
	entry := c.lockEntryLocked(root)
	entry.waiting++
	for entry.writer || entry.readers > 0 {
		ch := entry.waitChanLocked()
		c.locksMu.Unlock()
		<-ch
		c.locksMu.Lock()
	}
	entry.waiting--
	entry.writer = true
	c.locksMu.Unlock()
	return c.releaseExclusive(root, entry)
}

// holdFamilyShared acquires shared coordination access to root, allowing
// concurrent per-session transcript appends while still fencing exclusive
// family record mutations and session/root closes.
func (c *coordinationCache) holdFamilyShared(ctx context.Context, root string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, context.Cause(ctx)
	}
	c.locksMu.Lock()
	entry := c.lockEntryLocked(root)
	for entry.writer || entry.waiting > 0 {
		ch := entry.waitChanLocked()
		c.locksMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			c.locksMu.Lock()
			c.dropLockEntryLocked(root, entry)
			c.locksMu.Unlock()
			return nil, context.Cause(ctx)
		}
		c.locksMu.Lock()
	}
	entry.readers++
	c.locksMu.Unlock()
	return func() {
		c.locksMu.Lock()
		entry.readers--
		if entry.readers == 0 {
			entry.wakeLocked()
		}
		c.dropLockEntryLocked(root, entry)
		c.locksMu.Unlock()
	}, nil
}

// family returns the family as memory holds it. The caller holds the family's
// lock and has made sure this store drives the family.
func (c *coordinationCache) family(parent []byte) (cachedFamily, bool) {
	c.mu.RLock()
	family, ok := c.families[string(parent)]
	c.mu.RUnlock()
	return family, ok
}

// peek is family's revision for a caller that does not hold the family lock.
func (c *coordinationCache) peek(parent string) (uint64, bool) {
	c.mu.RLock()
	family, ok := c.families[parent]
	c.mu.RUnlock()
	return family.revision, ok
}

func (c *coordinationCache) evictUndrivenLocked(driven func(root string) bool) {
	for root := range c.families {
		if !driven(root) {
			delete(c.families, root)
		}
	}
}

// clearUndriven drops cached families this store does not drive, after
// recovering another store's update log.
func (c *coordinationCache) clearUndriven(driven func(root string) bool) {
	c.mu.Lock()
	c.evictUndrivenLocked(driven)
	c.mu.Unlock()
}

// records returns the family's records as conn's open transaction sees them,
// and their revision, reading the table only when memory does not hold them.
// A commit through another connection discards the families this store does
// not drive, as driven reports: nobody else changes the records of one it
// does, and memory may hold values of theirs that were never written. The
// caller holds the family's lock, has already read from the transaction, and
// must not modify the result.
func (c *coordinationCache) records(ctx context.Context, conn *sql.Conn, parent []byte, driven func(root string) bool) (map[string]map[string]json.RawMessage, uint64, error) {
	var version int64
	if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return nil, 0, err
	}
	var driver any
	if err := conn.Raw(func(d any) error { driver = d; return nil }); err != nil {
		return nil, 0, err
	}
	c.mu.Lock()
	if driver != c.conn {
		clear(c.families)
		c.conn, c.version = driver, version
	} else if version != c.version {
		c.evictUndrivenLocked(driven)
		c.version = version
	}
	if family, ok := c.families[string(parent)]; ok {
		c.mu.Unlock()
		return family.records, family.revision, nil
	}
	c.mu.Unlock()

	records, err := readSwarmRecords(ctx, conn, parent)
	if err != nil {
		return nil, 0, err
	}
	c.mu.Lock()
	if len(c.families) >= maxCachedFamilies {
		// The families this store drives stay: forgetting one changes its
		// revision, which its runtime then takes for a change by someone
		// else. Only when they alone fill the cache does it start over.
		c.evictUndrivenLocked(driven)
		if len(c.families) >= maxCachedFamilies {
			clear(c.families)
		}
	}
	c.revisions++
	rev := c.revisions
	c.families[string(parent)] = cachedFamily{records, rev}
	c.mu.Unlock()
	return records, rev, nil
}

// replace records the family's committed records and returns their revision.
// The caller holds the family's lock and gives up records.
func (c *coordinationCache) replace(parent []byte, records map[string]map[string]json.RawMessage) uint64 {
	c.mu.Lock()
	c.revisions++
	rev := c.revisions
	if _, ok := c.families[string(parent)]; ok {
		c.families[string(parent)] = cachedFamily{records, rev}
	}
	c.mu.Unlock()
	return rev
}

// forget drops a family whose stored records may no longer match memory.
func (c *coordinationCache) forget(parent []byte) {
	c.mu.Lock()
	delete(c.families, string(parent))
	c.mu.Unlock()
}

// applyRecordChanges moves changes into records, the cache's own maps: a nil
// payload deletes.
func applyRecordChanges(records, changes map[string]map[string]json.RawMessage) {
	for kind, group := range changes {
		for id, value := range group {
			if value == nil {
				delete(records[kind], id)
				continue
			}
			if records[kind] == nil {
				records[kind] = map[string]json.RawMessage{}
			}
			records[kind][id] = value
		}
	}
}

// copyRecords returns records with maps and payload bytes of its own. The
// payloads share one allocation, each capped so an append cannot reach the
// next.
func copyRecords(records map[string]map[string]json.RawMessage) map[string]map[string]json.RawMessage {
	size := 0
	for _, group := range records {
		for _, value := range group {
			size += len(value)
		}
	}
	bytes := make([]byte, 0, size)
	out := make(map[string]map[string]json.RawMessage, len(records))
	for kind, group := range records {
		copied := make(map[string]json.RawMessage, len(group))
		for id, value := range group {
			start := len(bytes)
			bytes = append(bytes, value...)
			copied[id] = bytes[start:len(bytes):len(bytes)]
		}
		out[kind] = copied
	}
	return out
}
