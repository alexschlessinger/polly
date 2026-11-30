package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

type sqliteSession struct {
	store      *SQLiteStore
	id         []byte
	ownerToken []byte
	artifacts  *sqliteArtifactStore

	ctx    context.Context
	cancel context.CancelCauseFunc

	// name is the name the session was acquired under or last renamed to,
	// nil once it may have changed some other way.
	name atomic.Pointer[string]
	// closeDone is closed after closeErr is set; a later Close waits on it
	// and reads the result.
	closeDone chan struct{}
	closeErr  error

	closed atomic.Bool

	// leaseExpiry is when the lease this handle last took or renewed runs
	// out, in Unix nanoseconds. Until then no other handle can have taken it.
	leaseExpiry atomic.Int64
	// usedCoord is set before any coordination operation or write that touches
	// coord under the family lock, paired with closed via Dekker ordering so
	// closing a freshly-created unused member handle skips the family lock.
	usedCoord atomic.Bool
	// appendMu serializes concurrent AppendTranscript calls on this handle.
	appendMu sync.Mutex
	// coord is what coordination updates answered from memory need to know
	// about this session's row. coordMu guards coord; family is coord.parent
	// for CoordinationRevision, which reads it without holding the family lock.
	family  atomic.Pointer[string]
	coordMu sync.Mutex
	coord   struct {
		// parent is the family's root; it never changes once known.
		parent []byte
		// sequence is the transcript's next sequence while known is set,
		// which it never is while writers is nonzero.
		sequence int64
		known    bool
		// writers counts operations in flight that may write the row some
		// other way, which makes sequence unknown until one asks again.
		writers int
		// hist caches decoded transcript messages for driven family sessions
		// while this store continuously owns the exclusive lease.
		hist historyCache
	}
}

type historyCache struct {
	valid   bool
	seq     int64
	msgs    []messages.ChatMessage
	pending [][]byte
}

func cloneHistory(src []messages.ChatMessage) []messages.ChatMessage {
	if len(src) == 0 {
		return nil
	}
	dst := make([]messages.ChatMessage, len(src))
	for i := range src {
		dst[i] = src[i].Clone()
	}
	return dst
}

func (s *sqliteSession) Context() context.Context {
	return s.ctx
}

// leaseFresh reports whether this handle certainly still holds its lease:
// another handle can take it only once it has run out.
func (s *sqliteSession) leaseFresh() bool {
	return time.Now().UnixNano() < s.leaseExpiry.Load()-int64(leaseStaleAfter/4)
}

// alive fails with the cause when the session or the caller is already done.
func (s *sqliteSession) alive(ctx context.Context) error {
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	if ctx != nil {
		return context.Cause(ctx)
	}
	return nil
}

// closedErr is why an operation on a closed handle fails. close marks the
// handle closed before it cancels the session context, so alive may still
// find nothing wrong.
func (s *sqliteSession) closedErr(ctx context.Context) error {
	if err := s.alive(ctx); err != nil {
		return err
	}
	return context.Canceled
}

// operationContext derives a context canceled by either the caller or the
// session. A session or caller that is already done fails fast with its cause.
func (s *sqliteSession) operationContext(ctx context.Context) (context.Context, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.alive(ctx); err != nil {
		return nil, nil, err
	}
	opCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	cleanup := func() {
		stop()
		cancel()
	}
	return opCtx, cleanup, nil
}

func (s *sqliteSession) mapError(caller context.Context, err error) error {
	if err == nil {
		return nil
	}
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	if caller != nil && caller.Err() != nil {
		return context.Cause(caller)
	}
	return err
}

func (s *sqliteSession) loseLease() error {
	s.cancel(ErrSessionLeaseLost)
	return ErrSessionLeaseLost
}

// leased runs fn inside a store transaction (a write one when write is set)
// after confirming this session still holds its lease. The context passed to
// fn ends with the caller's or the session's; errors are mapped to the cause.
// A write finds the session's rows as every accepted update left them: what
// is pending for the session is written first, in the same transaction.
func (s *sqliteSession) leased(ctx context.Context, write bool, fn func(context.Context, *sql.Conn) error) error {
	return s.leasedWrite(ctx, write, false, fn)
}

// leasedSettled is leased for a write that replaces the session's transcript.
// It settles first: once the transcript starts over, an update accepted for
// the old one must be behind the store's checkpoint, where whoever recovers
// the log leaves it alone.
func (s *sqliteSession) leasedSettled(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	return s.leasedWrite(ctx, true, true, fn)
}

func (s *sqliteSession) leasedWrite(ctx context.Context, write, settle bool, fn func(context.Context, *sql.Conn) error) error {
	if write {
		s.usedCoord.Store(true)
		if s.closed.Load() {
			return s.closedErr(ctx)
		}
		// A write may move the row a coordination update answers from
		// memory. When this session belongs to a known family, serialize
		// briefly against that family's lock so every update accepted before
		// this write is queued ahead of the wait in withTransaction; standalone
		// sessions take only their own leaf coordMu.
		s.coordMu.Lock()
		parent := s.coord.parent
		if parent == nil {
			s.coord.writers++
			s.coord.known = false
			s.coord.hist = historyCache{}
			s.coordMu.Unlock()
		} else {
			s.coordMu.Unlock()
			release, err := s.store.coordination.holdFamily(ctx, string(parent))
			if err != nil {
				return err
			}
			s.coordMu.Lock()
			s.coord.writers++
			s.coord.known = false
			s.coord.hist = historyCache{}
			s.coordMu.Unlock()
			release()
		}
		defer func() {
			s.coordMu.Lock()
			s.coord.writers--
			s.coordMu.Unlock()
		}()
	}
	if !write || settle {
		return s.leasedUntracked(ctx, write, fn)
	}
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	writer := s.store.writer
	var pending []pendingPart
	err = s.store.withTransactionThen(opCtx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		if err := s.requireLease(opCtx, conn); err != nil {
			return err
		}
		var err error
		if pending, err = writer.pendingFor(s.id, s.ownerToken); err != nil {
			return err
		}
		for i := range pending {
			if _, err := writePendingSession(opCtx, conn, &pending[i].session, false); err != nil {
				return err
			}
		}
		return fn(opCtx, conn)
	}, func() { writer.wrote(pending) })
	return s.mapError(ctx, err)
}

// leasedUntracked is leased for the coordination paths, which hold the cache
// and keep the session's remembered row themselves.
func (s *sqliteSession) leasedUntracked(ctx context.Context, write bool, fn func(context.Context, *sql.Conn) error) error {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	transaction := s.store.withRead
	if write {
		transaction = s.store.withWrite
	}
	err = transaction(opCtx, func(conn *sql.Conn) error {
		if err := s.requireLease(opCtx, conn); err != nil {
			return err
		}
		return fn(opCtx, conn)
	})
	return s.mapError(ctx, err)
}

// readSnapshot reads this session's row and checks its lease in one query,
// under an operation context with mapped errors. It does not settle: the row
// is as of the last checkpoint, and GetMetadata adds what is pending.
func (s *sqliteSession) readSnapshot(ctx context.Context) (sessionSnapshot, error) {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return sessionSnapshot{}, err
	}
	defer cleanup()
	s.store.dbMu.RLock()
	defer s.store.dbMu.RUnlock()
	var snap sessionSnapshot
	err = s.store.look(opCtx, func(db queryer) (err error) {
		snap, err = scanSnapshotWhere(opCtx, db, `s.id = ? AND EXISTS (
			SELECT 1 FROM session_leases WHERE session_id = s.id AND owner_token = ?)`, s.id, s.ownerToken)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = s.loseLease()
	}
	return snap, s.mapError(ctx, err)
}

// confirmLease checks the lease without reading the session row, for callers
// that need no session data. A handle whose lease is fresh holds it without
// asking the database; one that cannot be sure reads the stored lease, as a
// read of the transcript would.
func (s *sqliteSession) confirmLease(ctx context.Context) error {
	if s.leaseFresh() {
		return s.alive(ctx)
	}
	return s.leasedRead(ctx, func(context.Context, *sql.Conn) error { return nil })
}

func (s *sqliteSession) requireLease(ctx context.Context, conn rowQuerier) error {
	var expiresNS int64
	err := conn.QueryRowContext(ctx, `
		SELECT expires_ns FROM session_leases
		WHERE session_id = ? AND owner_token = ?`, s.id, s.ownerToken).Scan(&expiresNS)
	if errors.Is(err, sql.ErrNoRows) {
		return s.loseLease()
	}
	return err
}

// leasedRead is leased for a read that does not settle: its caller adds what
// is pending for the rows it reads.
func (s *sqliteSession) leasedRead(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	err = s.store.withReadTransaction(opCtx, func(conn *sql.Conn) error {
		if err := s.requireLease(opCtx, conn); err != nil {
			return err
		}
		return fn(opCtx, conn)
	})
	return s.mapError(ctx, err)
}

func (s *sqliteSession) GetHistory(ctx context.Context) ([]messages.ChatMessage, error) {
	if history, ok, err := s.cachedHistory(ctx); ok || err != nil {
		return history, err
	}
	// What is pending is read first: a checkpoint that lands between the two
	// reads moves messages into the table, never out of both.
	start, tail := s.store.writer.pendingTail(s.id)
	var payloads [][]byte
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		next, err := nextSequence(ctx, conn, s.id)
		if err != nil {
			return err
		}
		payloads, err = readHistoryPayloads(ctx, conn, s.id, next)
		return err
	})
	if err != nil {
		return nil, err
	}
	if stored := int64(len(payloads)); stored < start+int64(len(tail)) {
		if stored < start {
			return nil, fmt.Errorf("session message sequence is corrupt: read %d messages, pending ones start at %d", stored, start)
		}
		payloads = append(payloads, tail[stored-start:]...)
	}
	// Decoding is the larger part of the cost and needs no connection.
	history, err := decodeHistory(payloads)
	if err != nil {
		return nil, err
	}
	if parent := s.family.Load(); parent != nil && s.leaseFresh() && s.store.writer.healthy() && s.store.driver(s, *parent) != nil {
		s.coordMu.Lock()
		if s.coord.known && s.coord.writers == 0 && s.coord.sequence == int64(len(history)) {
			s.coord.hist = historyCache{valid: true, seq: s.coord.sequence, msgs: cloneHistory(history)}
		}
		s.coordMu.Unlock()
	}
	return history, nil
}

// cachedHistory answers GetHistory from the session's in-memory decoded cache
// when this store drives the session's family and holds a fresh lease, decoding
// only newly appended payloads since the previous GetHistory call.
func (s *sqliteSession) cachedHistory(ctx context.Context) ([]messages.ChatMessage, bool, error) {
	parent := s.family.Load()
	if parent == nil || !s.leaseFresh() || !s.store.writer.healthy() || s.store.driver(s, *parent) == nil {
		return nil, false, nil
	}
	if err := s.alive(ctx); err != nil {
		return nil, false, err
	}
	s.coordMu.Lock()
	if !s.coord.known || s.coord.writers != 0 || !s.coord.hist.valid || s.coord.hist.seq != s.coord.sequence {
		s.coordMu.Unlock()
		return nil, false, nil
	}
	baseLen := len(s.coord.hist.msgs)
	if len(s.coord.hist.pending) == 0 {
		snap := s.coord.hist.msgs[:baseLen:baseLen]
		s.coordMu.Unlock()
		return cloneHistory(snap), true, nil
	}
	pending := append([][]byte(nil), s.coord.hist.pending...)
	s.coordMu.Unlock()

	decoded, err := decodeHistory(pending)
	if err != nil {
		return nil, false, err
	}
	s.coordMu.Lock()
	if !s.coord.known || s.coord.writers != 0 || !s.coord.hist.valid || len(s.coord.hist.msgs) != baseLen || len(s.coord.hist.pending) < len(pending) {
		s.coordMu.Unlock()
		return nil, false, nil
	}
	merged := make([]messages.ChatMessage, baseLen+len(decoded))
	copy(merged, s.coord.hist.msgs)
	copy(merged[baseLen:], decoded)
	s.coord.hist.msgs = merged
	rem := s.coord.hist.pending[len(pending):]
	if len(rem) == 0 {
		s.coord.hist.pending = nil
	} else {
		s.coord.hist.pending = append([][]byte(nil), rem...)
	}
	if len(s.coord.hist.pending) == 0 && s.coord.hist.seq == s.coord.sequence {
		snap := s.coord.hist.msgs[:len(s.coord.hist.msgs):len(s.coord.hist.msgs)]
		s.coordMu.Unlock()
		return cloneHistory(snap), true, nil
	}
	s.coordMu.Unlock()
	return nil, false, nil
}

func nextSequence(ctx context.Context, conn rowQuerier, id []byte) (int64, error) {
	var next int64
	err := conn.QueryRowContext(ctx, "SELECT next_sequence FROM sessions WHERE id = ?", id).Scan(&next)
	return next, err
}

// appendMessages stores msgs at sequences next, next+1, ... and returns the
// sequence after the last one.
func appendMessages(ctx context.Context, conn *sql.Conn, id []byte, next int64, msgs []messages.ChatMessage) (int64, error) {
	payloads, err := encodeMessages(msgs)
	if err != nil {
		return 0, err
	}
	return insertMessages(ctx, conn, id, next, payloads)
}

func encodeMessages(msgs []messages.ChatMessage) ([][]byte, error) {
	payloads := make([][]byte, len(msgs))
	for i, msg := range msgs {
		payload, err := json.Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("encode message %d: %w", i, err)
		}
		payloads[i] = payload
	}
	return payloads, nil
}

// insertMessages is appendMessages for messages already encoded.
func insertMessages(ctx context.Context, conn *sql.Conn, id []byte, next int64, payloads [][]byte) (int64, error) {
	for i, payload := range payloads {
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO messages(session_id,sequence,payload_json) VALUES(?,?,?)",
			id, next+int64(i), payload); err != nil {
			return 0, err
		}
	}
	return next + int64(len(payloads)), nil
}

// touchSQL advances updated_ns to now, and strictly past its old value even
// within one clock tick, so ReadView revisions never repeat. Binds now.
const touchSQL = "updated_ns = max(updated_ns + 1, ?)"

// recordTurn commits appended messages: it moves next_sequence past them,
// touches the session and marks it as having had a turn.
func recordTurn(ctx context.Context, conn *sql.Conn, id []byte, next, nowNS int64) error {
	_, err := conn.ExecContext(ctx,
		"UPDATE sessions SET next_sequence = ?, "+touchSQL+", has_turn = 1 WHERE id = ?", next, nowNS, id)
	return err
}

// seedSystemPrompt stores prompt, when there is one, as the sequence-0 system
// message of an empty transcript and returns the next sequence.
func seedSystemPrompt(ctx context.Context, conn *sql.Conn, id []byte, prompt string) (int64, error) {
	if prompt == "" {
		return 0, nil
	}
	return appendMessages(ctx, conn, id, 0, []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: prompt}})
}

func (s *sqliteSession) AddMessage(ctx context.Context, message messages.ChatMessage) error {
	return s.AddMessages(ctx, []messages.ChatMessage{message})
}

func (s *sqliteSession) AddMessages(ctx context.Context, messagesToAdd []messages.ChatMessage) error {
	if len(messagesToAdd) == 0 {
		return s.alive(ctx)
	}

	nowNS := time.Now().UTC().UnixNano()
	return s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		next, err := nextSequence(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if next, err = appendMessages(ctx, conn, s.id, next, messagesToAdd); err != nil {
			return err
		}
		return recordTurn(ctx, conn, s.id, next, nowNS)
	})
}

func (s *sqliteSession) Clear(ctx context.Context) error {
	nowNS := time.Now().UTC().UnixNano()
	err := s.leasedSettled(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, metadata, err := loadMetadata(ctx, conn, s.id)
		if err != nil {
			return err
		}
		s.store.writer.noteReset(s.id)
		next, err := replaceSessionContents(ctx, conn, s.id, metadata)
		if err != nil {
			return err
		}
		if err := writeTranscriptIdentity(ctx, conn, s.id, nil, next); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx,
			"UPDATE sessions SET next_sequence = ?, "+touchSQL+" WHERE id = ?", next, nowNS, s.id)
		return err
	})
	if err == nil {
		s.store.incrementalVacuum(ctx)
	}
	return err
}

// Reset atomically replaces the session settings and conversation contents.
// Canonical identity and timestamps remain owned by the store; the supplied
// metadata controls all other settings, including the rebuilt system message.
func (s *sqliteSession) Reset(ctx context.Context, info *Metadata) error {
	return s.storeSettings(ctx, info, true)
}

func (s *sqliteSession) SetMetadata(ctx context.Context, info *Metadata) error {
	return s.storeSettings(ctx, info, false)
}

// storeSettings writes info as the session's settings, keeping the fields the
// store owns. With replace, the transcript and unpinned artifacts go too;
// otherwise a write that changes nothing is skipped, since it is not a use.
func (s *sqliteSession) storeSettings(ctx context.Context, info *Metadata, replace bool) error {
	if info == nil {
		return fmt.Errorf("metadata cannot be nil")
	}
	metadata := cloneMetadata(info)
	now := time.Now().UTC()
	transaction := s.leasedSettled
	if !replace {
		transaction = func(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
			return s.leased(ctx, true, fn)
		}
	}
	err := transaction(ctx, func(ctx context.Context, conn *sql.Conn) error {
		snap, current, err := loadMetadata(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if err := adoptStoredFields(metadata, current); err != nil {
			return err
		}
		next := snap.nextSeq
		if replace {
			metadata.Transcript = nil
			s.store.writer.noteReset(s.id)
			if next, err = replaceSessionContents(ctx, conn, s.id, metadata); err != nil {
				return err
			}
		} else {
			// LastUsed is storage state too; compare everything else.
			metadata.LastUsed = current.LastUsed
			if reflect.DeepEqual(metadata, current) {
				return nil
			}
		}
		metadata.LastUsed = now
		settings, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("encode session metadata: %w", err)
		}
		_, err = conn.ExecContext(ctx, `
			UPDATE sessions
			SET `+touchSQL+`, ttl_ns = ?, ttl_explicit = ?, settings_json = ?, next_sequence = ?
			WHERE id = ?`, now.UnixNano(), int64(metadata.TTL), snap.ttlExplicitFor(metadata.TTL), settings, next, s.id)
		return err
	})
	if err == nil && replace {
		s.store.incrementalVacuum(ctx)
	}
	return err
}

// adoptStoredFields overwrites the fields of metadata that the store owns
// (identity, creation time, parent link, spawn record and title) with the
// stored values in current, and rejects a negative TTL.
func adoptStoredFields(metadata, current *Metadata) error {
	metadata.Name = current.Name
	metadata.Created = current.Created
	metadata.Parent = current.Parent
	metadata.Transcript = current.Transcript
	preserveSpawnMetadata(metadata, current)
	metadata.Title, metadata.TitleSource = current.Title, current.TitleSource
	if metadata.TTL < 0 {
		return fmt.Errorf("session TTL cannot be negative")
	}
	return nil
}

// ttlExplicitFor reports the ttl_explicit flag after a write of ttl: an
// implicit TTL becomes explicit the first time a caller changes it.
func (snap sessionSnapshot) ttlExplicitFor(ttl time.Duration) int {
	if snap.ttlExplicit == 0 && int64(ttl) != snap.ttlNS {
		return 1
	}
	return snap.ttlExplicit
}

func replaceSessionContents(ctx context.Context, conn *sql.Conn, sessionID []byte, metadata *Metadata) (int64, error) {
	if _, err := conn.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ?", sessionID); err != nil {
		return 0, err
	}
	next, err := seedSystemPrompt(ctx, conn, sessionID, metadata.SystemPrompt)
	if err != nil {
		return 0, err
	}
	// Workspace evidence is session state, independent of transcript resets.
	var baseline, report []byte
	if metadata.ChangeBaseline != nil {
		baseline, _ = artifactDigest(metadata.ChangeBaseline.Pack.ID)
	}
	if metadata.WorkspaceChanges != nil {
		report, _ = artifactDigest(metadata.WorkspaceChanges.ID)
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM session_artifacts WHERE session_id = ? AND digest != COALESCE(?,X'') AND digest != COALESCE(?,X'')", sessionID, baseline, report); err != nil {
		return 0, err
	}
	if err := garbageCollectArtifacts(ctx, conn); err != nil {
		return 0, err
	}
	return next, nil
}

func (s *sqliteSession) GetName(ctx context.Context) (string, error) {
	// Only this handle renames the session while its lease stands, so the
	// name it knows is the stored one.
	if name := s.name.Load(); name != nil && s.leaseFresh() {
		return *name, s.alive(ctx)
	}
	snap, err := s.readSnapshot(ctx)
	return snap.name, err
}

func (s *sqliteSession) Rename(ctx context.Context, newName string) error {
	if err := validateSessionName(newName); err != nil {
		return err
	}
	now := time.Now().UTC()
	// Unknown until the rename is known to have landed.
	s.name.Store(nil)
	err := s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		snap, metadata, err := loadMetadata(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if snap.name != newName {
			if _, err := sessionIDByName(ctx, conn, newName); err == nil {
				return fmt.Errorf("session %q already exists", newName)
			} else if !errors.Is(err, ErrSessionNotFound) {
				return err
			}
		}
		metadata.Name = newName
		metadata.LastUsed = now
		if snap.ttlExplicit == 0 {
			metadata.TTL = 0
			snap.ttlNS = 0
		}
		settings, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `
			UPDATE sessions
			SET name = ?, retention = 'named', `+touchSQL+`, ttl_ns = ?, settings_json = ?
			WHERE id = ?`, newName, now.UnixNano(), snap.ttlNS, settings, s.id)
		return err
	})
	if err == nil {
		s.name.Store(&newName)
	}
	return err
}

func (s *sqliteSession) GetMetadata(ctx context.Context) (*Metadata, error) {
	// Read first, as in GetHistory: a checkpoint in between moves what is
	// pending into the row.
	identity, usedNS, outcome := s.store.writer.pendingIdentity(s.id)
	snap, err := s.readSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := metadataFromSnapshot(snap)
	if err != nil {
		return nil, err
	}
	if identity != nil && (metadata.Transcript == nil || metadata.Transcript.Sequence <= identity.Sequence) {
		metadata.Transcript = identity
	}
	if used := time.Unix(0, usedNS).UTC(); usedNS > 0 && used.After(metadata.LastUsed) {
		metadata.LastUsed = used
	}
	if metadata.SpawnOutcome == "" {
		metadata.SpawnOutcome = outcome
	}
	return metadata, nil
}

// First-run identity and outcome are write-once. Preserve them inside the
// transaction so a stale settings snapshot cannot erase a concurrent finish.
func preserveSpawnMetadata(metadata, current *Metadata) {
	if current.SwarmID != "" {
		metadata.SwarmID = current.SwarmID
	}
	if current.ExecutionContext != "" {
		metadata.ExecutionContext = current.ExecutionContext
	}
	if current.SpawnCallID != "" {
		metadata.SpawnCallID = current.SpawnCallID
	}
	if current.SpawnOutcome != "" {
		metadata.SpawnOutcome = current.SpawnOutcome
	}
}

func (s *sqliteSession) CacheSessionID(ctx context.Context) (string, error) {
	// The id never changes; the read only confirms the lease.
	if err := s.confirmLease(ctx); err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte("polly-cache-session-v1\x00"), s.id...))
	return hex.EncodeToString(digest[:]), nil
}

func (s *sqliteSession) ArtifactStore() artifacts.Store {
	return s.artifacts
}

func (s *sqliteSession) Close() error {
	return s.close(context.Canceled)
}

func (s *sqliteSession) close(cause error) error {
	if !s.closed.CompareAndSwap(false, true) {
		<-s.closeDone
		return s.closeErr
	}
	// A handle closed for no other reason than that its work is done may
	// leave its lease with the store.
	orderly := cause == context.Canceled && s.ctx.Err() == nil
	s.cancel(cause)
	defer s.store.untrack(s)
	var result error
	defer func() {
		s.closeErr = result
		close(s.closeDone)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// An update answered from memory runs under its family's lock and checks
	// this handle first, so after one turn at that lock none is under way on
	// this session or on a family it roots. A freshly created member handle
	// that never ran a coordination operation or write skips the family lock
	// (paired with closed via Dekker ordering).
	cache := s.store.coordination
	s.coordMu.Lock()
	parent := s.coord.parent
	s.coordMu.Unlock()
	isMember := parent != nil && string(s.id) != string(parent)
	var release func()
	if !isMember || s.usedCoord.Load() {
		lockRoot := string(s.id)
		if parent != nil {
			lockRoot = string(parent)
		}
		release = cache.holdFamilyUninterruptible(lockRoot)
		// A family this session rooted is no longer the store's to answer for
		// from memory, where it may hold values that were never written.
		if !isMember {
			cache.forget(s.id)
		}
	}
	s.coordMu.Lock()
	known := s.coord.known && s.coord.writers == 0
	var hist historyCache
	if known && s.coord.hist.valid {
		hist = s.coord.hist
	}
	kept := &keptLease{
		lease:    lease{id: s.id, token: s.ownerToken},
		name:     s.name.Load(),
		root:     string(s.coord.parent),
		expiry:   s.leaseExpiry.Load(),
		since:    time.Now(),
		sequence: s.coord.sequence,
		known:    known,
		hist:     hist,
	}
	s.coordMu.Unlock()
	if release != nil {
		release()
	}
	if orderly && s.store.keep(s, kept) {
		return nil
	}
	// The members of a family this session rooted are nobody's to wake now.
	err := s.store.releaseKept(ctx, func(member *keptLease) bool { return member.root == string(s.id) })
	err = errors.Join(err, s.store.release(ctx, kept.lease))
	if s.store.closed.Load() && isClosedDatabaseError(err) {
		err = nil
	}
	result = err
	return result
}
