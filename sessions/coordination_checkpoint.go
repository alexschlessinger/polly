package sessions

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/alexschlessinger/pollytool/sessions/internal/updatelog"
)

// logLoop writes accepted updates to the log, everything accepted since its
// last write in one frame.
func (w *coordinationWriter) logLoop() {
	defer close(w.logDone)
	for {
		w.mu.Lock()
		updates, first, last := w.unlogged, w.unloggedFirst, w.unloggedLast
		log, closed := w.log, w.closed
		if len(updates) > 0 {
			// The buffer being written is nobody's until the write is over.
			w.unlogged, w.spare = w.spare[:0], nil
		}
		w.mu.Unlock()
		if len(updates) == 0 {
			if closed {
				return
			}
			<-w.wakeLog
			continue
		}
		err := log.Append(first, last, updates)
		w.mu.Lock()
		w.spare = updates[:0]
		if err != nil {
			// A frame cut short hides every frame after it from a reader,
			// so nothing more goes into this log.
			w.logErr = fmt.Errorf("accepted coordination updates were not logged: %w", err)
			w.stopped.Store(true)
			slog.Error("update_log_write_failed", "error", err)
		} else {
			w.logged = last
		}
		announce(&w.loggedMoved)
		w.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// applyLoop runs the checkpoints.
func (w *coordinationWriter) applyLoop() {
	defer close(w.applyDone)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		w.mu.Lock()
		if w.applyErr != nil {
			w.mu.Unlock()
			return
		}
		pending := w.window.last > 0
		wait := checkpointDelay - time.Since(w.since)
		if !pending || !w.closed && w.wanted <= w.applied && w.window.bytes < checkpointBytes && wait > 0 {
			closed := w.closed
			w.mu.Unlock()
			if closed {
				return
			}
			if !pending {
				<-w.wakeApply
				continue
			}
			timer.Reset(wait)
			select {
			case <-w.wakeApply:
			case <-timer.C:
			}
			continue
		}
		window := w.window
		w.applying, w.window = window, newPendingWindow()
		log := w.log
		w.mu.Unlock()
		err := w.apply(window, log)
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			err = w.apply(window, log)
		}
		w.mu.Lock()
		if err != nil {
			w.applyErr = fmt.Errorf("accepted coordination updates were not written: %w", err)
			w.stopped.Store(true)
			slog.Error("coordination_checkpoint_failed", "error", err)
		} else {
			w.applied, w.applying = max(w.applied, window.last), nil
		}
		announce(&w.appliedMoved)
		w.mu.Unlock()
		if err != nil {
			return
		}
		if log != nil {
			log.Release(window.last)
		}
	}
}

// pendingRecord is one record a checkpoint writes; a nil value deletes it.
type pendingRecord struct {
	kind, id string
	value    json.RawMessage
}

// apply writes window to the database, in as many transactions as keep each
// near checkpointRows. It outlives every caller's context: the callers have
// already been told their updates succeeded. Writing a window twice leaves
// the database as writing it once does.
func (w *coordinationWriter) apply(window *pendingWindow, log *updatelog.Log) error {
	type step struct {
		rows  int
		write func(context.Context, *sql.Conn) error
	}
	var steps []step
	for _, family := range window.families {
		total := 0
		for _, group := range family.records {
			total += len(group)
		}
		records := make([]pendingRecord, 0, total)
		for kind, group := range family.records {
			for id, value := range group {
				records = append(records, pendingRecord{kind, id, value})
			}
		}
		for len(records) > 0 {
			chunk := records[:min(len(records), checkpointRows)]
			records = records[len(chunk):]
			steps = append(steps, step{len(chunk), func(ctx context.Context, conn *sql.Conn) error {
				return w.writePendingRecords(ctx, conn, family, chunk)
			}})
		}
	}
	// A session's handle, or a release of its lease, may write what is
	// pending for it in a transaction of its own before or between this
	// checkpoint's, and take it out of the window, so the map is read
	// under mu.
	w.mu.Lock()
	sessions := slices.AppendSeq(make([]*pendingSession, 0, len(window.sessions)), maps.Values(window.sessions))
	w.mu.Unlock()
	for {
		var writing []*pendingSession
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := w.store.withTransactionThen(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
			rows, taken := 0, 0
			for taken < len(steps) && rows < checkpointRows {
				if err := steps[taken].write(ctx, conn); err != nil {
					return err
				}
				rows += steps[taken].rows
				taken++
			}
			steps = steps[taken:]
			if len(steps) == 0 {
				writing, sessions = w.claim(window, sessions, checkpointRows-rows)
				for _, session := range writing {
					lost, err := writePendingSession(ctx, conn, session, true)
					if err != nil {
						return err
					}
					if lost {
						w.lose(session.id, session.token)
					}
				}
			}
			if len(steps) > 0 || len(sessions) > 0 || log == nil {
				return nil
			}
			// The mark tells whoever recovers this log which of its updates
			// the database already holds.
			_, err := conn.ExecContext(ctx, `INSERT INTO update_log_marks(owner, place) VALUES(?, ?)
				ON CONFLICT(owner) DO UPDATE SET place = excluded.place`, log.Owner(), int64(window.last))
			return err
		}, func() {
			// Written, the sessions are no longer pending. A handle that
			// has the turn next must not find them here.
			w.mu.Lock()
			for _, session := range writing {
				delete(window.sessions, string(session.id))
			}
			w.mu.Unlock()
		})
		cancel()
		if err != nil || len(steps) == 0 && len(sessions) == 0 {
			return err
		}
	}
}

// claim returns the next sessions of window, about rows' worth of them, for
// the transaction that asked to write, and the rest. A session its handle
// wrote meanwhile is no longer pending.
func (w *coordinationWriter) claim(window *pendingWindow, sessions []*pendingSession, rows int) (claimed, rest []*pendingSession) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(sessions) > 0 && rows > 0 {
		session := sessions[0]
		sessions = sessions[1:]
		if window.sessions[string(session.id)] != session {
			continue
		}
		claimed = append(claimed, session)
		rows -= len(session.tail) + 2
	}
	return claimed, sessions
}

// writePendingRecords writes records of a family whose root is still leased
// as it was when they were accepted.
func (w *coordinationWriter) writePendingRecords(ctx context.Context, conn *sql.Conn, family *pendingFamily, records []pendingRecord) error {
	_, held, err := leasedSequence(ctx, conn, family.root, family.token)
	if err != nil {
		return err
	}
	if !held {
		// Memory may hold records the database never will.
		w.store.coordination.forget(family.root)
		w.lose(family.root, family.token)
		slog.Warn("coordination_updates_dropped", "family", hex.EncodeToString(family.root), "records", len(records))
		return nil
	}
	for _, record := range records {
		if err := writeRecord(ctx, conn, family.root, record.kind, record.id, record.value); err != nil {
			return err
		}
	}
	return nil
}

func writePendingParts(ctx context.Context, conn *sql.Conn, pending []pendingPart) error {
	for i := range pending {
		if _, err := writePendingSession(ctx, conn, &pending[i].session, false); err != nil {
			return err
		}
	}
	return nil
}

// writePendingSession writes what is pending for one session: its new
// messages and its transcript identity. With fenced set it first checks that
// the session is still leased as it was when they were accepted; a caller
// that passes false has checked the lease in the same transaction. lost
// reports that the fence dropped them: the lease is no longer the session's.
func writePendingSession(ctx context.Context, conn *sql.Conn, session *pendingSession, fenced bool) (lost bool, err error) {
	next, held, err := leasedSequence(ctx, conn, session.id, session.token)
	if err != nil {
		return false, err
	}
	end := session.start + int64(len(session.tail))
	// A transcript at end holds the messages already: a checkpoint that was
	// cut short wrote them.
	if fenced && !held || len(session.tail) > 0 && next != session.start && next != end {
		slog.Warn("coordination_updates_dropped", "session", hex.EncodeToString(session.id), "messages", len(session.tail))
		return fenced && !held, nil
	}
	appended := len(session.tail) > 0 && next == session.start
	if appended {
		if _, err := insertMessages(ctx, conn, session.id, session.start, session.tail); err != nil {
			return false, err
		}
	}
	// The session's row is changed once for the turn and the identity.
	switch {
	case appended && session.transcript != nil:
		err = recordTurnWithIdentity(ctx, conn, session.id, end, session.transcript, session.transcript.Sequence)
	case appended:
		err = recordTurn(ctx, conn, session.id, end, session.nowNS)
	case session.transcript != nil:
		err = writeTranscriptIdentity(ctx, conn, session.id, session.transcript, session.transcript.Sequence)
	}
	if err != nil {
		return false, err
	}
	if session.outcome != "" {
		return false, writeSpawnOutcome(ctx, conn, session.id, session.outcome, session.outcomeNS)
	}
	return false, nil
}
