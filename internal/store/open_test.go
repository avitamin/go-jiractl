package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
)

func TestOpenRejectsUnsafePermissions(t *testing.T) {
	for _, entry := range []string{".", "blobs", "manifest.sqlite"} {
		t.Run(entry, func(t *testing.T) {
			root := testRoot(t)
			s, err := Open(root, 1024)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, entry)
			mode := os.FileMode(0755)
			if entry == "manifest.sqlite" {
				mode = 0644
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			if s, err := Open(root, 1024); err == nil {
				s.Close()
				t.Fatal("unsafe existing store accepted")
			} else if code(err) != "STORAGE_ERROR" {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Fatal("store silently changed permissions")
			}
		})
	}
}

func TestUnsafeBlobRejectedForReadAndReuse(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data := []byte(`{"synthetic":true}`)
	a, err := s.Put(context.Background(), localNS(), data, domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(s.blobs, a.SHA256), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(context.Background(), a.Ref, localNS()); code(err) != "STORAGE_ERROR" {
		t.Fatal("unsafe blob read accepted")
	}
	if _, err := s.Put(context.Background(), localNS(), data, domain.Meta{}); code(err) != "STORAGE_ERROR" {
		t.Fatal("unsafe blob reused")
	}
}

func TestStorageOpenDiagnosticsAreSanitized(t *testing.T) {
	for _, tt := range []struct {
		err    error
		reason string
	}{
		{syscall.EROFS, "read_only_filesystem"},
		{syscall.EACCES, "permission_denied"},
		{syscall.EPERM, "permission_denied"},
		{syscall.ENOSPC, "no_space"},
	} {
		err := openError("create_store", &os.PathError{Op: "mkdir", Path: "/private/path-secret-canary", Err: tt.err})
		b, _ := json.Marshal(err)
		if err.Exit != 11 || err.Details["reason"] != tt.reason || err.Recovery["hint"] == nil || strings.Contains(string(b), "path-secret-canary") {
			t.Fatalf("unsafe or incomplete diagnosis: %s", b)
		}
	}
}
