package store

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var blobName = regexp.MustCompile(`^[0-9a-f]{64}$`)
var publishTempName = regexp.MustCompile(`^\.publish-[0-9a-f]{32}$`)

// Prune is a user-invoked local mutation. Development tests inject unlink;
// they must not invoke filesystem deletion through this entrypoint.
func (s *Store) Prune(ctx context.Context) (map[string]any, error) {
	return s.prune(ctx, os.Remove)
}

func (s *Store) prune(ctx context.Context, unlink func(string) error) (map[string]any, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError("cannot lock retention state")
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE live(ref) AS (
 SELECT ref FROM artifacts WHERE expires_at=0 OR expires_at>?
 UNION SELECT pins.child FROM pins JOIN live ON pins.owner=live.ref
) SELECT ref FROM artifacts WHERE expires_at>0 AND expires_at<=? AND ref NOT IN (SELECT ref FROM live)`, time.Now().Unix(), time.Now().Unix())
	if err != nil {
		return nil, storageError("cannot inspect retention")
	}
	refs := []string{}
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			rows.Close()
			return nil, storageError("cannot inspect retention")
		}
		refs = append(refs, ref)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, storageError("cannot inspect retention")
	}
	for _, ref := range refs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM pins WHERE owner=?`, ref); err != nil {
			return nil, storageError("cannot retire artifact pins")
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE ref=?`, ref); err != nil {
			return nil, storageError("cannot retire artifact reference")
		}
	}
	// Commit retirement first. A crash can leave only unreferenced blobs;
	// a published live manifest never points at a deleted blob.
	if err := tx.Commit(); err != nil {
		return nil, storageError("cannot commit artifact retirement")
	}
	lock, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError("cannot lock orphan cleanup")
	}
	defer lock.Rollback()
	if err := s.ensurePhysicalUsage(ctx, lock); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.blobs)
	if err != nil {
		return nil, storageError("cannot inspect orphan blobs")
	}
	removed := 0
	removedTemps := 0
	var size int64
	var physicallyRemoved int64
	var generation string
	for _, entry := range entries {
		isBlob := blobName.MatchString(entry.Name())
		isTemp := publishTempName.MatchString(entry.Name())
		if !isBlob && !isTemp {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil, storageError("unsafe orphan blob")
		}
		var count int
		if isBlob {
			err = lock.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifacts a LEFT JOIN run_checkpoints c ON c.ref=a.ref WHERE a.sha256=? AND c.ref IS NULL`, entry.Name()).Scan(&count)
		}
		if err == nil && count == 0 {
			if generation == "" {
				generation, err = s.advanceBlobGeneration()
			}
			path := filepath.Join(s.blobs, entry.Name())
			if err == nil {
				err = unlink(path)
			}
			if err == nil {
				if isTemp {
					removedTemps++
				} else {
					removed++
				}
				size += info.Size()
				if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
					physicallyRemoved += info.Size()
				}
			}
		}
		if err != nil {
			lock.Rollback()
			_ = s.reconcilePhysicalUsage(context.WithoutCancel(ctx))
			return nil, storageError("orphan cleanup incomplete; retired refs remain retired")
		}
	}
	if err := updatePhysicalUsage(ctx, lock, -physicallyRemoved, generation); err != nil {
		lock.Rollback()
		if reconcileErr := s.reconcilePhysicalUsage(context.WithoutCancel(ctx)); reconcileErr != nil {
			return nil, reconcileErr
		}
		return nil, err
	}
	if err := lock.Commit(); err != nil {
		_ = s.reconcilePhysicalUsage(context.WithoutCancel(ctx))
		return nil, storageError("cannot commit orphan cleanup")
	}
	return map[string]any{"apply": true, "retired_refs": len(refs), "removed_blobs": removed, "removed_temporary_files": removedTemps, "bytes": size}, nil
}
