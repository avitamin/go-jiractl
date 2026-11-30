package store

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestMalformedPrivateGenerationMarkerIsRepaired(t *testing.T) {
	root := testRoot(t)
	marker := filepath.Join(root, blobGenerationName)
	malformed := make([]byte, 4096)
	if err := os.WriteFile(marker, malformed, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(root, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	generation, err := readBlobGeneration(root)
	if err != nil || len(generation) != 32 {
		t.Fatalf("generation=%q err=%v", generation, err)
	}
	var committed string
	if err := s.db.QueryRow(`SELECT committed_generation FROM store_stats WHERE singleton=1`).Scan(&committed); err != nil {
		t.Fatal(err)
	}
	if committed != generation {
		t.Fatalf("committed=%q generation=%q", committed, generation)
	}
}

func TestUnsafeGenerationMarkerFailsClosedWithoutTruncation(t *testing.T) {
	t.Run("mode", func(t *testing.T) {
		root := testRoot(t)
		marker := filepath.Join(root, blobGenerationName)
		original := []byte("unsafe-mode-canary")
		if err := os.WriteFile(marker, original, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(marker, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(root, 1024); code(err) != "STORAGE_ERROR" {
			t.Fatalf("unsafe marker accepted: %v", err)
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != string(original) {
			t.Fatalf("unsafe marker changed: %q %v", data, err)
		}
		if info, err := os.Stat(marker); err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("unsafe mode changed: %v %v", info, err)
		}
	})

	t.Run("type", func(t *testing.T) {
		root := testRoot(t)
		marker := filepath.Join(root, blobGenerationName)
		if err := os.Mkdir(marker, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(root, 1024); code(err) != "STORAGE_ERROR" {
			t.Fatalf("unsafe marker accepted: %v", err)
		}
		if info, err := os.Lstat(marker); err != nil || !info.IsDir() {
			t.Fatalf("unsafe marker replaced: %v %v", info, err)
		}
	})
}

func TestParallelFirstOpenInitializesOneAccountingRow(t *testing.T) {
	root := testRoot(t)
	const handles = 8
	start := make(chan struct{})
	errs := make(chan error, handles)
	var wg sync.WaitGroup
	for range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := Open(root, 1024)
			if err == nil {
				err = s.Close()
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	s, err := Open(root, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var rows int
	var committed string
	if err := s.db.QueryRowContext(context.Background(), `SELECT COUNT(*),MIN(committed_generation) FROM store_stats`).Scan(&rows, &committed); err != nil {
		t.Fatal(err)
	}
	generation, err := readBlobGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 1 || committed != generation {
		t.Fatalf("rows=%d committed=%q generation=%q", rows, committed, generation)
	}
}
