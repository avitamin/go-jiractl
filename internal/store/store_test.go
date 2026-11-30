package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
)

func testRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jiractl-store-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("retained test directory: %s", dir)
	return dir
}

func localNS() domain.Namespace {
	return domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}
}

func jiraNS(principal string) domain.Namespace {
	return domain.Namespace{Kind: "jira", BaseURL: "https://jira.invalid", Profile: "default", Principal: principal, SchemaVersion: domain.SchemaVersion}
}

func TestPutGetChecksumPermissionsAndNamespace(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, err := s.Put(context.Background(), jiraNS("account-1"), []byte(`{"x":1}`), domain.Meta{Source: "jira"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Ref[:2] != "a_" || a.Bytes != 7 || len(a.SHA256) != 64 {
		t.Fatalf("bad artifact: %+v", a)
	}
	data, meta, err := s.Get(context.Background(), a.Ref, jiraNS("account-1"))
	if err != nil || string(data) != `{"x":1}` || meta.Source != "jira" {
		t.Fatalf("get: %q %+v %v", data, meta, err)
	}
	if _, _, err = s.Get(context.Background(), a.Ref, jiraNS("account-2")); code(err) != "INVALID_REFERENCE" {
		t.Fatalf("namespace leaked: %v", err)
	}
	if _, _, err = s.Get(context.Background(), a.Ref, jiraNS("")); err != nil {
		t.Fatalf("offline artifact read: %v", err)
	}
	for _, path := range []string{s.root, s.blobs} {
		if info, e := os.Stat(path); e != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("mode %s: %v %v", path, info, e)
		}
	}
	if info, e := os.Stat(filepath.Join(s.blobs, a.SHA256)); e != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("blob mode: %v %v", info, e)
	}
}

func TestCorruptionAndInvalidReferenceAreBounded(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, err := s.Put(context.Background(), localNS(), []byte("original"), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.blobs, a.SHA256), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Get(context.Background(), a.Ref, localNS()); code(err) != "STORAGE_ERROR" {
		t.Fatalf("corruption: %v", err)
	}
	if _, _, err = s.Get(context.Background(), "a_../../secret", localNS()); code(err) != "INVALID_REFERENCE" {
		t.Fatalf("ref: %v", err)
	}
}

func TestQuotaIsTransactionalAcrossConcurrentWriters(t *testing.T) {
	root := testRoot(t)
	s, err := Open(root, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s2, err := Open(root, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	stores := []*Store{s, s2}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(current *Store) {
			defer wg.Done()
			_, e := current.Put(context.Background(), localNS(), make([]byte, 60), domain.Meta{})
			errs <- e
		}(stores[i])
	}
	wg.Wait()
	close(errs)
	ok, quota := 0, 0
	for err := range errs {
		if err == nil {
			ok++
		} else if code(err) == "STORAGE_ERROR" {
			quota++
		} else {
			t.Fatalf("unexpected: %v", err)
		}
	}
	if ok != 1 || quota != 1 {
		t.Fatalf("ok=%d quota=%d", ok, quota)
	}
}

func TestRecordsUpdateAndOfflineBoundary(t *testing.T) {
	s, err := Open(testRoot(t), 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	ref, err := s.Save(ctx, "r", jiraNS("account-1"), map[string]any{"state": "old"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err = s.Load(ctx, ref, jiraNS(""), &got); code(err) != "INVALID_REFERENCE" {
		t.Fatalf("receipt offline leak: %v", err)
	}
	if err = s.Update(ctx, ref, jiraNS("account-1"), map[string]any{"state": "new"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Load(ctx, ref, jiraNS("account-1"), &got); err != nil || got["state"] != "new" {
		t.Fatalf("load: %#v %v", got, err)
	}
	snapshot, err := s.Save(ctx, "s", jiraNS("account-1"), got)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Load(ctx, snapshot, jiraNS(""), &got); err != nil {
		t.Fatalf("snapshot offline: %v", err)
	}
	if err = s.Update(ctx, snapshot, jiraNS("account-1"), got); code(err) != "INVALID_REFERENCE" {
		t.Fatalf("updated non-receipt: %v", err)
	}
	if _, err = s.Save(ctx, "c", jiraNS(""), got); code(err) != "PRECONDITION_FAILED" {
		t.Fatalf("missing principal: %v", err)
	}
}

func TestRejectsSymlinkStoreRoot(t *testing.T) {
	base := testRoot(t)
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(link, "store"), 1); code(err) != "STORAGE_ERROR" {
		t.Fatalf("symlink accepted: %v", err)
	}
}

func TestCursorHasFixedFifteenMinuteExpiry(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before := time.Now().Unix()
	ref, err := s.Save(context.Background(), "c", localNS(), map[string]string{"cursor": "opaque"})
	if err != nil {
		t.Fatal(err)
	}
	var expires int64
	if err := s.db.QueryRow(`SELECT expires_at FROM artifacts WHERE ref=?`, ref).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if expires < before+14*60 || expires > before+16*60 {
		t.Fatalf("unexpected expiry: %d", expires)
	}
}

func code(err error) string {
	var de *domain.Error
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

func TestSavePreservesJSONNumbersFromRawMessage(t *testing.T) {
	s, err := Open(testRoot(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v := map[string]json.RawMessage{"n": json.RawMessage(`9007199254740993`)}
	ref, err := s.Save(context.Background(), "s", localNS(), v)
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := s.Get(context.Background(), ref, localNS())
	if err != nil || string(data) != `{"n":9007199254740993}` {
		t.Fatalf("%s %v", data, err)
	}
}
