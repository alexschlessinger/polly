package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions/internal/updatelog"
)

// holdCheckpoints keeps checkpoints from running on their own for the rest of
// the test, so what is pending stays pending until something settles.
func holdCheckpoints(t *testing.T) {
	t.Helper()
	old := checkpointDelay
	checkpointDelay = time.Hour
	t.Cleanup(func() { checkpointDelay = old })
}

// crashStore drops the store as a killed process would: nothing pending
// reaches the database, the log's files stay, and the lock on them goes. The
// leases its sessions held are left to run out.
func crashStore(t *testing.T, store *SQLiteStore) {
	t.Helper()
	w := store.writer
	if err := w.wait(context.Background(), accepted(store)); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.applyErr = errors.New("crashed")
	w.closed = true
	w.stopped.Store(true)
	started, log := w.started, w.log
	w.log = nil
	w.mu.Unlock()
	if started {
		wake(w.wakeLog)
		wake(w.wakeApply)
		<-w.logDone
		<-w.applyDone
	}
	store.closed.Store(true)
	store.cancel(ErrStoreClosed)
	store.wg.Wait()
	if log != nil {
		if err := log.Close(false); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
}

// readOwnLog reads what the store has written to its part of the log.
func readOwnLog(t *testing.T, store *SQLiteStore, path string) []updatelog.Entry {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(updatelog.Dir(path), store.writer.owner()+"-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var updates []updatelog.Entry
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		_, read, err := updatelog.ReadFile(data)
		if err != nil {
			t.Fatal(err)
		}
		updates = append(updates, read...)
	}
	return updates
}

// storedRecord reads a record from the table, without settling first.
func storedRecord(t *testing.T, store *SQLiteStore, kind, id string) string {
	t.Helper()
	var stored []byte
	ctx := context.Background()
	err := store.withTransactionNow(ctx, "BEGIN", func(conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `SELECT payload_json FROM swarm_records WHERE kind=? AND id=?`, kind, id).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(stored)
}

// storedMessages counts the messages in the table, without settling first.
func storedMessages(t *testing.T, store *SQLiteStore) int {
	t.Helper()
	var count int
	ctx := context.Background()
	if err := store.withTransactionNow(ctx, "BEGIN", func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&count)
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

// Stall a second store just before it can use its SQLite connection to
// recover the crashed writer. A third store must not fence the old lease
// until one of them has replayed the pending message.
func TestOverlappingLogRecovery(t *testing.T) {
	for _, op := range []string{"detach", "acquire"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			writer, path, parent := drivenFamily(t)
			open := func() *SQLiteStore {
				s, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				return s
			}
			slow, fast := open(), open()
			child := pendingChild(t, writer)
			id, root := child.(ViewIdentity).ViewID(), parent.(ViewIdentity).ViewID()
			owner, err := hex.DecodeString(writer.writer.owner())
			if err != nil {
				t.Fatal(err)
			}
			crashStore(t, writer)
			if _, err := fast.db.ExecContext(ctx, "UPDATE session_leases SET expires_ns=0"); err != nil {
				t.Fatal(err)
			}
			conn, err := slow.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			done := make(chan error, 1)
			go func() {
				_, err := slow.recoverOwner(ctx, updatelog.Dir(path), owner, true)
				done <- err
			}()
			eventually(t, "recovery never reached its connection", func() bool { return len(slow.turn) != 0 })
			if op == "detach" {
				err = fast.DetachFromParent(ctx, id, root, "")
			} else {
				var session Session
				session, err = fast.Acquire(ctx, "child", AcquireOptions{ExpectedID: id})
				if err == nil {
					err = session.Close()
				}
			}
			_ = conn.Close()
			if slowErr := <-done; slowErr != nil || err != nil {
				t.Fatalf("overlapping recovery: slow %v, fast %v", slowErr, err)
			}
			view, err := fast.ReadView(ctx, ViewTarget{ID: id}, "")
			if err != nil || len(view.History) != 1 || view.History[0].Content != "one" {
				t.Fatalf("lost saved message: %+v %v", view, err)
			}
		})
	}
}

// Stall the driver just after SQLite has let the next writer in. Even if
// recovery has not returned yet, its file lock must not impersonate a live
// owner and make the next recoverer skip a still-pending message.
type recoveryDriver struct {
	base                      driver.Driver
	fail                      string
	cancel                    context.CancelFunc
	begin, rolledBack, resume chan struct{}
}

func (d *recoveryDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &recoveryConn{Conn: conn, d: d}, nil
}

type recoveryConn struct {
	driver.Conn
	d *recoveryDriver
}

func (c *recoveryConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	d := c.d
	mark := strings.HasPrefix(query, "INSERT INTO update_log_marks")
	if mark && d.fail == "replay" {
		d.cancel()
		return nil, ctx.Err()
	}
	if query == "COMMIT" && d.fail == "commit" {
		return nil, errors.New("injected failure to commit")
	}
	result, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if err == nil {
		switch {
		case strings.HasPrefix(query, "BEGIN"):
			close(d.begin)
			<-d.resume
		case mark && d.fail == "before-commit":
			d.cancel()
		case query == "ROLLBACK":
			close(d.rolledBack)
			<-d.resume
		}
	}
	return result, err
}

func TestInterruptedRecoveryBeforeLeaseTakeover(t *testing.T) {
	for _, fail := range []string{"replay", "before-commit", "commit"} {
		for _, op := range []string{"detach", "acquire"} {
			t.Run(fail+"/"+op, func(t *testing.T) {
				ctx := t.Context()
				writer, path, parent := drivenFamily(t)
				fast, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
				if err != nil {
					t.Fatal(err)
				}
				defer fast.Close()
				child := pendingChild(t, writer)
				id, root := child.(ViewIdentity).ViewID(), parent.(ViewIdentity).ViewID()
				owner, err := hex.DecodeString(writer.writer.owner())
				if err != nil {
					t.Fatal(err)
				}
				crashStore(t, writer)
				if _, err := fast.db.ExecContext(ctx, "UPDATE session_leases SET expires_ns=0"); err != nil {
					t.Fatal(err)
				}
				slowCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				d := &recoveryDriver{base: fast.db.Driver(), fail: fail, cancel: cancel,
					begin: make(chan struct{}), rolledBack: make(chan struct{}), resume: make(chan struct{})}
				name := fmt.Sprintf("recovery-%d", transactionDriverIDs.Add(1))
				sql.Register(name, d)
				db, err := sql.Open(name, sqliteDataSource(ModeDisk, path))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				slow := &SQLiteStore{db: db, turn: make(chan struct{}, 1)}
				done := make(chan error, 1)
				defer close(d.resume)
				go func() {
					_, err := slow.recoverOwner(slowCtx, updatelog.Dir(path), owner, true)
					done <- err
				}()
				wait := func(signal chan struct{}) {
					t.Helper()
					select {
					case <-signal:
					case err := <-done:
						t.Fatalf("recovery ended early: %v", err)
					case <-time.After(5 * time.Second):
						t.Fatal("stalled recovery")
					}
				}
				wait(d.begin)
				// Recovery must exclude a competing writer before testing
				// whether the log owner is alive, even before the first SQL write.
				probe, err := sql.Open("sqlite", path+"?_busy_timeout=0")
				if err != nil {
					t.Fatal(err)
				}
				_, err = probe.ExecContext(ctx, "BEGIN IMMEDIATE")
				probe.Close()
				if !isSQLiteBusy(err) {
					t.Fatalf("recovery let another writer in: %v", err)
				}
				d.resume <- struct{}{}
				wait(d.rolledBack)
				if op == "detach" {
					err = fast.DetachFromParent(ctx, id, root, "")
				} else {
					var session Session
					session, err = fast.Acquire(ctx, "child", AcquireOptions{ExpectedID: id})
					if err == nil {
						err = session.Close()
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				d.resume <- struct{}{}
				if err := <-done; err == nil || (fail != "commit" && !errors.Is(err, context.Canceled)) {
					t.Fatalf("unexpected recovery result: %v", err)
				}
				if err := fast.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				view, err := reopened.ReadView(ctx, ViewTarget{ID: id}, "")
				if err != nil || len(view.History) != 1 || view.History[0].Content != "one" {
					t.Fatalf("lost saved message on reopen: %+v %v", view, err)
				}
				if files := logFiles(t, path); len(files) != 1 || files[0] != reopened.writer.owner()+".lock" {
					t.Fatalf("recovered log files still present: %v", files)
				}
			})
		}
	}
}

func TestRecoveryLeavesUnclaimedLogs(t *testing.T) {
	writer, path, _ := drivenFamily(t)
	pendingChild(t, writer)
	owner, err := hex.DecodeString(writer.writer.owner())
	if err != nil {
		t.Fatal(err)
	}
	dir := updatelog.Dir(path)
	paths, err := updatelog.OwnerFiles(dir, owner)
	if err != nil || len(paths) != 1 {
		t.Fatalf("pending files: %v %v", paths, err)
	}
	lockPath := updatelog.LockPath(dir, owner)
	lock, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	other, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	check := func(want []byte) {
		t.Helper()
		if wrote, err := other.recoverOwner(t.Context(), dir, owner, true); err != nil || wrote {
			t.Fatalf("recovered unclaimed log: wrote=%v err=%v", wrote, err)
		}
		if info, err := os.Stat(lockPath); err != nil || !os.SameFile(lock, info) {
			t.Fatalf("owner lock disappeared or was replaced: %v", err)
		}
		if data, err := os.ReadFile(paths[0]); err != nil || !bytes.Equal(data, want) {
			t.Fatalf("owner log changed: %v", err)
		}
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	check(data)
	crashStore(t, writer)
	unknown := []byte("unknown update log format")
	if err := os.WriteFile(paths[0], unknown, 0600); err != nil {
		t.Fatal(err)
	}
	check(unknown)
}

func logFiles(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(updatelog.Dir(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// A store that dies leaves in its log the updates no checkpoint wrote. The
// next store to open the database writes them and removes the log.
func TestNextStoreRecoversTheLogOfOneThatDied(t *testing.T) {
	ctx := context.Background()
	holdCheckpoints(t)
	store, path := openTestStore(t, ModeDisk, nil, 0)
	parent := acquireNamed(t, store, "parent")
	coord := parent.(CoordinationSession)
	if err := coord.UpdateCoordination(ctx, setRecord("task", "a", `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	updateFrom(t, coord, changeRecord("task", "a", `{"n":2}`, "one"))
	updateFrom(t, coord, func(state *CoordinationState) error {
		state.Changes = map[string]map[string]json.RawMessage{"task": {"a": nil, "b": json.RawMessage(`{"n":3}`)}}
		state.Transcript = &TranscriptIdentity{Execution: "run", Generation: 1}
		return nil
	})
	updateFrom(t, coord, changeRecord("task", "c", `{"n":4}`, "two", "three"))
	if got := storedMessages(t, store); got != 0 {
		t.Fatalf("%d messages reached the table before a checkpoint", got)
	}
	crashStore(t, store)
	if files := logFiles(t, path); len(files) != 2 {
		t.Fatalf("a store that died left %v", files)
	}

	next, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	for id, want := range map[string]string{"a": "", "b": `{"n":3}`, "c": `{"n":4}`} {
		if got := storedRecord(t, next, "task", id); got != want {
			t.Fatalf("task %s after recovery = %q, want %q", id, got, want)
		}
	}
	view, err := next.ReadView(ctx, ViewTarget{Name: "parent"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, message := range view.History {
		texts = append(texts, message.Content)
	}
	if got := strings.Join(texts, ","); got != "one,two,three" || view.Sequence != 3 {
		t.Fatalf("transcript after recovery = %q, next %d", got, view.Sequence)
	}
	if id := view.Metadata.Transcript; id == nil || id.Execution != "run" || id.Sequence != 1 {
		t.Fatalf("transcript identity after recovery = %+v", id)
	}
	// Only the new store's own lock is left.
	if files := logFiles(t, path); len(files) != 1 || files[0] != next.writer.owner()+".lock" {
		t.Fatalf("the log after recovery holds %v", files)
	}
}

// A lease taken since an update was accepted means someone has gone on from
// what the database held, so recovery leaves that family's records and that
// session's transcript as they are.
func TestRecoveryLeavesWhatWasLeasedAgain(t *testing.T) {
	ctx := context.Background()
	holdCheckpoints(t)
	store, path := openTestStore(t, ModeDisk, nil, 0)
	parent := acquireNamed(t, store, "parent")
	coord := parent.(CoordinationSession)
	if err := coord.UpdateCoordination(ctx, setRecord("task", "a", `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	child, err := store.Acquire(ctx, "child", AcquireOptions{Parent: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	updateFrom(t, child.(CoordinationSession), changeRecord("task", "a", `{"n":2}`, "from the child"))
	updateFrom(t, coord, changeRecord("task", "b", `{"n":3}`, "from the parent"))
	crashStore(t, store)
	// A store that knows nothing of the log takes the parent over and goes on.
	db, err := sql.Open("sqlite", sqliteDataSource(ModeDisk, path))
	if err != nil {
		t.Fatal(err)
	}
	other := make([]byte, 16)
	if _, err := db.ExecContext(ctx, `UPDATE session_leases SET owner_token = ? WHERE session_id = ?`, other, parent.(*sqliteSession).id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE swarm_records SET payload_json = ? WHERE kind = 'task' AND id = 'a'`, []byte(`{"n":9}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	next, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if a, b := storedRecord(t, next, "task", "a"), storedRecord(t, next, "task", "b"); a != `{"n":9}` || b != "" {
		t.Fatalf("records of a family leased again after recovery: a=%q b=%q", a, b)
	}
	// The child's lease is still the one its update was accepted under.
	for name, want := range map[string]int{"parent": 0, "child": 1} {
		view, err := next.ReadView(ctx, ViewTarget{Name: name}, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(view.History) != want {
			t.Fatalf("%s holds %d messages after recovery, want %d", name, len(view.History), want)
		}
	}
	if files := logFiles(t, path); len(files) != 1 {
		t.Fatalf("the log after recovery holds %v", files)
	}
}

// A store that is already open when another dies recovers the log before it
// takes over a lease the dead store let run out.
func TestTakingOverALeaseRecoversTheLogFirst(t *testing.T) {
	ctx := context.Background()
	holdCheckpoints(t)
	oldStale, oldRetry := leaseStaleAfter, leaseRetryInterval
	leaseStaleAfter, leaseRetryInterval = 400*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { leaseStaleAfter, leaseRetryInterval = oldStale, oldRetry })
	path := filepath.Join(t.TempDir(), "polly.db")
	open := func() *SQLiteStore {
		store, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	here, there := open(), open()
	parent := acquireNamed(t, here, "parent")
	coord := parent.(CoordinationSession)
	if err := coord.UpdateCoordination(ctx, setRecord("task", "a", `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	updateFrom(t, coord, changeRecord("task", "a", `{"n":2}`, "one", "two"))
	crashStore(t, here)

	taken, err := there.Acquire(ctx, "parent", AcquireOptions{ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if got := historyText(t, taken); got != "one,two" {
		t.Fatalf("transcript after taking the lease over = %q", got)
	}
	if got := readRecord(t, taken.(CoordinationSession), "task", "a"); got != `{"n":2}` {
		t.Fatalf("record after taking the lease over = %q", got)
	}
}

// A session reads its transcript over what is pending for it. A member that
// closes leaves its pending messages with its lease, which the store keeps.
// Giving the lease up writes them, without a checkpoint of everything else.
func TestSessionReadsAndClosesOverItsPendingMessages(t *testing.T) {
	ctx := context.Background()
	holdCheckpoints(t)
	store, _ := openTestStore(t, ModeDisk, nil, 0)
	parent := acquireNamed(t, store, "parent")
	coord := parent.(CoordinationSession)
	if err := coord.UpdateCoordination(ctx, setRecord("task", "a", `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	child, err := store.Acquire(ctx, "child", AcquireOptions{Parent: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	if err := child.AddMessage(ctx, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "stored"}); err != nil {
		t.Fatal(err)
	}
	member := child.(CoordinationSession)
	updateFrom(t, member, changeRecord("task", "a", `{"n":2}`, "pending one"))
	updateFrom(t, member, changeRecord("task", "a", `{"n":3}`, "pending two"))
	if got := storedMessages(t, store); got != 1 {
		t.Fatalf("%d messages in the table before a checkpoint", got)
	}
	if got := historyText(t, child); got != "stored,pending one,pending two" {
		t.Fatalf("transcript read over pending messages = %q", got)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	if got := storedMessages(t, store); got != 1 {
		t.Fatalf("%d messages in the table after the member closed", got)
	}
	// Asked for by name alone, the session is taken in the database, so the
	// store gives up the lease it kept.
	again, err := store.Acquire(ctx, "child", AcquireOptions{ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := storedMessages(t, store); got != 3 {
		t.Fatalf("%d messages in the table after the kept lease was given up", got)
	}
	// The family's records wait for the checkpoint, or for the root to close.
	if got := storedRecord(t, store, "task", "a"); got != `{"n":1}` {
		t.Fatalf("giving up a member's lease wrote the family's record: %q", got)
	}
	if got := historyText(t, again); got != "stored,pending one,pending two" {
		t.Fatalf("transcript after acquiring again = %q", got)
	}
	updateFrom(t, again.(CoordinationSession), changeRecord("task", "a", `{"n":4}`, "pending three"))
	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
	if err := parent.Close(); err != nil {
		t.Fatal(err)
	}
	if got := storedRecord(t, store, "task", "a"); got != `{"n":4}` {
		t.Fatalf("the record after the root closed = %q", got)
	}
	if got := storedMessages(t, store); got != 4 {
		t.Fatalf("%d messages in the table after the root closed", got)
	}
}

// The log keeps an update until the file holding it is full, long after a
// checkpoint wrote it. The store marks how far its checkpoints got, so that
// recovery does not write such an update over what came after it.
func TestRecoveryLeavesUpdatesTheCheckpointWrote(t *testing.T) {
	ctx := context.Background()
	holdCheckpoints(t)
	store, path := openTestStore(t, ModeDisk, nil, 0)
	parent := acquireNamed(t, store, "parent")
	coord := parent.(CoordinationSession)
	if err := coord.UpdateCoordination(ctx, setRecord("task", "a", `{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	updateFrom(t, coord, changeRecord("task", "a", `{"n":2}`, "old one", "old two"))
	// The log holds the update before a checkpoint writes it.
	if err := store.writer.wait(ctx, accepted(store)); err != nil {
		t.Fatal(err)
	}
	if err := store.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// The transcript starts over and the record moves on, both in the
	// database, with the first update still in the log.
	if err := parent.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if err := coord.UpdateCoordination(ctx, setRecord("task", "a", `{"n":3}`)); err != nil {
		t.Fatal(err)
	}
	if logged := readOwnLog(t, store, path); len(logged) != 1 {
		t.Fatalf("the log holds %d updates", len(logged))
	}
	crashStore(t, store)

	next, err := OpenStore(StoreConfig{Mode: ModeDisk, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if record, appended := storedRecord(t, next, "task", "a"), storedMessages(t, next); record != `{"n":3}` || appended != 0 {
		t.Fatalf("after recovery the record is %q and the transcript holds %d messages", record, appended)
	}
}
