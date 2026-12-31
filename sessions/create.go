package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrSessionExists reports that Create found a session with the name.
var ErrSessionExists = errors.New("session already exists")

// SessionCreator is optional. Create is Acquire for a session that must not
// exist yet, and stores it as the caller wants it to start in the transaction
// that creates it. configure, when given, edits the metadata the session
// starts with, the store's defaults, and may give it a title; the store sets
// the name, the parent and the times after it. It may run more than once and
// must not call the store. With AcquireOptions.Member the same transaction
// makes the session a member of its parent's family.
type SessionCreator interface {
	Create(ctx context.Context, name string, options AcquireOptions, configure func(*Metadata)) (Session, error)
}

func (s *SQLiteStore) Create(ctx context.Context, name string, options AcquireOptions, configure func(*Metadata)) (Session, error) {
	if options.ExistingOnly || options.ExpectedID != "" {
		return nil, errors.New("a session to create cannot be an existing one")
	}
	if options.Member && options.Parent == "" {
		return nil, errors.New("a member needs a parent")
	}
	options.create, options.configure = true, configure
	return s.Acquire(ctx, name, options)
}

// configureNew applies a Create's configure to the metadata of the session
// being created and checks what it left.
func configureNew(metadata *Metadata, configure func(*Metadata)) error {
	if configure == nil {
		return nil
	}
	configure(metadata)
	metadata.Transcript = nil
	if metadata.TTL < 0 {
		return fmt.Errorf("session TTL cannot be negative")
	}
	if metadata.Title == "" {
		metadata.TitleSource = ""
		return nil
	}
	title, err := validateTitle(metadata.Title, metadata.TitleSource)
	if err != nil {
		return err
	}
	metadata.Title = title
	return nil
}

// createdSession is what createSession wrote of a new session's row: its id,
// the root of its family, which is its parent or itself, and its
// transcript's next sequence.
type createdSession struct {
	id, root []byte
	sequence int64
}

type preparedSessionRow struct {
	id           []byte
	retention    string
	ttlNS        int64
	ttlExplicit  int
	settings     []byte
	systemPrompt string
}

func (s *SQLiteStore) prepareSessionRow(name string, options AcquireOptions, now time.Time) (preparedSessionRow, error) {
	id, err := randomBytes(16)
	if err != nil {
		return preparedSessionRow{}, err
	}
	metadata := cloneMetadata(s.defaults)
	if err := configureNew(metadata, options.configure); err != nil {
		return preparedSessionRow{}, err
	}
	metadata.Name = name
	metadata.Created = now
	metadata.LastUsed = now
	retention := retentionNamed
	if options.Auto {
		retention = retentionAuto
	}
	ttlExplicit := 0
	if metadata.TTL > 0 {
		ttlExplicit = 1
	} else if options.Auto {
		metadata.TTL = s.autoTTL
	}
	// The parent link is by id; the name in the settings is what the
	// session remembers of a parent that is later deleted.
	metadata.Parent = options.Parent
	settings, err := json.Marshal(metadata)
	if err != nil {
		return preparedSessionRow{}, fmt.Errorf("encode default session metadata: %w", err)
	}
	return preparedSessionRow{
		id:           id,
		retention:    retention,
		ttlNS:        int64(metadata.TTL),
		ttlExplicit:  ttlExplicit,
		settings:     settings,
		systemPrompt: metadata.SystemPrompt,
	}, nil
}

func insertSessionRow(ctx context.Context, conn *sql.Conn, row preparedSessionRow, name string, parentID []byte, nowNS int64) (int64, error) {
	initialNext := int64(0)
	if row.systemPrompt != "" {
		initialNext = 1
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO sessions
		(id,name,retention,created_ns,updated_ns,ttl_ns,ttl_explicit,settings_json,next_sequence,parent_id)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		row.id, name, row.retention, nowNS, nowNS, row.ttlNS, row.ttlExplicit, row.settings, initialNext, parentID); err != nil {
		return 0, err
	}
	return seedSystemPrompt(ctx, conn, row.id, row.systemPrompt)
}

// createSession inserts the session name with the store's default settings,
// its transcript seeded with the default system prompt, and returns what it
// wrote.
func (s *SQLiteStore) createSession(ctx context.Context, conn *sql.Conn, name string, options AcquireOptions, now time.Time) (*createdSession, error) {
	row, err := s.prepareSessionRow(name, options, now)
	if err != nil {
		return nil, err
	}
	var parentID []byte
	if options.Parent != "" {
		if parentID, err = sessionIDByName(ctx, conn, options.Parent); err != nil {
			return nil, fmt.Errorf("parent %q: %w", options.Parent, err)
		}
	}
	next, err := insertSessionRow(ctx, conn, row, name, parentID, now.UnixNano())
	if err != nil {
		return nil, err
	}
	created := &createdSession{id: row.id, root: row.id, sequence: next}
	if parentID != nil && !options.SwarmRoot {
		created.root = parentID
	}
	return created, nil
}

// createBatchLimit bounds how many concurrent member creations share one
// SQLite transaction.
const createBatchLimit = 64

type createBatchItem struct {
	ctx     context.Context
	name    string
	options AcquireOptions
	owner   []byte

	id      []byte
	created *createdSession
	expiry  int64
	err     error
	turn    chan bool
}

// tryCreateMemberBatched batches concurrent member session creations into one
// BEGIN IMMEDIATE transaction with leader handoff, so each caller returns once
// its own batch commits rather than waiting behind later waves.
func (s *SQLiteStore) tryCreateMemberBatched(ctx context.Context, name string, options AcquireOptions, owner []byte) ([]byte, *createdSession, int64, error) {
	item := &createBatchItem{ctx: ctx, name: name, options: options, owner: owner}
	s.createMu.Lock()
	if s.createLed {
		item.turn = make(chan bool, 1)
		s.createWaiting = append(s.createWaiting, item)
		s.createMu.Unlock()
		var done bool
		select {
		case done = <-item.turn:
		case <-ctx.Done():
			// Still waiting: step out of the line. An item a leader already
			// took, or one named the next leader, has to see its turn through.
			s.createMu.Lock()
			if at := slices.Index(s.createWaiting, item); at >= 0 {
				s.createWaiting = slices.Delete(s.createWaiting, at, at+1)
				s.createMu.Unlock()
				return nil, nil, 0, context.Cause(ctx)
			}
			s.createMu.Unlock()
			done = <-item.turn
		}
		if done {
			return item.id, item.created, item.expiry, item.err
		}
	} else {
		s.createLed = true
		s.createMu.Unlock()
	}

	batch := make([]*createBatchItem, 1, createBatchLimit)
	batch[0] = item
	s.createMu.Lock()
	if take := min(len(s.createWaiting), createBatchLimit-1); take > 0 {
		batch = append(batch, s.createWaiting[:take]...)
		if s.createWaiting = s.createWaiting[take:]; len(s.createWaiting) == 0 {
			s.createWaiting = nil
		}
	}
	s.createMu.Unlock()

	defer func() {
		s.createMu.Lock()
		if len(s.createWaiting) == 0 {
			s.createLed = false
			s.createMu.Unlock()
			return
		}
		heir := s.createWaiting[0]
		if s.createWaiting = s.createWaiting[1:]; len(s.createWaiting) == 0 {
			s.createWaiting = nil
		}
		s.createMu.Unlock()
		heir.turn <- false
	}()

	s.runCreateMemberBatch(batch)
	for _, follower := range batch[1:] {
		follower.turn <- true
	}
	return item.id, item.created, item.expiry, item.err
}

type preparedMemberRow struct {
	item *createBatchItem
	row  preparedSessionRow
}

func (s *SQLiteStore) runCreateMemberBatch(batch []*createBatchItem) {
	now, expiresNS := leaseWindow()
	nowNS := now.UnixNano()
	prepared := make([]preparedMemberRow, 0, len(batch))
	for _, it := range batch {
		if err := it.ctx.Err(); err != nil {
			it.err = context.Cause(it.ctx)
			continue
		}
		row, err := s.prepareSessionRow(it.name, it.options, now)
		if err != nil {
			it.err = err
			continue
		}
		prepared = append(prepared, preparedMemberRow{item: it, row: row})
	}
	if len(prepared) == 0 {
		return
	}
	// A shared transaction is no single caller's to cancel, but it is held to
	// the time any one of them would have waited for a lease.
	txCtx, cancelTx := context.WithTimeout(s.ctx, leaseAcquireTimeout)
	defer cancelTx()
	if len(prepared) == 1 {
		txCtx = prepared[0].item.ctx
	}
	type parentVerification struct {
		id  []byte
		err error
	}
	txErr := s.withTransactionNow(txCtx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		parents := make(map[string]parentVerification, 1)
		for i := range prepared {
			entry := &prepared[i]
			it := entry.item
			if err := it.ctx.Err(); err != nil {
				it.err = context.Cause(it.ctx)
				continue
			}
			var storedID []byte
			var retention string
			var updatedNS, ttlNS int64
			var ttlExplicit int
			err := conn.QueryRowContext(txCtx,
				"SELECT id, retention, updated_ns, ttl_ns, ttl_explicit FROM sessions WHERE name = ?", it.name).
				Scan(&storedID, &retention, &updatedNS, &ttlNS, &ttlExplicit)
			if err == nil && expiredAt(updatedNS, s.effectiveTTL(retention, ttlExplicit, ttlNS), nowNS) {
				retired, deleteErr := deleteSessions(txCtx, conn, "id = ? AND NOT "+retainedSQL, storedID, nowNS)
				if deleteErr != nil {
					return deleteErr
				}
				if retired {
					err = sql.ErrNoRows
				}
			}
			if err == nil {
				it.err = fmt.Errorf("%w: %s", ErrSessionExists, it.name)
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			parentName := it.options.Parent
			pv, cached := parents[parentName]
			if !cached {
				parentID, pErr := sessionIDByName(txCtx, conn, parentName)
				if pErr != nil {
					if errors.Is(pErr, ErrSessionNotFound) {
						pv = parentVerification{err: fmt.Errorf("parent %q: %w", parentName, pErr)}
					} else {
						return fmt.Errorf("parent %q: %w", parentName, pErr)
					}
				} else if vErr, fatal := s.verifyMemberParent(txCtx, conn, parentID); fatal {
					return fmt.Errorf("parent %q: %w", parentName, vErr)
				} else if vErr != nil {
					pv = parentVerification{err: fmt.Errorf("parent %q: %w", parentName, vErr)}
				} else {
					pv = parentVerification{id: parentID}
				}
				parents[parentName] = pv
			}
			if pv.err != nil {
				it.err = pv.err
				continue
			}
			next, err := insertSessionRow(txCtx, conn, entry.row, it.name, pv.id, nowNS)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(txCtx, `INSERT INTO swarm_members VALUES(?,?)`, pv.id, entry.row.id); err != nil {
				return err
			}
			if _, err := conn.ExecContext(txCtx, `
				INSERT INTO session_leases(session_id,owner_token,heartbeat_ns,expires_ns)
				VALUES(?,?,?,?)`, entry.row.id, it.owner, nowNS, expiresNS); err != nil {
				return err
			}
			it.id = entry.row.id
			it.created = &createdSession{id: entry.row.id, root: pv.id, sequence: next}
			it.expiry = expiresNS
		}
		return nil
	})
	if txErr != nil {
		for i := range prepared {
			it := prepared[i].item
			if it.err == nil {
				it.id = nil
				it.created = nil
				it.err = txErr
			}
		}
	}
}

// verifyMemberParent validates that parent is a root session leased by this
// store. fatal distinguishes database errors (which abort the batch
// transaction) from application rejections (which fail only matching items).
func (s *SQLiteStore) verifyMemberParent(ctx context.Context, conn *sql.Conn, parent []byte) (err error, fatal bool) {
	root := s.handle(string(parent))
	if root == nil {
		return errors.New("a member's parent must be open in the store that creates it"), false
	}
	if _, held, err := leasedSequence(ctx, conn, parent, root.ownerToken); err != nil {
		return err, true
	} else if !held {
		return ErrSessionLeaseLost, false
	}
	var nested bool
	if err := conn.QueryRowContext(ctx, `SELECT NOT `+isSwarmRootSQL+` FROM sessions WHERE id = ?`, parent).Scan(&nested); err != nil {
		return err, true
	}
	if nested {
		return errors.New("only the root of a family has members"), false
	}
	return nil, false
}
