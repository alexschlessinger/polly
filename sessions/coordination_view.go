package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// CoordinationViewStore is a trusted-host display extension. It reads one
// stable root identity without acquiring a lease or loading any transcript.
// It is not a model tool and grants no coordination mutation authority.
type CoordinationViewStore interface {
	ReadCoordinationView(context.Context, string) (*CoordinationState, error)
}

func (s *SQLiteStore) ReadCoordinationView(ctx context.Context, rootID string) (*CoordinationState, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	id, err := decodeSessionID(rootID)
	if err != nil {
		return nil, err
	}
	release, err := s.coordination.holdFamily(ctx, string(id))
	if err != nil {
		return nil, err
	}
	defer release()
	state := &CoordinationState{ActorID: rootID, ParentID: rootID}
	// A family this store drives is the one in memory: the handle on its
	// root says the session is there, and the table may be a checkpoint behind.
	if root := s.handle(string(id)); root != nil && s.driver(root, string(id)) != nil {
		if family, ok := s.coordination.family(id); ok {
			state.Records, state.Revision = copyRecords(family.records), family.revision
			return state, nil
		}
	}
	err = s.withRead(ctx, func(conn *sql.Conn) error {
		var parentID []byte
		var updatedNS, ttlNS int64
		err := conn.QueryRowContext(ctx, "SELECT parent_id, updated_ns, ttl_ns FROM sessions WHERE id = ?", id).Scan(&parentID, &updatedNS, &ttlNS)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionNotFound
		}
		if err != nil {
			return err
		}
		if len(parentID) > 0 {
			return ErrSessionNotFound
		}
		if _, err := s.visibleSession(ctx, conn, id, updatedNS, ttlNS, time.Now().UnixNano()); err != nil {
			return err
		}
		state.Records, state.Revision, err = s.coordination.records(ctx, conn, id, s.drives)
		return err
	})
	if err != nil {
		return nil, err
	}
	state.Records = copyRecords(state.Records)
	return state, nil
}
