package sessions

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

// CoordinationSession is optional. Bare Session and SessionStore clients do
// not need to construct a swarm. Updates are fenced by the caller's lease.
// Managed execution requires this capability on both parent and child handles.
// UpdateCoordination invokes its callback at most once. Records, transcript
// appends, member retention and artifact pins commit together or not at all,
// except that a store answering from memory may register members ahead of the
// rest: a member can then be retained by a family that holds no record of it.
// An error may represent an uncertain commit; callers must inspect durable
// receipts rather than blindly retrying the callback or its external effects.
type CoordinationSession interface {
	ViewIdentity
	ReadCoordination(context.Context) (*CoordinationState, error)
	UpdateCoordination(context.Context, func(*CoordinationState) error) error
	// OpenPublishedArtifact opens an artifact the caller's family published
	// and grants the caller private ownership of its bytes, which then
	// outlive the author and the parent until every owner releases them.
	OpenPublishedArtifact(context.Context, string) (artifacts.Ref, io.ReadCloser, error)
}

// CoordinationState is a transaction-local copy. Runtime records are grouped
// by domain (run, task, member, mail, publication, workflow, execution). The
// store owns identity, atomicity and retention; the runtime owns transitions.
// Callbacks must not call back into the store or retain this value.
type CoordinationState struct {
	ActorID, ParentID string
	Records           map[string]map[string]json.RawMessage
	// Revision identifies the family's records within this store handle: two
	// states with the same nonzero Revision hold the same Records. Zero means
	// the store does not track it. After a successful UpdateCoordination the
	// state passed to the callback carries the committed records' Revision.
	// It and Written are the fields a caller may read once the update returns.
	Revision uint64
	// Written is set by an UpdateCoordinationFrom that returned while a crash
	// of the process could still lose its changes. It returns once one no
	// longer can, or with the reason that will never be so. A store that
	// logs its updates returns from it when the log holds the update, which
	// may be before the database does. Nil means there is nothing to wait
	// for.
	Written func(context.Context) error
	// Changes is how an UpdateCoordinationFrom callback reports its work,
	// kind then id; a nil payload deletes the record. Records is nil there.
	Changes map[string]map[string]json.RawMessage
	// Volatile names records among Changes, kind then id, whose new value
	// says what the caller is doing at the moment and need not outlive the
	// process. A store may keep such a value in memory only: its own readers
	// see it at once, and it is written with the record's next change that
	// is not volatile, if there is one. A store is free to write it anyway.
	Volatile map[string]map[string]bool
	// Append and ExpectedSequence atomically checkpoint generated output and
	// admitted mail with the records containing its delivery receipts.
	Append           []messages.ChatMessage
	ExpectedSequence *int64
	Sequence         int64
	// Transcript binds the resulting conversation to an execution in this
	// transaction. The store fills its Sequence from the committed append.
	Transcript *TranscriptIdentity
	// Pins name artifacts the actor already owns. Publication pins survive
	// retirement of the actor and are collected with the parent.
	Pins []string
	// PinOwner may be a direct child when the parent records that child's
	// publication. A member can only pin its own bytes.
	PinOwner string
	// Members pins child conversations until the parent is removed. TTL
	// sweeps leave a parent with records, and the members it pins, alone
	// until the parent is deleted explicitly.
	Members []string
}

func applySchemaV5(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE TABLE swarm_records (
		 parent_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		 kind TEXT NOT NULL, id TEXT NOT NULL, payload_json BLOB NOT NULL,
		 PRIMARY KEY(parent_id,kind,id)) STRICT`,
		`CREATE TABLE swarm_artifacts (
		 parent_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		 digest BLOB NOT NULL REFERENCES artifact_blobs(digest) ON DELETE CASCADE,
		 PRIMARY KEY(parent_id,digest)) STRICT`,
		`CREATE TABLE swarm_members (
		 parent_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		 member_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		 PRIMARY KEY(parent_id,member_id)) STRICT`,
	)
}

// A session's display parent need not be its coordination parent.
const isSwarmRootSQL = `(sessions.parent_id IS NULL OR EXISTS (SELECT 1 FROM swarm_roots WHERE session_id=sessions.id))`
const familyIDSQL = `CASE WHEN ` + isSwarmRootSQL + ` THEN id ELSE parent_id END`

var errMemberAsRoot = errors.New("a swarm member cannot be a root")

// claimSwarmRoot runs under the exclusive lease. Only an unretained
// conversation may start a family of its own.
func claimSwarmRoot(ctx context.Context, conn *sql.Conn, id []byte) error {
	var member bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM swarm_members WHERE member_id=?)`, id).Scan(&member); err != nil {
		return err
	}
	if member {
		return errMemberAsRoot
	}
	_, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO swarm_roots(session_id)
		SELECT id FROM sessions WHERE id=? AND parent_id IS NOT NULL`, id)
	return err
}

// loadCoordination reads the family state for a session whose lease the
// caller has already confirmed. The caller holds the coordination cache; the
// records it returns belong to the cache and must not be modified.
func (s *sqliteSession) loadCoordination(ctx context.Context, conn *sql.Conn) (*CoordinationState, []byte, error) {
	var parent []byte
	var sequence int64
	err := conn.QueryRowContext(ctx, `SELECT `+familyIDSQL+`,next_sequence FROM sessions WHERE id=?`, s.id).Scan(&parent, &sequence)
	if err != nil {
		return nil, nil, err
	}
	state := &CoordinationState{ActorID: s.ViewID(), ParentID: hex.EncodeToString(parent), Sequence: sequence}
	state.Records, state.Revision, err = s.store.coordination.records(ctx, conn, parent, s.store.drives)
	return state, parent, err
}

// readSwarmRecords loads the family's records grouped by kind, then id.
func readSwarmRecords(ctx context.Context, conn *sql.Conn, parent []byte) (map[string]map[string]json.RawMessage, error) {
	records := map[string]map[string]json.RawMessage{}
	err := queryEach(ctx, conn, `SELECT kind,id,payload_json FROM swarm_records WHERE parent_id=? ORDER BY kind,id`, []any{parent}, func(rows *sql.Rows) error {
		var kind, id string
		var value []byte
		if err := rows.Scan(&kind, &id, &value); err != nil {
			return err
		}
		if records[kind] == nil {
			records[kind] = map[string]json.RawMessage{}
		}
		records[kind][id] = value
		return nil
	})
	return records, err
}

// familyRoot returns this session's immutable family root ID, reading it once
// from the database on first coordination use.
func (s *sqliteSession) familyRoot(ctx context.Context) ([]byte, error) {
	s.coordMu.Lock()
	parent := s.coord.parent
	s.coordMu.Unlock()
	if parent != nil {
		return parent, nil
	}
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT `+familyIDSQL+` FROM sessions WHERE id=?`, s.id).Scan(&parent)
	})
	if err != nil {
		return nil, err
	}
	s.coordMu.Lock()
	if s.coord.parent == nil {
		s.coord.parent = parent
		s.family.Store(new(string(parent)))
	} else {
		parent = s.coord.parent
	}
	s.coordMu.Unlock()
	return parent, nil
}

func (s *sqliteSession) holdFamily(ctx context.Context) ([]byte, func(), error) {
	root, err := s.familyRoot(ctx)
	if err != nil {
		return nil, nil, err
	}
	release, err := s.store.coordination.holdFamily(ctx, string(root))
	if err != nil {
		return nil, nil, err
	}
	return root, release, nil
}

func (s *sqliteSession) enterCoordinationFamily(ctx context.Context) ([]byte, func(), error) {
	s.usedCoord.Store(true)
	if s.closed.Load() {
		return nil, nil, s.closedErr(ctx)
	}
	return s.holdFamily(ctx)
}

func (s *sqliteSession) ReadCoordination(ctx context.Context) (*CoordinationState, error) {
	_, release, err := s.enterCoordinationFamily(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if family, _, ok := s.remembered(ctx, true); ok {
		if err := s.alive(ctx); err != nil {
			return nil, err
		}
		state := s.rememberedState(family)
		state.Records = copyRecords(family.records)
		return state, nil
	}
	state, err := s.reload(ctx)
	if err != nil {
		return nil, err
	}
	state.Records = copyRecords(state.Records)
	return state, nil
}

// reload reads the family through the database and remembers this session's
// row. The caller holds the family lock; the cache owns the records returned.
func (s *sqliteSession) reload(ctx context.Context) (*CoordinationState, error) {
	var state *CoordinationState
	err := s.leasedUntracked(ctx, false, func(ctx context.Context, conn *sql.Conn) (err error) {
		var parent []byte
		state, parent, err = s.loadCoordination(ctx, conn)
		if err == nil {
			s.remember(parent, state.Sequence)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

// rememberedFamily returns the family's records when this session can answer
// from memory: its lease cannot have been taken, the writer is working, and
// this store drives the family. It also returns the handle on the family's
// root. The caller holds the family lock.
func (s *sqliteSession) rememberedFamily() (cachedFamily, *sqliteSession, bool) {
	s.coordMu.Lock()
	parent := s.coord.parent
	s.coordMu.Unlock()
	if parent == nil || !s.leaseFresh() || !s.store.writer.healthy() {
		return cachedFamily{}, nil, false
	}
	root := s.store.driver(s, string(parent))
	if root == nil {
		return cachedFamily{}, nil, false
	}
	family, ok := s.store.coordination.family(parent)
	return family, root, ok
}

// remembered is rememberedFamily for a handle that may not know its row yet:
// one just acquired, or one whose row a transaction has written since. Such a
// handle first reads its root and, when sequence is set, its transcript's
// next sequence, so that a family this store drives is answered from memory
// from the handle's first call on. With sequence set, ok also says the next
// sequence is known. The caller holds the family lock.
func (s *sqliteSession) remembered(ctx context.Context, sequence bool) (cachedFamily, *sqliteSession, bool) {
	if !s.leaseFresh() || !s.store.writer.healthy() {
		return cachedFamily{}, nil, false
	}
	s.coordMu.Lock()
	parent, known, writers := s.coord.parent, s.coord.known, s.coord.writers
	s.coordMu.Unlock()
	if parent == nil || sequence && !known && writers == 0 {
		if parent != nil && s.store.driver(s, string(parent)) == nil {
			return cachedFamily{}, nil, false
		}
		if err := s.learn(ctx); err != nil {
			return cachedFamily{}, nil, false
		}
	}
	family, root, ok := s.rememberedFamily()
	if !ok {
		return cachedFamily{}, nil, false
	}
	if sequence {
		s.coordMu.Lock()
		known = s.coord.known
		s.coordMu.Unlock()
		if !known {
			return cachedFamily{}, nil, false
		}
	}
	return family, root, true
}

// learn reads this session's root and next sequence and remembers them. It
// does not settle: the row is as of the last checkpoint, and the messages
// pending for the session come after it. The caller holds the family lock.
func (s *sqliteSession) learn(ctx context.Context) error {
	start, tail, _ := s.store.writer.pendingTail(s.id, s.ownerToken)
	var parent []byte
	var sequence int64
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT `+familyIDSQL+`,next_sequence FROM sessions WHERE id=?`, s.id).Scan(&parent, &sequence)
	})
	if err != nil {
		return err
	}
	if len(tail) > 0 {
		sequence = max(sequence, start+int64(len(tail)))
	}
	s.remember(parent, sequence)
	return nil
}

// rememberedState is the state loadCoordination would read, without Records.
func (s *sqliteSession) rememberedState(family cachedFamily) *CoordinationState {
	s.coordMu.Lock()
	parent, seq := s.coord.parent, s.coord.sequence
	s.coordMu.Unlock()
	return &CoordinationState{ActorID: s.ViewID(), ParentID: hex.EncodeToString(parent), Sequence: seq, Revision: family.revision}
}

// remember keeps what a transaction just read or wrote of this session's
// row.
func (s *sqliteSession) remember(parent []byte, sequence int64) {
	s.coordMu.Lock()
	s.coord.parent, s.coord.sequence = parent, sequence
	if known := s.family.Load(); known == nil || *known != string(parent) {
		s.family.Store(new(string(parent)))
	}
	// A write in flight on the row may land after this transaction.
	s.coord.known = s.coord.writers == 0
	s.coordMu.Unlock()
}

// CoordinationRevisionSession is optional. It answers whether the family's
// records changed since a state the caller still holds, without copying them.
type CoordinationRevisionSession interface {
	// CoordinationRevision returns the Revision ReadCoordination would.
	CoordinationRevision(context.Context) (uint64, error)
}

func (s *sqliteSession) CoordinationRevision(ctx context.Context) (uint64, error) {
	cache := s.store.coordination
	// The usual answer needs no turn at the family lock: this session's lease
	// is fresh and this store drives the family.
	if parent, _, ok := s.drivenFamily(); ok {
		if revision, ok := cache.peek(parent); ok {
			if err := s.alive(ctx); err != nil {
				return 0, err
			}
			return revision, nil
		}
	}
	_, release, err := s.holdFamily(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	if family, _, ok := s.remembered(ctx, false); ok {
		if err := s.alive(ctx); err != nil {
			return 0, err
		}
		return family.revision, nil
	}
	state, err := s.reload(ctx)
	if err != nil {
		return 0, err
	}
	return state.Revision, nil
}

// requireDirectChild excludes linked conversations that own a separate swarm.
func requireDirectChild(ctx context.Context, conn rowQuerier, child, parent []byte, what string) error {
	var direct bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND parent_id=? AND NOT `+isSwarmRootSQL+`)`, child, parent).Scan(&direct); err != nil {
		return err
	}
	if !direct {
		return errors.New(what + " is not a direct child")
	}
	return nil
}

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
		var root bool
		var updatedNS, ttlNS int64
		err := conn.QueryRowContext(ctx, "SELECT "+isSwarmRootSQL+", updated_ns, ttl_ns FROM sessions WHERE id = ?", id).Scan(&root, &updatedNS, &ttlNS)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrSessionNotFound
		}
		if err != nil {
			return err
		}
		if !root {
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
