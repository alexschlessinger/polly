package sessions

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
)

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
			r.finished = true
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

func garbageCollectArtifacts(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `
		DELETE FROM artifact_blobs
		WHERE NOT EXISTS (
			SELECT 1 FROM session_artifacts
			WHERE session_artifacts.digest = artifact_blobs.digest
		) AND NOT EXISTS (SELECT 1 FROM swarm_artifacts WHERE swarm_artifacts.digest=artifact_blobs.digest)`)
	return err
}

// pinArtifacts publishes state.Pins to the family. A member publishes only
// artifacts it owns; the parent may also publish a direct child's.
func (s *sqliteSession) pinArtifacts(ctx context.Context, conn *sql.Conn, parent []byte, state *CoordinationState) error {
	if len(state.Pins) == 0 {
		return nil
	}
	owner := s.id
	if state.PinOwner != "" && state.PinOwner != state.ActorID {
		if state.ActorID != state.ParentID {
			return errors.New("members may publish only their own artifacts")
		}
		var err error
		owner, err = decodeSessionID(state.PinOwner)
		if err != nil {
			return err
		}
		if err := requireDirectChild(ctx, conn, owner, parent, "artifact owner"); err != nil {
			return err
		}
	}
	for _, id := range state.Pins {
		digest, err := artifactDigest(id)
		if err != nil {
			return err
		}
		var owns bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_artifacts WHERE session_id=? AND digest=?)`, owner, digest).Scan(&owns); err != nil {
			return err
		}
		if !owns {
			return errors.New("cannot publish an artifact the caller does not own")
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO swarm_artifacts VALUES(?,?)`, parent, digest); err != nil {
			return err
		}
	}
	return nil
}

// OpenPublishedArtifact grants the caller a private reference only after the
// family publication pin is checked atomically. Arbitrary private blobs remain
// inaccessible even if a member guesses their content digest.
// Metadata uses the stored byte count and a bounded content-type probe; the
// returned reader starts at byte zero and does not load the entire artifact.
func (s *sqliteSession) OpenPublishedArtifact(ctx context.Context, id string) (artifacts.Ref, io.ReadCloser, error) {
	digest, err := artifactDigest(id)
	if err != nil {
		return artifacts.Ref{}, nil, err
	}
	ref := artifacts.Ref{ID: id}
	err = s.leased(ctx, true, func(ctx context.Context, conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `SELECT b.byte_count FROM artifact_blobs b
			JOIN swarm_artifacts a ON a.digest=b.digest
			WHERE a.digest=? AND a.parent_id=(SELECT coalesce(parent_id,id) FROM sessions WHERE id=?)`, digest, s.id).Scan(&ref.Bytes)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("artifact is not published in this swarm")
		}
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT OR IGNORE INTO session_artifacts(session_id,digest) VALUES(?,?)`, s.id, digest)
		return err
	})
	if err != nil {
		return artifacts.Ref{}, nil, err
	}
	r, err := s.ArtifactStore().Open(ctx, id)
	if err != nil {
		return artifacts.Ref{}, nil, err
	}
	buffered := bufio.NewReaderSize(r, 512)
	probe, err := buffered.Peek(512)
	if err != nil && err != io.EOF {
		return artifacts.Ref{}, nil, errors.Join(err, r.Close())
	}
	ref.MIMEType = http.DetectContentType(probe)
	switch {
	case strings.HasPrefix(ref.MIMEType, "text/"):
		ref.Kind = artifacts.KindText
	case strings.HasPrefix(ref.MIMEType, "image/"):
		ref.Kind = artifacts.KindImage
		ref.ImageToken = "[image " + id + "]"
	default:
		ref.Kind = artifacts.KindBinary
	}
	return ref, &publishedArtifactReader{Reader: buffered, Closer: r}, nil
}

type publishedArtifactReader struct {
	io.Reader
	io.Closer
}
