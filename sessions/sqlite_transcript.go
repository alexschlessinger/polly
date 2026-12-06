package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
)

// TranscriptIdentity binds a saved conversation boundary to the execution
// that wrote it. Sequence prevents unrelated appends from inheriting the
// binding; execution and generation fence follow-ups and resumed work. Counts
// is the execution's own note of how far it had come at the boundary, which
// the store keeps with the binding and never reads.
type TranscriptIdentity struct {
	Execution  string `json:"execution"`
	Generation int    `json:"generation"`
	Sequence   int64  `json:"sequence"`
	Counts     string `json:"counts,omitempty"`
}

func (i *TranscriptIdentity) validate() error {
	if i.Execution == "" || i.Generation <= 0 {
		return errors.New("invalid transcript execution identity")
	}
	return nil
}

// writeTranscriptIdentity binds the session's conversation, as it ends at
// sequence, to identity; nil removes the binding. The binding is one key of
// the stored settings, which SQLite replaces where it sits: nothing else in
// them is read, decoded or written.
func writeTranscriptIdentity(ctx context.Context, conn *sql.Conn, id []byte, identity *TranscriptIdentity, sequence int64) error {
	return writeIdentity(ctx, conn, id, identity, sequence, nil)
}

// recordTurnWithIdentity is recordTurn and writeTranscriptIdentity for a
// session that got both, in the one change to its row.
func recordTurnWithIdentity(ctx context.Context, conn *sql.Conn, id []byte, next int64, identity *TranscriptIdentity, sequence int64) error {
	return writeIdentity(ctx, conn, id, identity, sequence, &next)
}

// writeIdentity is writeTranscriptIdentity, and with turn set also recordTurn
// for messages that left the transcript's next sequence at turn.
func writeIdentity(ctx context.Context, conn *sql.Conn, id []byte, identity *TranscriptIdentity, sequence int64, turn *int64) error {
	set, args := "", []any{}
	if turn != nil {
		set, args = "next_sequence = ?, has_turn = 1, ", append(args, *turn)
	}
	change := "json_remove(CAST(settings_json AS TEXT), '$.transcript')"
	if identity != nil {
		if err := identity.validate(); err != nil {
			return err
		}
		bound := *identity
		bound.Sequence = sequence
		data, err := json.Marshal(bound)
		if err != nil {
			return err
		}
		change, args = "json_set(CAST(settings_json AS TEXT), '$.transcript', json(?))", append(args, string(data))
	}
	n, err := execAffected(ctx, conn, "UPDATE sessions SET "+set+"settings_json = CAST("+change+" AS BLOB), "+touchSQL+" WHERE id = ?",
		append(args, time.Now().UnixNano(), id)...)
	if err == nil && n == 0 {
		err = sql.ErrNoRows
	}
	return err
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

func (s *sqliteSession) advanceCoordHistory(seq, next int64, appended [][]byte) {
	s.coordMu.Lock()
	s.coord.sequence = next
	if len(appended) > 0 {
		if s.coord.hist.valid && s.coord.hist.seq == seq {
			s.coord.hist.pending = append(s.coord.hist.pending, appended...)
			s.coord.hist.seq = next
		} else {
			s.coord.hist = historyCache{}
		}
	}
	s.coordMu.Unlock()
}

// maxResetAttempts is how many times a read of a session's row and of what is
// pending for it starts over because a Clear or Reset came between the two.
const maxResetAttempts = 4

func (s *sqliteSession) GetHistory(ctx context.Context) ([]messages.ChatMessage, error) {
	return s.readHistory(ctx, true)
}

// HistorySnapshot returns a full-slice-clipped, read-only view of the session's
// decoded history without deep-cloning immutable messages. Callers must not
// mutate the returned slice or any nested containers inside its elements.
func (s *sqliteSession) HistorySnapshot(ctx context.Context) ([]messages.ChatMessage, error) {
	return s.readHistory(ctx, false)
}

func (s *sqliteSession) readHistory(ctx context.Context, clone bool) ([]messages.ChatMessage, error) {
	if history, ok, err := s.cachedHistory(ctx, clone); ok || err != nil {
		return history, err
	}
	var payloads [][]byte
	var coordGen uint64
	var resetChanged bool
	for attempt := range maxResetAttempts {
		s.coordMu.Lock()
		coordGen = s.coord.gen
		s.coordMu.Unlock()
		// What is pending is read first: a checkpoint that lands between the two
		// reads moves messages into the table, never out of both.
		start, tail, resetBefore := s.store.writer.pendingTail(s.id, s.ownerToken)
		resetChanged = false
		err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
			next, err := nextSequence(ctx, conn, s.id)
			if err != nil {
				return err
			}
			if attempt < maxResetAttempts-1 && s.store.writer.resetGen(s.id) != resetBefore {
				resetChanged = true
				return nil
			}
			payloads, err = readHistoryPayloads(ctx, conn, s.id, next)
			return err
		})
		if err != nil {
			return nil, err
		}
		if resetChanged || s.store.writer.resetGen(s.id) != resetBefore {
			resetChanged = true
			if attempt < maxResetAttempts-1 {
				continue
			}
			// Every attempt overlapped a concurrent Clear; return the consistent
			// SQLite snapshot read on the final attempt without grafting the
			// stale pre-reset tail.
			break
		}
		if stored := int64(len(payloads)); stored < start+int64(len(tail)) {
			if stored < start {
				return nil, fmt.Errorf("session message sequence is corrupt: read %d messages, pending ones start at %d", stored, start)
			}
			payloads = append(payloads, tail[stored-start:]...)
		}
		break
	}
	// Decoding is the larger part of the cost and needs no connection.
	history, err := decodeHistory(payloads)
	if err != nil {
		return nil, err
	}
	if !resetChanged && s.canCacheHistory() {
		cached := history
		if clone {
			cached = cloneHistory(history)
		}
		s.coordMu.Lock()
		if s.coord.writers == 0 && s.coord.gen == coordGen && (!s.coord.known || s.coord.sequence == int64(len(history))) {
			s.coord.hist = historyCache{valid: true, seq: int64(len(history)), msgs: cached}
		}
		s.coordMu.Unlock()
	}
	if !clone {
		return history[:len(history):len(history)], nil
	}
	return history, nil
}

// cachedHistory answers GetHistory or HistorySnapshot from the session's
// in-memory decoded cache while this handle holds a fresh exclusive lease,
// decoding only newly appended payloads since the previous read.
func (s *sqliteSession) cachedHistory(ctx context.Context, clone bool) ([]messages.ChatMessage, bool, error) {
	if !s.canCacheHistory() {
		return nil, false, nil
	}
	if err := s.alive(ctx); err != nil {
		return nil, false, err
	}
	s.coordMu.Lock()
	if s.coord.writers != 0 || !s.coord.hist.valid || (s.coord.known && s.coord.hist.seq != s.coord.sequence) {
		s.coordMu.Unlock()
		return nil, false, nil
	}
	gen := s.coord.gen
	baseLen := len(s.coord.hist.msgs)
	if len(s.coord.hist.pending) == 0 {
		snap := s.coord.hist.msgs[:baseLen:baseLen]
		s.coordMu.Unlock()
		if !clone {
			return snap, true, nil
		}
		return cloneHistory(snap), true, nil
	}
	pending := slices.Clone(s.coord.hist.pending)
	s.coordMu.Unlock()

	decoded, err := decodeHistory(pending)
	if err != nil {
		return nil, false, err
	}
	s.coordMu.Lock()
	if s.coord.writers != 0 || s.coord.gen != gen || !s.coord.hist.valid || len(s.coord.hist.msgs) != baseLen || len(s.coord.hist.pending) < len(pending) {
		s.coordMu.Unlock()
		return nil, false, nil
	}
	// Concurrent readers hold snap[:baseLen:baseLen], so appending past baseLen
	// grows geometrically without racing on shared elements.
	s.coord.hist.msgs = append(s.coord.hist.msgs, decoded...)
	rem := s.coord.hist.pending[len(pending):]
	if len(rem) == 0 {
		s.coord.hist.pending = nil
	} else {
		s.coord.hist.pending = slices.Clone(rem)
	}
	if len(s.coord.hist.pending) == 0 && (!s.coord.known || s.coord.hist.seq == s.coord.sequence) {
		snap := s.coord.hist.msgs[:len(s.coord.hist.msgs):len(s.coord.hist.msgs)]
		s.coordMu.Unlock()
		if !clone {
			return snap, true, nil
		}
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
	payloads, err := encodeMessages(messagesToAdd)
	if err != nil {
		return err
	}
	nowNS := time.Now().UTC().UnixNano()
	var prevSeq, newSeq int64
	return s.leasedAppend(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		prevSeq, err = nextSequence(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if newSeq, err = insertMessages(ctx, conn, s.id, prevSeq, payloads); err != nil {
			return err
		}
		return recordTurn(ctx, conn, s.id, newSeq, nowNS)
	}, func(commitErr error, soleWriter bool) {
		if commitErr != nil || !soleWriter {
			s.coord.known = false
			s.coord.gen++
			s.coord.hist = historyCache{}
			return
		}
		if s.coord.hist.valid && s.coord.hist.seq == prevSeq {
			s.coord.hist.pending = append(s.coord.hist.pending, payloads...)
			s.coord.hist.seq = newSeq
		} else {
			s.coord.hist = historyCache{}
		}
	})
}

// readHistoryPayloads reads a transcript's encoded messages, in order. A
// caller that decodes them after letting go of the connection keeps the
// connection only for the read.
func readHistoryPayloads(ctx context.Context, conn *sql.Conn, id []byte, next int64) ([][]byte, error) {
	var payloads [][]byte
	if next > 0 {
		payloads = make([][]byte, 0, min(int(next), 4096))
	}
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
