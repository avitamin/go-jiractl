package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
)

func initializeRunCheckpoints(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS run_checkpoints (
		ref TEXT PRIMARY KEY REFERENCES artifacts(ref) ON DELETE CASCADE,
		revision TEXT NOT NULL,
		data BLOB NOT NULL
	)`)
	if err != nil {
		return openError("initialize_run_checkpoints", err)
	}
	return nil
}

// CreateRun creates a mutable run checkpoint without publishing its JSON as a blob.
func (s *Store) CreateRun(ctx context.Context, ns domain.Namespace, value any) (ref, revision string, err error) {
	if !s.runCheckpoints {
		if s.runCheckpointInitErr != nil {
			return "", "", s.runCheckpointInitErr
		}
		return "", "", storageError("run checkpoints are unavailable")
	}
	if err := validateWriteNamespace(ns); err != nil {
		return "", "", err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", "", storageError("record is not valid JSON")
	}
	metaJSON, _ := json.Marshal(domain.Meta{})
	for attempts := 0; attempts < 4; attempts++ {
		ref, err = newRef("r")
		if err != nil {
			return "", "", storageError("cannot create reference")
		}
		revision = randomHex(16)
		sum := sha256.Sum256(data)
		tx, beginErr := s.db.BeginTx(ctx, nil)
		if beginErr != nil {
			return "", "", openError("update_manifest", beginErr)
		}
		var used int64
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM artifacts`).Scan(&used)
		if err == nil && !fitsQuota(s.quota, used, int64(len(data))) {
			err = storageError("artifact quota exceeded")
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO artifacts(ref,kind,sha256,bytes,ns_kind,base_url,profile,principal,schema_version,meta_json,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,0)`,
				ref, "json", hex.EncodeToString(sum[:]), len(data), ns.Kind, ns.BaseURL, ns.Profile, ns.Principal, ns.SchemaVersion, metaJSON)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO run_checkpoints(ref,revision,data) VALUES(?,?,?)`, ref, revision, data)
		}
		if err == nil {
			err = replacePins(ctx, tx, ref, data)
		}
		if err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
		if err == nil {
			return ref, revision, nil
		}
		if !isUniqueConstraint(err) {
			return "", "", openError("update_manifest", err)
		}
	}
	return "", "", storageError("artifact reference collision")
}

// LoadRun loads either a row-backed checkpoint or a legacy blob-backed r_ record.
func (s *Store) LoadRun(ctx context.Context, ref string, ns domain.Namespace, out any) (string, error) {
	if !receiptPattern.MatchString(ref) || out == nil {
		return "", invalidReference()
	}
	data, _, revision, err := s.readRecord(ctx, ref, ns)
	if err != nil {
		return "", err
	}
	if json.Unmarshal(data, out) != nil {
		return "", storageError("record is not valid JSON")
	}
	return revision, nil
}

// UpdateRun atomically compares the revision, replaces the checkpoint and its pins,
// and migrates a matching legacy blob-backed r_ record on first update.
func (s *Store) UpdateRun(ctx context.Context, ref string, ns domain.Namespace, expectedRevision string, value any) (string, error) {
	if !s.runCheckpoints {
		if s.runCheckpointInitErr != nil {
			return "", s.runCheckpointInitErr
		}
		return "", storageError("run checkpoints are unavailable")
	}
	if !receiptPattern.MatchString(ref) || expectedRevision == "" {
		return "", invalidReference()
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", storageError("record is not valid JSON")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", openError("update_manifest", err)
	}
	defer tx.Rollback()
	revision, err := s.replaceRun(ctx, tx, ref, ns, expectedRevision, data, false)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", openError("update_manifest", err)
	}
	return revision, nil
}

// The immediate write transaction serializes the revision check with the new
// checkpoint, pin replacement and, during finalization, the immutable manifest.
func (s *Store) replaceRun(ctx context.Context, tx *sql.Tx, ref string, ns domain.Namespace, expected string, data []byte, finish bool) (string, error) {
	var stored domain.Namespace
	var oldBytes, expiresAt int64
	var current string
	err := tx.QueryRowContext(ctx, `SELECT a.bytes,a.ns_kind,a.base_url,a.profile,a.principal,a.schema_version,a.expires_at,COALESCE(c.revision,a.sha256)
		FROM artifacts a LEFT JOIN run_checkpoints c ON c.ref=a.ref WHERE a.ref=?`, ref).
		Scan(&oldBytes, &stored.Kind, &stored.BaseURL, &stored.Profile, &stored.Principal, &stored.SchemaVersion, &expiresAt, &current)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !namespaceMatches('r', stored, ns) {
		return "", invalidReference()
	}
	if err != nil {
		return "", openError("read_manifest", err)
	}
	if err := checkRetention(ctx, tx, ref, expiresAt); err != nil {
		return "", err
	}
	if current != expected {
		return "", domain.Failure("PRECONDITION_FAILED", "run checkpoint revision conflict", 7)
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM artifacts`).Scan(&used); err != nil {
		return "", openError("check_quota", err)
	}
	if !fitsQuota(s.quota, used-oldBytes, int64(len(data))) {
		return "", storageError("artifact quota exceeded")
	}
	if finish {
		expiresAt = time.Now().Add(s.retention).Unix()
	}
	nextRevision := randomHex(16)
	sum := sha256.Sum256(data)
	if _, err := tx.ExecContext(ctx, `UPDATE artifacts SET sha256=?,bytes=?,expires_at=? WHERE ref=?`, hex.EncodeToString(sum[:]), len(data), expiresAt, ref); err != nil {
		return "", openError("update_manifest", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_checkpoints(ref,revision,data) VALUES(?,?,?)
		ON CONFLICT(ref) DO UPDATE SET revision=excluded.revision,data=excluded.data`, ref, nextRevision, data); err != nil {
		return "", openError("update_manifest", err)
	}
	if err := replacePins(ctx, tx, ref, data); err != nil {
		return "", err
	}
	return nextRevision, nil
}

func isUniqueConstraint(err error) bool {
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) {
		return false
	}
	// Extended SQLite error codes for PRIMARY KEY and UNIQUE constraints.
	return sqliteErr.Code() == 1555 || sqliteErr.Code() == 2067
}
