package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	blobGenerationName = ".blob-generation"
	blobGenerationSize = 33
)

var blobGenerationPattern = regexp.MustCompile(`^[0-9a-f]{32}\n$`)

type blobGenerationState uint8

const (
	blobGenerationMissing blobGenerationState = iota
	blobGenerationMalformed
	blobGenerationValid
)

func initializeBlobAccounting(db *sql.DB, root, blobs string) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS store_stats (
		singleton INTEGER PRIMARY KEY CHECK(singleton=1),
		physical_bytes INTEGER NOT NULL CHECK(physical_bytes>=0),
		committed_generation TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return openError("initialize_blob_accounting", err)
	}

	// A clean existing store opens read-only without beginning a write
	// transaction or touching the marker.
	generation, state, err := inspectBlobGeneration(root)
	if err != nil {
		return err
	}
	if state == blobGenerationValid {
		var committed string
		err := db.QueryRow(`SELECT committed_generation FROM store_stats WHERE singleton=1`).Scan(&committed)
		if err == nil && committed == generation {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return openError("initialize_blob_accounting", err)
		}
	}

	// Marker creation/repair and the first singleton row are serialized with
	// every publisher. A concurrent first Open rechecks state after the lock.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return openError("lock_blob_accounting", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO store_stats(singleton,physical_bytes,committed_generation) VALUES(1,0,'')`); err != nil {
		return openError("initialize_blob_accounting", err)
	}
	generation, err = ensureBlobGeneration(root)
	if err != nil {
		return err
	}
	var committed string
	if err := tx.QueryRow(`SELECT committed_generation FROM store_stats WHERE singleton=1`).Scan(&committed); err != nil {
		return openError("initialize_blob_accounting", err)
	}
	if committed != generation {
		if err := reconcilePhysicalUsageTx(context.Background(), tx, blobs, generation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return openError("update_blob_accounting", err)
	}
	return nil
}

func inspectBlobGeneration(root string) (string, blobGenerationState, error) {
	path := filepath.Join(root, blobGenerationName)
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", blobGenerationMissing, nil
	}
	if err != nil {
		return "", blobGenerationMissing, openError("inspect_blob_generation", err)
	}
	f, err := openVerifiedPrivateMarker(path, os.O_RDONLY)
	if err != nil {
		return "", blobGenerationMissing, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, blobGenerationSize+1))
	closeErr := f.Close()
	if readErr != nil {
		return "", blobGenerationMissing, openError("read_blob_generation", readErr)
	}
	if closeErr != nil {
		return "", blobGenerationMissing, openError("read_blob_generation", closeErr)
	}
	if len(data) != blobGenerationSize || !blobGenerationPattern.Match(data) {
		return "", blobGenerationMalformed, nil
	}
	return strings.TrimSuffix(string(data), "\n"), blobGenerationValid, nil
}

func readBlobGeneration(root string) (string, error) {
	generation, state, err := inspectBlobGeneration(root)
	if err != nil {
		return "", err
	}
	switch state {
	case blobGenerationValid:
		return generation, nil
	case blobGenerationMissing:
		return "", openError("read_blob_generation", fs.ErrNotExist)
	default:
		return "", storageError("blob generation marker requires recovery")
	}
}

func ensureBlobGeneration(root string) (string, error) {
	generation, state, err := inspectBlobGeneration(root)
	if err != nil {
		return "", err
	}
	switch state {
	case blobGenerationValid:
		return generation, nil
	case blobGenerationMissing:
		return writeBlobGeneration(root, true, "create_blob_generation")
	case blobGenerationMalformed:
		return writeBlobGeneration(root, false, "recover_blob_generation")
	default:
		return "", storageError("blob generation marker is unavailable")
	}
}

// writeBlobGeneration is the only marker writer. Replacement is allowed only
// after the existing path has been verified as a private regular file.
func writeBlobGeneration(root string, create bool, operation string) (string, error) {
	path := filepath.Join(root, blobGenerationName)
	var f *os.File
	var err error
	if create {
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	} else {
		f, err = openVerifiedPrivateMarker(path, os.O_WRONLY)
	}
	if err != nil {
		return "", openError(operation, err)
	}
	if create && !openedMarkerMatchesPath(path, f, nil) {
		f.Close()
		return "", storageError("new blob generation marker is unsafe")
	}
	if !create {
		if err := f.Truncate(0); err != nil {
			f.Close()
			return "", openError(operation, err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			f.Close()
			return "", openError(operation, err)
		}
	}
	generation := randomHex(16)
	if _, err = f.WriteString(generation + "\n"); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", openError(operation, err)
	}
	if err := syncDirectory(root); err != nil {
		return "", err
	}
	return generation, nil
}

func openVerifiedPrivateMarker(path string, flags int) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, openError("inspect_blob_generation", err)
	}
	if !privateMarkerInfo(before) {
		return nil, checkPrivatePath(path, false)
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, openError("open_blob_generation", err)
	}
	if !openedMarkerMatchesPath(path, f, before) {
		f.Close()
		return nil, storageError("blob generation marker changed during inspection")
	}
	return f, nil
}

func openedMarkerMatchesPath(path string, f *os.File, before os.FileInfo) bool {
	opened, statErr := f.Stat()
	current, lstatErr := os.Lstat(path)
	if statErr != nil || lstatErr != nil || !privateMarkerInfo(opened) || !privateMarkerInfo(current) || !os.SameFile(opened, current) {
		return false
	}
	return before == nil || os.SameFile(before, opened)
}

func privateMarkerInfo(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && info.Mode().Perm() == 0o600 && info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

// advanceBlobGeneration is called while holding SQLite's immediate writer lock.
// The marker is durable before any blob filesystem mutation starts.
func (s *Store) advanceBlobGeneration() (string, error) {
	return writeBlobGeneration(s.root, false, "write_blob_generation")
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return openError("sync_store_directory", err)
	}
	err = dir.Sync()
	closeErr := dir.Close()
	if err != nil || closeErr != nil {
		return storageError("cannot sync store directory")
	}
	return nil
}

func (s *Store) reconcilePhysicalUsage(ctx context.Context) error {
	return reconcilePhysicalUsageDB(ctx, s.db, s.root, s.blobs)
}

func reconcilePhysicalUsageDB(ctx context.Context, db *sql.DB, root, blobs string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return openError("lock_blob_accounting", err)
	}
	defer tx.Rollback()
	generation, err := ensureBlobGeneration(root)
	if err != nil {
		return err
	}
	if err := reconcilePhysicalUsageTx(ctx, tx, blobs, generation); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return openError("update_blob_accounting", err)
	}
	return nil
}

func reconcilePhysicalUsageTx(ctx context.Context, tx *sql.Tx, blobs, generation string) error {
	used, err := scanBlobUsage(blobs)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE store_stats SET physical_bytes=?,committed_generation=? WHERE singleton=1`, used, generation); err != nil {
		return openError("update_blob_accounting", err)
	}
	return nil
}

func scanBlobUsage(blobs string) (int64, error) {
	entries, err := os.ReadDir(blobs)
	if err != nil {
		return 0, storageError("cannot inspect blob usage")
	}
	var used int64
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < 0 {
			return 0, storageError("unsafe blob entry")
		}
		if info.Size() > int64(^uint64(0)>>1)-used {
			return 0, storageError("blob usage overflow")
		}
		used += info.Size()
	}
	return used, nil
}

// ensurePhysicalUsage is O(1) on the clean path. A marker mismatch means a
// process may have stopped between filesystem mutation and SQLite commit.
func (s *Store) ensurePhysicalUsage(ctx context.Context, tx *sql.Tx) error {
	if !s.blobAccounting {
		if s.blobAccountingInitErr != nil {
			return s.blobAccountingInitErr
		}
		return storageError("blob accounting is unavailable")
	}
	generation, err := ensureBlobGeneration(s.root)
	if err != nil {
		return err
	}
	var committed string
	if err := tx.QueryRowContext(ctx, `SELECT committed_generation FROM store_stats WHERE singleton=1`).Scan(&committed); err != nil {
		return openError("inspect_blob_accounting", err)
	}
	if committed == generation {
		return nil
	}
	return reconcilePhysicalUsageTx(ctx, tx, s.blobs, generation)
}

func updatePhysicalUsage(ctx context.Context, tx *sql.Tx, delta int64, generation string) error {
	if generation == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE store_stats
		SET physical_bytes=physical_bytes+?,committed_generation=?
		WHERE singleton=1 AND physical_bytes+?>=0`, delta, generation, delta)
	if err != nil {
		return openError("update_blob_accounting", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storageError("cannot update blob accounting")
	}
	return nil
}
