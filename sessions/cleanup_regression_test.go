package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions/internal/updatelog"
)

func TestSyncSucceedsWithActiveWALReader(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	store, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "sync-reader", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}

	// Pin a read snapshot on the reader pool so PRAGMA wal_checkpoint(FULL)
	// reports busy=1, checkpointed < logged and Sync exercises syncWALFile.
	readConn, err := store.readers.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer readConn.Close()
	if _, err := readConn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := readConn.QueryRowContext(ctx, "SELECT count(*) FROM sessions").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := sess.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "world"}); err != nil {
		t.Fatal(err)
	}
	// The reader stays pinned until after Sync. Have the test's single
	// writer report a busy checkpoint immediately instead of waiting 10s.
	if _, err := store.db.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	if err := store.Sync(ctx); err != nil {
		t.Fatalf("Sync with pinned reader failed: %v", err)
	}
	var busy, logged, checkpointed int
	if err := store.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &logged, &checkpointed); err != nil {
		t.Fatal(err)
	}
	if busy != 1 || checkpointed < 0 || checkpointed >= logged {
		t.Fatalf("expected a pinned WAL reader, got busy=%d logged=%d checkpointed=%d", busy, logged, checkpointed)
	}
	_, _ = readConn.ExecContext(ctx, "COMMIT")
}

// While another connection has the write-ahead log's checkpoint lock, a
// checkpoint of Sync's own is refused, and Sync asks again until it gets one.
// The other checkpoint may take as long as it likes, and Close needs the turn
// at the connection and the gate that Sync holds meanwhile. So a store that
// closes ends Sync's wait. With an update pending, Close writes it before it
// cancels the store's context, and the write waits for the turn as well: what
// tells Sync is the store being closed, not that context.
func TestSyncStopsAskingForItsCheckpointWhenTheStoreCloses(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "nothing pending"
		if pending {
			name = "an update pending"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, path, parent := drivenFamily(t)
			// Sync settles first, which is not what is looked at here.
			if err := store.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			// A reader left on an older snapshot keeps a checkpoint of the
			// whole log from finishing. Another connection's checkpoint
			// waits for the reader, with the checkpoint lock held.
			other, err := sql.Open("sqlite", sqliteDataSource(ModeDisk, path))
			if err != nil {
				t.Fatal(err)
			}
			reader, err := other.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var count int
			if _, err := reader.ExecContext(ctx, "BEGIN"); err != nil {
				t.Fatal(err)
			}
			if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM sessions").Scan(&count); err != nil {
				t.Fatal(err)
			}
			later, err := store.Acquire(ctx, "later", AcquireOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(later.AddMessage(ctx, userMessage("past the reader's snapshot")), later.Close()); err != nil {
				t.Fatal(err)
			}
			var running sync.WaitGroup
			var checkpointErr error
			running.Go(func() {
				for {
					var busy, logged, checkpointed int64
					checkpointErr = other.QueryRow("PRAGMA wal_checkpoint(FULL)").Scan(&busy, &logged, &checkpointed)
					// Refused: the look below at who has the lock had it.
					if checkpointErr != nil || busy == 0 || logged >= 0 {
						return
					}
				}
			})
			release := func() {
				_, _ = reader.ExecContext(ctx, "ROLLBACK")
				_ = reader.Close()
			}
			t.Cleanup(func() {
				release()
				running.Wait()
				_ = other.Close()
			})
			eventually(t, "the other connection never held the checkpoint lock", func() bool {
				var busy, logged, checkpointed int64
				if err := other.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logged, &checkpointed); err != nil {
					t.Fatal(err)
				}
				return busy == 1 && logged < 0
			})

			synced := make(chan error, 1)
			running.Go(func() { synced <- store.Sync(ctx) })
			eventually(t, "Sync never took its turn at the connection", func() bool { return len(store.turn) == 1 })
			if pending {
				updateFrom(t, parent.(CoordinationSession), changeRecord("task", "a", `{"n":2}`))
			}
			closed := make(chan error, 1)
			running.Go(func() { closed <- store.Close() })
			select {
			case err := <-synced:
				if !errors.Is(err, ErrStoreClosed) {
					t.Fatalf("Sync of a store that closed meanwhile = %v, want ErrStoreClosed", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Sync went on asking for a checkpoint after the store closed")
			}
			// The other checkpoint ends, and with it its hold on the database.
			release()
			if err := <-closed; err != nil {
				t.Fatal(err)
			}
			running.Wait()
			if checkpointErr != nil {
				t.Fatal(checkpointErr)
			}
			if !pending {
				return
			}
			// Close wrote what was pending once Sync was out of its way.
			reopened, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if got := storedRecord(t, reopened, "task", "a"); got != `{"n":2}` {
				t.Fatalf("the record on disk after Close = %s, want the pending update's", got)
			}
		})
	}
}

func TestApplyLoggedSessionDoesNotRewindOrDangleTranscriptIdentity(t *testing.T) {
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "log-identity", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	raw := sess.(*sqliteSession)

	// Write 2 messages and set transcript identity to generation 2 at sequence 2.
	if err := sess.AddMessages(ctx, []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "m0"},
		{Role: messages.MessageRoleAssistant, Content: "m1"},
	}); err != nil {
		t.Fatal(err)
	}
	want := &TranscriptIdentity{Execution: "exec-new", Generation: 2, Sequence: 2}
	if err := store.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		return writeTranscriptIdentity(ctx, conn, raw.id, want, 2)
	}); err != nil {
		t.Fatal(err)
	}

	m0, err := json.Marshal(messages.ChatMessage{Role: messages.MessageRoleUser, Content: "stale"})
	if err != nil {
		t.Fatal(err)
	}
	// Case 1: Replaying an older logged update (sequence=0 < next=2) must NOT
	// rewind settings_json.transcript back to exec-old.
	older := &queuedUpdate{
		session:      raw.id,
		sessionToken: raw.ownerToken,
		sequence:     0,
		appended:     [][]byte{m0},
		transcript:   &TranscriptIdentity{Execution: "exec-old", Generation: 1, Sequence: 1},
		nowNS:        time.Now().UnixNano(),
	}
	if err := store.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		return applyLoggedSession(ctx, conn, older)
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := sess.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Transcript == nil || meta.Transcript.Execution != "exec-new" || meta.Transcript.Sequence != 2 {
		t.Fatalf("older logged update rewound transcript identity: %+v", meta.Transcript)
	}

	// Case 2: Replaying a future logged update (sequence=4 > next=2) must NOT
	// write a dangling transcript identity pointing past stored messages.
	future := &queuedUpdate{
		session:      raw.id,
		sessionToken: raw.ownerToken,
		sequence:     4,
		appended:     [][]byte{m0},
		transcript:   &TranscriptIdentity{Execution: "exec-future", Generation: 3, Sequence: 5},
		nowNS:        time.Now().UnixNano(),
	}
	if err := store.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		return applyLoggedSession(ctx, conn, future)
	}); err != nil {
		t.Fatal(err)
	}
	meta, err = sess.GetMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Transcript == nil || meta.Transcript.Execution != "exec-new" || meta.Transcript.Sequence != 2 {
		t.Fatalf("future logged update wrote dangling transcript identity: %+v", meta.Transcript)
	}
}

func TestPendingTailAndIdentityFilterByOwnerTokenAndLostTenure(t *testing.T) {
	w := &coordinationWriter{
		window: newPendingWindow(),
		lost:   map[string]struct{}{},
	}
	id := []byte("0123456789abcdef")
	tok1 := []byte("token-1")
	tok2 := []byte("token-2")
	w.window.sessions[string(id)] = &pendingSession{
		id:         id,
		token:      tok1,
		start:      0,
		tail:       [][]byte{[]byte(`{"role":"user","content":"from-tok1"}`)},
		transcript: &TranscriptIdentity{Execution: "e1", Generation: 1, Sequence: 1},
		nowNS:      1234,
		outcome:    ReportFinished,
	}

	// Different token must see nothing from tok1's tenure.
	if start, tail, _ := w.pendingTail(id, tok2); start != 0 || len(tail) != 0 {
		t.Fatalf("pendingTail leaked other tenure: start=%d tail=%d", start, len(tail))
	}
	if ident, used, out, _ := w.pendingIdentity(id, tok2); ident != nil || used != 0 || out != "" {
		t.Fatalf("pendingIdentity leaked other tenure: %+v %d %q", ident, used, out)
	}

	// Matching live token sees its own pending tail and identity.
	if start, tail, _ := w.pendingTail(id, tok1); start != 0 || len(tail) != 1 {
		t.Fatalf("pendingTail missed live tenure: start=%d tail=%d", start, len(tail))
	}
	if ident, used, out, _ := w.pendingIdentity(id, tok1); ident == nil || ident.Execution != "e1" || used != 1234 || out != ReportFinished {
		t.Fatalf("pendingIdentity missed live tenure: %+v %d %q", ident, used, out)
	}

	// Once tok1 is marked lost, even tok1 sees nothing.
	w.lost[string(tok1)] = struct{}{}
	if start, tail, _ := w.pendingTail(id, tok1); start != 0 || len(tail) != 0 {
		t.Fatalf("pendingTail leaked lost tenure: start=%d tail=%d", start, len(tail))
	}
	if ident, used, out, _ := w.pendingIdentity(id, tok1); ident != nil || used != 0 || out != "" {
		t.Fatalf("pendingIdentity leaked lost tenure: %+v %d %q", ident, used, out)
	}
}

func TestGetHistoryDoesNotStaleCacheAcrossClear(t *testing.T) {
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "aba-clear", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	raw := sess.(*sqliteSession)

	// Establish driven coordination family and populate history cache with 2 messages.
	if err := raw.UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.Append = []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "old-0"},
			{Role: messages.MessageRoleAssistant, Content: "old-1"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h1, err := sess.GetHistory(ctx)
	if err != nil || len(h1) != 2 || h1[0].Content != "old-0" {
		t.Fatalf("initial history = %+v, err=%v", h1, err)
	}

	// Clear and repopulate to the exact same length (2); gen bump prevents ABA.
	if err := sess.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if err := raw.UpdateCoordination(ctx, func(s *CoordinationState) error {
		s.Append = []messages.ChatMessage{
			{Role: messages.MessageRoleUser, Content: "new-0"},
			{Role: messages.MessageRoleAssistant, Content: "new-1"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h2, err := sess.GetHistory(ctx)
	if err != nil || len(h2) != 2 || h2[0].Content != "new-0" || h2[1].Content != "new-1" {
		t.Fatalf("post-clear history poisoned: %+v, err=%v", h2, err)
	}
}

// holdReaders takes every connection the store reads through, so that a read
// which does not need the writing connection waits where it asks for one.
// release gives them back.
func holdReaders(t *testing.T, store *SQLiteStore) (release func()) {
	t.Helper()
	held := make([]*sql.Conn, 0, readConnections)
	release = func() {
		for _, conn := range held {
			_ = conn.Close()
		}
		held = nil
	}
	t.Cleanup(release)
	for range readConnections {
		conn, err := store.readers.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	return release
}

// A session's metadata is its row with what is pending for the session laid
// over it, and the two are read one after the other. A Clear or Reset that
// comes in between writes what was pending and starts the transcript over:
// the identity read as pending binds the transcript that is gone, and is not
// laid over the row of the new one.
func TestGetMetadataLeavesOutAnIdentityPendingBeforeTheTranscriptStartedOver(t *testing.T) {
	ctx := context.Background()
	bound := func(execution string, texts ...string) func(*CoordinationState) error {
		return func(state *CoordinationState) error {
			for _, text := range texts {
				state.Append = append(state.Append, userMessage(text))
			}
			state.Transcript = &TranscriptIdentity{Execution: execution, Generation: 1}
			return nil
		}
	}
	for name, startOver := range map[string]func(session Session, was *Metadata) (want *TranscriptIdentity, err error){
		"clear": func(session Session, _ *Metadata) (*TranscriptIdentity, error) {
			return nil, session.Clear(ctx)
		},
		"reset": func(session Session, was *Metadata) (*TranscriptIdentity, error) {
			return nil, session.Reset(ctx, was)
		},
		// The new transcript is bound in its row, at a sequence the old
		// one's identity is past.
		"clear and bind again": func(session Session, _ *Metadata) (*TranscriptIdentity, error) {
			if err := session.Clear(ctx); err != nil {
				return nil, err
			}
			err := session.(CoordinationSession).UpdateCoordination(ctx, bound("new", "new one"))
			return &TranscriptIdentity{Execution: "new", Generation: 1, Sequence: 1}, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, _, parent := drivenFamily(t)
			updateFrom(t, parent.(CoordinationSession), bound("old", "old one", "old two"))
			was, err := parent.GetMetadata(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if id := was.Transcript; id == nil || id.Execution != "old" || id.Sequence != 2 || storedMessages(t, store) != 0 {
				t.Fatalf("identity before the transcript started over = %+v, with %d messages stored", id, storedMessages(t, store))
			}
			// With no connection to read its row through, GetMetadata stops
			// between its two reads.
			release := holdReaders(t, store)
			waiting := store.readers.Stats().WaitCount
			type result struct {
				metadata *Metadata
				err      error
			}
			read := make(chan result, 1)
			go func() {
				metadata, err := parent.GetMetadata(ctx)
				read <- result{metadata, err}
			}()
			eventually(t, "GetMetadata never came to read the session's row", func() bool {
				return store.readers.Stats().WaitCount > waiting
			})
			want, err := startOver(parent, was)
			if err != nil {
				t.Fatal(err)
			}
			release()
			got := <-read
			if got.err != nil {
				t.Fatal(got.err)
			}
			if id := got.metadata.Transcript; (id == nil) != (want == nil) || id != nil && *id != *want {
				t.Fatalf("identity read across the transcript starting over = %+v, want %+v", id, want)
			}
		})
	}
}

func TestRunCreateMemberBatchRespectsNamedSessionTTL(t *testing.T) {
	ttl := time.Hour
	store, err := OpenStore(StoreConfig{
		Mode:            ModeMemory,
		NamedSessionTTL: func() time.Duration { return ttl },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	parent, err := store.Create(ctx, "parent-ttl", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()

	// Create a named standalone session with ttl_ns=0, then age its updated_ns
	// past NamedSessionTTL (1h).
	stale, err := store.Create(ctx, "stale-member-name", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	staleID := stale.(*sqliteSession).id
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	oldNS := time.Now().Add(-2 * time.Hour).UnixNano()
	if err := store.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "UPDATE sessions SET updated_ns = ?, ttl_ns = 0, ttl_explicit = 0 WHERE id = ?", oldNS, staleID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Batched member creation must respect NamedSessionTTL and retire stale-member-name.
	member, err := store.Create(ctx, "stale-member-name", AcquireOptions{Parent: "parent-ttl", Member: true}, nil)
	if err != nil {
		t.Fatalf("Create member failed to retire NamedSessionTTL-expired session: %v", err)
	}
	_ = member.Close()
}

func TestArtifactReaderDoesNotLatchEOFOnCorruptFinalCheck(t *testing.T) {
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "corrupt-artifact", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	ref, err := sess.ArtifactStore().Put(ctx, artifacts.Blob{Data: []byte("good payload"), MIMEType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the stored chunk bytes while keeping size identical so SHA-256 fails at EOF.
	if err := store.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "UPDATE artifact_chunks SET data = ? WHERE chunk_index = 0", []byte("BAD! payload"))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	rc, err := sess.ArtifactStore().Open(ctx, ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	buf := make([]byte, 64)
	// Drain payload bytes first.
	if _, err := rc.Read(buf); err != nil {
		t.Fatalf("unexpected error draining payload: %v", err)
	}
	// Final verification must fail with ErrArtifactCorrupt.
	if _, err := rc.Read(buf); !errors.Is(err, ErrArtifactCorrupt) {
		t.Fatalf("first EOF read err = %v, want ErrArtifactCorrupt", err)
	}
	// Calling Read again must still report ErrArtifactCorrupt, never clean io.EOF.
	if _, err := rc.Read(buf); !errors.Is(err, ErrArtifactCorrupt) || errors.Is(err, io.EOF) {
		t.Fatalf("second EOF read err = %v, want ErrArtifactCorrupt (not io.EOF)", err)
	}
}

func TestRecoverOwnerHandlesVanishedLockWithoutCreatingOrphan(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	store, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	logsDir := updatelog.Dir(dbPath)
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ghostOwner, err := randomBytes(updatelog.IDBytes)
	if err != nil {
		t.Fatal(err)
	}
	// hasLogs=false simulates a .lock seen by ReadDir that vanished before recoverOwner ran.
	wrote, err := store.recoverOwner(context.Background(), logsDir, ghostOwner, false)
	if err != nil || wrote {
		t.Fatalf("recoverOwner on vanished lock = (%v, %v), want (false, nil)", wrote, err)
	}
	if _, statErr := os.Stat(updatelog.LockPath(logsDir, ghostOwner)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("recoverOwner created orphan lock file: %v", statErr)
	}
}

func TestRenameDoesNotOverwriteInvalidatedCache(t *testing.T) {
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "initial-name", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	raw := sess.(*sqliteSession)

	if err := sess.Rename(ctx, "renamed-once"); err != nil {
		t.Fatal(err)
	}
	got, err := sess.GetName(ctx)
	if err != nil || got != "renamed-once" {
		t.Fatalf("GetName = %q, %v; want renamed-once", got, err)
	}
	// Clearing the cached name (as Promote does) forces GetName to query SQLite.
	raw.name.Store(nil)
	got, err = sess.GetName(ctx)
	if err != nil || got != "renamed-once" {
		t.Fatalf("GetName after invalidate = %q, %v", got, err)
	}
}

func TestPromoteAfterCloseDoesNotLeakUpdateLogLock(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "promoted.db")
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Promote(context.Background(), dbPath); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("Promote after Close = %v, want ErrStoreClosed", err)
	}
	entries, err := os.ReadDir(updatelog.Dir(dbPath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leaked update log entries after refused Promote: %v", entries)
	}
}

// A promotion copies the memory store's sessions into the disk database in
// one transaction. A store that closes while the copy is under way is not
// promoted, and the copy goes with the transaction: committed, it would leave
// on disk sessions that no handle follows there, under leases nobody renews.
func TestPromoteOfAStoreClosedMeanwhileLeavesNothingOnDisk(t *testing.T) {
	// No heartbeat comes to wait for the connection the test holds.
	overrideLeaseTiming(t, time.Hour, leaseStaleAfter)
	ctx := context.Background()
	store, _ := openTestStore(t, ModeMemory, nil, 0)
	session := acquireNamed(t, store, "in-memory")
	if err := session.AddMessage(ctx, userMessage("one")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "polly.db")

	// With the memory database's one connection taken, the promotion stops
	// inside its transaction, at the first table it reads to copy.
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	waiting := store.db.Stats().WaitCount
	promoted := make(chan error, 1)
	go func() { promoted <- store.Promote(ctx, path) }()
	eventually(t, "the promotion never came to copy the sessions", func() bool {
		return store.db.Stats().WaitCount > waiting
	})
	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	eventually(t, "the store never began to close", store.closed.Load)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-promoted; !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("Promote of a store closed meanwhile = %v, want ErrStoreClosed", err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}

	disk, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	names, err := disk.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var leases int
	if err := disk.db.QueryRow("SELECT count(*) FROM session_leases").Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if len(names) != 0 || leases != 0 {
		t.Fatalf("a promotion that was refused left sessions %q and %d leases on disk", names, leases)
	}
	if files := logFiles(t, path); len(files) != 1 || files[0] != disk.writer.owner()+".lock" {
		t.Fatalf("a promotion that was refused left %v in the update log", files)
	}
}

// Wherever in a promotion the store closes, the promotion lands whole or not
// at all. One the store was closed in time for is refused and leaves nothing
// on disk. One that had committed stands, and Close then closes the disk
// store it made: the sessions are there with what they held, and no lease is.
func TestPromoteRacingCloseLandsWholeOrNotAtAll(t *testing.T) {
	ctx := context.Background()
	// A family in memory: its root open, a member that appended a message
	// and whose lease the store keeps.
	family := func() *SQLiteStore {
		store, _ := openTestStore(t, ModeMemory, nil, 0)
		parent := acquireNamed(t, store, "parent")
		if err := parent.(CoordinationSession).UpdateCoordination(ctx, setRecord("task", "a", `{"n":1}`)); err != nil {
			t.Fatal(err)
		}
		memberSlice(t, store, nil, "one")
		return store
	}
	// How long a promotion takes here, to spread the closes over it.
	alone := family()
	start := time.Now()
	if err := alone.Promote(ctx, filepath.Join(t.TempDir(), "polly.db")); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)

	const rounds = 24
	landed, refused := 0, 0
	for round := range rounds {
		store := family()
		path := filepath.Join(t.TempDir(), "polly.db")
		promoted := make(chan error, 1)
		go func() { promoted <- store.Promote(ctx, path) }()
		time.Sleep(took * time.Duration(round) / (rounds / 2))
		if err := store.Close(); err != nil {
			t.Fatalf("round %d: Close = %v", round, err)
		}
		err := <-promoted

		disk, openErr := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
		if openErr != nil {
			t.Fatal(openErr)
		}
		names, listErr := disk.List(ctx)
		if listErr != nil {
			t.Fatal(listErr)
		}
		var leases int
		if err := disk.db.QueryRow("SELECT count(*) FROM session_leases").Scan(&leases); err != nil {
			t.Fatal(err)
		}
		holds := fmt.Sprintf("sessions %q, %d messages, task %q, %d leases, log %v",
			names, storedMessages(t, disk), storedRecord(t, disk, "task", "a"), leases, logFiles(t, path))
		ownLock := disk.writer.owner() + ".lock"
		if err := disk.Close(); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("sessions %q, %d messages, task %q, %d leases, log %v", []string(nil), 0, "", 0, []string{ownLock})
		switch {
		case err == nil:
			landed++
			want = fmt.Sprintf("sessions %q, %d messages, task %q, %d leases, log %v", []string{"child", "parent"}, 1, `{"n":2}`, 0, []string{ownLock})
		case errors.Is(err, ErrStoreClosed):
			refused++
		default:
			t.Fatalf("round %d: Promote = %v", round, err)
		}
		if holds != want {
			t.Fatalf("round %d: Promote = %v, and the disk holds %s, want %s", round, err, holds, want)
		}
	}
	t.Logf("%d promotions landed and %d were refused", landed, refused)
}

func TestGetHistoryNeverReturnsEmptyWhenClearsOverlap(t *testing.T) {
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "overlap-clear", AcquireOptions{}, func(m *Metadata) {
		m.SystemPrompt = "keep me"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if err := sess.Clear(ctx); err != nil {
					t.Errorf("Clear failed: %v", err)
					return
				}
			}
		}
	}()

	for range 100 {
		h, err := sess.GetHistory(ctx)
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("GetHistory failed during concurrent Clear: %v", err)
		}
		if len(h) == 0 || h[0].Role != messages.MessageRoleSystem || h[0].Content != "keep me" {
			close(stop)
			wg.Wait()
			t.Fatalf("GetHistory lost system prompt during concurrent Clear: %+v", h)
		}
	}
	close(stop)
	wg.Wait()
}

func TestConcurrentRenameNeverLeavesStaleCachedName(t *testing.T) {
	store, err := OpenStore(StoreConfig{Mode: ModeMemory})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	sess, err := store.Create(ctx, "race-start", AcquireOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	raw := sess.(*sqliteSession)

	for round := range 25 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 4 {
			name := fmt.Sprintf("race-%d-%d", round, i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := sess.Rename(ctx, name); err != nil {
					t.Errorf("Rename(%q) failed: %v", name, err)
				}
			}()
		}
		close(start)
		wg.Wait()

		got, err := sess.GetName(ctx)
		if err != nil {
			t.Fatalf("round %d GetName: %v", round, err)
		}
		snap, err := raw.readSnapshot(ctx)
		if err != nil {
			t.Fatalf("round %d readSnapshot: %v", round, err)
		}
		if got != snap.name {
			t.Fatalf("round %d stale cached name: GetName=%q, SQLite=%q", round, got, snap.name)
		}
	}
}
