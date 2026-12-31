package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// DetachFromParent makes a linked conversation a root, optionally renaming
// it in the same transaction. Both IDs must still identify the link the
// caller saw. Its transcript, artifacts, settings and children stay with it.
// It takes no coordination records or publications from its former parent.
// Close the conversation first. A retained member cannot be detached.
func (s *SQLiteStore) DetachFromParent(ctx context.Context, id, parentID, newName string) error {
	child, err := decodeSessionID(id)
	if err != nil {
		return err
	}
	parent, err := decodeSessionID(parentID)
	if err != nil {
		return err
	}
	if newName != "" {
		if err := validateSessionName(newName); err != nil {
			return err
		}
	}
	if err := s.ensureOpen(); err != nil {
		return err
	}
	// Like acquiring a fresh lease, settle pending writes and recover a
	// previous writer before fencing its lease. No open handle can retain
	// a cached coordination parent after this transition.
	s.yieldKept(ctx, child)
	if err := s.recoverLogs(ctx); err != nil {
		return err
	}
	return s.withWrite(ctx, func(conn *sql.Conn) error {
		snap, md, err := loadMetadata(ctx, conn, child)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionNotFound
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(snap.parentID, parent) {
			return ErrSessionNotFound
		}
		busy, err := s.visibleSession(ctx, conn, child, snap.updatedNS, snap.ttlNS, time.Now().UnixNano())
		if err != nil {
			return err
		}
		if busy {
			return ErrSessionInUse
		}
		var retained bool
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM swarm_members WHERE member_id=?)", child).Scan(&retained); err != nil {
			return err
		}
		if retained || md.SwarmID != "" || md.SpawnCallID != "" {
			return errors.New("cannot detach a worker session")
		}
		if newName != "" && newName != snap.name {
			if _, err := sessionIDByName(ctx, conn, newName); err == nil {
				return ErrSessionExists
			} else if !errors.Is(err, ErrSessionNotFound) {
				return err
			}
			md.Name = newName
		}
		md.Parent = ""
		data, err := json.Marshal(md)
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "DELETE FROM session_leases WHERE session_id=?", child); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, "UPDATE sessions SET parent_id=NULL,name=?,settings_json=? WHERE id=?", md.Name, data, child)
		return err
	})
}
