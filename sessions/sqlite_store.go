package sessions

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

func (s *SQLiteStore) track(session *sqliteSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return false
	}
	s.open[session] = struct{}{}
	s.byID[string(session.id)] = session
	// A lease taken in the database replaced whichever one was kept.
	delete(s.kept, string(session.id))
	return true
}

func (s *SQLiteStore) untrackLocked(session *sqliteSession) {
	delete(s.open, session)
	if s.byID[string(session.id)] == session {
		delete(s.byID, string(session.id))
	}
}

func (s *SQLiteStore) untrack(session *sqliteSession) {
	s.mu.Lock()
	s.untrackLocked(session)
	s.mu.Unlock()
}

// handle returns this store's open handle on the session id, if it has one.
func (s *SQLiteStore) handle(id string) *sqliteSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byID[id]
}

// drives reports whether this store drives the family rooted at root.
func (s *SQLiteStore) drives(root string) bool {
	holder := s.handle(root)
	return holder != nil && !holder.closed.Load() && holder.leaseFresh()
}

// driver returns the handle through which this store drives the family
// rooted at root: its handle on the root session, session itself when that
// is the root, while the handle's lease cannot have run out. A family the
// store drives is answered from memory; nobody else changes its records.
func (s *SQLiteStore) driver(session *sqliteSession, root string) *sqliteSession {
	holder := session
	if string(session.id) != root {
		holder = s.handle(root)
	}
	if holder == nil || holder.closed.Load() || !holder.leaseFresh() {
		return nil
	}
	return holder
}

// Acquire opens or creates name and obtains its exclusive lease.
func (s *SQLiteStore) Acquire(ctx context.Context, name string, options AcquireOptions) (Session, error) {
	s.mu.RLock()
	if s.closed.Load() {
		s.mu.RUnlock()
		return nil, ErrStoreClosed
	}
	s.acquiring.Add(1)
	s.mu.RUnlock()
	defer s.acquiring.Done()
	if err := validateSessionName(name); err != nil {
		return nil, err
	}
	if options.Parent != "" {
		if err := validateSessionName(options.Parent); err != nil {
			return nil, fmt.Errorf("parent: %w", err)
		}
	}
	if options.Member && !options.create {
		return nil, errors.New("only Create makes a session a member")
	}
	if options.SwarmRoot && options.Member {
		return nil, errMemberAsRoot
	}
	// A kept lease belongs to its previous family. Root requests must
	// check membership in the transaction that acquires the lease.
	if !options.SwarmRoot {
		if session := s.retake(name, options.ExpectedID); session != nil {
			return session, nil
		}
	}
	owner, err := randomBytes(16)
	if err != nil {
		return nil, fmt.Errorf("generate session lease owner: %w", err)
	}

	acquireCtx, acquireCancel := context.WithCancel(ctx)
	stopStoreCancel := context.AfterFunc(s.ctx, acquireCancel)
	defer func() {
		stopStoreCancel()
		acquireCancel()
	}()
	waitCtx, cancel := context.WithTimeout(acquireCtx, leaseAcquireTimeout)
	defer cancel()
	recovered := false
	// waitErr says why waiting for the lease ended: the caller gave up, the
	// store closed, or the acquire timeout elapsed with the session busy.
	waitErr := func() error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if cause := context.Cause(s.ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("%w: %s", ErrSessionInUse, name)
	}
	for {
		var id []byte
		var created *createdSession
		var busy bool
		var expiry int64
		var err error
		if options.create && options.Member {
			id, created, expiry, err = s.tryCreateMemberBatched(waitCtx, name, options, owner)
		} else {
			// Taken before the lease is, so it never outlasts the stored one.
			_, expiry = leaseWindow()
			id, created, busy, err = s.tryAcquire(waitCtx, name, options, owner, recovered)
		}
		if errors.Is(err, errRecoverLogs) {
			recovered = true
			if err = s.recoverLogs(waitCtx); err == nil {
				continue
			}
		}
		if err == nil && busy && s.yieldKept(waitCtx, id) {
			// The lease was this store's own, kept for a handle that would
			// have asked for the session by the name and id it had.
			continue
		}
		if err == nil && !busy {
			session := s.newSession(id, owner, name, expiry)
			if created != nil && options.Member {
				// A brand-new member's handle knows the row just written for
				// it, has never rooted a cached family, and starts with an
				// empty history when no system prompt was seeded.
				session.remember(created.root, created.sequence)
				if created.sequence == 0 {
					session.coordMu.Lock()
					session.coord.hist = historyCache{valid: true, seq: 0}
					session.coordMu.Unlock()
				}
			}
			if !s.track(session) {
				// The store closed while the lease was taken. A session
				// created for this handle is nobody's: it goes with the
				// lease, since a family would keep a member for good.
				session.cancel(ErrStoreClosed)
				if created != nil {
					_ = s.discardCreated(context.Background(), id, owner)
				} else {
					_ = s.releaseLease(context.Background(), id, owner)
				}
				return nil, ErrStoreClosed
			}
			if created == nil || !options.Member {
				// What this store remembers of a family the session roots was
				// read while anyone could change it. From here on the store
				// drives the family, and reads it once more to start from.
				release := s.coordination.holdFamilyUninterruptible(string(id))
				s.coordination.forget(id)
				release()
			}
			return session, nil
		}
		if err != nil && !isSQLiteBusy(err) {
			if waitCtx.Err() != nil {
				return nil, waitErr()
			}
			return nil, fmt.Errorf("acquire session %q: %w", name, err)
		}
		if sleepContext(waitCtx, leaseRetryInterval) != nil {
			return nil, waitErr()
		}
	}
}

// sleepContext waits for d, or returns ctx's cause if it ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(d):
		return nil
	}
}

// leaseWindow returns the current time and the moment a lease renewed now
// goes stale.
func leaseWindow() (now time.Time, expiresNS int64) {
	now = time.Now().UTC()
	return now, now.Add(leaseStaleAfter).UnixNano()
}

// extendLease renews the lease on id if owner still holds it.
func extendLease(ctx context.Context, conn execer, id, owner []byte, nowNS, expiresNS int64) (owned bool, err error) {
	changed, err := execAffected(ctx, conn, `
		UPDATE session_leases
		SET heartbeat_ns = ?, expires_ns = ?
		WHERE session_id = ? AND owner_token = ?`, nowNS, expiresNS, id, owner)
	return changed == 1, err
}

// sessionIDByName resolves a session name; a missing one is ErrSessionNotFound.
func sessionIDByName(ctx context.Context, conn rowQuerier, name string) ([]byte, error) {
	var id []byte
	err := conn.QueryRowContext(ctx, "SELECT id FROM sessions WHERE name = ?", name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	return id, err
}

// deleteSessions removes the sessions matching where, collecting the
// artifacts they alone referenced, and reports whether any row went.
func deleteSessions(ctx context.Context, conn *sql.Conn, where string, args ...any) (bool, error) {
	count, err := execAffected(ctx, conn, "DELETE FROM sessions WHERE "+where, args...)
	if err != nil || count == 0 {
		return false, err
	}
	return true, garbageCollectArtifacts(ctx, conn)
}

// tryAcquire takes the lease on name once, or reports the session busy: its
// lease is somebody's. It does not settle: no pending
// update touches a row it reads or writes. A lease that ran out may be all
// that is left of a store whose update log still holds the session's last
// messages, so unless recovered says the log was just recovered, tryAcquire
// asks for that with errRecoverLogs before it takes such a lease.
func (s *SQLiteStore) tryAcquire(ctx context.Context, name string, options AcquireOptions, owner []byte, recovered bool) (id []byte, created *createdSession, busy bool, err error) {
	now, expiresNS := leaseWindow()
	nowNS := now.UnixNano()
	err = s.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		var storedID []byte
		var updatedNS, ttlNS int64
		var retention string
		var ttlExplicit int
		err := conn.QueryRowContext(ctx,
			"SELECT id, updated_ns, ttl_ns, retention, ttl_explicit FROM sessions WHERE name = ?", name).Scan(&storedID, &updatedNS, &ttlNS, &retention, &ttlExplicit)
		ttlNS = s.effectiveTTL(retention, ttlExplicit, ttlNS)
		if options.ExpectedID != "" && (errors.Is(err, sql.ErrNoRows) || err == nil && hex.EncodeToString(storedID) != options.ExpectedID) {
			return ErrSessionNotFound
		}
		if err == nil && expiredAt(updatedNS, ttlNS, nowNS) {
			// The session idled past its TTL: retire it now instead of
			// serving stale history until the next sweep observes it. A live
			// lease means an active holder, so the guarded delete leaves the
			// row alone and the lease upsert below reports busy.
			retired, deleteErr := deleteSessions(ctx, conn, "id = ? AND NOT "+retainedSQL, storedID, nowNS)
			if deleteErr != nil {
				return deleteErr
			}
			if retired {
				err = sql.ErrNoRows
			}
		}
		if err == nil && options.create {
			return fmt.Errorf("%w: %s", ErrSessionExists, name)
		}
		if errors.Is(err, sql.ErrNoRows) {
			if options.ExistingOnly || options.ExpectedID != "" {
				return ErrSessionNotFound
			}
			if created, err = s.createSession(ctx, conn, name, options, now); err != nil {
				return err
			}
			storedID = created.id
		} else if err != nil {
			return err
		}
		if !recovered && s.mode == ModeDisk {
			var stale bool
			if err := conn.QueryRowContext(ctx,
				"SELECT EXISTS(SELECT 1 FROM session_leases WHERE session_id = ? AND expires_ns <= ?)", storedID, nowNS).Scan(&stale); err != nil {
				return err
			}
			if stale {
				return errRecoverLogs
			}
		}

		changed, err := execAffected(ctx, conn, `
			INSERT INTO session_leases(session_id,owner_token,heartbeat_ns,expires_ns)
			VALUES(?,?,?,?)
			ON CONFLICT(session_id) DO UPDATE SET
				owner_token=excluded.owner_token,
				heartbeat_ns=excluded.heartbeat_ns,
				expires_ns=excluded.expires_ns
			WHERE session_leases.expires_ns <= ?`, storedID, owner, nowNS, expiresNS, nowNS)
		if err != nil {
			return err
		}
		id, busy = storedID, changed == 0
		if !busy && options.SwarmRoot {
			return claimSwarmRoot(ctx, conn, id)
		}
		return nil
	})
	if err != nil {
		created = nil
	}
	return id, created, busy, err
}

// discardCreated deletes a session the store created under the lease owner
// and could not hand to its caller.
func (s *SQLiteStore) discardCreated(ctx context.Context, id, owner []byte) error {
	return s.execNowTimeout(ctx, 2*time.Second, `DELETE FROM sessions WHERE id = ? AND EXISTS
		(SELECT 1 FROM session_leases WHERE session_id = sessions.id AND owner_token = ?)`, id, owner)
}

func (s *SQLiteStore) releaseLease(ctx context.Context, id, owner []byte) error {
	return s.execNowTimeout(ctx, 2*time.Second, "DELETE FROM session_leases WHERE session_id = ? AND owner_token = ?", id, owner)
}

func (s *SQLiteStore) Delete(ctx context.Context, name string) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if err := validateSessionName(name); err != nil {
		return err
	}
	// A lease this store only keeps is no use of the session.
	s.yieldKeptNamed(ctx, name)
	nowNS := time.Now().UTC().UnixNano()
	deleted := false
	err := s.withWrite(ctx, func(conn *sql.Conn) error {
		id, err := sessionIDByName(ctx, conn, name)
		if errors.Is(err, ErrSessionNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		var active bool
		if err := conn.QueryRowContext(ctx,
			"SELECT "+leaseActiveSQL("sessions.id")+" FROM sessions WHERE id = ?", nowNS, id).Scan(&active); err != nil {
			return err
		}
		if active {
			return fmt.Errorf("%w: %s", ErrSessionInUse, name)
		}
		deleted, err = deleteSessions(ctx, conn, "id = ?", id)
		return err
	})
	if err != nil {
		return fmt.Errorf("delete session %q: %w", name, err)
	}
	if deleted {
		s.incrementalVacuum(ctx)
	}
	return nil
}

var listSummariesQuery = "SELECT " + snapshotColumns + "," + leaseActiveSQL("s.id") + snapshotFrom + `
			ORDER BY s.updated_ns DESC,s.name`

func (s *SQLiteStore) List(ctx context.Context) ([]string, error) {
	var names []string
	err := s.withOpenLook(ctx, func(db queryer) error {
		return queryEach(ctx, db, "SELECT name FROM sessions ORDER BY name", nil, func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			names = append(names, name)
			return nil
		})
	})
	return names, err
}

func (s *SQLiteStore) Exists(ctx context.Context, name string) (bool, error) {
	var exists bool
	err := s.withOpenLook(ctx, func(db queryer) error {
		if err := validateSessionName(name); err != nil {
			return nil
		}
		return db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE name = ?)", name).Scan(&exists)
	})
	return exists, err
}

// GetMetadata reads one session's metadata by name: one indexed row, where
// GetAllMetadata scans and decodes every session.
func (s *SQLiteStore) GetMetadata(ctx context.Context, name string) (*Metadata, error) {
	var snap sessionSnapshot
	err := s.withOpenLook(ctx, func(db queryer) (err error) {
		if err := validateSessionName(name); err != nil {
			return ErrSessionNotFound
		}
		snap, err = scanSnapshotWhere(ctx, db, "s.name = ?", name)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	return metadataFromSnapshot(snap)
}

func (s *SQLiteStore) GetAllMetadata(ctx context.Context) (map[string]*Metadata, error) {
	result := make(map[string]*Metadata)
	err := s.withOpenLook(ctx, func(db queryer) error {
		var snap sessionSnapshot
		targets := snap.scanTargets()
		return queryEach(ctx, db, snapshotSelect, nil, func(rows *sql.Rows) error {
			snap = sessionSnapshot{}
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			metadata, err := metadataFromSnapshot(snap)
			if err != nil {
				return err
			}
			result[metadata.Name] = metadata
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *SQLiteStore) ListSummaries(ctx context.Context) ([]SessionSummary, error) {
	nowNS := time.Now().UTC().UnixNano()
	var result []SessionSummary
	err := s.withOpenLook(ctx, func(db queryer) error {
		var snap sessionSnapshot
		var inUse bool
		targets := append(snap.scanTargets(), &inUse)
		return queryEach(ctx, db, listSummariesQuery, []any{nowNS}, func(rows *sql.Rows) error {
			snap = sessionSnapshot{}
			inUse = false
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			metadata, err := metadataFromSnapshot(snap)
			if err != nil {
				return err
			}
			result = append(result, SessionSummary{ID: hex.EncodeToString(snap.id), ParentID: hex.EncodeToString(snap.parentID), Metadata: metadata, MessageCount: int(snap.nextSeq), InUse: inUse && !s.keeps(snap.id)})
			return nil
		})
	})
	return result, err
}

func (s *SQLiteStore) GetLast(ctx context.Context) (string, error) {
	var name string
	err := s.withOpenLook(ctx, func(db queryer) error {
		return db.QueryRowContext(ctx, "SELECT name FROM sessions ORDER BY updated_ns DESC, name LIMIT 1").Scan(&name)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// swarmPinnedSQL matches a session the swarm tables keep alive: a member of a
// family, or a parent whose records (and, by cascade, members, mailboxes and
// paused executions) would vanish with it. TTL sweeps leave both alone until
// the family is cleaned up explicitly.
const swarmPinnedSQL = `(EXISTS (SELECT 1 FROM swarm_members WHERE member_id=sessions.id)
			      OR EXISTS (SELECT 1 FROM swarm_records WHERE parent_id=sessions.id))`

// leaseActiveSQL matches a live lease on the session id names (a column
// reference or a bind parameter); it binds the current time once.
func leaseActiveSQL(id string) string {
	return `EXISTS (SELECT 1 FROM session_leases WHERE session_leases.session_id = ` + id + ` AND session_leases.expires_ns > ?)`
}

// retainedSQL matches a session a TTL sweep leaves alone: pinned by a swarm
// or held by a live lease. It binds the current time once.
var retainedSQL = `(` + swarmPinnedSQL + ` OR ` + leaseActiveSQL("sessions.id") + `)`

// expiredSQL matches a session idle past its TTL; it binds the current time
// twice. expiredAt is the same rule for values already read.
const expiredSQL = `(sessions.ttl_ns > 0 AND sessions.updated_ns <= ? AND sessions.ttl_ns <= ? - sessions.updated_ns)`

// liveNamedSQL matches the sessions StoreConfig.NamedSessionTTL governs: named,
// with no TTL of their own. effectiveTTL is the same rule for values already read.
const liveNamedSQL = `(sessions.retention = 'named' AND sessions.ttl_explicit = 0)`

// effectiveTTL is the TTL a session expires by: the live named-session TTL
// when the store has one and the session has none of its own, else its stored one.
func (s *SQLiteStore) effectiveTTL(retention string, ttlExplicit int, storedNS int64) int64 {
	if s.namedTTL == nil || retention != retentionNamed || ttlExplicit != 0 {
		return storedNS
	}
	return max(0, int64(s.namedTTL()))
}

// expiredWhere is the sweep's predicate and its arguments: expiredSQL by the
// stored TTL, or, with a live named-session TTL, by that for the sessions it governs.
func (s *SQLiteStore) expiredWhere(nowNS int64) (string, []any) {
	if s.namedTTL == nil {
		return expiredSQL, []any{nowNS, nowNS}
	}
	liveNS := max(0, int64(s.namedTTL()))
	return `((` + liveNamedSQL + ` AND ? > 0 AND sessions.updated_ns <= ? AND ? <= ? - sessions.updated_ns)
		OR (NOT ` + liveNamedSQL + ` AND ` + expiredSQL + `))`, []any{liveNS, nowNS, liveNS, nowNS, nowNS, nowNS}
}

func expiredAt(updatedNS, ttlNS, nowNS int64) bool {
	return ttlNS > 0 && updatedNS <= nowNS && ttlNS <= nowNS-updatedNS
}

// visibleSession reports whether lease-free readers may still see the
// session id: it is not idle past its TTL, or a live lease or swarm pin keeps
// it (a swarm parent or member outlives its TTL until the family is cleaned
// up). It also reports the live lease, for a view's InUse. An invisible
// session is ErrSessionNotFound.
func (s *SQLiteStore) visibleSession(ctx context.Context, conn rowQuerier, id []byte, updatedNS, ttlNS, nowNS int64) (inUse bool, err error) {
	var pinned bool
	var retention string
	var ttlExplicit int
	if err := conn.QueryRowContext(ctx, "SELECT "+leaseActiveSQL("sessions.id")+", "+swarmPinnedSQL+", sessions.retention, sessions.ttl_explicit FROM sessions WHERE id = ?", nowNS, id).Scan(&inUse, &pinned, &retention, &ttlExplicit); err != nil {
		return false, err
	}
	if !inUse && !pinned && expiredAt(updatedNS, s.effectiveTTL(retention, ttlExplicit, ttlNS), nowNS) {
		return false, ErrSessionNotFound
	}
	return inUse, nil
}

func (s *SQLiteStore) Expire(ctx context.Context) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	nowNS := time.Now().UTC().UnixNano()
	deleted := false
	err := s.withWrite(ctx, func(conn *sql.Conn) (err error) {
		where, args := s.expiredWhere(nowNS)
		deleted, err = deleteSessions(ctx, conn, where+" AND NOT "+retainedSQL, append(args, nowNS)...)
		return err
	})
	if err != nil {
		return err
	}
	if deleted {
		s.incrementalVacuum(ctx)
	}
	return nil
}

func (s *SQLiteStore) incrementalVacuum(ctx context.Context) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.mode != ModeDisk || ctx.Err() != nil {
		return
	}
	_ = s.execNow(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", boundedVacuumPages))
}

// validateSessionName rejects a name that cannot be a session's resume handle.
func validateSessionName(name string) error {
	var reason string
	switch {
	case name == "":
		reason = "name cannot be empty"
	case strings.ContainsAny(name, "/\\:*?\"<>|"):
		reason = "name contains invalid characters"
	case name == "." || name == "..":
		reason = "name is reserved"
	case strings.HasPrefix(name, " ") || strings.HasSuffix(name, " ") ||
		strings.HasPrefix(name, ".") || strings.HasSuffix(name, "."):
		reason = "name cannot start or end with spaces or dots"
	case strings.ContainsFunc(name, func(r rune) bool { return r < 32 || r == 127 }):
		reason = "name contains control characters"
	default:
		return nil
	}
	return fmt.Errorf("invalid session name %q: %s", name, reason)
}

func randomBytes(size int) ([]byte, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	return value, nil
}

func metadataFromSnapshot(snap sessionSnapshot) (*Metadata, error) {
	var metadata Metadata
	if err := json.Unmarshal(snap.settings, &metadata); err != nil {
		return nil, fmt.Errorf("decode metadata for session %q: %w", snap.name, err)
	}
	canonicalizeTitle(&metadata)
	metadata.Name = snap.name
	metadata.Created = time.Unix(0, snap.createdNS).UTC()
	metadata.LastUsed = time.Unix(0, snap.updatedNS).UTC()
	metadata.TTL = time.Duration(snap.ttlNS)
	// The parent is the linked session's current name; a session whose
	// parent is gone keeps the last name it knew.
	if snap.parent.Valid {
		metadata.Parent = snap.parent.String
	}
	return &metadata, nil
}

// GetModelCache reads shared discovery data without acquiring a session lease.
func (s *SQLiteStore) GetModelCache(ctx context.Context, key string) ([]byte, error) {
	var data []byte
	err := s.withLook(ctx, func(db queryer) error {
		return db.QueryRowContext(ctx, "SELECT payload FROM model_metadata_cache WHERE cache_key = ?", key).Scan(&data)
	})
	return data, err
}

// modelCacheMaxBytes bounds one cache record; llm's model metadata cache
// applies the same limit when it reads records back.
const modelCacheMaxBytes = 16 << 20

func (s *SQLiteStore) PutModelCache(ctx context.Context, key string, data []byte) error {
	if len(data) > modelCacheMaxBytes {
		return fmt.Errorf("model metadata cache record too large")
	}
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return s.execNow(ctx, `INSERT INTO model_metadata_cache(cache_key,payload) VALUES(?,?) ON CONFLICT(cache_key) DO UPDATE SET payload=excluded.payload`, key, data)
}
