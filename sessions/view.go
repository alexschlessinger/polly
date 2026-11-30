package sessions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

// ViewTarget resolves an existing session. ID is an opaque, stable identity
// returned by ReadView. Otherwise use Name, or Parent and SpawnCallID together.
// A target never creates a session; ambiguous child links fail closed.
type ViewTarget struct {
	ID, Name, Parent, SpawnCallID string
}

// SessionView is a consistent, read-only snapshot. Reading it neither acquires
// a lease nor updates last-used time. Artifacts remains usable after a writer
// closes, but cannot write and never resolves a deleted/reused session name.
type SessionView struct {
	ID, Revision string
	// Sequence is the atomic next-message cursor, including on Unchanged views.
	// A same-process live tail may be appended only at this exact boundary.
	Sequence int64
	// ParentID is the linked parent's stable identity. Metadata.Parent may
	// retain a display name after deletion and must not be used as identity.
	ParentID         string
	Metadata         *Metadata
	History          []messages.ChatMessage
	Artifacts        artifacts.Store
	InUse, Unchanged bool
}

// ViewStore is optional so existing SessionStore implementations keep working.
// Matching knownRevision omits History; metadata and identity are still checked.
type ViewStore interface {
	ReadView(context.Context, ViewTarget, string) (*SessionView, error)
}

// ViewIdentity is implemented by sessions that can be addressed without a
// lease. The identity remains safe to read after Close; it grants no writes.
type ViewIdentity interface{ ViewID() string }

func (s *sqliteSession) ViewID() string { return hex.EncodeToString(s.id) }

var ErrReadOnlyView = errors.New("session view is read-only")

func (s *sqliteArtifactStore) requireReadAccess(ctx context.Context) error {
	if !s.readOnly {
		return s.session.store.look(ctx, func(db queryer) error { return s.session.requireLease(ctx, db) })
	}
	return s.session.store.ensureOpen()
}

var errReadViewRetry = errors.New("retry session view after concurrent reset")

func (s *SQLiteStore) resolveViewTarget(ctx context.Context, target ViewTarget) ([]byte, error) {
	if target.ID != "" {
		return decodeSessionID(target.ID)
	}
	if target.Name == "" && (target.Parent == "" || target.SpawnCallID == "") {
		return nil, ErrSessionNotFound
	}
	var id []byte
	err := s.withReadTransaction(ctx, func(conn *sql.Conn) (err error) {
		if target.Parent != "" && target.SpawnCallID != "" {
			id, err = childIDBySpawn(ctx, conn, target.Parent, target.SpawnCallID)
		} else {
			id, err = sessionIDByName(ctx, conn, target.Name)
		}
		return err
	})
	return id, err
}

func (s *SQLiteStore) ReadView(ctx context.Context, target ViewTarget, knownRevision string) (*SessionView, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	id, err := s.resolveViewTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	var view *SessionView
	var payloads [][]byte
	readInTx := func(conn *sql.Conn, pending pendingSessionView, hasPending bool) (bool, error) {
		view = &SessionView{}
		payloads = nil
		snap, err := scanSnapshot(ctx, conn, id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrSessionNotFound
		}
		if err != nil {
			return false, err
		}
		if hasPending {
			// Clear/Reset retain the same owner_token, so next_sequence alone
			// cannot detect a reset when pending.start is 0, 1 with a system
			// prompt, or matched by post-reset appends. Re-check resetGen
			// after the read transaction has acquired its snapshot.
			if s.writer.resetGen(id) != pending.resetGen {
				return false, errReadViewRetry
			}
			var owner []byte
			leaseErr := conn.QueryRowContext(ctx, "SELECT owner_token FROM session_leases WHERE session_id = ?", id).Scan(&owner)
			if leaseErr != nil && !errors.Is(leaseErr, sql.ErrNoRows) {
				return false, leaseErr
			}
			if errors.Is(leaseErr, sql.ErrNoRows) || !bytes.Equal(owner, pending.token) {
				hasPending = false
			}
		}
		if hasPending && len(pending.tail) > 0 && snap.nextSeq < pending.start {
			// A concurrent Clear/Reset settled the writer and reset next_sequence.
			return false, errReadViewRetry
		}
		nextSeq := snap.nextSeq
		updatedNS := snap.updatedNS
		if hasPending {
			if len(pending.tail) > 0 {
				nextSeq = max(nextSeq, pending.start+int64(len(pending.tail)))
			}
			if pending.usedNS > updatedNS {
				updatedNS = pending.usedNS
			}
		}
		view.Metadata, err = metadataFromSnapshot(snap)
		if err != nil {
			return false, err
		}
		overlaidTranscript := false
		overlaidOutcome := false
		if hasPending {
			if pending.transcript != nil && pending.transcript.Sequence <= nextSeq &&
				(view.Metadata.Transcript == nil || view.Metadata.Transcript.Sequence <= pending.transcript.Sequence) {
				if view.Metadata.Transcript == nil || *view.Metadata.Transcript != *pending.transcript {
					copied := *pending.transcript
					view.Metadata.Transcript = &copied
					overlaidTranscript = true
				}
			}
			if pending.outcome != "" && view.Metadata.SpawnOutcome == "" {
				view.Metadata.SpawnOutcome = pending.outcome
				overlaidOutcome = true
				if pending.outcomeNS > updatedNS {
					updatedNS = pending.outcomeNS
				}
			}
			if updatedNS > snap.updatedNS {
				view.Metadata.LastUsed = time.Unix(0, updatedNS).UTC()
			}
		}
		view.InUse, err = s.visibleSession(ctx, conn, id, updatedNS, snap.ttlNS, time.Now().UnixNano())
		if err != nil {
			return false, err
		}
		view.InUse = view.InUse && !s.keeps(id)
		view.ID = hex.EncodeToString(id)
		view.Sequence = nextSeq
		view.ParentID = hex.EncodeToString(snap.parentID)
		// Includes metadata and parent/name changes, as well as history changes
		// that preserve the message count (Clear/Reset followed by appends).
		// Writers advance updated_ns monotonically, even within one clock tick.
		hasher := sha256.New()
		for _, part := range [][]byte{[]byte(snap.name), []byte(snap.parent.String), strconv.AppendInt(nil, updatedNS, 10), strconv.AppendInt(nil, nextSeq, 10)} {
			hasher.Write(part)
			hasher.Write([]byte{0})
		}
		hasher.Write(snap.settings)
		if overlaidTranscript {
			if encoded, mErr := json.Marshal(view.Metadata.Transcript); mErr == nil {
				hasher.Write([]byte{0, 't'})
				hasher.Write(encoded)
			}
		}
		if overlaidOutcome {
			hasher.Write([]byte{0, 'o'})
			hasher.Write([]byte(view.Metadata.SpawnOutcome))
		}
		view.Revision = hex.EncodeToString(hasher.Sum(nil))
		view.Unchanged = view.Revision == knownRevision
		if !view.Unchanged {
			payloads, err = readHistoryPayloads(ctx, conn, id, snap.nextSeq)
		}
		return hasPending, err
	}
	var pending pendingSessionView
	var pendingApplied bool
	for attempt := 0; attempt < 2; attempt++ {
		// Read pending in-memory updates first: a checkpoint landing between
		// this read and the WAL read transaction moves updates into SQLite,
		// never out of both. This keeps ReadView on the WAL reader pool and
		// avoids forcing premature coordination checkpoints.
		var hasPending bool
		pending, hasPending = s.writer.pendingView(id)
		pendingApplied = false
		err = s.withReadTransaction(ctx, func(conn *sql.Conn) error {
			var txErr error
			pendingApplied, txErr = readInTx(conn, pending, hasPending)
			return txErr
		})
		if errors.Is(err, errReadViewRetry) {
			continue
		}
		break
	}
	if errors.Is(err, errReadViewRetry) {
		// Repeated concurrent resets raced the fast WAL reader path: settle the
		// writer and read a consistent database snapshot directly.
		pending = pendingSessionView{}
		pendingApplied = false
		err = s.withRead(ctx, func(conn *sql.Conn) error {
			_, txErr := readInTx(conn, pendingSessionView{}, false)
			return txErr
		})
	}
	if err != nil {
		return nil, err
	}
	if !view.Unchanged && pendingApplied && len(pending.tail) > 0 {
		if stored := int64(len(payloads)); stored < pending.start+int64(len(pending.tail)) {
			payloads = append(payloads, pending.tail[stored-pending.start:]...)
		}
	}
	// Decoding is the larger part of the cost and needs no connection.
	if view.History, err = decodeHistory(payloads); err != nil {
		return nil, err
	}
	// This read handle owns no lease, heartbeat, or runtime. Store shutdown
	// cancels readers; the artifact membership query is still scoped by id.
	view.Artifacts = &sqliteArtifactStore{session: &sqliteSession{store: s, id: id, ctx: s.ctx}, readOnly: true}
	return view, nil
}

// childIDBySpawn resolves the session that the spawn_agent call spawnCallID
// of the session named parent created. None is ErrSessionNotFound; more than
// one fails closed.
func childIDBySpawn(ctx context.Context, conn *sql.Conn, parent, spawnCallID string) ([]byte, error) {
	var id []byte
	err := queryEach(ctx, conn, `SELECT c.id FROM sessions c JOIN sessions p ON p.id=c.parent_id WHERE p.name=? AND json_extract(c.settings_json, '$.spawnCallID')=? LIMIT 2`, []any{parent, spawnCallID}, func(rows *sql.Rows) error {
		if id != nil {
			return fmt.Errorf("agent session is ambiguous")
		}
		return rows.Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	if id == nil {
		return nil, ErrSessionNotFound
	}
	return id, nil
}

// readHistoryPayloads reads a transcript's encoded messages, in order. A
// caller that decodes them after letting go of the connection keeps the
// connection only for the read.
func readHistoryPayloads(ctx context.Context, conn *sql.Conn, id []byte, next int64) ([][]byte, error) {
	var payloads [][]byte
	err := queryEach(ctx, conn, "SELECT sequence,payload_json FROM messages WHERE session_id=? ORDER BY sequence", []any{id}, func(rows *sql.Rows) error {
		var sequence int64
		var payload []byte
		if err := rows.Scan(&sequence, &payload); err != nil {
			return err
		}
		if sequence != int64(len(payloads)) {
			return fmt.Errorf("session message sequence is corrupt: got %d, want %d", sequence, len(payloads))
		}
		payloads = append(payloads, payload)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if int64(len(payloads)) != next {
		return nil, fmt.Errorf("session message sequence is corrupt: read %d messages, expected %d", len(payloads), next)
	}
	return payloads, nil
}

func decodeHistory(payloads [][]byte) ([]messages.ChatMessage, error) {
	var history []messages.ChatMessage
	if len(payloads) > 0 {
		history = make([]messages.ChatMessage, len(payloads))
	}
	for sequence, payload := range payloads {
		if err := json.Unmarshal(payload, &history[sequence]); err != nil {
			return nil, fmt.Errorf("decode session message %d: %w", sequence, err)
		}
	}
	return history, nil
}
