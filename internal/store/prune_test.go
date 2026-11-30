package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
)

func TestPruneRetiresExpiredUnpinnedWithFakeDeletion(t *testing.T) {
	ctx := context.Background()
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	free, err := s.Put(ctx, localNS(), []byte(`{"free":true}`), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := s.Put(ctx, localNS(), []byte(`{"protected":true}`), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(ctx, "r", localNS(), map[string]any{"payload": pinned.Ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE artifacts SET expires_at=1 WHERE ref IN (?,?)`, free.Ref, pinned.Ref); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PrunePreview(ctx)
	if err != nil || preview["eligible_refs"] != 1 {
		t.Fatalf("preview %v %v", preview, err)
	}
	removed := []string{}
	receipt, err := s.prune(ctx, func(path string) error { removed = append(removed, path); return nil })
	if err != nil || receipt["retired_refs"] != 1 || len(removed) != 1 || filepath.Base(removed[0]) != free.SHA256 {
		t.Fatalf("prune %v %v %v", receipt, removed, err)
	}
	if _, err := os.Stat(removed[0]); err != nil {
		t.Fatal("test must not delete actual files")
	}
	if _, _, err := s.Get(ctx, pinned.Ref, localNS()); err != nil {
		t.Fatal("pinned artifact inaccessible", err)
	}
	if _, _, err := s.Get(ctx, free.Ref, localNS()); err == nil {
		t.Fatal("expired ref still accessible")
	}
}

func TestRejectedQuotaDoesNotPublishBlob(t *testing.T) {
	s, err := Open(testRoot(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Put(context.Background(), localNS(), []byte("too large"), domain.Meta{}); err == nil {
		t.Fatal("accepted oversized blob")
	}
	entries, err := os.ReadDir(s.blobs)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected blob published: %v %v", entries, err)
	}
}

func TestCompletedSnapshotAndRunCanExpire(t *testing.T) {
	ctx := context.Background()
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, err := s.Put(ctx, localNS(), []byte(`{"captured":true}`), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Save(ctx, "r", localNS(), map[string]any{"payload": a.Ref})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.Save(ctx, "s", localNS(), map[string]any{"run": run, "payload": a.Ref})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, run, localNS()); err != nil {
		t.Fatal(err)
	}
	var expires int64
	if err := s.db.QueryRow(`SELECT expires_at FROM artifacts WHERE ref=?`, run).Scan(&expires); err != nil || expires == 0 {
		t.Fatal("completed run immortal", err)
	}
	if _, err := s.db.Exec(`UPDATE artifacts SET expires_at=1 WHERE ref IN (?,?,?)`, a.Ref, run, ref); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PrunePreview(ctx)
	if err != nil || preview["eligible_refs"] != 3 {
		t.Fatalf("retention remains pinned: %v %v", preview, err)
	}
}
