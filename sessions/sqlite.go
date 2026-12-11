package sessions

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/sessions/internal/stmtcache"
	"modernc.org/sqlite"
)

const (
	schemaVersion     = 12
	artifactChunkSize = 1 << 20
	journalSizeLimit  = 64 << 20
	// pageCacheKiB is how much of the database a connection may keep in
	// memory. A checkpoint writes rows that lie on about as many pages, and
	// with SQLite's two megabytes most of them are read back from the file
	// and written out again before the transaction commits.
	pageCacheKiB = 64 << 10
	// walCheckpointPages is how many pages the write-ahead log holds before
	// SQLite copies them into the database and syncs both. A page rewritten
	// many times meanwhile is copied once. It stays inside journalSizeLimit.
	walCheckpointPages = 8192
	// readConnections is how many connections a disk store keeps for reads
	// that need not wait behind its writes, and readCacheKiB is the page
	// cache of each.
	readConnections          = 4
	readCacheKiB             = 8 << 10
	boundedVacuumPages       = 128
	retentionNamed           = "named"
	retentionAuto            = "auto"
	defaultCleanupInterval   = time.Hour
	defaultLeaseHeartbeat    = 5 * time.Second
	defaultLeaseStaleAfter   = 20 * time.Second
	defaultLeaseAcquireLimit = 10 * time.Second
	defaultLeaseRetry        = 100 * time.Millisecond
	journalConfigRetryLimit  = 10 * time.Second
	journalConfigRetryDelay  = 10 * time.Millisecond
)

// Variables make the otherwise fixed production lease timings practical to
// exercise in focused package tests.
var (
	leaseHeartbeatInterval = defaultLeaseHeartbeat
	leaseStaleAfter        = defaultLeaseStaleAfter
	leaseAcquireTimeout    = defaultLeaseAcquireLimit
	leaseRetryInterval     = defaultLeaseRetry
	cleanupInterval        = defaultCleanupInterval
)

var (
	ErrSessionInUse     = errors.New("session is in use")
	ErrSessionNotFound  = errors.New("session not found")
	ErrSessionLeaseLost = errors.New("session lease lost")
	ErrStoreClosed      = errors.New("session store is closed")
	ErrArtifactCorrupt  = errors.New("artifact is corrupt")
)

// SQLiteStore is the common implementation used for both ephemeral and
// persistent sessions.
type SQLiteStore struct {
	dbMu sync.RWMutex // gates handle-preserving memory-to-disk promotion
	db   *sql.DB
	// readers are connections of a disk store's that only read. The
	// write-ahead log lets them read while db's one connection writes, so a
	// read through them takes no turn. A memory store has none. See
	// withReadTransaction.
	readers *sql.DB
	// turn orders the callers that wait for db's one connection. See enter.
	turn     chan struct{}
	mode     StoreMode
	path     string
	defaults *Metadata
	autoTTL  time.Duration
	namedTTL func() time.Duration
	cleanup  time.Duration

	ctx       context.Context
	cancel    context.CancelCauseFunc
	wg        sync.WaitGroup
	acquiring sync.WaitGroup

	closed atomic.Bool
	mu     sync.RWMutex
	open   map[*sqliteSession]struct{}
	// byID finds the open handle on a session, which holds its lease.
	byID map[string]*sqliteSession
	// kept holds, by session id, the leases on sessions whose handle closed
	// and whose next handle the store expects soon.
	kept map[string]*keptLease

	// createQueue batches concurrent member session creations into shared
	// SQLite transactions so large fleet launches do not pay one commit each.
	createMu      sync.Mutex
	createLed     bool
	createWaiting []*createBatchItem

	coordination *coordinationCache
	writer       *coordinationWriter
}

type sessionSnapshot struct {
	id          []byte
	parentID    []byte
	name        string
	createdNS   int64
	updatedNS   int64
	ttlNS       int64
	ttlExplicit int
	settings    []byte
	nextSeq     int64
	// parent is the current name of the session that spawned this one,
	// invalid when there is none or it is gone.
	parent sql.NullString
}

// snapshotColumns and snapshotFrom select a session row joined to its
// parent's current name, in the order scanTargets reads it.
const (
	snapshotColumns = `s.id,s.parent_id,s.name,s.created_ns,s.updated_ns,s.ttl_ns,s.ttl_explicit,s.settings_json,s.next_sequence,p.name`
	snapshotFrom    = ` FROM sessions AS s LEFT JOIN sessions AS p ON p.id = s.parent_id`
	snapshotSelect  = "SELECT " + snapshotColumns + snapshotFrom
)

func (snap *sessionSnapshot) scanTargets() []any {
	return []any{&snap.id, &snap.parentID, &snap.name, &snap.createdNS, &snap.updatedNS, &snap.ttlNS, &snap.ttlExplicit, &snap.settings, &snap.nextSeq, &snap.parent}
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func execAffected(ctx context.Context, conn execer, query string, args ...any) (int64, error) {
	result, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// scanSnapshotWhere reads the one session row matching where, a clause over
// the joined aliases s (the session) and p (its parent).
func scanSnapshotWhere(ctx context.Context, conn rowQuerier, where string, args ...any) (sessionSnapshot, error) {
	var snap sessionSnapshot
	err := conn.QueryRowContext(ctx, snapshotSelect+" WHERE "+where, args...).Scan(snap.scanTargets()...)
	return snap, err
}

// scanSnapshot reads one session row by id.
func scanSnapshot(ctx context.Context, conn rowQuerier, id []byte) (sessionSnapshot, error) {
	return scanSnapshotWhere(ctx, conn, "s.id = ?", id)
}

// loadMetadata reads one session row by id and decodes its metadata.
func loadMetadata(ctx context.Context, conn rowQuerier, id []byte) (sessionSnapshot, *Metadata, error) {
	snap, err := scanSnapshot(ctx, conn, id)
	if err != nil {
		return snap, nil, err
	}
	metadata, err := metadataFromSnapshot(snap)
	return snap, metadata, err
}

// decodeSessionID parses a ViewID; anything but a 16-byte hex identity is
// ErrSessionNotFound.
func decodeSessionID(viewID string) ([]byte, error) {
	id, err := hex.DecodeString(viewID)
	if err != nil || len(id) != 16 {
		return nil, ErrSessionNotFound
	}
	return id, nil
}

type rowsQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// queryEach runs query and calls fn with the rows positioned on each result
// row in turn, then closes them; it reports the first error from the query,
// fn, iteration or close.
func queryEach(ctx context.Context, conn rowsQuerier, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	return eachRow(rows, func() error { return fn(rows) })
}

// eachRow calls fn for every row, then closes rows and reports the first
// error from iteration or close.
func eachRow(rows *sql.Rows, fn func() error) error {
	defer rows.Close()
	for rows.Next() {
		if err := fn(); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return rows.Close()
}

// OpenStore opens and validates a unified SQLite store. Disk mode never
// imports, changes, or removes the legacy contexts directory.
func OpenStore(config StoreConfig) (*SQLiteStore, error) {
	if config.Mode != ModeMemory && config.Mode != ModeDisk {
		return nil, fmt.Errorf("invalid session store mode %d", config.Mode)
	}
	if config.AutoSessionTTL < 0 {
		return nil, fmt.Errorf("auto-session TTL cannot be negative")
	}
	if config.DefaultMetadata != nil && config.DefaultMetadata.TTL < 0 {
		return nil, fmt.Errorf("default session TTL cannot be negative")
	}
	if config.CleanupInterval < 0 {
		return nil, fmt.Errorf("cleanup interval cannot be negative")
	}

	var dsnPath string
	if config.Mode == ModeDisk {
		if strings.TrimSpace(config.Path) == "" {
			return nil, fmt.Errorf("disk session store path is required")
		}
		absolutePath, err := filepath.Abs(config.Path)
		if err != nil {
			return nil, fmt.Errorf("resolve session database path: %w", err)
		}
		dsnPath = absolutePath
		if err := prepareDiskStore(absolutePath); err != nil {
			return nil, err
		}
	} else {
		dsnPath = "polly-" + ids.New()
	}
	dsn := sqliteDataSource(config.Mode, dsnPath)
	db := openSQLitePool(dsn, 1)

	sweep := cleanupInterval
	if config.CleanupInterval > 0 {
		sweep = config.CleanupInterval
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	store := &SQLiteStore{
		db:       db,
		mode:     config.Mode,
		path:     dsnPath,
		defaults: cloneMetadata(config.DefaultMetadata),
		autoTTL:  config.AutoSessionTTL,
		namedTTL: config.NamedSessionTTL,
		cleanup:  sweep,
		ctx:      ctx,
		cancel:   cancel,
		open:     make(map[*sqliteSession]struct{}),
		byID:     make(map[string]*sqliteSession),
		kept:     make(map[string]*keptLease),
		turn:     make(chan struct{}, 1),

		coordination: newCoordinationCache(),
	}
	store.writer = newCoordinationWriter(store)
	if store.defaults == nil {
		store.defaults = &Metadata{}
	}

	fail := func(err error) (*SQLiteStore, error) {
		cancel(err)
		if store.readers != nil {
			_ = store.readers.Close()
		}
		_ = db.Close()
		return nil, err
	}
	if err := store.configureAndMigrate(ctx); err != nil {
		return fail(err)
	}
	if config.Mode == ModeDisk {
		if err := protectSQLiteFiles(dsnPath); err != nil {
			return fail(err)
		}
		// Opened once the database is in its journal mode and has its schema.
		store.readers = openSQLitePool(sqliteReaderSource(dsnPath), readConnections)
		// What a store that is gone left in the update log belongs in the
		// database before anything reads it. A log that cannot be recovered
		// now stays for the next store to try.
		if err := store.recoverLogs(ctx); err != nil {
			slog.Warn("update_log_recovery_failed", "error", err)
		}
		store.writer.openLog(dsnPath)
	}
	if err := store.Expire(ctx); err != nil {
		store.writer.finish()
		return fail(fmt.Errorf("expire sessions at startup: %w", err))
	}
	store.startPeriodic(store.cleanup, func() { _ = store.Expire(store.ctx) })
	store.startPeriodic(leaseHeartbeatInterval, store.renewLeases)
	return store, nil
}

func openSQLitePool(dsn string, conns int) *sql.DB {
	db := sql.OpenDB(stmtcache.NewConnector(dsn))
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	return db
}

// prepareDiskStore closes the first-open exposure window without changing the
// process-wide umask or the permissions of a caller-owned parent directory.
// SQLite derives new WAL and SHM modes from the already-existing main database,
// so that file must be private before SQLite is allowed to open it.
func prepareDiskStore(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create session database directory: %w", err)
	}
	for {
		file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			// O_EXCL reports an existing directory as ErrExist on POSIX but
			// as an "is a directory" error on Windows; classify any existing
			// path through the same refusal logic.
			if !errors.Is(err, os.ErrExist) {
				if _, statErr := os.Lstat(path); statErr != nil {
					return fmt.Errorf("create session database securely: %w", err)
				}
			}
			err = protectExistingSQLiteFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			return fmt.Errorf("protect session database: %w", err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("close session database after secure creation: %w", err)
		}
		break
	}
	// A process killed during an older vulnerable first open may have left
	// permissive sidecars behind. Protect or reject them before SQLite can read,
	// map, or follow any of those paths. The post-open pass still covers
	// sidecars created by this process.
	return protectSQLiteFiles(path)
}

func protectSQLiteFiles(path string) error {
	for _, candidate := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := protectExistingSQLiteFile(candidate); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
	}
	return nil
}

func protectExistingSQLiteFile(path string) error {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symbolic-link SQLite file %q", path)
	}
	if !pathInfo.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular SQLite file %q", path)
	}
	// Chmod by path, never through an opened descriptor: closing any
	// descriptor for a SQLite file releases this process's POSIX locks on it,
	// including locks held by SQLite's own descriptors. This also applies to
	// the shared-memory sidecar and to stores already open in this process.
	// The lstat above leaves a race a symlink swap could win, but the store
	// lives in a directory only its owner can write, and a redirected chmod
	// can only tighten a file the owner already controls.
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("protect SQLite file %q: %w", path, err)
	}
	return nil
}

// sqliteDataSource names the database at path for the connection that
// writes it.
func sqliteDataSource(mode StoreMode, path string) string {
	return sqliteSource(mode, path, false)
}

// sqliteReaderSource names the disk database at path for one of the
// connections that only read it.
func sqliteReaderSource(path string) string {
	return sqliteSource(ModeDisk, path, true)
}

func sqliteSource(mode StoreMode, path string, reader bool) string {
	query := make(url.Values)
	query.Set("_foreign_keys", "on")
	query.Set("_busy_timeout", "10000")
	// NORMAL leaves a commit in the write-ahead log without waiting for the
	// disk. A process crash loses nothing; a power loss or system crash can
	// lose the latest commits but leaves the database consistent. Sync is for
	// a caller that needs a commit on disk before it goes on.
	query.Set("_synchronous", "NORMAL")
	if !reader {
		query.Set("_txlock", "immediate")
	}
	query.Add("_pragma", "trusted_schema(OFF)")
	uri := url.URL{Scheme: "file"}
	if mode == ModeMemory {
		uri.Opaque = path
		query.Set("mode", "memory")
		query.Set("cache", "shared")
	} else {
		normalized := filepath.ToSlash(path)
		if !isWindowsDrivePath(normalized) && !filepath.IsAbs(path) {
			if absolute, err := filepath.Abs(path); err == nil {
				normalized = filepath.ToSlash(absolute)
			}
		}
		// Keep drive letters in the URI path. Without the leading slash,
		// net/url renders C:/... as file://C:/..., where SQLite interprets C:
		// as a forbidden URI authority instead of a Windows volume.
		if isWindowsDrivePath(normalized) {
			normalized = strings.ReplaceAll(normalized, "\\", "/")
			normalized = "/" + normalized
		}
		uri.Path = normalized
		// What a statement sets aside to undo itself stays in memory.
		query.Add("_pragma", "temp_store(MEMORY)")
		if reader {
			query.Add("_pragma", fmt.Sprintf("cache_size(-%d)", readCacheKiB))
			query.Add("_pragma", "query_only(ON)")
		} else {
			query.Add("_pragma", fmt.Sprintf("cache_size(-%d)", pageCacheKiB))
			query.Add("_pragma", fmt.Sprintf("wal_autocheckpoint(%d)", walCheckpointPages))
		}
	}
	uri.RawQuery = query.Encode()
	return uri.String()
}

// isWindowsDrivePath reports whether path starts with a drive letter, either
// as given or after filepath.Abs resolved a relative path on Windows.
func isWindowsDrivePath(path string) bool {
	return len(path) >= 3 && path[1] == ':' && (path[2] == '/' || path[2] == '\\')
}

func configureJournal(ctx context.Context, conn *sql.Conn, mode StoreMode) error {
	journal := "MEMORY"
	if mode == ModeDisk {
		journal = "WAL"
	}
	deadline := time.Now().Add(journalConfigRetryLimit)
	for {
		_, err := conn.ExecContext(ctx, "PRAGMA journal_mode = "+journal)
		if err == nil {
			break
		}
		if !isSQLiteBusy(err) || time.Now().After(deadline) {
			return fmt.Errorf("configure SQLite journal mode %s: %w", journal, err)
		}
		if err := sleepContext(ctx, journalConfigRetryDelay); err != nil {
			return fmt.Errorf("configure SQLite journal mode %s: %w", journal, err)
		}
	}
	if mode == ModeDisk {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA journal_size_limit = %d", journalSizeLimit)); err != nil {
			return fmt.Errorf("configure SQLite journal size: %w", err)
		}
	}
	return nil
}

func (s *SQLiteStore) startPeriodic(interval time.Duration, fn func()) {
	s.wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				fn()
			}
		}
	})
}

func (s *SQLiteStore) ensureOpen() error {
	if s.closed.Load() {
		return ErrStoreClosed
	}
	return nil
}

// Sync returns once the database holds every update accepted so far and
// every commit made so far is on disk. Commits otherwise reach the disk when
// SQLite next checkpoints its write-ahead log, so a caller about to do
// something it cannot undo, on the strength of what it just stored, calls
// Sync first. A memory store has no disk to wait for.
func (s *SQLiteStore) Sync(ctx context.Context) error {
	if err := s.writer.settle(ctx); err != nil {
		return err
	}
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.mode != ModeDisk {
		return nil
	}
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// A checkpoint syncs the log before it copies it into the database file,
	// and the file after. Another checkpointer holding WAL_CKPT_LOCK makes
	// PRAGMA wal_checkpoint(FULL) return (busy=1, logged=-1, checkpointed=-1)
	// without invoking the busy handler; retry until the checkpoint runs. If a
	// reader holds a snapshot so the copy cannot finish (checkpointed < logged),
	// SQLite may skip fsyncing the WAL, so fsync the -wal file directly.
	var busy, logged, checkpointed int64
	for {
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &logged, &checkpointed); err != nil {
			return fmt.Errorf("sync session database: %w", err)
		}
		if busy == 0 || logged >= 0 {
			break
		}
		// The other checkpoint may be a long one, and the wait for it keeps
		// the turn at the connection and the gate, both of which a store that
		// closes needs. Close flips closed before anything of its own waits
		// for either, and may cancel the store's context only after.
		if err := s.ensureOpen(); err != nil {
			return fmt.Errorf("sync session database: %w", err)
		}
		if err := sleepContext(ctx, 10*time.Millisecond); err != nil {
			return fmt.Errorf("sync session database: %w", err)
		}
	}
	if busy != 0 && checkpointed < logged {
		if err := syncWALFile(s.path); err != nil {
			return fmt.Errorf("sync session database wal: %w", err)
		}
	}
	return nil
}

func syncWALFile(dbPath string) error {
	walPath := dbPath + "-wal"
	f, err := os.OpenFile(walPath, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		// Fallback to read-only open when permissions disallow O_RDWR.
		f, err = os.Open(walPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	return errors.Join(syncErr, closeErr)
}

func (s *SQLiteStore) withWrite(ctx context.Context, fn func(*sql.Conn) error) error {
	return s.withTransaction(ctx, "BEGIN IMMEDIATE", fn)
}

func (s *SQLiteStore) withRead(ctx context.Context, fn func(*sql.Conn) error) error {
	return s.withTransaction(ctx, "BEGIN", fn)
}

// withTransaction runs fn in a transaction that sees every coordination
// update accepted so far: it waits for the ones still queued to be written.
func (s *SQLiteStore) withTransaction(ctx context.Context, begin string, fn func(*sql.Conn) error) error {
	if err := s.writer.settle(ctx); err != nil {
		return err
	}
	return s.withTransactionNow(ctx, begin, fn)
}

// enter waits for the caller's turn at the database's one connection, and
// leave ends it. database/sql hands a connection that comes free to one of
// its waiters picked at random. With thousands of sessions waiting, each for
// a fraction of a millisecond of work, that leaves a few of them waiting many
// times longer than the rest, past what their callers allow. Turns are taken
// in the order they were asked for.
func (s *SQLiteStore) enter(ctx context.Context) error {
	select {
	case s.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SQLiteStore) leave() { <-s.turn }

// queryer is what a read needs of a connection or of a pool of them.
type queryer interface {
	rowQuerier
	rowsQuerier
}

// look runs fn on what the store reads through when it needs no transaction:
// one of its readers, or for a memory store its one connection, in the
// caller's turn at it. The read does not settle. Nothing goes to the writing
// connection outside a turn: database/sql hands that connection to whoever
// waits for it in no order, so a crowd of readers would keep the caller whose
// turn it is waiting behind them. The caller holds dbMu.
func (s *SQLiteStore) look(ctx context.Context, fn func(queryer) error) error {
	if s.readers != nil {
		return fn(s.readers)
	}
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	return fn(s.db)
}

// withLook acquires dbMu for reading and runs fn via look.
func (s *SQLiteStore) withLook(ctx context.Context, fn func(queryer) error) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return s.look(ctx, fn)
}

// withOpenLook checks that the store is open under dbMu and runs fn via look.
func (s *SQLiteStore) withOpenLook(ctx context.Context, fn func(queryer) error) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return err
	}
	return s.look(ctx, fn)
}

// execNow runs one statement on the writing connection in the caller's turn
// at it, without settling. The caller holds dbMu.
func (s *SQLiteStore) execNow(ctx context.Context, query string, args ...any) error {
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	_, err := s.db.ExecContext(ctx, query, args...)
	return err
}

// execNowTimeout runs one statement under dbMu with a bounded timeout.
func (s *SQLiteStore) execNowTimeout(ctx context.Context, timeout time.Duration, query string, args ...any) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.execNow(opCtx, query, args...)
}

// withReadTransaction runs fn in a transaction that only reads and sees the
// database as of its start. A disk store runs it on one of its readers, so
// it does not wait its turn behind the writes; a memory store has the one
// connection.
func (s *SQLiteStore) withReadTransaction(ctx context.Context, fn func(*sql.Conn) error) error {
	s.dbMu.RLock()
	if s.readers == nil {
		s.dbMu.RUnlock()
		return s.withTransactionNow(ctx, "BEGIN", fn)
	}
	defer s.dbMu.RUnlock()
	conn, err := s.readers.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return runTransaction(ctx, conn, "BEGIN", func() error { return fn(conn) })
}

// withTransactionNow is withTransaction without the wait, for the writer.
func (s *SQLiteStore) withTransactionNow(ctx context.Context, begin string, fn func(*sql.Conn) error) error {
	return s.withTransactionThen(ctx, begin, fn, nil)
}

// withTransactionThen is withTransactionNow that runs then once fn's
// transaction has committed, before the caller's turn at the connection
// ends: whoever has the turn next finds what then did.
func (s *SQLiteStore) withTransactionThen(ctx context.Context, begin string, fn func(*sql.Conn) error, then func()) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := runTransaction(ctx, conn, begin, func() error { return fn(conn) }); err != nil {
		return err
	}
	if then != nil {
		then()
	}
	return nil
}

// runTransaction runs fn inside a transaction opened on conn with begin and
// commits it when fn succeeds. Rollback is armed before BEGIN is dispatched:
// cancellation can mask a BEGIN that SQLite already executed, and the
// connection must never return to the pool in an uncertain transaction.
//
// An error means the transaction did not commit. Cancellation can mask a
// COMMIT that SQLite already executed too, so a context that has ended ends
// the transaction before the commit, and the commit itself runs to its end.
func runTransaction(ctx context.Context, conn *sql.Conn, begin string, fn func() error) (err error) {
	committed := false
	defer func() {
		if !committed {
			rollbackConn(conn)
		}
	}()
	if _, err = conn.ExecContext(ctx, begin); err != nil {
		return err
	}
	if err = fn(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if _, err = conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func rollbackConn(conn *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = conn.ExecContext(ctx, "ROLLBACK")
}

// SQLite primary result codes for a lock held by another connection.
const (
	sqliteBusy   = 5
	sqliteLocked = 6
)

func isSQLiteBusy(err error) bool {
	sqliteErr, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return false
	}
	code := sqliteErr.Code() & 0xff
	return code == sqliteBusy || code == sqliteLocked
}

// isClosedDatabaseError reports whether err is the driver's response to using
// a closed database, which store shutdown predicts but cannot type: the
// driver surfaces it as text, not a sentinel.
func isClosedDatabaseError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "closed")
}

func (s *SQLiteStore) Close() error {
	s.mu.Lock()
	if !s.closed.CompareAndSwap(false, true) {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	s.writer.close()
	s.cancel(ErrStoreClosed)
	s.wg.Wait()
	// Wait for any in-flight Acquire calls to finish tracking or discarding
	// newly created sessions while s.db is still open.
	s.acquiring.Wait()

	s.mu.Lock()
	open := slices.AppendSeq(make([]*sqliteSession, 0, len(s.open)), maps.Keys(s.open))
	s.mu.Unlock()

	var closeErr error
	for _, session := range open {
		if err := session.close(context.Canceled); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	releaseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := s.releaseKept(releaseCtx, nil); err != nil && !isClosedDatabaseError(err) {
		closeErr = errors.Join(closeErr, err)
	}
	cancel()
	// Wait for any in-flight Promote holding dbMu to observe s.closed (or
	// finish attaching its update log) before writer.finish() tears down logs.
	s.dbMu.Lock()
	s.dbMu.Unlock()
	s.writer.finish()
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.readers != nil {
		if err := s.readers.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if err := s.db.Close(); err != nil {
		closeErr = errors.Join(closeErr, err)
	}
	return closeErr
}
