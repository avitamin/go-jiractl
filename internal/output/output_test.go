package output

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

func outputStore(t *testing.T) *store.Store {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jiractl-output-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("retained test directory: %s", dir)
	s, err := store.Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestEncodeInlineHasSingleLF(t *testing.T) {
	r := domain.Success("issue.get", "default", "local", map[string]string{"text": "привет"})
	b, err := Encode(context.Background(), r, 4096, localOutputNS(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' || (len(b) > 1 && b[len(b)-2] == '\n') {
		t.Fatalf("line: %q", b)
	}
}

func TestEncodeSpillsExactUTF8Data(t *testing.T) {
	s := outputStore(t)
	raw := json.RawMessage(`{"text":"` + strings.Repeat("🙂漢字", 200) + `","n":9007199254740993}`)
	r := domain.Success("issues.search", "default", "jira", raw)
	ns := domain.Namespace{Kind: "jira", BaseURL: "https://jira.invalid", Profile: "default", Principal: "account-1", SchemaVersion: domain.SchemaVersion}
	b, err := Encode(context.Background(), r, 500, ns, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	var envelope domain.Response
	if err := json.Unmarshal(b, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Artifact == nil || envelope.Data != nil || envelope.Meta.Delivery != "artifact" {
		t.Fatalf("bad spill: %s", b)
	}
	stored, _, err := s.Get(context.Background(), envelope.Artifact.Ref, ns)
	if err != nil || string(stored) != string(raw) {
		t.Fatalf("stored=%s err=%v", stored, err)
	}
}

func TestEncodeMissingPrincipalAndTinyBudgetFailSafely(t *testing.T) {
	s := outputStore(t)
	r := domain.Success("issues.search", "default", "jira", map[string]string{"large": string(make([]byte, 1024))})
	ns := domain.Namespace{Kind: "jira", BaseURL: "https://jira.invalid", Profile: "default", SchemaVersion: domain.SchemaVersion}
	if _, err := Encode(context.Background(), r, 300, ns, s, nil); errorExit(err) != 7 {
		t.Fatalf("principal error: %v", err)
	}
	ns.Principal = "account-1"
	if b, err := Encode(context.Background(), r, 1, ns, s, nil); len(b) != 0 || errorExit(err) != 7 {
		t.Fatalf("tiny budget leaked %q: %v", b, err)
	}
}

func localOutputNS() domain.Namespace {
	return domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}
}

func errorExit(err error) int {
	var de *domain.Error
	if errors.As(err, &de) {
		return de.Exit
	}
	return 0
}
