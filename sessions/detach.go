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
	if err := s.releaseBeforeChange(ctx, func(k *keptLease) bool { return bytes.Equal(k.id, child) }); err != nil {
		return err
	}
	var recovered []byte
	for {
		err := s.withWrite(ctx, func(conn *sql.Conn) error {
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
			now := time.Now().UnixNano()
			// A crashed writer may have extended the session lifetime in
			// its log. Recover before checking expiry, then recheck the link
			// and the exact writer token in case another writer intervened.
			if s.mode == ModeDisk {
				var token []byte
				err := conn.QueryRowContext(ctx, "SELECT owner_token FROM session_leases WHERE session_id=? AND expires_ns<=?", child, now).Scan(&token)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err == nil && !bytes.Equal(token, recovered) {
					recovered = token
					return errRecoverLogs
				}
			}
			busy, err := s.visibleSession(ctx, conn, child, snap.updatedNS, snap.ttlNS, now)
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
			if retained || md.SwarmID != "" || md.ExecutionContext != "" || md.SpawnCallID != "" {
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
		if !errors.Is(err, errRecoverLogs) {
			return err
		}
		if err := s.recoverLogs(ctx); err != nil {
			return err
		}
	}
}

// Once removed from the kept set, leases must finish releasing even if the
// caller cancels. Otherwise a retry sees our own lease as a busy session.
// Only the release gets a separate deadline, never the requested mutation.
func (s *SQLiteStore) releaseBeforeChange(ctx context.Context, match func(*keptLease) bool) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.releaseKept(drain, match); err != nil {
		return err
	}
	return context.Cause(ctx)
}
