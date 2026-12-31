package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SwarmClearer clears the root's transcript, coordination records, publications
// and retained worker sessions in one transaction. Other linked conversations
// and the root identity survive. Close the runtime before calling this method.
// A live worker lease prevents the reset. Session.Clear clears history and
// unpinned transcript artifacts while preserving the swarm.
// Normal retention applies on close. A now-empty automatic root with no plan
// or todos can be deleted then.
type SwarmClearer interface {
	ClearWithSwarm(context.Context) error
}

func (s *sqliteSession) ClearWithSwarm(ctx context.Context) error {
	root, release, err := s.enterCoordinationFamily(ctx)
	if err != nil {
		return err
	}
	defer release()
	if string(root) != string(s.id) {
		return errors.New("only the swarm root can clear its swarm")
	}

	// Closed workers may still have a lease kept for their next invocation.
	if err := s.store.releaseBeforeChange(ctx, func(k *keptLease) bool { return k.root == string(root) }); err != nil {
		return err
	}
	// The family lock excludes coordination updates while the settled write
	// checkpoints prior updates. Discard both caches even on an uncertain commit.
	var changed bool
	err = s.leasedUntracked(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		var busy, invalid bool
		if err := conn.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM swarm_members m WHERE m.parent_id=? AND `+leaseActiveSQL("m.member_id")+`),
			EXISTS (SELECT 1 FROM swarm_members m JOIN sessions ON sessions.id=m.member_id
				WHERE m.parent_id=? AND (sessions.parent_id IS NOT m.parent_id
				OR EXISTS (SELECT 1 FROM sessions child WHERE child.parent_id=sessions.id)))`, root, time.Now().UnixNano(), root).Scan(&busy, &invalid); err != nil {
			return err
		}
		if busy {
			return ErrSessionInUse
		}
		if invalid {
			return errors.New("cannot clear a swarm with nested or detached members")
		}
		changed = true
		for _, q := range []string{
			"DELETE FROM sessions WHERE id IN (SELECT member_id FROM swarm_members WHERE parent_id=?)",
			"DELETE FROM swarm_records WHERE parent_id=?",
			"DELETE FROM swarm_artifacts WHERE parent_id=?",
		} {
			if _, err := conn.ExecContext(ctx, q, root); err != nil {
				return err
			}
		}
		// Clearing the transcript also collects newly unreferenced blobs.
		return s.clearTranscript(ctx, conn)
	})
	if changed {
		s.invalidateCoord()
		s.store.coordination.forget(root)
	}
	if err == nil {
		s.store.incrementalVacuum(ctx)
	}
	return err
}
