package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/alexschlessinger/pollytool/sessions/internal/updatelog"
)

func encodeLogUpdate(dst []byte, update *queuedUpdate) ([]byte, error) {
	rec := updatelog.Record{
		Parent:       update.parent,
		ParentToken:  update.parentToken,
		Session:      update.session,
		SessionToken: update.sessionToken,
		Sequence:     update.sequence,
		NowNS:        update.nowNS,
		Appended:     update.appended,
		Outcome:      string(update.outcome),
		Changes:      update.changes,
	}
	if update.transcript != nil {
		rec.Transcript = &updatelog.Transcript{
			Execution:  update.transcript.Execution,
			Generation: update.transcript.Generation,
			Sequence:   update.transcript.Sequence,
			Counts:     update.transcript.Counts,
		}
	}
	return updatelog.AppendRecord(dst, &rec)
}

func decodeLoggedEntry(entry updatelog.Entry) (uint64, queuedUpdate) {
	u := queuedUpdate{
		parent:       entry.Parent,
		parentToken:  entry.ParentToken,
		session:      entry.Session,
		sessionToken: entry.SessionToken,
		sequence:     entry.Sequence,
		nowNS:        entry.NowNS,
		appended:     entry.Appended,
		outcome:      ReportStatus(entry.Outcome),
		changes:      entry.Changes,
	}
	if entry.Transcript != nil {
		u.transcript = &TranscriptIdentity{
			Execution:  entry.Transcript.Execution,
			Generation: entry.Transcript.Generation,
			Sequence:   entry.Transcript.Sequence,
			Counts:     entry.Transcript.Counts,
		}
	}
	return entry.Place, u
}

// applyLoggedSession writes one update's transcript part as its owner would
// have, when the session's lease is still the one the update was accepted
// under and the transcript is where the update left it.
func applyLoggedSession(ctx context.Context, conn *sql.Conn, update *queuedUpdate) error {
	if len(update.appended) == 0 && update.transcript == nil && update.outcome == "" {
		return nil
	}
	next, held, err := leasedSequence(ctx, conn, update.session, update.sessionToken)
	if err != nil || !held {
		return err
	}
	if update.outcome != "" {
		if err := writeSpawnOutcome(ctx, conn, update.session, update.outcome, update.nowNS); err != nil {
			return err
		}
	}
	// A transcript past the update already holds it; one short of it lost an
	// earlier update, and neither messages nor transcript identity may jump
	// backward or past what the table actually stores.
	if next != update.sequence {
		return nil
	}
	end := update.sequence + int64(len(update.appended))
	if len(update.appended) == 0 {
		if update.transcript != nil {
			return writeTranscriptIdentity(ctx, conn, update.session, update.transcript, end)
		}
		return nil
	}
	if _, err := insertMessages(ctx, conn, update.session, update.sequence, update.appended); err != nil {
		return err
	}
	if update.transcript != nil {
		return recordTurnWithIdentity(ctx, conn, update.session, end, update.transcript, end)
	}
	return recordTurn(ctx, conn, update.session, end, update.nowNS)
}

// leasedSequence reads a session's next sequence and whether its lease is
// still the one token names.
func leasedSequence(ctx context.Context, conn rowQuerier, id, token []byte) (next int64, held bool, err error) {
	var owner []byte
	err = conn.QueryRowContext(ctx, `SELECT s.next_sequence, l.owner_token FROM sessions s
		LEFT JOIN session_leases l ON l.session_id = s.id WHERE s.id = ?`, id).Scan(&next, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return next, bytes.Equal(owner, token), err
}

// errRecoverLogs is tryAcquire's request to recover the update log before it
// takes a lease its holder let run out.
var errRecoverLogs = errors.New("recover the update log first")

// recoverLogs writes to the database what owners that are gone left in the
// update log, and removes their files. An update's records are written only
// while the family's root is still leased as it was when the update was
// accepted, and its transcript part only while its session is: a lease taken
// since means someone has gone on from what the database held.
func (s *SQLiteStore) recoverLogs(ctx context.Context) error {
	s.dbMu.RLock()
	mode, dir := s.mode, updatelog.Dir(s.path)
	s.dbMu.RUnlock()
	if mode != ModeDisk {
		return nil
	}
	owners, err := updatelog.ScanOwners(dir, s.writer.owner())
	if err != nil {
		return err
	}
	recovered := false
	for owner, hasLogs := range owners {
		id, err := hex.DecodeString(owner)
		if err != nil {
			continue
		}
		wrote, err := s.recoverOwner(ctx, dir, id, hasLogs)
		if err != nil {
			return fmt.Errorf("recover update log of %s: %w", owner, err)
		}
		recovered = recovered || wrote
	}
	if recovered {
		s.coordination.clearUndriven(s.drives)
	}
	return nil
}

// abandonedFiles checks the owner's liveness while SQLite excludes other
// recoverers. Release the file lock before doing any SQL, even on failure.
// Otherwise a second store can enter after rollback, mistake our lock for
// a live writer and take the expired lease without replaying its messages.
func abandonedFiles(dir string, owner []byte, hasLogs bool) (files []string, claimed bool, err error) {
	lockPath := updatelog.LockPath(dir, owner)
	flags := os.O_RDWR
	if hasLogs {
		flags |= os.O_CREATE
	}
	lock, err := os.OpenFile(lockPath, flags, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() {
		err = errors.Join(err, lock.Close())
		if claimed && len(files) == 0 && err == nil {
			// Only empty owners can still be starting up. Retire their
			// stale lock now, never during a later cleanup pass.
			err = updatelog.RemoveIfPresent(lockPath)
		}
	}()
	if held, err := updatelog.TryLock(lock); err != nil || !held {
		return nil, false, err
	}
	// A clean close can unlink this path before we lock it.
	if same, err := updatelog.SameFilePath(lock, lockPath); err != nil || !same {
		return nil, false, err
	}
	files, err = updatelog.OwnerFiles(dir, owner)
	return files, err == nil, err
}

// recoverOwner recovers one owner's files if the owner is gone, and reports
// whether it wrote anything to the database.
func (s *SQLiteStore) recoverOwner(ctx context.Context, dir string, owner []byte, hasLogs bool) (wrote bool, err error) {
	const forget = `DELETE FROM update_log_marks WHERE owner = ?`
	var replayed []string
	err = s.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		files, claimed, err := abandonedFiles(dir, owner, hasLogs)
		if err != nil || !claimed {
			return err
		}
		if len(files) == 0 {
			_, err = conn.ExecContext(ctx, forget, owner)
			return err
		}
		var entries []updatelog.Entry
		for _, path := range files {
			data, err := os.ReadFile(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			named, read, err := updatelog.ReadFile(data)
			if err != nil || !bytes.Equal(named, owner) {
				// Leave unknown formats for a store that can read them.
				slog.Warn("update_log_left_unread", "file", path, "error", err)
				return nil
			}
			entries = append(entries, read...)
		}
		replayed = files
		var last uint64
		if len(entries) > 0 {
			last = entries[len(entries)-1].Place
		}
		var mark uint64
		err = conn.QueryRowContext(ctx, `SELECT place FROM update_log_marks WHERE owner = ?`, owner).Scan(&mark)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		roots := map[string]bool{}
		for i := range entries {
			place, update := decodeLoggedEntry(entries[i])
			if place <= mark {
				continue
			}
			wrote = true
			if len(update.changes) > 0 {
				held, known := roots[string(update.parent)+string(update.parentToken)]
				if !known {
					if _, held, err = leasedSequence(ctx, conn, update.parent, update.parentToken); err != nil {
						return err
					}
					roots[string(update.parent)+string(update.parentToken)] = held
				}
				if held {
					if _, err := checkChanges(update.changes); err != nil {
						return err
					}
					if err := writeRecordDelta(ctx, conn, update.parent, update.changes); err != nil {
						return err
					}
				}
			}
			if err := applyLoggedSession(ctx, conn, &update); err != nil {
				return err
			}
		}
		// The mark outlives the files: a recovery that stops before it
		// removes them finds nothing left to write the next time.
		_, err = conn.ExecContext(ctx, `INSERT INTO update_log_marks(owner, place) VALUES(?, ?)
			ON CONFLICT(owner) DO UPDATE SET place = max(place, excluded.place)`, owner, int64(last))
		return err
	})
	if err != nil || len(replayed) == 0 {
		return false, err
	}
	// Replay has committed. Serialize cleanup with the next scan so it
	// sees either the log and its mark or neither. If another store got
	// here first, the mark prevented duplicate replay and removal is safe.
	err = s.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		for _, path := range replayed {
			if err := updatelog.RemoveIfPresent(path); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, forget, owner); err != nil {
			return err
		}
		return updatelog.RemoveIfPresent(updatelog.LockPath(dir, owner))
	})
	return wrote, err
}
