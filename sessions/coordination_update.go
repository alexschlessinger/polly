package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
)

func (s *sqliteSession) UpdateCoordination(ctx context.Context, fn func(*CoordinationState) error) error {
	return s.updateCoordination(ctx, nil, fn)
}

// ErrCoordinationStale reports that the family's records are no longer at the
// revision an UpdateCoordinationFrom caller holds. Nothing ran or changed.
var ErrCoordinationStale = errors.New("coordination records changed")

// CoordinationDeltaSession is optional. It serves a caller that holds the
// family's records in memory and so needs neither a copy of them nor a
// comparison to find what it changed.
type CoordinationDeltaSession interface {
	// UpdateCoordinationFrom is UpdateCoordination for a caller holding the
	// records at revision known. The callback receives no Records and reports
	// the records it changed in Changes. When the family is no longer at
	// known, it returns ErrCoordinationStale without invoking the callback.
	// A store may answer before it has written the update: every later read
	// sees it, and the callback's state carries Written for a caller that
	// must not act on the update before a crash could no longer undo it.
	UpdateCoordinationFrom(ctx context.Context, known uint64, fn func(*CoordinationState) error) error
}

func (s *sqliteSession) UpdateCoordinationFrom(ctx context.Context, known uint64, fn func(*CoordinationState) error) error {
	return s.updateCoordination(ctx, &known, fn)
}

// ErrTranscriptAppendFallback reports that a session cannot answer a
// transcript-only append from memory right now (for example, the family is
// not driven in memory, the lease needs renewal, or another write is in
// flight); callers fall back to UpdateCoordinationFrom or UpdateCoordination.
var ErrTranscriptAppendFallback = errors.New("transcript append requires full coordination update")

// TranscriptAppend describes a transcript-only checkpoint on a leased session
// of a driven family: no coordination records change, so concurrent members
// append in parallel without serializing on the family's record lock.
type TranscriptAppend struct {
	Append           []messages.ChatMessage
	ExpectedSequence *int64
	Transcript       *TranscriptIdentity
}

// TranscriptAppendResult reports the sequence after a TranscriptAppend and any
// wait required for crash durability.
type TranscriptAppendResult struct {
	Sequence int64
	Written  func(context.Context) error
}

// CoordinationTranscriptSession is optional. It appends to a session's own
// transcript and updates its transcript identity without mutating family
// coordination records.
type CoordinationTranscriptSession interface {
	AppendTranscript(context.Context, TranscriptAppend) (TranscriptAppendResult, error)
}

func bindTranscriptIdentity(identity *TranscriptIdentity, next int64) *TranscriptIdentity {
	if identity == nil {
		return nil
	}
	bound := *identity
	bound.Sequence = next
	return &bound
}

func (s *sqliteSession) acceptUpdate(ctx, opCtx context.Context, update *queuedUpdate) (func(context.Context) error, error) {
	writer := s.store.writer
	place, kept, err := writer.accept(opCtx, update)
	if err != nil {
		return nil, s.mapError(ctx, err)
	}
	if kept {
		return nil, nil
	}
	return func(ctx context.Context) error {
		return writer.wait(ctx, place, update.parentToken, update.sessionToken)
	}, nil
}

func (s *sqliteSession) AppendTranscript(ctx context.Context, req TranscriptAppend) (TranscriptAppendResult, error) {
	s.usedCoord.Store(true)
	if req.Transcript != nil {
		if err := req.Transcript.validate(); err != nil {
			return TranscriptAppendResult{}, err
		}
	}
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return TranscriptAppendResult{}, err
	}
	defer cleanup()
	if !s.leaseFresh() || !s.store.writer.healthy() {
		return TranscriptAppendResult{}, ErrTranscriptAppendFallback
	}
	parent := s.family.Load()
	if parent == nil {
		return TranscriptAppendResult{}, ErrTranscriptAppendFallback
	}
	// Encode messages outside all locks so concurrent members serialize JSON
	// in parallel across cores.
	appended, err := encodeMessages(req.Append)
	if err != nil {
		return TranscriptAppendResult{}, err
	}
	release, err := s.store.coordination.holdFamilyShared(opCtx, *parent)
	if err != nil {
		return TranscriptAppendResult{}, s.mapError(ctx, err)
	}
	defer release()
	if err := s.alive(opCtx); err != nil {
		return TranscriptAppendResult{}, err
	}
	if !s.leaseFresh() || !s.store.writer.healthy() {
		return TranscriptAppendResult{}, ErrTranscriptAppendFallback
	}
	root := s.store.driver(s, *parent)
	if root == nil {
		return TranscriptAppendResult{}, ErrTranscriptAppendFallback
	}
	if _, ok := s.store.coordination.family([]byte(*parent)); !ok {
		return TranscriptAppendResult{}, ErrTranscriptAppendFallback
	}

	s.appendMu.Lock()
	defer s.appendMu.Unlock()
	s.coordMu.Lock()
	known, writers, seq, parentBytes := s.coord.known, s.coord.writers, s.coord.sequence, s.coord.parent
	s.coordMu.Unlock()
	if !known || writers != 0 || parentBytes == nil {
		return TranscriptAppendResult{}, ErrTranscriptAppendFallback
	}
	if req.ExpectedSequence != nil && *req.ExpectedSequence != seq {
		return TranscriptAppendResult{}, errors.New("checkpoint sequence changed")
	}
	next := seq + int64(len(req.Append))
	var written func(context.Context) error
	if len(req.Append) > 0 || req.Transcript != nil {
		update := &queuedUpdate{
			parent: parentBytes, parentToken: root.ownerToken,
			session: s.id, sessionToken: s.ownerToken,
			sequence: seq, appended: appended, transcript: bindTranscriptIdentity(req.Transcript, next),
			nowNS: time.Now().UnixNano(),
		}
		written, err = s.acceptUpdate(ctx, opCtx, update)
		if err != nil {
			return TranscriptAppendResult{}, err
		}
	}
	s.advanceCoordHistory(seq, next, appended)
	return TranscriptAppendResult{Sequence: next, Written: written}, nil
}

// updateCoordination runs one coordination transaction. With known set the
// callback reports changes against that revision; otherwise it edits a copy
// of the records and the difference is what gets written.
func (s *sqliteSession) updateCoordination(ctx context.Context, known *uint64, fn func(*CoordinationState) error) error {
	if fn == nil {
		return errors.New("coordination update is required")
	}
	cache := s.store.coordination
	rootID, release, err := s.enterCoordinationFamily(ctx)
	if err != nil {
		return err
	}
	defer release()
	if known != nil {
		if family, root, ok := s.remembered(ctx, true); ok {
			return s.updateRemembered(ctx, *known, family, root, fn)
		}
	}
	// A family this store does not drive is what the database holds, and a
	// store that is gone may have left its last updates in the log.
	if s.store.driver(s, string(rootID)) == nil {
		if err := s.store.recoverLogs(ctx); err != nil {
			return s.mapError(ctx, err)
		}
	}
	var parent []byte
	// committed is the state fn accepted, set once the transaction starts
	// writing it.
	var committed *CoordinationState
	var before map[string]map[string]json.RawMessage
	var changed bool
	var next int64
	var appendedPayloads [][]byte
	err = s.leasedUntracked(ctx, true, func(opCtx context.Context, conn *sql.Conn) error {
		state, family, err := s.loadCoordination(opCtx, conn)
		if err != nil {
			return err
		}
		parent, before = family, state.Records
		if known != nil {
			if state.Revision != *known {
				return ErrCoordinationStale
			}
			state.Records = nil
		} else {
			state.Records = copyRecords(before)
		}
		if err := fn(state); err != nil {
			return err
		}
		if state.ExpectedSequence != nil && *state.ExpectedSequence != state.Sequence {
			return errors.New("checkpoint sequence changed")
		}
		committed = state
		if known != nil {
			if changed, err = checkChanges(state.Changes); err == nil {
				err = writeRecordDelta(opCtx, conn, parent, state.Changes)
			}
		} else {
			changed, err = writeRecordChanges(opCtx, conn, parent, before, state.Records)
		}
		if err != nil {
			return err
		}
		if changed {
			if err := s.requireUndriven(opCtx, conn, parent); err != nil {
				return err
			}
		}
		next, appendedPayloads, err = s.writeRest(opCtx, conn, parent, state)
		return err
	})
	if err != nil {
		if committed != nil {
			// The commit may or may not have landed; the table decides.
			s.invalidateCoord()
			cache.forget(parent)
		}
		return err
	}
	if len(committed.Append) > 0 {
		s.coordMu.Lock()
		s.coord.gen++
		if s.coord.writers == 0 && s.coord.hist.valid && s.coord.hist.seq == committed.Sequence {
			s.coord.hist.pending = append(s.coord.hist.pending, appendedPayloads...)
			s.coord.hist.seq = next
		} else {
			s.coord.hist = historyCache{}
		}
		s.coordMu.Unlock()
	}
	s.remember(parent, next)
	if changed {
		records := committed.Records
		if known != nil {
			// The family's maps belong to the cache; only the changed records move.
			applyRecordChanges(before, committed.Changes)
			records = before
		}
		committed.Revision = cache.replace(parent, records)
	}
	return nil
}

// ErrFamilyDriven reports a change to a family's records made through a
// store handle that does not hold the family's root session while another
// one does. The handle that holds the root answers for the family from
// memory, so the records in the database are not the ones to change.
var ErrFamilyDriven = fmt.Errorf("%w: another store handle drives its family", ErrSessionInUse)

// requireUndriven fails with ErrFamilyDriven when a handle of another store
// holds the root of the family this session's transaction is changing.
func (s *sqliteSession) requireUndriven(ctx context.Context, conn rowQuerier, parent []byte) error {
	var owner []byte
	err := conn.QueryRowContext(ctx, `SELECT owner_token FROM session_leases WHERE session_id = ? AND expires_ns > ?`, parent, time.Now().UnixNano()).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if root := s.store.handle(string(parent)); root != nil && bytes.Equal(root.ownerToken, owner) {
		return nil
	}
	return ErrFamilyDriven
}

// writeRest writes what an update asks for beyond its records: members, pins,
// the transcript identity and the appended messages. It returns the
// transcript's next sequence and the encoded payloads of appended messages.
func (s *sqliteSession) writeRest(ctx context.Context, conn *sql.Conn, parent []byte, state *CoordinationState) (int64, [][]byte, error) {
	if err := registerMembers(ctx, conn, parent, state); err != nil {
		return 0, nil, err
	}
	if err := s.pinArtifacts(ctx, conn, parent, state); err != nil {
		return 0, nil, err
	}
	next := state.Sequence + int64(len(state.Append))
	if len(state.Append) == 0 {
		if state.Transcript != nil {
			return next, nil, writeTranscriptIdentity(ctx, conn, s.id, state.Transcript, next)
		}
		return next, nil, nil
	}
	payloads, err := encodeMessages(state.Append)
	if err != nil {
		return 0, nil, err
	}
	if _, err := insertMessages(ctx, conn, s.id, state.Sequence, payloads); err != nil {
		return 0, nil, err
	}
	if state.Transcript != nil {
		return next, payloads, recordTurnWithIdentity(ctx, conn, s.id, next, state.Transcript, next)
	}
	return next, payloads, recordTurn(ctx, conn, s.id, next, time.Now().UnixNano())
}

// updateRemembered is UpdateCoordinationFrom answered from memory. The
// callback sees what a transaction would have read. Its changes go to the
// family in memory and to the writer, and the update returns without
// touching the database, leaving in Written the wait for the update to be
// safe from a crash. An update that pins artifacts has rows to check and is
// written before it returns; one that only registers members writes the
// registration first and queues the rest. root is the handle on the family's
// root. The caller holds the cache.
func (s *sqliteSession) updateRemembered(ctx context.Context, known uint64, family cachedFamily, root *sqliteSession, fn func(*CoordinationState) error) error {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	if family.revision != known {
		return ErrCoordinationStale
	}
	cache := s.store.coordination
	s.coordMu.Lock()
	parent := s.coord.parent
	s.coordMu.Unlock()
	state := s.rememberedState(family)
	if err := fn(state); err != nil {
		return err
	}
	if state.ExpectedSequence != nil && *state.ExpectedSequence != state.Sequence {
		return errors.New("checkpoint sequence changed")
	}
	changed, err := checkChanges(state.Changes)
	if err != nil {
		return err
	}
	if state.Transcript != nil {
		if err := state.Transcript.validate(); err != nil {
			return err
		}
	}
	// What is volatile changes the family in memory and goes no further.
	kept := keptChanges(state.Changes, state.Volatile)
	next := state.Sequence + int64(len(state.Append))
	if len(state.Pins) == 0 && len(state.Members) > 0 {
		// Registering a session that exists as a member keeps its
		// conversation with the family's. It has a row to check and none
		// that a queued update writes, so it is written by itself, ahead of
		// the records, which go the usual way.
		err := s.store.withTransactionNow(opCtx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
			if err := s.requireLease(opCtx, conn); err != nil {
				return err
			}
			return registerMembers(opCtx, conn, parent, state)
		})
		if err != nil {
			return s.mapError(ctx, err)
		}
	}
	var appendedPayloads [][]byte
	if len(state.Pins) > 0 {
		err := s.leasedUntracked(ctx, true, func(opCtx context.Context, conn *sql.Conn) error {
			if len(state.Changes) > 0 && !bytes.Equal(s.id, parent) {
				if err := root.requireLease(opCtx, conn); err != nil {
					return err
				}
			}
			if err := writeRecordDelta(opCtx, conn, parent, state.Changes); err != nil {
				return err
			}
			_, appendedPayloads, err = s.writeRest(opCtx, conn, parent, state)
			return err
		})
		if err != nil {
			// The commit may or may not have landed; the table decides.
			cache.forget(parent)
			s.invalidateCoord()
			return err
		}
	} else if len(kept) > 0 || len(state.Append) > 0 || state.Transcript != nil {
		update := &queuedUpdate{
			parent: parent, parentToken: root.ownerToken, changes: kept,
			session: s.id, sessionToken: s.ownerToken, sequence: state.Sequence,
			transcript: bindTranscriptIdentity(state.Transcript, next), nowNS: time.Now().UnixNano(),
		}
		if update.appended, err = encodeMessages(state.Append); err != nil {
			return err
		}
		appendedPayloads = update.appended
		if state.Written, err = s.acceptUpdate(ctx, opCtx, update); err != nil {
			return err
		}
	}
	if len(state.Append) > 0 && len(appendedPayloads) == 0 {
		s.coordMu.Lock()
		s.coord.sequence = next
		s.coord.hist = historyCache{}
		s.coordMu.Unlock()
	} else {
		s.advanceCoordHistory(state.Sequence, next, appendedPayloads)
	}
	if changed {
		// The family's maps belong to the cache; only the changed records move.
		applyRecordChanges(family.records, state.Changes)
		state.Revision = cache.replace(parent, family.records)
	}
	return nil
}

// keptChanges returns the changes that are not volatile, nil when none is.
func keptChanges(changes map[string]map[string]json.RawMessage, volatile map[string]map[string]bool) map[string]map[string]json.RawMessage {
	var kept map[string]map[string]json.RawMessage
	for kind, group := range changes {
		passing := volatile[kind]
		for id, value := range group {
			if passing[id] {
				continue
			}
			if len(passing) == 0 {
				// Nothing of this kind is volatile: the group is kept whole.
				if kept == nil {
					kept = make(map[string]map[string]json.RawMessage, len(changes))
				}
				kept[kind] = group
				break
			}
			if kept == nil {
				kept = make(map[string]map[string]json.RawMessage, len(changes))
			}
			if kept[kind] == nil {
				kept[kind] = map[string]json.RawMessage{}
			}
			kept[kind][id] = value
		}
	}
	return kept
}

// checkRecord reports whether value may be stored as the record kind/id.
func checkRecord(kind, id string, value json.RawMessage) error {
	if !json.Valid(value) || kind == "" || id == "" {
		return errors.New("invalid coordination record")
	}
	return nil
}

// checkChanges validates the records a callback named, where a nil payload
// deletes, and reports whether it named any.
func checkChanges(changes map[string]map[string]json.RawMessage) (changed bool, err error) {
	for kind, group := range changes {
		for id, value := range group {
			if value != nil {
				if err := checkRecord(kind, id, value); err != nil {
					return false, err
				}
			}
			changed = true
		}
	}
	return changed, nil
}

func deleteRecord(ctx context.Context, conn *sql.Conn, parent []byte, kind, id string) error {
	_, err := conn.ExecContext(ctx, `DELETE FROM swarm_records WHERE parent_id=? AND kind=? AND id=?`, parent, kind, id)
	return err
}

func putRecord(ctx context.Context, conn *sql.Conn, parent []byte, kind, id string, value json.RawMessage) error {
	// A record that exists is changed where it lies: replacing the row would
	// delete it and its key and insert both again.
	_, err := conn.ExecContext(ctx, `INSERT INTO swarm_records VALUES(?,?,?,?)
		ON CONFLICT(parent_id,kind,id) DO UPDATE SET payload_json = excluded.payload_json`, parent, kind, id, []byte(value))
	return err
}

func writeRecord(ctx context.Context, conn *sql.Conn, parent []byte, kind, id string, value json.RawMessage) error {
	if value == nil {
		return deleteRecord(ctx, conn, parent, kind, id)
	}
	return putRecord(ctx, conn, parent, kind, id, value)
}

// writeRecordDelta writes changes that checkChanges accepted.
func writeRecordDelta(ctx context.Context, conn *sql.Conn, parent []byte, changes map[string]map[string]json.RawMessage) error {
	for kind, group := range changes {
		for id, value := range group {
			if err := writeRecord(ctx, conn, parent, kind, id, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeRecordChanges writes only the records the callback changed: it
// deletes the ones removed and upserts the ones added or altered. A checkpoint
// touches one execution and a few messages, never the family's whole set.
func writeRecordChanges(ctx context.Context, conn *sql.Conn, parent []byte, before, after map[string]map[string]json.RawMessage) (changed bool, err error) {
	for kind, group := range before {
		for id := range group {
			if after[kind][id] == nil {
				if err := deleteRecord(ctx, conn, parent, kind, id); err != nil {
					return false, err
				}
				changed = true
			}
		}
	}
	for kind, group := range after {
		for id, value := range group {
			// An unchanged value came from the table and was checked when
			// it was written.
			if previous, ok := before[kind][id]; ok && bytes.Equal(previous, value) {
				continue
			}
			if err := checkRecord(kind, id, value); err != nil {
				return false, err
			}
			if err := putRecord(ctx, conn, parent, kind, id, value); err != nil {
				return false, err
			}
			changed = true
		}
	}
	return changed, nil
}

// registerMembers pins state.Members, direct children of the parent, to the
// family. Only the parent registers members.
func registerMembers(ctx context.Context, conn *sql.Conn, parent []byte, state *CoordinationState) error {
	if len(state.Members) > 0 && state.ActorID != state.ParentID {
		return errors.New("only the parent can register members")
	}
	for _, id := range state.Members {
		member, err := decodeSessionID(id)
		if err != nil {
			return err
		}
		if err := requireDirectChild(ctx, conn, member, parent, "member"); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO swarm_members VALUES(?,?)`, parent, member); err != nil {
			return err
		}
	}
	return nil
}
