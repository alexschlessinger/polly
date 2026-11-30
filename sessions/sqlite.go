package sessions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/messages"
	"modernc.org/sqlite"
)

const (
	schemaVersion     = 11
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
	cleanup  time.Duration

	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup

	closed atomic.Bool
	mu     sync.Mutex
	open   map[*sqliteSession]struct{}
	// byID finds the open handle on a session, which holds its lease.
	byID map[string]*sqliteSession
	// kept holds, by session id, the leases on sessions whose handle closed
	// and whose next handle the store expects soon.
	kept map[string]*keptLease

	coordination *coordinationCache
	writer       *coordinationWriter
}

type sqliteSession struct {
	store      *SQLiteStore
	id         []byte
	ownerToken []byte
	artifacts  *sqliteArtifactStore

	ctx    context.Context
	cancel context.CancelCauseFunc

	// name is the name the session was acquired under or last renamed to,
	// nil once it may have changed some other way.
	name atomic.Pointer[string]
	// closeDone is closed after closeErr is set; a later Close waits on it
	// and reads the result.
	closeDone chan struct{}
	closeErr  error

	closed atomic.Bool

	// leaseExpiry is when the lease this handle last took or renewed runs
	// out, in Unix nanoseconds. Until then no other handle can have taken it.
	leaseExpiry atomic.Int64
	// coord is what coordination updates answered from memory need to know
	// about this session's row. coordMu guards coord; family is coord.parent
	// for CoordinationRevision, which reads it without holding the family lock.
	family  atomic.Pointer[string]
	coordMu sync.Mutex
	coord   struct {
		// parent is the family's root; it never changes once known.
		parent []byte
		// sequence is the transcript's next sequence while known is set,
		// which it never is while writers is nonzero.
		sequence int64
		known    bool
		// writers counts operations in flight that may write the row some
		// other way, which makes sequence unknown until one asks again.
		writers int
	}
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

	db := sql.OpenDB(&statementConnector{dsn: dsn})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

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
		store.readers = sql.OpenDB(&statementConnector{dsn: sqliteReaderSource(dsnPath)})
		store.readers.SetMaxOpenConns(readConnections)
		store.readers.SetMaxIdleConns(readConnections)
		store.readers.SetConnMaxLifetime(0)
		store.readers.SetConnMaxIdleTime(0)
	}
	if config.Mode == ModeDisk {
		// What a store that is gone left in the update log belongs in the
		// database before anything reads it. A log that cannot be recovered
		// now stays for the next store to try.
		if err := store.recoverLogs(ctx, false); err != nil {
			slog.Warn("update_log_recovery_failed", "error", err)
		}
		store.writer.openLog(dsnPath)
	}
	if err := store.Expire(ctx); err != nil {
		store.writer.finish()
		return fail(fmt.Errorf("expire sessions at startup: %w", err))
	}
	store.wg.Add(2)
	go store.cleanupLoop()
	go store.leaseLoop()
	return store, nil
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

func (s *SQLiteStore) configureAndMigrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open SQLite connection: %w", err)
	}
	defer conn.Close()

	var quickCheck string
	if err := conn.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&quickCheck); err != nil {
		return fmt.Errorf("check session database: %w", err)
	}
	if quickCheck != "ok" {
		return fmt.Errorf("session database integrity check failed: %s", quickCheck)
	}

	// Every would-be migrator configures auto-vacuum before competing for the
	// schema write lock. Whichever connection wins therefore configures the
	// empty database before creating its first table. On existing databases this
	// is a no-op unless a VACUUM is run, so validation below still rejects an
	// incompatible setting.
	if s.mode == ModeDisk {
		if _, err := conn.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return fmt.Errorf("configure incremental auto-vacuum: %w", err)
		}
	}
	if err := configureJournal(ctx, conn, s.mode); err != nil {
		return err
	}
	if err := migrateSchema(ctx, conn); err != nil {
		return err
	}

	if err := validateSchema(ctx, conn); err != nil {
		return err
	}
	// foreign_key_check reports one row per violation; a clean database has none.
	var violation [4]any
	switch err := conn.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&violation[0], &violation[1], &violation[2], &violation[3]); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("check session database foreign keys: %w", err)
	default:
		return fmt.Errorf("session database contains foreign-key violations")
	}
	if s.mode == ModeDisk {
		var autoVacuum int
		if err := conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
			return fmt.Errorf("read session database auto-vacuum mode: %w", err)
		}
		if autoVacuum != 2 {
			return fmt.Errorf("session database auto-vacuum mode is %d, want incremental", autoVacuum)
		}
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

func migrateSchema(ctx context.Context, conn *sql.Conn) error {
	err := runTransaction(ctx, conn, "BEGIN IMMEDIATE", func() error {
		var version int
		if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("read version: %w", err)
		}
		if version > schemaVersion {
			return fmt.Errorf("database version %d is newer than supported version %d", version, schemaVersion)
		}
		if version == 0 {
			var tableCount int
			if err := conn.QueryRowContext(ctx, `
				SELECT count(*) FROM sqlite_master
				WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tableCount); err != nil {
				return fmt.Errorf("inspect unversioned database: %w", err)
			}
			if tableCount != 0 {
				return fmt.Errorf("refusing unrecognized unversioned database")
			}
		}
		// schemaMigrations[n] upgrades a version-n database to version n+1;
		// the loop records and names each step so no step can mis-number
		// itself.
		for ; version < schemaVersion; version++ {
			if err := schemaMigrations[version](ctx, conn); err != nil {
				return fmt.Errorf("apply v%d: %w", version+1, err)
			}
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
				return fmt.Errorf("record version %d: %w", version+1, err)
			}
		}
		if err := execAll(ctx, conn, unversionedSchema...); err != nil {
			return fmt.Errorf("create unversioned schema: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("session schema migration: %w", err)
	}
	return nil
}

// unversionedSchema is created on every open instead of by a migration.
// Older binaries validate only the tables and indexes they name, so they
// tolerate these, while a version bump would stop them opening a shared
// database.
var unversionedSchema = []string{
	// swarm_members' primary key leads with the parent, so pinning checks
	// and the cascade from a deleted session otherwise scan the table.
	`CREATE INDEX IF NOT EXISTS swarm_members_member_idx ON swarm_members(member_id)`,
	// The place up to which the database holds the updates of one owner of
	// the update log, written with the checkpoint that brought it there.
	`CREATE TABLE IF NOT EXISTS update_log_marks (
		owner BLOB PRIMARY KEY NOT NULL CHECK(length(owner) = 16),
		place INTEGER NOT NULL CHECK(place >= 0)
	) STRICT, WITHOUT ROWID`,
}

var schemaMigrations = [schemaVersion]func(context.Context, *sql.Conn) error{
	applySchemaV1, applySchemaV2, applySchemaV3, applySchemaV4, applySchemaV5, applySchemaV6, applySchemaV7, applySchemaV8, applySchemaV9, applySchemaV10, applySchemaV11,
}

// applySchemaV6 rebuilt session_reports to admit the paused status. Schema
// v9 drops the table, so there is nothing left to do.
func applySchemaV6(context.Context, *sql.Conn) error { return nil }

// applySchemaV8 indexes the artifact reference tables by digest. Their
// primary keys lead with the owner, so artifact garbage collection and the
// blob cascade otherwise scan both tables once per blob. Re-running on a
// database that has the indexes is harmless, as for v3, v4 and v7: tests
// rewind user_version on a migrated database to exercise the migrator.
func applySchemaV8(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE INDEX IF NOT EXISTS session_artifacts_digest_idx ON session_artifacts(digest)`,
		`CREATE INDEX IF NOT EXISTS swarm_artifacts_digest_idx ON swarm_artifacts(digest)`,
	)
}

// applySchemaV9 drops session_reports. A child's result travels as swarm mail
// and Metadata.SpawnOutcome, and nothing has posted a report since the launch
// paths were unified. Re-running is harmless.
func applySchemaV9(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn, `DROP TABLE IF EXISTS session_reports`)
}

// execAll runs statements in order and returns the first failure.
func execAll(ctx context.Context, conn *sql.Conn, statements ...string) error {
	for _, statement := range statements {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func applySchemaV1(ctx context.Context, conn *sql.Conn) error {
	return execAll(ctx, conn,
		`CREATE TABLE sessions (
			id BLOB PRIMARY KEY NOT NULL CHECK(length(id) = 16),
			name TEXT NOT NULL UNIQUE,
			retention TEXT NOT NULL CHECK(retention IN ('named','auto')),
			created_ns INTEGER NOT NULL,
			updated_ns INTEGER NOT NULL,
			ttl_ns INTEGER NOT NULL DEFAULT 0 CHECK(ttl_ns >= 0),
			ttl_explicit INTEGER NOT NULL DEFAULT 0 CHECK(ttl_explicit IN (0,1)),
			settings_json BLOB NOT NULL,
			next_sequence INTEGER NOT NULL DEFAULT 0 CHECK(next_sequence >= 0),
			has_turn INTEGER NOT NULL DEFAULT 0 CHECK(has_turn IN (0,1))
		) STRICT`,
		`CREATE INDEX sessions_updated_idx ON sessions(updated_ns DESC, name)`,
		`CREATE INDEX sessions_expiry_idx ON sessions(ttl_ns, updated_ns)`,
		`CREATE TABLE messages (
			session_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			sequence INTEGER NOT NULL CHECK(sequence >= 0),
			payload_json BLOB NOT NULL,
			PRIMARY KEY(session_id, sequence)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE artifact_blobs (
			digest BLOB PRIMARY KEY NOT NULL CHECK(length(digest) = 32),
			byte_count INTEGER NOT NULL CHECK(byte_count >= 0),
			chunk_count INTEGER NOT NULL CHECK(chunk_count >= 0),
			created_ns INTEGER NOT NULL
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE artifact_chunks (
			digest BLOB NOT NULL REFERENCES artifact_blobs(digest) ON DELETE CASCADE,
			chunk_index INTEGER NOT NULL CHECK(chunk_index >= 0),
			data BLOB NOT NULL CHECK(length(data) <= 1048576),
			PRIMARY KEY(digest, chunk_index)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE session_artifacts (
			session_id BLOB NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			digest BLOB NOT NULL REFERENCES artifact_blobs(digest) ON DELETE CASCADE,
			PRIMARY KEY(session_id, digest)
		) STRICT, WITHOUT ROWID`,
		`CREATE TABLE session_leases (
			session_id BLOB PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			owner_token BLOB NOT NULL CHECK(length(owner_token) = 16),
			heartbeat_ns INTEGER NOT NULL,
			expires_ns INTEGER NOT NULL
		) STRICT, WITHOUT ROWID`,
	)
}

// legacySystemPromptDefaults are the pre-display-contract default system
// prompts that v1 databases stored verbatim, both in settings_json and as the
// seeded system row at sequence 0. Schema v2 strips both, so a resumed
// context reads as persona-less and the request-time display contract is the
// only contract the model sees.
var legacySystemPromptDefaults = []string{
	"Your output will be displayed in a unix terminal. Be terse, 512 characters max. Do not use markdown.",
	"Your output will be displayed in a unix tui. Be terse. Use markdown where it aids readability. Use code blocks where appropriate, including for markdown.",
}

func isLegacySystemPrompt(s string) bool {
	return slices.Contains(legacySystemPromptDefaults, s)
}

// applySchemaV2 rewrites data, not shape, so the v1 table specs still describe
// the tables: it strips the legacy default prompts (settings_json and the
// seeded sequence-0 system row, renumbering the rest of that session) and
// moves --add text imports from the "=== name ===" Content form into the
// text-part-with-FileName form the writer produces now.
func applySchemaV2(ctx context.Context, conn *sql.Conn) error {
	if err := stripLegacySystemPrompts(ctx, conn); err != nil {
		return err
	}
	return upgradeImportedTextFiles(ctx, conn)
}

// applySchemaV3 added session_reports, the mailbox for a child agent's reply.
// Schema v9 drops it, so a database below v3 skips creating it.
func applySchemaV3(context.Context, *sql.Conn) error { return nil }

// applySchemaV4 links a session to the one that spawned it by id: a parent
// renamed or deleted no longer leaves its children pointing at a name. The
// link is filled from the parent name each row's settings carried until now,
// where a session by that name exists. Re-running is harmless.
func applySchemaV4(ctx context.Context, conn *sql.Conn) error {
	var hasColumn int
	if err := conn.QueryRowContext(ctx,
		"SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'parent_id'").Scan(&hasColumn); err != nil {
		return err
	}
	if hasColumn == 0 {
		if _, err := conn.ExecContext(ctx,
			"ALTER TABLE sessions ADD COLUMN parent_id BLOB REFERENCES sessions(id) ON DELETE SET NULL"); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx,
		"CREATE INDEX IF NOT EXISTS sessions_parent_idx ON sessions(parent_id)"); err != nil {
		return err
	}
	type link struct {
		id     []byte
		parent string
	}
	var links []link
	err := queryEach(ctx, conn, "SELECT id, settings_json FROM sessions WHERE parent_id IS NULL", nil, func(rows *sql.Rows) error {
		var id, settings []byte
		if err := rows.Scan(&id, &settings); err != nil {
			return err
		}
		var metadata Metadata
		if err := json.Unmarshal(settings, &metadata); err != nil {
			return fmt.Errorf("decode metadata: %w", err)
		}
		if metadata.Parent != "" {
			links = append(links, link{id: id, parent: metadata.Parent})
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, l := range links {
		if _, err := conn.ExecContext(ctx,
			"UPDATE sessions SET parent_id = (SELECT id FROM sessions WHERE name = ?) WHERE id = ?", l.parent, l.id); err != nil {
			return err
		}
	}
	return nil
}

// stripLegacySystemPrompts blanks a legacy default in settings_json and drops
// the seeded system row that repeats it. Untouched rows stay byte-identical,
// updated_ns stays put (a migration is not a use), and the gap left by the
// dropped row is closed because GetHistory requires contiguous sequences
// that account for next_sequence.
func stripLegacySystemPrompts(ctx context.Context, conn *sql.Conn) error {
	type settingsRow struct {
		id       []byte
		settings []byte
	}
	var rewrites []settingsRow
	err := queryEach(ctx, conn, "SELECT id, settings_json FROM sessions", nil, func(rows *sql.Rows) error {
		var id, raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		// Decode through Metadata, the blob's own codec, so every other
		// field round-trips unchanged.
		var metadata Metadata
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return fmt.Errorf("decode session settings: %w", err)
		}
		if !isLegacySystemPrompt(metadata.SystemPrompt) {
			return nil
		}
		metadata.SystemPrompt = ""
		settings, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		rewrites = append(rewrites, settingsRow{id: id, settings: settings})
		return nil
	})
	if err != nil {
		return err
	}
	for _, row := range rewrites {
		if _, err := conn.ExecContext(ctx, "UPDATE sessions SET settings_json = ? WHERE id = ?", row.settings, row.id); err != nil {
			return err
		}
	}

	var stripped [][]byte
	err = queryEach(ctx, conn, "SELECT session_id, payload_json FROM messages WHERE sequence = 0", nil, func(rows *sql.Rows) error {
		var id, payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		var message messages.ChatMessage
		if err := json.Unmarshal(payload, &message); err != nil {
			return fmt.Errorf("decode session message: %w", err)
		}
		if message.Role == messages.MessageRoleSystem && len(message.Parts) == 0 && isLegacySystemPrompt(message.Content) {
			stripped = append(stripped, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Renumbering moves every remaining row through a far-off range first,
	// so no intermediate step collides on the (session_id, sequence) key.
	const shift = int64(1) << 40
	for _, id := range stripped {
		for _, step := range []struct {
			sql  string
			args []any
		}{
			{"DELETE FROM messages WHERE session_id = ? AND sequence = 0", []any{id}},
			{"UPDATE messages SET sequence = sequence + ? WHERE session_id = ?", []any{shift, id}},
			{"UPDATE messages SET sequence = sequence - ? WHERE session_id = ?", []any{shift + 1, id}},
			{"UPDATE sessions SET next_sequence = next_sequence - 1 WHERE id = ?", []any{id}},
		} {
			if _, err := conn.ExecContext(ctx, step.sql, step.args...); err != nil {
				return err
			}
		}
	}
	return nil
}

// upgradeImportedTextFiles rewrites the v1 form of an --add text import, a
// context-import user message whose Content is "=== name ===\n<body>", into
// one text part carrying the same text plus FileName. The model-visible text
// is unchanged; the REPL can now show "[attached: name]" without parsing the
// header. Only rows flagged as context imports qualify, so a typed prompt
// that happens to start with the header is left alone.
func upgradeImportedTextFiles(ctx context.Context, conn *sql.Conn) error {
	type importRow struct {
		id       []byte
		sequence int64
		payload  []byte
	}
	var rewrites []importRow
	err := queryEach(ctx, conn, `SELECT session_id, sequence, payload_json FROM messages WHERE instr(payload_json, '"content":"=== ') > 0`, nil, func(rows *sql.Rows) error {
		var id, payload []byte
		var sequence int64
		if err := rows.Scan(&id, &sequence, &payload); err != nil {
			return err
		}
		var message messages.ChatMessage
		if err := json.Unmarshal(payload, &message); err != nil {
			return fmt.Errorf("decode session message: %w", err)
		}
		name, ok := importedTextFileName(message)
		if !ok {
			return nil
		}
		message.Parts = []messages.ContentPart{{Type: "text", Text: message.Content, FileName: name}}
		message.Content = ""
		upgraded, err := json.Marshal(message)
		if err != nil {
			return err
		}
		rewrites = append(rewrites, importRow{id: id, sequence: sequence, payload: upgraded})
		return nil
	})
	if err != nil {
		return err
	}
	for _, row := range rewrites {
		if _, err := conn.ExecContext(ctx, "UPDATE messages SET payload_json = ? WHERE session_id = ? AND sequence = ?", row.payload, row.id, row.sequence); err != nil {
			return err
		}
	}
	return nil
}

// importedTextFileName reports the file name of a v1-form --add text import.
func importedTextFileName(msg messages.ChatMessage) (string, bool) {
	if msg.Role != messages.MessageRoleUser || len(msg.Parts) != 0 {
		return "", false
	}
	if imported, _ := msg.Metadata[messages.MetadataKeyContextImport].(bool); !imported {
		return "", false
	}
	if !strings.HasPrefix(msg.Content, "=== ") {
		return "", false
	}
	lineEnd := strings.IndexByte(msg.Content, '\n')
	if lineEnd < 8 {
		return "", false
	}
	header := msg.Content[:lineEnd]
	if !strings.HasSuffix(header, " ===") {
		return "", false
	}
	name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(header, "=== "), " ==="))
	return name, name != ""
}

type schemaColumnSpec struct {
	name       string
	typeName   string
	notNull    int
	primaryKey int
	defaultSQL string
}

type schemaTableSpec struct {
	columns      []schemaColumnSpec
	withoutRowID int
	requiredSQL  []string
}

// schemaTables describes the current shape of every table; the comments name
// the schema version that introduced a table or column.
var schemaTables = map[string]schemaTableSpec{
	"sessions": {
		columns: []schemaColumnSpec{
			{"id", "BLOB", 1, 1, ""}, {"name", "TEXT", 1, 0, ""},
			{"retention", "TEXT", 1, 0, ""}, {"created_ns", "INTEGER", 1, 0, ""},
			{"updated_ns", "INTEGER", 1, 0, ""}, {"ttl_ns", "INTEGER", 1, 0, "0"},
			{"ttl_explicit", "INTEGER", 1, 0, "0"}, {"settings_json", "BLOB", 1, 0, ""},
			{"next_sequence", "INTEGER", 1, 0, "0"}, {"has_turn", "INTEGER", 1, 0, "0"},
			{"parent_id", "BLOB", 0, 0, ""}, // added by schema v4
		},
		requiredSQL: []string{
			"check(length(id)=16)", "check(retentionin('named','auto'))", "check(ttl_ns>=0)",
			"check(ttl_explicitin(0,1))", "check(next_sequence>=0)", "check(has_turnin(0,1))",
		},
	},
	"messages": {
		columns: []schemaColumnSpec{
			{"session_id", "BLOB", 1, 1, ""}, {"sequence", "INTEGER", 1, 2, ""},
			{"payload_json", "BLOB", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL:  []string{"check(sequence>=0)"},
	},
	"artifact_blobs": {
		columns: []schemaColumnSpec{
			{"digest", "BLOB", 1, 1, ""}, {"byte_count", "INTEGER", 1, 0, ""},
			{"chunk_count", "INTEGER", 1, 0, ""}, {"created_ns", "INTEGER", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL: []string{
			"check(length(digest)=32)", "check(byte_count>=0)", "check(chunk_count>=0)",
		},
	},
	"artifact_chunks": {
		columns: []schemaColumnSpec{
			{"digest", "BLOB", 1, 1, ""}, {"chunk_index", "INTEGER", 1, 2, ""},
			{"data", "BLOB", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL:  []string{"check(chunk_index>=0)", "check(length(data)<=1048576)"},
	},
	"session_artifacts": {
		columns: []schemaColumnSpec{
			{"session_id", "BLOB", 1, 1, ""}, {"digest", "BLOB", 1, 2, ""},
		},
		withoutRowID: 1,
	},
	"session_leases": {
		columns: []schemaColumnSpec{
			{"session_id", "BLOB", 1, 1, ""}, {"owner_token", "BLOB", 1, 0, ""},
			{"heartbeat_ns", "INTEGER", 1, 0, ""}, {"expires_ns", "INTEGER", 1, 0, ""},
		},
		withoutRowID: 1,
		requiredSQL:  []string{"check(length(owner_token)=16)"},
	},
	// schema v5
	"swarm_records":   {columns: []schemaColumnSpec{{"parent_id", "BLOB", 1, 1, ""}, {"kind", "TEXT", 1, 2, ""}, {"id", "TEXT", 1, 3, ""}, {"payload_json", "BLOB", 1, 0, ""}}},
	"swarm_artifacts": {columns: []schemaColumnSpec{{"parent_id", "BLOB", 1, 1, ""}, {"digest", "BLOB", 1, 2, ""}}},
	"swarm_members":   {columns: []schemaColumnSpec{{"parent_id", "BLOB", 1, 1, ""}, {"member_id", "BLOB", 1, 2, ""}}},
	// schema v7
	"model_metadata_cache": {columns: []schemaColumnSpec{{"cache_key", "TEXT", 1, 1, ""}, {"payload", "BLOB", 1, 0, ""}}},
	// schema v10
	"session_plans": {
		columns:      []schemaColumnSpec{{"session_id", "BLOB", 1, 1, ""}, {"mode", "TEXT", 1, 0, ""}, {"path", "TEXT", 1, 0, ""}, {"base", "TEXT", 1, 0, ""}, {"revision", "TEXT", 1, 0, ""}, {"snapshot", "TEXT", 1, 0, ""}},
		withoutRowID: 1,
		requiredSQL:  []string{"check(modein('draft','exited','accepted'))", "check(length(path)>0)"},
	},
	// schema v11
	"session_todos": {
		columns:      []schemaColumnSpec{{"session_id", "BLOB", 1, 1, ""}, {"number", "INTEGER", 1, 2, ""}, {"text", "TEXT", 1, 0, ""}, {"state", "TEXT", 1, 0, ""}, {"reason", "TEXT", 1, 0, ""}, {"plan_step", "INTEGER", 1, 0, ""}},
		withoutRowID: 1,
		requiredSQL:  []string{"check(number>0)", "check(length(text)>0)", "check(statein('pending','active','blocked','done'))", "check((state='blocked')=(length(reason)>0))", "check(plan_step>=0)"},
	},
	// unversioned
	"update_log_marks": {
		columns:      []schemaColumnSpec{{"owner", "BLOB", 1, 1, ""}, {"place", "INTEGER", 1, 0, ""}},
		withoutRowID: 1,
		requiredSQL:  []string{"check(length(owner)=16)", "check(place>=0)"},
	},
}

func validateSchema(ctx context.Context, conn *sql.Conn) error {
	for table, spec := range schemaTables {
		if err := validateSchemaTable(ctx, conn, table, spec); err != nil {
			return fmt.Errorf("session database table %s: %w", table, err)
		}
	}
	for index, columns := range map[string][]string{
		"sessions_parent_idx":          {"parent_id"},
		"sessions_updated_idx":         {"updated_ns", "name"},
		"sessions_expiry_idx":          {"ttl_ns", "updated_ns"},
		"session_artifacts_digest_idx": {"digest"}, // schema v8
		"swarm_artifacts_digest_idx":   {"digest"}, // schema v8
		"swarm_members_member_idx":     {"member_id"},
		"session_todos_step_idx":       {"session_id", "plan_step"},
		"session_todos_title_idx":      {"session_id", "text"},
	} {
		if err := requireIndexColumns(ctx, conn, index, columns); err != nil {
			return err
		}
	}
	if err := requireUniqueColumn(ctx, conn, "sessions", "name"); err != nil {
		return err
	}
	expectedForeignKeys := map[string]map[string]bool{
		"swarm_records":     {"parent_id>sessions.id:CASCADE": true},
		"swarm_artifacts":   {"parent_id>sessions.id:CASCADE": true, "digest>artifact_blobs.digest:CASCADE": true},
		"swarm_members":     {"parent_id>sessions.id:CASCADE": true, "member_id>sessions.id:CASCADE": true},
		"messages":          {"session_id>sessions.id:CASCADE": true},
		"artifact_chunks":   {"digest>artifact_blobs.digest:CASCADE": true},
		"session_artifacts": {"session_id>sessions.id:CASCADE": true, "digest>artifact_blobs.digest:CASCADE": true},
		"sessions":          {"parent_id>sessions.id:SET NULL": true},
		"session_leases":    {"session_id>sessions.id:CASCADE": true},
		"session_plans":     {"session_id>sessions.id:CASCADE": true},
		"session_todos":     {"session_id>sessions.id:CASCADE": true},
	}
	for table, expected := range expectedForeignKeys {
		if err := validateForeignKeys(ctx, conn, table, expected); err != nil {
			return err
		}
	}
	return nil
}

func validateSchemaTable(ctx context.Context, conn *sql.Conn, table string, spec schemaTableSpec) error {
	var actual []schemaColumnSpec
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA table_info(%q)", table), nil, func(rows *sql.Rows) error {
		var cid int
		var column schemaColumnSpec
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &column.name, &column.typeName, &column.notNull, &defaultValue, &column.primaryKey); err != nil {
			return err
		}
		if cid != len(actual) {
			return fmt.Errorf("non-contiguous column IDs")
		}
		column.defaultSQL = defaultValue.String
		actual = append(actual, column)
		return nil
	})
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(actual, spec.columns) {
		return fmt.Errorf("column shape differs: got %+v", actual)
	}
	var columnCount, withoutRowID, strict int
	if err := conn.QueryRowContext(ctx, `
		SELECT ncol,wr,strict FROM pragma_table_list
		WHERE schema='main' AND type='table' AND name=?`, table).Scan(&columnCount, &withoutRowID, &strict); err != nil {
		return err
	}
	if columnCount != len(spec.columns) || withoutRowID != spec.withoutRowID || strict != 1 {
		return fmt.Errorf("table flags differ (columns=%d without-rowid=%d strict=%d)", columnCount, withoutRowID, strict)
	}
	var createSQL string
	if err := conn.QueryRowContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&createSQL); err != nil {
		return err
	}
	compact := compactSchemaSQL(createSQL)
	for _, required := range spec.requiredSQL {
		if !strings.Contains(compact, required) {
			return fmt.Errorf("missing constraint %s", required)
		}
	}
	return nil
}

func compactSchemaSQL(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(value)), "")
}

// indexColumns lists the columns of index in key order.
func indexColumns(ctx context.Context, conn *sql.Conn, index string) ([]string, error) {
	var columns []string
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA index_info(%q)", index), nil, func(rows *sql.Rows) error {
		var sequence, cid int
		var name string
		if err := rows.Scan(&sequence, &cid, &name); err != nil {
			return err
		}
		columns = append(columns, name)
		return nil
	})
	return columns, err
}

func requireIndexColumns(ctx context.Context, conn *sql.Conn, index string, expected []string) error {
	columns, err := indexColumns(ctx, conn, index)
	if err != nil {
		return err
	}
	if !slices.Equal(columns, expected) {
		return fmt.Errorf("session database index %s has columns %v, want %v", index, columns, expected)
	}
	return nil
}

func requireUniqueColumn(ctx context.Context, conn *sql.Conn, table, column string) error {
	var uniqueIndexes []string
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA index_list(%q)", table), nil, func(rows *sql.Rows) error {
		var sequence, unique, partial int
		var name, origin string
		if err := rows.Scan(&sequence, &name, &unique, &origin, &partial); err != nil {
			return err
		}
		if unique == 1 && partial == 0 {
			uniqueIndexes = append(uniqueIndexes, name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, index := range uniqueIndexes {
		columns, err := indexColumns(ctx, conn, index)
		if err != nil {
			return err
		}
		if slices.Equal(columns, []string{column}) {
			return nil
		}
	}
	return fmt.Errorf("session database table %s lacks UNIQUE(%s)", table, column)
}

func validateForeignKeys(ctx context.Context, conn *sql.Conn, table string, expected map[string]bool) error {
	actual := make(map[string]bool)
	err := queryEach(ctx, conn, fmt.Sprintf("PRAGMA foreign_key_list(%q)", table), nil, func(rows *sql.Rows) error {
		var id, sequence int
		var parent, from, to, onUpdate, onDelete, match string
		if err := rows.Scan(&id, &sequence, &parent, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			return err
		}
		actual[from+">"+parent+"."+to+":"+strings.ToUpper(onDelete)] = true
		return nil
	})
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(actual, expected) {
		return fmt.Errorf("session database table %s foreign keys differ: got %v", table, actual)
	}
	return nil
}

func (s *SQLiteStore) cleanupLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cleanup)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			_ = s.Expire(s.ctx)
		}
	}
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
	// and the file after. Another process reading the database can keep the
	// copy from finishing; the log is synced all the same.
	var busy, logged, checkpointed int64
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(FULL)").Scan(&busy, &logged, &checkpointed); err != nil {
		return fmt.Errorf("sync session database: %w", err)
	}
	return nil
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

func (s *SQLiteStore) track(session *sqliteSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return false
	}
	s.open[session] = struct{}{}
	s.byID[string(session.id)] = session
	// A lease taken in the database replaced whichever one was kept.
	delete(s.kept, string(session.id))
	return true
}

func (s *SQLiteStore) untrack(session *sqliteSession) {
	s.mu.Lock()
	delete(s.open, session)
	if s.byID[string(session.id)] == session {
		delete(s.byID, string(session.id))
	}
	s.mu.Unlock()
}

// handle returns this store's open handle on the session id, if it has one.
func (s *SQLiteStore) handle(id string) *sqliteSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byID[id]
}

// drives reports whether this store drives the family rooted at root.
func (s *SQLiteStore) drives(root string) bool {
	holder := s.handle(root)
	return holder != nil && !holder.closed.Load() && holder.leaseFresh()
}

// driver returns the handle through which this store drives the family
// rooted at root: its handle on the root session, session itself when that
// is the root, while the handle's lease cannot have run out. A family the
// store drives is answered from memory; nobody else changes its records.
func (s *SQLiteStore) driver(session *sqliteSession, root string) *sqliteSession {
	holder := session
	if string(session.id) != root {
		holder = s.handle(root)
	}
	if holder == nil || holder.closed.Load() || !holder.leaseFresh() {
		return nil
	}
	return holder
}

// Acquire opens or creates name and obtains its exclusive lease.
func (s *SQLiteStore) Acquire(ctx context.Context, name string, options AcquireOptions) (Session, error) {
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	if err := validateSessionName(name); err != nil {
		return nil, err
	}
	if options.Parent != "" {
		if err := validateSessionName(options.Parent); err != nil {
			return nil, fmt.Errorf("parent: %w", err)
		}
	}
	if options.Member && !options.create {
		return nil, errors.New("only Create makes a session a member")
	}
	if session := s.retake(name, options.ExpectedID); session != nil {
		return session, nil
	}
	owner, err := randomBytes(16)
	if err != nil {
		return nil, fmt.Errorf("generate session lease owner: %w", err)
	}

	acquireCtx, acquireCancel := context.WithCancel(ctx)
	stopStoreCancel := context.AfterFunc(s.ctx, acquireCancel)
	defer func() {
		stopStoreCancel()
		acquireCancel()
	}()
	waitCtx, cancel := context.WithTimeout(acquireCtx, leaseAcquireTimeout)
	defer cancel()
	recovered := false
	// waitErr says why waiting for the lease ended: the caller gave up, the
	// store closed, or the acquire timeout elapsed with the session busy.
	waitErr := func() error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if cause := context.Cause(s.ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("%w: %s", ErrSessionInUse, name)
	}
	for {
		// Taken before the lease is, so it never outlasts the stored one.
		_, expiry := leaseWindow()
		id, created, busy, err := s.tryAcquire(waitCtx, name, options, owner, recovered)
		if errors.Is(err, errRecoverLogs) {
			recovered = true
			if err = s.recoverLogs(waitCtx, false); err == nil {
				continue
			}
		}
		if err == nil && busy && s.yieldKept(waitCtx, id) {
			// The lease was this store's own, kept for a handle that would
			// have asked for the session by the name and id it had.
			continue
		}
		if err == nil && !busy {
			session := s.newSession(id, owner, name, expiry)
			if !s.track(session) {
				// The store closed while the lease was taken. A session
				// created for this handle is nobody's: it goes with the
				// lease, since a family would keep a member for good.
				session.cancel(ErrStoreClosed)
				if created != nil {
					_ = s.discardCreated(context.Background(), id, owner)
				} else {
					_ = s.releaseLease(context.Background(), id, owner)
				}
				return nil, ErrStoreClosed
			}
			// What this store remembers of a family the session roots was
			// read while anyone could change it. From here on the store
			// drives the family, and reads it once more to start from.
			release := s.coordination.holdFamilyUninterruptible(string(id))
			s.coordination.forget(id)
			if created != nil && options.Member {
				// A member's handle knows the row just written for it, so
				// its first update of the family asks the database for
				// nothing, and the store can keep its lease when it closes.
				session.remember(created.root, created.sequence)
			}
			release()
			return session, nil
		}
		if err != nil && !isSQLiteBusy(err) {
			if waitCtx.Err() != nil {
				return nil, waitErr()
			}
			return nil, fmt.Errorf("acquire session %q: %w", name, err)
		}
		if sleepContext(waitCtx, leaseRetryInterval) != nil {
			return nil, waitErr()
		}
	}
}

// sleepContext waits for d, or returns ctx's cause if it ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(d):
		return nil
	}
}

// leaseWindow returns the current time and the moment a lease renewed now
// goes stale.
func leaseWindow() (now time.Time, expiresNS int64) {
	now = time.Now().UTC()
	return now, now.Add(leaseStaleAfter).UnixNano()
}

// extendLease renews the lease on id if owner still holds it.
func extendLease(ctx context.Context, conn execer, id, owner []byte, nowNS, expiresNS int64) (owned bool, err error) {
	result, err := conn.ExecContext(ctx, `
		UPDATE session_leases
		SET heartbeat_ns = ?, expires_ns = ?
		WHERE session_id = ? AND owner_token = ?`, nowNS, expiresNS, id, owner)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// sessionIDByName resolves a session name; a missing one is ErrSessionNotFound.
func sessionIDByName(ctx context.Context, conn rowQuerier, name string) ([]byte, error) {
	var id []byte
	err := conn.QueryRowContext(ctx, "SELECT id FROM sessions WHERE name = ?", name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	return id, err
}

// deleteSessions removes the sessions matching where, collecting the
// artifacts they alone referenced, and reports whether any row went.
func deleteSessions(ctx context.Context, conn *sql.Conn, where string, args ...any) (bool, error) {
	result, err := conn.ExecContext(ctx, "DELETE FROM sessions WHERE "+where, args...)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	return true, garbageCollectArtifacts(ctx, conn)
}

// tryAcquire takes the lease on name once, or reports the session busy: its
// lease is somebody's. It does not settle: no pending
// update touches a row it reads or writes. A lease that ran out may be all
// that is left of a store whose update log still holds the session's last
// messages, so unless recovered says the log was just recovered, tryAcquire
// asks for that with errRecoverLogs before it takes such a lease.
func (s *SQLiteStore) tryAcquire(ctx context.Context, name string, options AcquireOptions, owner []byte, recovered bool) (id []byte, created *createdSession, busy bool, err error) {
	now, expiresNS := leaseWindow()
	nowNS := now.UnixNano()
	err = s.withTransactionNow(ctx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		var storedID []byte
		var updatedNS, ttlNS int64
		err := conn.QueryRowContext(ctx,
			"SELECT id, updated_ns, ttl_ns FROM sessions WHERE name = ?", name).Scan(&storedID, &updatedNS, &ttlNS)
		if options.ExpectedID != "" && (errors.Is(err, sql.ErrNoRows) || err == nil && hex.EncodeToString(storedID) != options.ExpectedID) {
			return ErrSessionNotFound
		}
		if err == nil && expiredAt(updatedNS, ttlNS, nowNS) {
			// The session idled past its TTL: retire it now instead of
			// serving stale history until the next sweep observes it. A live
			// lease means an active holder, so the guarded delete leaves the
			// row alone and the lease upsert below reports busy.
			retired, deleteErr := deleteSessions(ctx, conn, "id = ? AND NOT "+retainedSQL, storedID, nowNS)
			if deleteErr != nil {
				return deleteErr
			}
			if retired {
				err = sql.ErrNoRows
			}
		}
		if err == nil && options.create {
			return fmt.Errorf("%w: %s", ErrSessionExists, name)
		}
		if errors.Is(err, sql.ErrNoRows) {
			if options.ExistingOnly || options.ExpectedID != "" {
				return ErrSessionNotFound
			}
			if created, err = s.createSession(ctx, conn, name, options, now); err != nil {
				return err
			}
			storedID = created.id
		} else if err != nil {
			return err
		}
		if !recovered && s.mode == ModeDisk {
			var stale bool
			if err := conn.QueryRowContext(ctx,
				"SELECT EXISTS(SELECT 1 FROM session_leases WHERE session_id = ? AND expires_ns <= ?)", storedID, nowNS).Scan(&stale); err != nil {
				return err
			}
			if stale {
				return errRecoverLogs
			}
		}

		result, err := conn.ExecContext(ctx, `
			INSERT INTO session_leases(session_id,owner_token,heartbeat_ns,expires_ns)
			VALUES(?,?,?,?)
			ON CONFLICT(session_id) DO UPDATE SET
				owner_token=excluded.owner_token,
				heartbeat_ns=excluded.heartbeat_ns,
				expires_ns=excluded.expires_ns
			WHERE session_leases.expires_ns <= ?`, storedID, owner, nowNS, expiresNS, nowNS)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		id, busy = storedID, changed == 0
		return nil
	})
	if err != nil {
		created = nil
	}
	return id, created, busy, err
}

// createdSession is what createSession wrote of a new session's row: its id,
// the root of its family, which is its parent or itself, and its
// transcript's next sequence.
type createdSession struct {
	id, root []byte
	sequence int64
}

// createSession inserts the session name with the store's default settings,
// its transcript seeded with the default system prompt, and returns what it
// wrote. With options.Member it also makes the session a member of the
// family its parent roots, which only the store that holds the parent does.
func (s *SQLiteStore) createSession(ctx context.Context, conn *sql.Conn, name string, options AcquireOptions, now time.Time) (*createdSession, error) {
	id, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	metadata := cloneMetadata(s.defaults)
	if err := configureNew(metadata, options.configure); err != nil {
		return nil, err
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
	var parentID []byte
	metadata.Parent = options.Parent
	if options.Parent != "" {
		if parentID, err = sessionIDByName(ctx, conn, options.Parent); err != nil {
			return nil, fmt.Errorf("parent %q: %w", options.Parent, err)
		}
	}
	settings, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode default session metadata: %w", err)
	}
	nowNS := now.UnixNano()
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO sessions
		(id,name,retention,created_ns,updated_ns,ttl_ns,ttl_explicit,settings_json,next_sequence,parent_id)
		VALUES(?,?,?,?,?,?,?,?,0,?)`, id, name, retention, nowNS, nowNS, int64(metadata.TTL), ttlExplicit, settings, parentID); err != nil {
		return nil, err
	}
	// The seed row needs the session row first; record its sequence after.
	next, err := seedSystemPrompt(ctx, conn, id, metadata.SystemPrompt)
	if err != nil {
		return nil, err
	}
	if next > 0 {
		if _, err := conn.ExecContext(ctx, "UPDATE sessions SET next_sequence = ? WHERE id = ?", next, id); err != nil {
			return nil, err
		}
	}
	created := &createdSession{id: id, root: id, sequence: next}
	if parentID != nil {
		created.root = parentID
	}
	if options.Member {
		if err := s.registerCreated(ctx, conn, parentID, id); err != nil {
			return nil, fmt.Errorf("parent %q: %w", options.Parent, err)
		}
	}
	return created, nil
}

// registerCreated makes the session a transaction is creating a member of
// the family its parent roots. A family's members are its root's to name, so
// the parent must be a root, and this store must hold its lease.
func (s *SQLiteStore) registerCreated(ctx context.Context, conn *sql.Conn, parent, member []byte) error {
	root := s.handle(string(parent))
	if root == nil {
		return errors.New("a member's parent must be open in the store that creates it")
	}
	if _, held, err := leasedSequence(ctx, conn, parent, root.ownerToken); err != nil {
		return err
	} else if !held {
		return ErrSessionLeaseLost
	}
	var nested bool
	if err := conn.QueryRowContext(ctx, `SELECT parent_id IS NOT NULL FROM sessions WHERE id = ?`, parent).Scan(&nested); err != nil {
		return err
	}
	if nested {
		return errors.New("only the root of a family has members")
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO swarm_members VALUES(?,?)`, parent, member)
	return err
}

// discardCreated deletes a session the store created under the lease owner
// and could not hand to its caller.
func (s *SQLiteStore) discardCreated(ctx context.Context, id, owner []byte) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.execNow(ctx, `DELETE FROM sessions WHERE id = ? AND EXISTS
		(SELECT 1 FROM session_leases WHERE session_id = sessions.id AND owner_token = ?)`, id, owner)
}

func (s *SQLiteStore) releaseLease(ctx context.Context, id, owner []byte) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	releaseCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.execNow(releaseCtx, "DELETE FROM session_leases WHERE session_id = ? AND owner_token = ?", id, owner)
}

// SQLite primary result codes for a lock held by another connection.
const (
	sqliteBusy   = 5
	sqliteLocked = 6
)

func isSQLiteBusy(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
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

func (s *SQLiteStore) Delete(ctx context.Context, name string) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if err := validateSessionName(name); err != nil {
		return err
	}
	// A lease this store only keeps is no use of the session.
	s.yieldKeptNamed(ctx, name)
	nowNS := time.Now().UTC().UnixNano()
	deleted := false
	err := s.withWrite(ctx, func(conn *sql.Conn) error {
		id, err := sessionIDByName(ctx, conn, name)
		if errors.Is(err, ErrSessionNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		var active bool
		if err := conn.QueryRowContext(ctx,
			"SELECT "+leaseActiveSQL("sessions.id")+" FROM sessions WHERE id = ?", nowNS, id).Scan(&active); err != nil {
			return err
		}
		if active {
			return fmt.Errorf("%w: %s", ErrSessionInUse, name)
		}
		deleted, err = deleteSessions(ctx, conn, "id = ?", id)
		return err
	})
	if err != nil {
		return fmt.Errorf("delete session %q: %w", name, err)
	}
	if deleted {
		s.incrementalVacuum(ctx)
	}
	return nil
}

func (s *SQLiteStore) List(ctx context.Context) ([]string, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	var names []string
	err := s.look(ctx, func(db queryer) error {
		return queryEach(ctx, db, "SELECT name FROM sessions ORDER BY name", nil, func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			names = append(names, name)
			return nil
		})
	})
	return names, err
}

func (s *SQLiteStore) Exists(ctx context.Context, name string) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return false, err
	}
	if err := validateSessionName(name); err != nil {
		return false, nil
	}
	var exists bool
	err := s.look(ctx, func(db queryer) error {
		return db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE name = ?)", name).Scan(&exists)
	})
	return exists, err
}

// GetMetadata reads one session's metadata by name: one indexed row, where
// GetAllMetadata scans and decodes every session.
func (s *SQLiteStore) GetMetadata(ctx context.Context, name string) (*Metadata, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	if err := validateSessionName(name); err != nil {
		return nil, ErrSessionNotFound
	}
	var snap sessionSnapshot
	err := s.look(ctx, func(db queryer) (err error) {
		snap, err = scanSnapshotWhere(ctx, db, "s.name = ?", name)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	return metadataFromSnapshot(snap)
}

func (s *SQLiteStore) GetAllMetadata(ctx context.Context) (map[string]*Metadata, error) {
	summaries, err := s.ListSummaries(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*Metadata, len(summaries))
	for _, summary := range summaries {
		result[summary.Metadata.Name] = summary.Metadata
	}
	return result, nil
}

func (s *SQLiteStore) ListSummaries(ctx context.Context) ([]SessionSummary, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	nowNS := time.Now().UTC().UnixNano()
	var result []SessionSummary
	err := s.look(ctx, func(db queryer) error {
		return queryEach(ctx, db, "SELECT "+snapshotColumns+","+leaseActiveSQL("s.id")+snapshotFrom+`
			ORDER BY s.updated_ns DESC,s.name`, []any{nowNS}, func(rows *sql.Rows) error {
			var snap sessionSnapshot
			var inUse bool
			if err := rows.Scan(append(snap.scanTargets(), &inUse)...); err != nil {
				return err
			}
			metadata, err := metadataFromSnapshot(snap)
			if err != nil {
				return err
			}
			result = append(result, SessionSummary{ID: hex.EncodeToString(snap.id), ParentID: hex.EncodeToString(snap.parentID), Metadata: metadata, MessageCount: int(snap.nextSeq), InUse: inUse && !s.keeps(snap.id)})
			return nil
		})
	})
	return result, err
}

func (s *SQLiteStore) GetLast(ctx context.Context) (string, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if err := s.ensureOpen(); err != nil {
		return "", err
	}
	var name string
	err := s.look(ctx, func(db queryer) error {
		return db.QueryRowContext(ctx, "SELECT name FROM sessions ORDER BY updated_ns DESC, name LIMIT 1").Scan(&name)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// swarmPinnedSQL matches a session the swarm tables keep alive: a member of a
// family, or a parent whose records (and, by cascade, members, mailboxes and
// paused executions) would vanish with it. TTL sweeps leave both alone until
// the family is cleaned up explicitly.
const swarmPinnedSQL = `(EXISTS (SELECT 1 FROM swarm_members WHERE member_id=sessions.id)
			      OR EXISTS (SELECT 1 FROM swarm_records WHERE parent_id=sessions.id))`

// leaseActiveSQL matches a live lease on the session id names (a column
// reference or a bind parameter); it binds the current time once.
func leaseActiveSQL(id string) string {
	return `EXISTS (SELECT 1 FROM session_leases WHERE session_leases.session_id = ` + id + ` AND session_leases.expires_ns > ?)`
}

// retainedSQL matches a session a TTL sweep leaves alone: pinned by a swarm
// or held by a live lease. It binds the current time once.
var retainedSQL = `(` + swarmPinnedSQL + ` OR ` + leaseActiveSQL("sessions.id") + `)`

// expiredSQL matches a session idle past its TTL; it binds the current time
// twice. expiredAt is the same rule for values already read.
const expiredSQL = `(sessions.ttl_ns > 0 AND sessions.updated_ns <= ? AND sessions.ttl_ns <= ? - sessions.updated_ns)`

func expiredAt(updatedNS, ttlNS, nowNS int64) bool {
	return ttlNS > 0 && updatedNS <= nowNS && ttlNS <= nowNS-updatedNS
}

// visibleSession reports whether lease-free readers may still see the
// session id: it is not idle past its TTL, or a live lease or swarm pin keeps
// it (a swarm parent or member outlives its TTL until the family is cleaned
// up). It also reports the live lease, for a view's InUse. An invisible
// session is ErrSessionNotFound.
func visibleSession(ctx context.Context, conn rowQuerier, id []byte, updatedNS, ttlNS, nowNS int64) (inUse bool, err error) {
	var pinned bool
	if err := conn.QueryRowContext(ctx, "SELECT "+leaseActiveSQL("sessions.id")+", "+swarmPinnedSQL+" FROM sessions WHERE id = ?", nowNS, id).Scan(&inUse, &pinned); err != nil {
		return false, err
	}
	if !inUse && !pinned && expiredAt(updatedNS, ttlNS, nowNS) {
		return false, ErrSessionNotFound
	}
	return inUse, nil
}

func (s *SQLiteStore) Expire(ctx context.Context) error {
	if err := s.ensureOpen(); err != nil {
		return err
	}
	nowNS := time.Now().UTC().UnixNano()
	deleted := false
	err := s.withWrite(ctx, func(conn *sql.Conn) (err error) {
		deleted, err = deleteSessions(ctx, conn, expiredSQL+" AND NOT "+retainedSQL, nowNS, nowNS, nowNS)
		return err
	})
	if err != nil {
		return err
	}
	if deleted {
		s.incrementalVacuum(ctx)
	}
	return nil
}

func (s *SQLiteStore) incrementalVacuum(ctx context.Context) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.mode != ModeDisk || ctx.Err() != nil {
		return
	}
	_ = s.execNow(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", boundedVacuumPages))
}

func (s *SQLiteStore) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.writer.close()
	s.cancel(ErrStoreClosed)
	s.wg.Wait()

	s.mu.Lock()
	open := make([]*sqliteSession, 0, len(s.open))
	for session := range s.open {
		open = append(open, session)
	}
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

// validateSessionName rejects a name that cannot be a session's resume handle.
func validateSessionName(name string) error {
	var reason string
	switch {
	case name == "":
		reason = "name cannot be empty"
	case strings.ContainsAny(name, "/\\:*?\"<>|"):
		reason = "name contains invalid characters"
	case name == "." || name == "..":
		reason = "name is reserved"
	case strings.HasPrefix(name, " ") || strings.HasSuffix(name, " ") ||
		strings.HasPrefix(name, ".") || strings.HasSuffix(name, "."):
		reason = "name cannot start or end with spaces or dots"
	case strings.ContainsFunc(name, func(r rune) bool { return r < 32 || r == 127 }):
		reason = "name contains control characters"
	default:
		return nil
	}
	return fmt.Errorf("invalid session name %q: %s", name, reason)
}

func randomBytes(size int) ([]byte, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}
	return value, nil
}

func metadataFromSnapshot(snap sessionSnapshot) (*Metadata, error) {
	var metadata Metadata
	if err := json.Unmarshal(snap.settings, &metadata); err != nil {
		return nil, fmt.Errorf("decode metadata for session %q: %w", snap.name, err)
	}
	canonicalizeTitle(&metadata)
	metadata.Name = snap.name
	metadata.Created = time.Unix(0, snap.createdNS).UTC()
	metadata.LastUsed = time.Unix(0, snap.updatedNS).UTC()
	metadata.TTL = time.Duration(snap.ttlNS)
	// The parent is the linked session's current name; a session whose
	// parent is gone keeps the last name it knew.
	if snap.parent.Valid {
		metadata.Parent = snap.parent.String
	}
	return &metadata, nil
}

func garbageCollectArtifacts(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `
		DELETE FROM artifact_blobs
		WHERE NOT EXISTS (
			SELECT 1 FROM session_artifacts
			WHERE session_artifacts.digest = artifact_blobs.digest
		) AND NOT EXISTS (SELECT 1 FROM swarm_artifacts WHERE swarm_artifacts.digest=artifact_blobs.digest)`)
	return err
}

func (s *sqliteSession) Context() context.Context {
	return s.ctx
}

// leaseFresh reports whether this handle certainly still holds its lease:
// another handle can take it only once it has run out.
func (s *sqliteSession) leaseFresh() bool {
	return time.Now().UnixNano() < s.leaseExpiry.Load()-int64(leaseStaleAfter/4)
}

// alive fails with the cause when the session or the caller is already done.
func (s *sqliteSession) alive(ctx context.Context) error {
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	if ctx != nil {
		return context.Cause(ctx)
	}
	return nil
}

// operationContext derives a context canceled by either the caller or the
// session. A session or caller that is already done fails fast with its cause.
func (s *sqliteSession) operationContext(ctx context.Context) (context.Context, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := s.alive(ctx); err != nil {
		return nil, nil, err
	}
	opCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	cleanup := func() {
		stop()
		cancel()
	}
	return opCtx, cleanup, nil
}

func (s *sqliteSession) mapError(caller context.Context, err error) error {
	if err == nil {
		return nil
	}
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	if caller != nil && caller.Err() != nil {
		return context.Cause(caller)
	}
	return err
}

func (s *sqliteSession) loseLease() error {
	s.cancel(ErrSessionLeaseLost)
	return ErrSessionLeaseLost
}

// leased runs fn inside a store transaction (a write one when write is set)
// after confirming this session still holds its lease. The context passed to
// fn ends with the caller's or the session's; errors are mapped to the cause.
// A write finds the session's rows as every accepted update left them: what
// is pending for the session is written first, in the same transaction.
func (s *sqliteSession) leased(ctx context.Context, write bool, fn func(context.Context, *sql.Conn) error) error {
	return s.leasedWrite(ctx, write, false, fn)
}

// leasedSettled is leased for a write that replaces the session's transcript.
// It settles first: once the transcript starts over, an update accepted for
// the old one must be behind the store's checkpoint, where whoever recovers
// the log leaves it alone.
func (s *sqliteSession) leasedSettled(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	return s.leasedWrite(ctx, true, true, fn)
}

func (s *sqliteSession) leasedWrite(ctx context.Context, write, settle bool, fn func(context.Context, *sql.Conn) error) error {
	if write {
		// A write may move the row a coordination update answers from
		// memory. When this session belongs to a known family, serialize
		// briefly against that family's lock so every update accepted before
		// this write is queued ahead of the wait in withTransaction; standalone
		// sessions take only their own leaf coordMu.
		s.coordMu.Lock()
		parent := s.coord.parent
		if parent == nil {
			s.coord.writers++
			s.coord.known = false
			s.coordMu.Unlock()
		} else {
			s.coordMu.Unlock()
			release, err := s.store.coordination.holdFamily(ctx, string(parent))
			if err != nil {
				return err
			}
			s.coordMu.Lock()
			s.coord.writers++
			s.coord.known = false
			s.coordMu.Unlock()
			release()
		}
		defer func() {
			s.coordMu.Lock()
			s.coord.writers--
			s.coordMu.Unlock()
		}()
	}
	if !write || settle {
		return s.leasedUntracked(ctx, write, fn)
	}
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	writer := s.store.writer
	var pending []pendingPart
	err = s.store.withTransactionThen(opCtx, "BEGIN IMMEDIATE", func(conn *sql.Conn) error {
		if err := s.requireLease(opCtx, conn); err != nil {
			return err
		}
		var err error
		if pending, err = writer.pendingFor(s.id, s.ownerToken); err != nil {
			return err
		}
		for i := range pending {
			if _, err := writePendingSession(opCtx, conn, &pending[i].session, false); err != nil {
				return err
			}
		}
		return fn(opCtx, conn)
	}, func() { writer.wrote(pending) })
	return s.mapError(ctx, err)
}

// leasedUntracked is leased for the coordination paths, which hold the cache
// and keep the session's remembered row themselves.
func (s *sqliteSession) leasedUntracked(ctx context.Context, write bool, fn func(context.Context, *sql.Conn) error) error {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	transaction := s.store.withRead
	if write {
		transaction = s.store.withWrite
	}
	err = transaction(opCtx, func(conn *sql.Conn) error {
		if err := s.requireLease(opCtx, conn); err != nil {
			return err
		}
		return fn(opCtx, conn)
	})
	return s.mapError(ctx, err)
}

// readSnapshot reads this session's row and checks its lease in one query,
// under an operation context with mapped errors. It does not settle: the row
// is as of the last checkpoint, and GetMetadata adds what is pending.
func (s *sqliteSession) readSnapshot(ctx context.Context) (sessionSnapshot, error) {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return sessionSnapshot{}, err
	}
	defer cleanup()
	s.store.dbMu.RLock()
	defer s.store.dbMu.RUnlock()
	var snap sessionSnapshot
	err = s.store.look(opCtx, func(db queryer) (err error) {
		snap, err = scanSnapshotWhere(opCtx, db, `s.id = ? AND EXISTS (
			SELECT 1 FROM session_leases WHERE session_id = s.id AND owner_token = ?)`, s.id, s.ownerToken)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = s.loseLease()
	}
	return snap, s.mapError(ctx, err)
}

// confirmLease checks the lease without reading the session row, for callers
// that need no session data. A handle whose lease is fresh holds it without
// asking the database; one that cannot be sure reads the stored lease, as a
// read of the transcript would.
func (s *sqliteSession) confirmLease(ctx context.Context) error {
	if s.leaseFresh() {
		return s.alive(ctx)
	}
	return s.leasedRead(ctx, func(context.Context, *sql.Conn) error { return nil })
}

func (s *sqliteSession) requireLease(ctx context.Context, conn rowQuerier) error {
	var expiresNS int64
	err := conn.QueryRowContext(ctx, `
		SELECT expires_ns FROM session_leases
		WHERE session_id = ? AND owner_token = ?`, s.id, s.ownerToken).Scan(&expiresNS)
	if errors.Is(err, sql.ErrNoRows) {
		return s.loseLease()
	}
	return err
}

// leasedRead is leased for a read that does not settle: its caller adds what
// is pending for the rows it reads.
func (s *sqliteSession) leasedRead(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	opCtx, cleanup, err := s.operationContext(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	err = s.store.withReadTransaction(opCtx, func(conn *sql.Conn) error {
		if err := s.requireLease(opCtx, conn); err != nil {
			return err
		}
		return fn(opCtx, conn)
	})
	return s.mapError(ctx, err)
}

func (s *sqliteSession) GetHistory(ctx context.Context) ([]messages.ChatMessage, error) {
	// What is pending is read first: a checkpoint that lands between the two
	// reads moves messages into the table, never out of both.
	start, tail := s.store.writer.pendingTail(s.id)
	var payloads [][]byte
	err := s.leasedRead(ctx, func(ctx context.Context, conn *sql.Conn) error {
		next, err := nextSequence(ctx, conn, s.id)
		if err != nil {
			return err
		}
		payloads, err = readHistoryPayloads(ctx, conn, s.id, next)
		return err
	})
	if err != nil {
		return nil, err
	}
	if stored := int64(len(payloads)); stored < start+int64(len(tail)) {
		if stored < start {
			return nil, fmt.Errorf("session message sequence is corrupt: read %d messages, pending ones start at %d", stored, start)
		}
		payloads = append(payloads, tail[stored-start:]...)
	}
	// Decoding is the larger part of the cost and needs no connection.
	return decodeHistory(payloads)
}

func nextSequence(ctx context.Context, conn rowQuerier, id []byte) (int64, error) {
	var next int64
	err := conn.QueryRowContext(ctx, "SELECT next_sequence FROM sessions WHERE id = ?", id).Scan(&next)
	return next, err
}

// appendMessages stores msgs at sequences next, next+1, ... and returns the
// sequence after the last one.
func appendMessages(ctx context.Context, conn *sql.Conn, id []byte, next int64, msgs []messages.ChatMessage) (int64, error) {
	payloads, err := encodeMessages(msgs)
	if err != nil {
		return 0, err
	}
	return insertMessages(ctx, conn, id, next, payloads)
}

func encodeMessages(msgs []messages.ChatMessage) ([][]byte, error) {
	payloads := make([][]byte, len(msgs))
	for i, msg := range msgs {
		payload, err := json.Marshal(msg)
		if err != nil {
			return nil, fmt.Errorf("encode message %d: %w", i, err)
		}
		payloads[i] = payload
	}
	return payloads, nil
}

// insertMessages is appendMessages for messages already encoded.
func insertMessages(ctx context.Context, conn *sql.Conn, id []byte, next int64, payloads [][]byte) (int64, error) {
	for i, payload := range payloads {
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO messages(session_id,sequence,payload_json) VALUES(?,?,?)",
			id, next+int64(i), payload); err != nil {
			return 0, err
		}
	}
	return next + int64(len(payloads)), nil
}

// touchSQL advances updated_ns to now, and strictly past its old value even
// within one clock tick, so ReadView revisions never repeat. Binds now.
const touchSQL = "updated_ns = max(updated_ns + 1, ?)"

// recordTurn commits appended messages: it moves next_sequence past them,
// touches the session and marks it as having had a turn.
func recordTurn(ctx context.Context, conn *sql.Conn, id []byte, next, nowNS int64) error {
	_, err := conn.ExecContext(ctx,
		"UPDATE sessions SET next_sequence = ?, "+touchSQL+", has_turn = 1 WHERE id = ?", next, nowNS, id)
	return err
}

// seedSystemPrompt stores prompt, when there is one, as the sequence-0 system
// message of an empty transcript and returns the next sequence.
func seedSystemPrompt(ctx context.Context, conn *sql.Conn, id []byte, prompt string) (int64, error) {
	if prompt == "" {
		return 0, nil
	}
	return appendMessages(ctx, conn, id, 0, []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: prompt}})
}

func (s *sqliteSession) AddMessage(ctx context.Context, message messages.ChatMessage) error {
	return s.AddMessages(ctx, []messages.ChatMessage{message})
}

func (s *sqliteSession) AddMessages(ctx context.Context, messagesToAdd []messages.ChatMessage) error {
	if len(messagesToAdd) == 0 {
		return s.alive(ctx)
	}

	nowNS := time.Now().UTC().UnixNano()
	return s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		next, err := nextSequence(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if next, err = appendMessages(ctx, conn, s.id, next, messagesToAdd); err != nil {
			return err
		}
		return recordTurn(ctx, conn, s.id, next, nowNS)
	})
}

func (s *sqliteSession) Clear(ctx context.Context) error {
	nowNS := time.Now().UTC().UnixNano()
	err := s.leasedSettled(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, metadata, err := loadMetadata(ctx, conn, s.id)
		if err != nil {
			return err
		}
		s.store.writer.noteReset(s.id)
		next, err := replaceSessionContents(ctx, conn, s.id, metadata)
		if err != nil {
			return err
		}
		if err := writeTranscriptIdentity(ctx, conn, s.id, nil, next); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx,
			"UPDATE sessions SET next_sequence = ?, "+touchSQL+" WHERE id = ?", next, nowNS, s.id)
		return err
	})
	if err == nil {
		s.store.incrementalVacuum(ctx)
	}
	return err
}

// Reset atomically replaces the session settings and conversation contents.
// Canonical identity and timestamps remain owned by the store; the supplied
// metadata controls all other settings, including the rebuilt system message.
func (s *sqliteSession) Reset(ctx context.Context, info *Metadata) error {
	return s.storeSettings(ctx, info, true)
}

func (s *sqliteSession) SetMetadata(ctx context.Context, info *Metadata) error {
	return s.storeSettings(ctx, info, false)
}

// storeSettings writes info as the session's settings, keeping the fields the
// store owns. With replace, the transcript and unpinned artifacts go too;
// otherwise a write that changes nothing is skipped, since it is not a use.
func (s *sqliteSession) storeSettings(ctx context.Context, info *Metadata, replace bool) error {
	if info == nil {
		return fmt.Errorf("metadata cannot be nil")
	}
	metadata := cloneMetadata(info)
	now := time.Now().UTC()
	transaction := s.leasedSettled
	if !replace {
		transaction = func(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
			return s.leased(ctx, true, fn)
		}
	}
	err := transaction(ctx, func(ctx context.Context, conn *sql.Conn) error {
		snap, current, err := loadMetadata(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if err := adoptStoredFields(metadata, current); err != nil {
			return err
		}
		next := snap.nextSeq
		if replace {
			metadata.Transcript = nil
			s.store.writer.noteReset(s.id)
			if next, err = replaceSessionContents(ctx, conn, s.id, metadata); err != nil {
				return err
			}
		} else {
			// LastUsed is storage state too; compare everything else.
			metadata.LastUsed = current.LastUsed
			if reflect.DeepEqual(metadata, current) {
				return nil
			}
		}
		metadata.LastUsed = now
		settings, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("encode session metadata: %w", err)
		}
		_, err = conn.ExecContext(ctx, `
			UPDATE sessions
			SET `+touchSQL+`, ttl_ns = ?, ttl_explicit = ?, settings_json = ?, next_sequence = ?
			WHERE id = ?`, now.UnixNano(), int64(metadata.TTL), snap.ttlExplicitFor(metadata.TTL), settings, next, s.id)
		return err
	})
	if err == nil && replace {
		s.store.incrementalVacuum(ctx)
	}
	return err
}

// adoptStoredFields overwrites the fields of metadata that the store owns
// (identity, creation time, parent link, spawn record and title) with the
// stored values in current, and rejects a negative TTL.
func adoptStoredFields(metadata, current *Metadata) error {
	metadata.Name = current.Name
	metadata.Created = current.Created
	metadata.Parent = current.Parent
	metadata.Transcript = current.Transcript
	preserveSpawnMetadata(metadata, current)
	metadata.Title, metadata.TitleSource = current.Title, current.TitleSource
	if metadata.TTL < 0 {
		return fmt.Errorf("session TTL cannot be negative")
	}
	return nil
}

// ttlExplicitFor reports the ttl_explicit flag after a write of ttl: an
// implicit TTL becomes explicit the first time a caller changes it.
func (snap sessionSnapshot) ttlExplicitFor(ttl time.Duration) int {
	if snap.ttlExplicit == 0 && int64(ttl) != snap.ttlNS {
		return 1
	}
	return snap.ttlExplicit
}

func replaceSessionContents(ctx context.Context, conn *sql.Conn, sessionID []byte, metadata *Metadata) (int64, error) {
	if _, err := conn.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ?", sessionID); err != nil {
		return 0, err
	}
	next, err := seedSystemPrompt(ctx, conn, sessionID, metadata.SystemPrompt)
	if err != nil {
		return 0, err
	}
	// Workspace evidence is session state, independent of transcript resets.
	var baseline, report []byte
	if metadata.ChangeBaseline != nil {
		baseline, _ = artifactDigest(metadata.ChangeBaseline.Pack.ID)
	}
	if metadata.WorkspaceChanges != nil {
		report, _ = artifactDigest(metadata.WorkspaceChanges.ID)
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM session_artifacts WHERE session_id = ? AND digest != COALESCE(?,X'') AND digest != COALESCE(?,X'')", sessionID, baseline, report); err != nil {
		return 0, err
	}
	if err := garbageCollectArtifacts(ctx, conn); err != nil {
		return 0, err
	}
	return next, nil
}

func (s *sqliteSession) GetName(ctx context.Context) (string, error) {
	// Only this handle renames the session while its lease stands, so the
	// name it knows is the stored one.
	if name := s.name.Load(); name != nil && s.leaseFresh() {
		return *name, s.alive(ctx)
	}
	snap, err := s.readSnapshot(ctx)
	return snap.name, err
}

func (s *sqliteSession) Rename(ctx context.Context, newName string) error {
	if err := validateSessionName(newName); err != nil {
		return err
	}
	now := time.Now().UTC()
	// Unknown until the rename is known to have landed.
	s.name.Store(nil)
	err := s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		snap, metadata, err := loadMetadata(ctx, conn, s.id)
		if err != nil {
			return err
		}
		if snap.name != newName {
			if _, err := sessionIDByName(ctx, conn, newName); err == nil {
				return fmt.Errorf("session %q already exists", newName)
			} else if !errors.Is(err, ErrSessionNotFound) {
				return err
			}
		}
		metadata.Name = newName
		metadata.LastUsed = now
		if snap.ttlExplicit == 0 {
			metadata.TTL = 0
			snap.ttlNS = 0
		}
		settings, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `
			UPDATE sessions
			SET name = ?, retention = 'named', `+touchSQL+`, ttl_ns = ?, settings_json = ?
			WHERE id = ?`, newName, now.UnixNano(), snap.ttlNS, settings, s.id)
		return err
	})
	if err == nil {
		s.name.Store(&newName)
	}
	return err
}

func (s *sqliteSession) GetMetadata(ctx context.Context) (*Metadata, error) {
	// Read first, as in GetHistory: a checkpoint in between moves what is
	// pending into the row.
	identity, usedNS, outcome := s.store.writer.pendingIdentity(s.id)
	snap, err := s.readSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := metadataFromSnapshot(snap)
	if err != nil {
		return nil, err
	}
	if identity != nil && (metadata.Transcript == nil || metadata.Transcript.Sequence <= identity.Sequence) {
		metadata.Transcript = identity
	}
	if used := time.Unix(0, usedNS).UTC(); usedNS > 0 && used.After(metadata.LastUsed) {
		metadata.LastUsed = used
	}
	if metadata.SpawnOutcome == "" {
		metadata.SpawnOutcome = outcome
	}
	return metadata, nil
}

// First-run identity and outcome are write-once. Preserve them inside the
// transaction so a stale settings snapshot cannot erase a concurrent finish.
func preserveSpawnMetadata(metadata, current *Metadata) {
	if current.SwarmID != "" {
		metadata.SwarmID = current.SwarmID
	}
	if current.ExecutionContext != "" {
		metadata.ExecutionContext = current.ExecutionContext
	}
	if current.SpawnCallID != "" {
		metadata.SpawnCallID = current.SpawnCallID
	}
	if current.SpawnOutcome != "" {
		metadata.SpawnOutcome = current.SpawnOutcome
	}
}

func (s *sqliteSession) CacheSessionID(ctx context.Context) (string, error) {
	// The id never changes; the read only confirms the lease.
	if err := s.confirmLease(ctx); err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte("polly-cache-session-v1\x00"), s.id...))
	return hex.EncodeToString(digest[:]), nil
}

func (s *sqliteSession) ArtifactStore() artifacts.Store {
	return s.artifacts
}

func (s *sqliteSession) Close() error {
	return s.close(context.Canceled)
}

func (s *sqliteSession) close(cause error) error {
	if !s.closed.CompareAndSwap(false, true) {
		<-s.closeDone
		return s.closeErr
	}
	// A handle closed for no other reason than that its work is done may
	// leave its lease with the store.
	orderly := cause == context.Canceled && s.ctx.Err() == nil
	s.cancel(cause)
	defer s.store.untrack(s)
	var result error
	defer func() {
		s.closeErr = result
		close(s.closeDone)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// An update answered from memory runs under its family's lock and checks
	// this handle first, so after one turn at that lock none is under way on
	// this session or on a family it roots.
	cache := s.store.coordination
	s.coordMu.Lock()
	parent := s.coord.parent
	s.coordMu.Unlock()
	lockRoot := string(s.id)
	if parent != nil {
		lockRoot = string(parent)
	}
	release := cache.holdFamilyUninterruptible(lockRoot)
	// A family this session rooted is no longer the store's to answer for
	// from memory, where it may hold values that were never written.
	cache.forget(s.id)
	s.coordMu.Lock()
	kept := &keptLease{
		lease:    lease{id: s.id, token: s.ownerToken},
		name:     s.name.Load(),
		root:     string(s.coord.parent),
		expiry:   s.leaseExpiry.Load(),
		since:    time.Now(),
		sequence: s.coord.sequence,
		known:    s.coord.known && s.coord.writers == 0,
	}
	s.coordMu.Unlock()
	release()
	if orderly && s.store.keep(s, kept) {
		return nil
	}
	// The members of a family this session rooted are nobody's to wake now.
	err := s.store.releaseKept(ctx, func(member *keptLease) bool { return member.root == string(s.id) })
	err = errors.Join(err, s.store.release(ctx, kept.lease))
	if s.store.closed.Load() && isClosedDatabaseError(err) {
		err = nil
	}
	result = err
	return result
}

type sqliteArtifactStore struct {
	session  *sqliteSession
	readOnly bool
}

func (s *sqliteArtifactStore) Put(ctx context.Context, blob artifacts.Blob) (artifacts.Ref, error) {
	if s.readOnly {
		return artifacts.Ref{}, ErrReadOnlyView
	}
	ref := artifacts.RefForBlob(blob)
	digest, err := artifactDigest(ref.ID)
	if err != nil {
		return artifacts.Ref{}, err
	}
	chunkCount := chunkCountFor(int64(len(blob.Data)))
	err = s.session.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		var storedBytes, storedChunks int64
		err := conn.QueryRowContext(ctx,
			"SELECT byte_count,chunk_count FROM artifact_blobs WHERE digest = ?", digest).Scan(&storedBytes, &storedChunks)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO artifact_blobs(digest,byte_count,chunk_count,created_ns)
				VALUES(?,?,?,?)`, digest, len(blob.Data), chunkCount, time.Now().UTC().UnixNano()); err != nil {
				return err
			}
			for index := range chunkCount {
				start := int(index) * artifactChunkSize
				end := min(start+artifactChunkSize, len(blob.Data))
				if _, err := conn.ExecContext(ctx, `
					INSERT INTO artifact_chunks(digest,chunk_index,data) VALUES(?,?,?)`,
					digest, index, blob.Data[start:end]); err != nil {
					return err
				}
			}
		case err != nil:
			return err
		default:
			if storedBytes != int64(len(blob.Data)) || storedChunks != chunkCount {
				return fmt.Errorf("%w: digest size mismatch", ErrArtifactCorrupt)
			}
			if err := verifyStoredArtifact(ctx, conn, digest, storedBytes, storedChunks); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(ctx,
			"INSERT OR IGNORE INTO session_artifacts(session_id,digest) VALUES(?,?)",
			s.session.id, digest)
		return err
	})
	if err != nil {
		return artifacts.Ref{}, err
	}
	return ref, nil
}

func verifyStoredArtifact(ctx context.Context, conn *sql.Conn, digest []byte, expectedBytes, expectedChunks int64) error {
	hasher := sha256.New()
	var index, size int64
	err := queryEach(ctx, conn, `
		SELECT chunk_index,data FROM artifact_chunks
		WHERE digest = ? ORDER BY chunk_index`, []any{digest}, func(rows *sql.Rows) error {
		var storedIndex int64
		var data []byte
		if err := rows.Scan(&storedIndex, &data); err != nil {
			return err
		}
		if err := checkChunk(storedIndex, index, expectedChunks, data); err != nil {
			return err
		}
		_, _ = hasher.Write(data)
		size += int64(len(data))
		index++
		return nil
	})
	if err != nil {
		return err
	}
	if index != expectedChunks {
		return fmt.Errorf("%w: stored chunk count is %d, declared %d", ErrArtifactCorrupt, index, expectedChunks)
	}
	return checkArtifactTotals(size, expectedBytes, hasher.Sum(nil), digest)
}

// chunkCountFor is the number of artifactChunkSize chunks n bytes occupy.
func chunkCountFor(n int64) int64 {
	return (n + artifactChunkSize - 1) / artifactChunkSize
}

// checkChunk validates the stored chunk at index against the one wanted:
// every chunk but the last of count is full, and none exceeds the chunk size.
func checkChunk(index, want, count int64, data []byte) error {
	if index != want || len(data) > artifactChunkSize || (want < count-1 && len(data) != artifactChunkSize) {
		return fmt.Errorf("%w: invalid chunk %d", ErrArtifactCorrupt, want)
	}
	return nil
}

// checkArtifactTotals compares a fully read artifact with its declared size
// and digest.
func checkArtifactTotals(readBytes, expected int64, sum, digest []byte) error {
	if readBytes != expected || !equalBytes(sum, digest) {
		return fmt.Errorf("%w: digest or size mismatch", ErrArtifactCorrupt)
	}
	return nil
}

func (s *sqliteArtifactStore) Open(ctx context.Context, id string) (reader io.ReadCloser, err error) {
	s.session.store.dbMu.RLock()
	defer s.session.store.dbMu.RUnlock()
	opCtx, cleanup, err := s.session.operationContext(ctx)
	if err != nil {
		return nil, err
	}
	// The reader owns the operation context on success only.
	defer func() {
		if reader == nil {
			cleanup()
		}
	}()
	digest, err := artifactDigest(id)
	if err != nil {
		return nil, err
	}
	if err := s.requireReadAccess(opCtx); err != nil {
		return nil, s.session.mapError(ctx, err)
	}
	var byteCount, chunkCount int64
	err = s.session.store.look(opCtx, func(db queryer) error {
		return db.QueryRowContext(opCtx, `
			SELECT artifact_blobs.byte_count,artifact_blobs.chunk_count
			FROM artifact_blobs
			JOIN session_artifacts ON session_artifacts.digest = artifact_blobs.digest
			WHERE session_artifacts.session_id = ? AND artifact_blobs.digest = ?`,
			s.session.id, digest).Scan(&byteCount, &chunkCount)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, s.session.mapError(ctx, err)
	}
	if chunkCount != chunkCountFor(byteCount) {
		return nil, fmt.Errorf("%w: invalid artifact dimensions", ErrArtifactCorrupt)
	}
	return &artifactReader{
		session:    s.session,
		ctx:        opCtx,
		cleanup:    cleanup,
		digest:     digest,
		expected:   byteCount,
		chunkCount: chunkCount,
		hasher:     sha256.New(),
	}, nil
}

func (s *sqliteArtifactStore) RemoveAll(ctx context.Context) error {
	if s.readOnly {
		return ErrReadOnlyView
	}
	err := s.session.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx,
			"DELETE FROM session_artifacts WHERE session_id = ?", s.session.id); err != nil {
			return err
		}
		return garbageCollectArtifacts(ctx, conn)
	})
	if err == nil {
		s.session.store.incrementalVacuum(ctx)
	}
	return err
}

type artifactReader struct {
	session *sqliteSession
	ctx     context.Context
	cleanup func()
	digest  []byte
	hasher  hash.Hash

	expected   int64
	chunkCount int64
	chunkIndex int64
	readBytes  int64
	chunk      []byte
	chunkPos   int
	finished   bool
	closed     bool
	mu         sync.Mutex
}

func (r *artifactReader) Read(p []byte) (int, error) {
	store := r.session.store
	store.dbMu.RLock()
	defer store.dbMu.RUnlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	if cause := context.Cause(r.session.ctx); cause != nil {
		return 0, cause
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := r.ctx.Err(); err != nil {
		return 0, r.session.mapError(r.ctx, err)
	}
	if r.finished {
		return 0, io.EOF
	}

	for len(r.chunk) == r.chunkPos {
		if r.chunkIndex == r.chunkCount {
			r.finished = true
			var storedChunks int64
			if err := store.look(r.ctx, func(db queryer) error {
				return db.QueryRowContext(r.ctx, "SELECT count(*) FROM artifact_chunks WHERE digest = ?", r.digest).Scan(&storedChunks)
			}); err != nil {
				return 0, r.session.mapError(r.ctx, err)
			}
			if storedChunks != r.chunkCount {
				return 0, fmt.Errorf("%w: stored chunk count is %d, declared %d", ErrArtifactCorrupt, storedChunks, r.chunkCount)
			}
			if err := checkArtifactTotals(r.readBytes, r.expected, r.hasher.Sum(nil), r.digest); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		var storedIndex int64
		var data []byte
		err := store.look(r.ctx, func(db queryer) error {
			return db.QueryRowContext(r.ctx, `
				SELECT chunk_index,data FROM artifact_chunks
				WHERE digest = ? AND chunk_index = ?`, r.digest, r.chunkIndex).Scan(&storedIndex, &data)
		})
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%w: missing chunk %d", ErrArtifactCorrupt, r.chunkIndex)
		}
		if err != nil {
			return 0, r.session.mapError(r.ctx, err)
		}
		if err := checkChunk(storedIndex, r.chunkIndex, r.chunkCount, data); err != nil {
			return 0, err
		}
		r.chunk = data
		r.chunkPos = 0
		r.chunkIndex++
	}

	n := copy(p, r.chunk[r.chunkPos:])
	_, _ = r.hasher.Write(r.chunk[r.chunkPos : r.chunkPos+n])
	r.chunkPos += n
	r.readBytes += int64(n)
	if r.readBytes > r.expected {
		return n, fmt.Errorf("%w: stored bytes exceed declared size", ErrArtifactCorrupt)
	}
	if r.chunkPos == len(r.chunk) {
		r.chunk = nil
		r.chunkPos = 0
	}
	return n, nil
}

func (r *artifactReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.chunk = nil
	r.cleanup()
	return nil
}

func artifactDigest(id string) ([]byte, error) {
	if !artifacts.ValidID(id) {
		return nil, artifacts.ErrInvalidID
	}
	// ValidID guarantees the "sha256:" suffix is lowercase hex of the right
	// length, so this decode cannot fail.
	digest, _ := hex.DecodeString(strings.TrimPrefix(id, "sha256:"))
	return digest, nil
}

func equalBytes(left, right []byte) bool {
	return subtle.ConstantTimeCompare(left, right) == 1
}
