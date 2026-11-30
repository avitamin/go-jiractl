package store

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
)

func TestRunCheckpointCASKeepsWinningValueAndPinsAtomic(t *testing.T) {
	root := testRoot(t)
	s1, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	s2, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	ctx := context.Background()
	child1, err := s1.Put(ctx, localNS(), []byte(`{"child":1}`), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	child2, err := s1.Put(ctx, localNS(), []byte(`{"child":2}`), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	ref, revision, err := s1.CreateRun(ctx, localNS(), map[string]any{"payload": child1.Ref, "writer": "initial"})
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		writer string
		next   string
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i, current := range []*Store{s1, s2} {
		writer := []string{"one", "two"}[i]
		child := []string{child1.Ref, child2.Ref}[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			next, updateErr := current.UpdateRun(ctx, ref, localNS(), revision, map[string]any{"payload": child, "writer": writer})
			results <- result{writer: writer, next: next, err: updateErr}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	winner, conflicts := "", 0
	for result := range results {
		if result.err == nil {
			winner = result.writer
			if result.next == "" || result.next == revision {
				t.Fatalf("bad next revision: %q", result.next)
			}
		} else if code(result.err) == "PRECONDITION_FAILED" {
			conflicts++
		} else {
			t.Fatalf("unexpected update error: %v", result.err)
		}
	}
	if winner == "" || conflicts != 1 {
		t.Fatalf("winner=%q conflicts=%d", winner, conflicts)
	}
	var got map[string]any
	loadedRevision, err := s1.LoadRun(ctx, ref, localNS(), &got)
	if err != nil || got["writer"] != winner || loadedRevision == revision {
		t.Fatalf("loaded=%#v revision=%q err=%v", got, loadedRevision, err)
	}
	var pins []string
	rows, err := s1.db.Query(`SELECT child FROM pins WHERE owner=?`, ref)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var child string
		if err := rows.Scan(&child); err != nil {
			t.Fatal(err)
		}
		pins = append(pins, child)
	}
	rows.Close()
	if len(pins) != 1 || pins[0] != got["payload"] {
		t.Fatalf("pins=%v value=%#v", pins, got)
	}
}

func TestRunCheckpointUpdatesDoNotAccumulateBlobs(t *testing.T) {
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	ref, revision, err := s.CreateRun(ctx, localNS(), map[string]any{"page": 0, "payload": string(make([]byte, 4096))})
	if err != nil {
		t.Fatal(err)
	}
	for page := 1; page <= 20; page++ {
		revision, err = s.UpdateRun(ctx, ref, localNS(), revision, map[string]any{"page": page, "payload": string(make([]byte, 4096))})
		if err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(s.blobs)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("checkpoint blobs accumulated: %v", entries)
	}
	if s.Root() == "" || !filepath.IsAbs(s.Root()) {
		t.Fatalf("unexpected root: %q", s.Root())
	}
}

func TestLegacyRunLoadsAndMigratesOnCASUpdate(t *testing.T) {
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	legacy := map[string]any{"state": "legacy"}
	ref, err := s.Save(ctx, "r", localNS(), legacy)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	revision, err := s.LoadRun(ctx, ref, localNS(), &got)
	if err != nil || got["state"] != "legacy" {
		t.Fatalf("legacy load: %#v %q %v", got, revision, err)
	}
	next, err := s.UpdateRun(ctx, ref, localNS(), revision, map[string]any{"state": "row"})
	if err != nil || next == revision {
		t.Fatalf("migration: %q %v", next, err)
	}
	if revision, err = s.LoadRun(ctx, ref, localNS(), &got); err != nil || revision != next || got["state"] != "row" {
		t.Fatalf("row load: %#v %q %v", got, revision, err)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM run_checkpoints WHERE ref=?`, ref).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("checkpoint rows=%d err=%v", rows, err)
	}
}

func TestOpenRecoversPhysicalAccountingAndPruneIncludesPublishTemps(t *testing.T) {
	root := testRoot(t)
	s, err := Open(root, 10)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(s.blobs, ".publish-0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(temp, []byte("12345678"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.blobs, ".publish-notes"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.advanceBlobGeneration(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(root, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Put(context.Background(), localNS(), []byte("abc"), domain.Meta{}); code(err) != "STORAGE_ERROR" {
		t.Fatalf("recovered physical quota not enforced: %v", err)
	}
	preview, err := s.PrunePreview(context.Background())
	if err != nil || preview["temporary_files"] != 1 || preview["temporary_bytes"] != int64(8) {
		t.Fatalf("preview=%v err=%v", preview, err)
	}
	var requested string
	receipt, err := s.prune(context.Background(), func(path string) error {
		requested = path
		return nil
	})
	if err != nil || requested != temp || receipt["removed_temporary_files"] != 1 {
		t.Fatalf("receipt=%v requested=%q err=%v", receipt, requested, err)
	}
	if _, err := os.Stat(temp); err != nil {
		t.Fatal("fake deletion must retain the temporary file")
	}
}

func TestCheckpointChecksumDetectsSQLiteDataCorruption(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ref, _, err := s.CreateRun(context.Background(), localNS(), map[string]any{"ok": true})
	if err != nil {
		t.Fatal(err)
	}
	bad := []byte(`{"ok":false}`)
	if _, err := s.db.Exec(`UPDATE run_checkpoints SET data=? WHERE ref=?`, bad, ref); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if _, err := s.LoadRun(context.Background(), ref, localNS(), &got); code(err) != "STORAGE_ERROR" {
		t.Fatalf("corruption accepted: %v", err)
	}
}

func TestAlreadyOpenHandleRecoversCrashBetweenPublishAndCommit(t *testing.T) {
	root := testRoot(t)
	writer, err := Open(root, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	observer, err := Open(root, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	ctx := context.Background()
	crashedData := []byte("12345678")

	tx, err := writer.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	additional, generation, err := writer.checkPhysicalQuota(ctx, tx, crashedData)
	if err != nil || additional != int64(len(crashedData)) || generation == "" {
		t.Fatalf("reservation additional=%d generation=%q err=%v", additional, generation, err)
	}
	if _, err := writer.publish(crashedData); err != nil {
		t.Fatal(err)
	}
	// Simulate process loss: the filesystem publication and durable marker
	// survive, while the SQLite accounting transaction rolls back.
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if _, err := observer.Put(ctx, localNS(), []byte("abc"), domain.Meta{}); code(err) != "STORAGE_ERROR" {
		t.Fatalf("stale handle exceeded physical quota: %v", err)
	}
	// Reusing the crashed content requires no physical bytes and commits the
	// recovered generation, returning future reservations to the O(1) path.
	if _, err := observer.Put(ctx, localNS(), crashedData, domain.Meta{}); err != nil {
		t.Fatal(err)
	}
	marker, err := readBlobGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	var used int64
	var committed string
	if err := observer.db.QueryRow(`SELECT physical_bytes,committed_generation FROM store_stats WHERE singleton=1`).Scan(&used, &committed); err != nil {
		t.Fatal(err)
	}
	if used != int64(len(crashedData)) || committed != marker {
		t.Fatalf("used=%d committed=%q marker=%q", used, committed, marker)
	}
}

func TestLegacyUpdateUsesCASForRowBackedRun(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	ref, before, err := s.CreateRun(ctx, localNS(), map[string]any{"state": "before"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(ctx, ref, localNS(), map[string]any{"state": "after"}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	after, err := s.LoadRun(ctx, ref, localNS(), &got)
	if err != nil || after == before || got["state"] != "after" {
		t.Fatalf("revision=%q before=%q value=%#v err=%v", after, before, got, err)
	}
}
