// Package store provides the private, namespaced artifact store.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	_ "modernc.org/sqlite"
)

var refPattern = regexp.MustCompile(`^[acsr]_[0-9a-f]{32}$`)
var receiptPattern = regexp.MustCompile(`^r_[0-9a-f]{32}$`)

type Store struct {
	db        *sql.DB
	root      string
	blobs     string
	quota     int64
	retention time.Duration
}

func Open(root string, quota int64) (*Store, error) {
	if root == "" || quota < 0 {
		return nil, storageError("invalid store configuration")
	}
	abs, err := filepath.Abs(root)
	if err != nil || filepath.Dir(abs) == abs || hasSymlinkComponent(abs) {
		return nil, storageError("unsafe store path")
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, openError("create_store", err)
	}
	if err := checkPrivatePath(abs, true); err != nil {
		return nil, err
	}
	blobs := filepath.Join(abs, "blobs")
	if err := os.MkdirAll(blobs, 0o700); err != nil {
		return nil, openError("create_blob_store", err)
	}
	if hasSymlinkComponent(blobs) {
		return nil, storageError("unsafe blob store path")
	}
	if err := checkPrivatePath(blobs, true); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(abs, "manifest.sqlite")
	// Create privately before SQLite opens the file. Never repair permissions
	// on an existing store, and never chmod an already secure read-only path.
	f, err := os.OpenFile(dbPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		if err := f.Close(); err != nil {
			return nil, openError("close_manifest", err)
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return nil, openError("create_manifest", err)
	}
	if err := checkPrivatePath(dbPath, false); err != nil {
		return nil, err
	}
	dbURL := url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}
	dsn := dbURL.String() + "?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, openError("open_manifest", err)
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS artifacts (
		ref TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		sha256 TEXT NOT NULL,
		bytes INTEGER NOT NULL CHECK(bytes >= 0),
		ns_kind TEXT NOT NULL,
		base_url TEXT NOT NULL,
		profile TEXT NOT NULL,
		principal TEXT NOT NULL,
		schema_version TEXT NOT NULL,
		meta_json BLOB NOT NULL,
		expires_at INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		return nil, openError("initialize_manifest", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS pins(owner TEXT NOT NULL, child TEXT NOT NULL, PRIMARY KEY(owner,child))`); err != nil {
		db.Close()
		return nil, openError("initialize_pins", err)
	}
	if err := initializeChanges(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, root: abs, blobs: blobs, quota: quota, retention: 7 * 24 * time.Hour}, nil
}

const storageRecovery = `state_dir="$(mktemp -d /tmp/jiractl-state.XXXXXX)" && export XDG_STATE_HOME="$state_dir"`

func checkPrivatePath(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return openError("inspect_store", err)
	}
	mode := os.FileMode(0o600)
	validType := info.Mode().IsRegular()
	if directory {
		mode, validType = 0o700, info.IsDir()
	}
	if !validType || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != mode || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		f := openError("validate_store", nil)
		f.Message = "unsafe store type or permissions; private directories require 0700 and files 0600"
		f.Details["reason"] = "unsafe_permissions_or_type"
		return f
	}
	return nil
}

// Keep raw filesystem/SQLite messages and paths out of the public envelope.
func openError(operation string, cause error) *domain.Error {
	var typed *domain.Error
	if errors.As(cause, &typed) {
		return typed
	}
	reason := "io_error"
	switch {
	case errors.Is(cause, syscall.EROFS):
		reason = "read_only_filesystem"
	case errors.Is(cause, fs.ErrPermission):
		reason = "permission_denied"
	case errors.Is(cause, syscall.ENOSPC):
		reason = "no_space"
	case errors.Is(cause, syscall.ENOTDIR):
		reason = "not_a_directory"
	}
	var sqliteErr interface{ Code() int }
	if errors.As(cause, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case 8: // SQLITE_READONLY (including extended codes)
			reason = "read_only_filesystem"
		case 3: // SQLITE_PERM
			reason = "permission_denied"
		case 13: // SQLITE_FULL
			reason = "no_space"
		}
	}
	f := domain.Failure("STORAGE_ERROR", "cannot "+strings.ReplaceAll(operation, "_", " ")+": "+reason, 11)
	f.Details = map[string]any{"operation": operation, "reason": reason}
	f.Recovery = map[string]any{
		"hint": storageRecovery,
		"note": "Select a writable private state directory, then rerun the original read. Existing references remain in the original store; a new directory does not migrate them.",
	}
	return f
}

func (s *Store) SetRetentionDays(days int) {
	if days > 0 && days <= 36500 {
		s.retention = time.Duration(days) * 24 * time.Hour
	}
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	if err := s.db.Close(); err != nil {
		return storageError("cannot close manifest")
	}
	return nil
}

// FinishRun gives a completed checkpoint the configured retention lifetime.
// Incomplete runs remain protected so interruption does not destroy recovery.
func (s *Store) FinishRun(ctx context.Context, ref string, ns domain.Namespace) error {
	if !receiptPattern.MatchString(ref) {
		return invalidReference()
	}
	if _, _, err := s.Get(ctx, ref, ns); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE artifacts SET expires_at=? WHERE ref=?`, time.Now().Add(s.retention).Unix(), ref); err != nil {
		return storageError("cannot finish run retention")
	}
	return nil
}

func (s *Store) Put(ctx context.Context, ns domain.Namespace, data []byte, meta domain.Meta) (domain.Artifact, error) {
	return s.put(ctx, "a", ns, data, meta)
}

func (s *Store) Save(ctx context.Context, prefix string, ns domain.Namespace, value any) (string, error) {
	if prefix != "c" && prefix != "r" && prefix != "s" {
		return "", invalidReference()
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", storageError("record is not valid JSON")
	}
	a, err := s.put(ctx, prefix, ns, data, domain.Meta{})
	return a.Ref, err
}

// SaveWithRef builds a self-referencing immutable record before publication.
func (s *Store) SaveWithRef(ctx context.Context, prefix string, ns domain.Namespace, build func(string) (any, error)) (string, error) {
	if prefix != "s" {
		return "", invalidReference()
	}
	ref, err := newRef(prefix)
	if err != nil {
		return "", storageError("cannot create reference")
	}
	value, err := build(ref)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", storageError("record is not valid JSON")
	}
	a, err := s.putRef(ctx, prefix, ns, data, domain.Meta{}, ref)
	return a.Ref, err
}

func (s *Store) Get(ctx context.Context, ref string, ns domain.Namespace) ([]byte, domain.Meta, error) {
	var (
		sha, kind, baseURL, profile, principal, schema string
		metaJSON                                       []byte
		nsKind                                         string
		declaredBytes                                  int64
	)
	if !refPattern.MatchString(ref) {
		return nil, domain.Meta{}, invalidReference()
	}
	var expiresAt int64
	err := s.db.QueryRowContext(ctx, `SELECT sha256, kind, bytes, ns_kind, base_url, profile, principal, schema_version, meta_json, expires_at FROM artifacts WHERE ref=?`, ref).
		Scan(&sha, &kind, &declaredBytes, &nsKind, &baseURL, &profile, &principal, &schema, &metaJSON, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, domain.Meta{}, invalidReference()
	}
	if err != nil {
		return nil, domain.Meta{}, storageError("cannot read manifest")
	}
	stored := domain.Namespace{Kind: nsKind, BaseURL: baseURL, Profile: profile, Principal: principal, SchemaVersion: schema}
	if !namespaceMatches(ref[0], stored, ns) {
		return nil, domain.Meta{}, invalidReference()
	}
	if expiresAt != 0 && time.Now().Unix() >= expiresAt {
		pinned, err := s.pinned(ctx, ref)
		if err != nil {
			return nil, domain.Meta{}, err
		}
		if !pinned {
			return nil, domain.Meta{}, invalidReference()
		}
	}
	path := filepath.Join(s.blobs, sha)
	if !within(s.blobs, path) {
		return nil, domain.Meta{}, invalidReference()
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, domain.Meta{}, storageError("artifact blob is unavailable")
	}
	if err := checkPrivatePath(path, false); err != nil {
		return nil, domain.Meta{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, domain.Meta{}, storageError("cannot read artifact blob")
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != declaredBytes || hex.EncodeToString(sum[:]) != sha {
		return nil, domain.Meta{}, storageError("artifact checksum mismatch")
	}
	var meta domain.Meta
	if err := json.Unmarshal(metaJSON, &meta); err != nil {
		return nil, domain.Meta{}, storageError("artifact metadata is invalid")
	}
	_ = kind
	return data, meta, nil
}

func (s *Store) Load(ctx context.Context, ref string, ns domain.Namespace, out any) error {
	data, _, err := s.Get(ctx, ref, ns)
	if err != nil {
		return err
	}
	if out == nil || json.Unmarshal(data, out) != nil {
		return storageError("record is not valid JSON")
	}
	return nil
}

func (s *Store) Update(ctx context.Context, ref string, ns domain.Namespace, value any) error {
	if !receiptPattern.MatchString(ref) {
		return invalidReference()
	}
	data, err := json.Marshal(value)
	if err != nil {
		return storageError("record is not valid JSON")
	}
	if _, _, err = s.Get(ctx, ref, ns); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return openError("update_manifest", err)
	}
	defer tx.Rollback()
	var oldBytes, used int64
	if err = tx.QueryRowContext(ctx, `SELECT bytes FROM artifacts WHERE ref=?`, ref).Scan(&oldBytes); err != nil {
		return openError("update_manifest", err)
	}
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM artifacts`).Scan(&used); err != nil {
		return storageError("cannot check quota")
	}
	if !fitsQuota(s.quota, used-oldBytes, int64(len(data))) {
		return storageError("artifact quota exceeded")
	}
	if err := s.checkPhysicalQuota(data); err != nil {
		return err
	}
	sha, err := s.publish(data)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE artifacts SET sha256=?, bytes=? WHERE ref=?`, sha, len(data), ref)
	if err != nil {
		return openError("update_manifest", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return invalidReference()
	}
	if err := replacePins(ctx, tx, ref, data); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return openError("update_manifest", err)
	}
	return nil
}

func (s *Store) put(ctx context.Context, prefix string, ns domain.Namespace, data []byte, meta domain.Meta) (domain.Artifact, error) {
	return s.putRef(ctx, prefix, ns, data, meta, "")
}

func (s *Store) putRef(ctx context.Context, prefix string, ns domain.Namespace, data []byte, meta domain.Meta, fixedRef string) (domain.Artifact, error) {
	if err := validateWriteNamespace(ns); err != nil {
		return domain.Artifact{}, err
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return domain.Artifact{}, storageError("artifact metadata is invalid")
	}
	for attempts := 0; attempts < 4; attempts++ {
		ref, err := newRef(prefix)
		if err != nil {
			return domain.Artifact{}, storageError("cannot create artifact reference")
		}
		if fixedRef != "" {
			ref = fixedRef
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return domain.Artifact{}, openError("update_manifest", err)
		}
		var used int64
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM artifacts`).Scan(&used)
		if err == nil && !fitsQuota(s.quota, used, int64(len(data))) {
			tx.Rollback()
			return domain.Artifact{}, storageError("artifact quota exceeded")
		}
		var sha string
		if err == nil {
			err = s.checkPhysicalQuota(data)
		}
		if err == nil {
			sha, err = s.publish(data)
		}
		if err == nil {
			expiresAt := int64(0)
			if prefix == "c" {
				expiresAt = time.Now().Add(15 * time.Minute).Unix()
			}
			if prefix == "a" || prefix == "s" {
				expiresAt = time.Now().Add(s.retention).Unix()
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO artifacts(ref,kind,sha256,bytes,ns_kind,base_url,profile,principal,schema_version,meta_json,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
				ref, "json", sha, len(data), ns.Kind, ns.BaseURL, ns.Profile, ns.Principal, ns.SchemaVersion, metaJSON, expiresAt)
			if err == nil {
				err = replacePins(ctx, tx, ref, data)
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
		if err == nil {
			return domain.Artifact{Ref: ref, Kind: "json", Bytes: int64(len(data)), SHA256: sha}, nil
		}
		if fixedRef != "" || !strings.Contains(err.Error(), "UNIQUE constraint") {
			return domain.Artifact{}, openError("update_manifest", err)
		}
	}
	return domain.Artifact{}, storageError("artifact reference collision")
}

func replacePins(ctx context.Context, tx *sql.Tx, ref string, data []byte) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM pins WHERE owner=?`, ref); err != nil {
		return storageError("cannot update pins")
	}
	var value any
	if json.Unmarshal(data, &value) != nil {
		return nil
	}
	refs := map[string]bool{}
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case string:
			if refPattern.MatchString(x) && x != ref {
				refs[x] = true
			}
		case []any:
			for _, v := range x {
				visit(v)
			}
		case map[string]any:
			for _, v := range x {
				visit(v)
			}
		}
	}
	visit(value)
	for child := range refs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pins(owner,child) VALUES(?,?)`, ref, child); err != nil {
			return storageError("cannot update pins")
		}
	}
	return nil
}

func (s *Store) pinned(ctx context.Context, ref string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `WITH RECURSIVE live(ref) AS (
 SELECT ref FROM artifacts WHERE expires_at=0 OR expires_at>?
 UNION SELECT pins.child FROM pins JOIN live ON pins.owner=live.ref
) SELECT COUNT(*) FROM live WHERE ref=?`, time.Now().Unix(), ref).Scan(&count)
	if err != nil {
		return false, storageError("cannot inspect pins")
	}
	return count > 0, nil
}

// PrunePreview never deletes data. Referenced payloads remain protected.
func (s *Store) PrunePreview(ctx context.Context) (map[string]any, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ref,bytes FROM artifacts WHERE expires_at>0 AND expires_at<=?`, time.Now().Unix())
	if err != nil {
		return nil, storageError("cannot inspect retention")
	}
	type candidate struct {
		ref   string
		bytes int64
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.ref, &c.bytes); err != nil {
			rows.Close()
			return nil, storageError("cannot inspect retention")
		}
		candidates = append(candidates, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, storageError("cannot inspect retention")
	}
	count := 0
	var size int64
	for _, c := range candidates {
		pinned, err := s.pinned(ctx, c.ref)
		if err != nil {
			return nil, err
		}
		if !pinned {
			count++
			size += c.bytes
		}
	}
	return map[string]any{"apply": false, "eligible_refs": count, "logical_bytes": size, "cleanup_implemented": true}, nil
}

func (s *Store) publish(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	target := filepath.Join(s.blobs, sha)
	if info, err := os.Lstat(target); err == nil {
		if info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			if err := checkPrivatePath(target, false); err != nil {
				return "", err
			}
			existing, readErr := os.ReadFile(target)
			if readErr == nil {
				existingSum := sha256.Sum256(existing)
				if existingSum == sum {
					return sha, nil
				}
			}
			return "", storageError("artifact checksum mismatch")
		}
		return "", storageError("unsafe artifact blob")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", storageError("cannot inspect artifact blob")
	}
	f, err := os.OpenFile(filepath.Join(s.blobs, ".publish-"+randomHex(16)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", openError("create_artifact_blob", err)
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", openError("write_artifact_blob", err)
	}
	if err := os.Rename(f.Name(), target); err != nil {
		return "", openError("publish_artifact_blob", err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		return "", openError("secure_artifact_blob", err)
	}
	dir, err := os.Open(s.blobs)
	if err != nil {
		return "", storageError("cannot sync blob directory")
	}
	err = dir.Sync()
	closeErr := dir.Close()
	if err != nil || closeErr != nil {
		return "", storageError("cannot sync blob directory")
	}
	return sha, nil
}

// Called under the SQLite immediate write transaction, so concurrent writers
// cannot reserve the same free capacity. Retained orphan/temp bytes count too.
func (s *Store) checkPhysicalQuota(data []byte) error {
	entries, err := os.ReadDir(s.blobs)
	if err != nil {
		return storageError("cannot inspect blob usage")
	}
	sum := sha256.Sum256(data)
	target := hex.EncodeToString(sum[:])
	additional := int64(len(data))
	var used int64
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return storageError("unsafe blob entry")
		}
		if info.Size() > s.quota-used {
			return storageError("artifact quota exceeded")
		}
		used += info.Size()
		if entry.Name() == target {
			additional = 0
		}
	}
	if !fitsQuota(s.quota, used, additional) {
		return storageError("artifact quota exceeded")
	}
	return nil
}

func validateNamespace(ns domain.Namespace) error {
	if (ns.Kind != "local" && ns.Kind != "jira") || ns.Profile == "" || ns.SchemaVersion != domain.SchemaVersion {
		return invalidReference()
	}
	return nil
}

func validateWriteNamespace(ns domain.Namespace) error {
	if err := validateNamespace(ns); err != nil {
		return err
	}
	if ns.Kind == "jira" && ns.Principal == "" {
		return domain.Failure("PRECONDITION_FAILED", "Jira principal is required", 7)
	}
	return nil
}

func namespaceMatches(prefix byte, stored, requested domain.Namespace) bool {
	if validateNamespace(requested) != nil {
		return false
	}
	if stored.Kind != requested.Kind || stored.BaseURL != requested.BaseURL || stored.Profile != requested.Profile || stored.SchemaVersion != requested.SchemaVersion {
		return false
	}
	if stored.Principal == requested.Principal {
		return true
	}
	return requested.Principal == "" && stored.Principal != "" && (prefix == 'a' || prefix == 's')
}

func newRef(prefix string) (string, error) {
	if prefix != "a" && prefix != "c" && prefix != "r" && prefix != "s" {
		return "", invalidReference()
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "_" + hex.EncodeToString(b), nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%x", sha256.Sum256([]byte(fmt.Sprint(os.Getpid()))))
	}
	return hex.EncodeToString(b)
}

func hasSymlinkComponent(path string) bool {
	cur := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Clean(path), string(filepath.Separator)), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func fitsQuota(quota, used, additional int64) bool {
	return quota >= 0 && used >= 0 && additional >= 0 && used <= quota && additional <= quota-used
}

func invalidReference() error {
	return domain.Failure("INVALID_REFERENCE", "artifact reference is invalid", 11)
}
func storageError(message string) error { return domain.Failure("STORAGE_ERROR", message, 11) }
