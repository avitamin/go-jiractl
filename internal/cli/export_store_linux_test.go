//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/avitamin/go-jiractl/internal/testenv"
)

func TestArtifactExportKeepsLocalNamespaceWithConfiguredProfile(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	profile := "strict"
	configPath := artifactTestConfig(t, state, profile, "https://selected.invalid/jira")
	want := map[string]any{"schema": strings.Repeat("x", 4000)}
	ref := artifactTestPut(t, state, domain.Namespace{Kind: "local", Profile: profile, SchemaVersion: domain.SchemaVersion}, want)
	exportDir := filepath.Join(state, "exports")
	if err := os.Mkdir(exportDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(exportDir, "describe.json")

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"--config", configPath, "--profile", profile, "artifact", "export", ref, "--out", outPath}, &stdout, &stderr)
	var response domain.Response
	if code != 0 || json.Unmarshal(stdout.Bytes(), &response) != nil || stderr.Len() != 0 {
		t.Fatalf("exit=%d out=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if json.Unmarshal(data, &got) != nil || got["schema"] != want["schema"] {
		t.Fatalf("exported data mismatch: %#v", got)
	}
}

func TestArtifactExportRejectsStoreDestinationBeforeOverwrite(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	ref := artifactTestPut(t, state, domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}, map[string]any{"value": "safe"})
	manifest := filepath.Join(state, "jiractl", "manifest.sqlite")
	before, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"artifact", "export", ref, "--out", manifest, "--overwrite"}, &stdout, &stderr)
	var response domain.Response
	if code != 12 || json.Unmarshal(stdout.Bytes(), &response) != nil || response.Error == nil || response.Error.Code != "POLICY_DENIED" || stderr.Len() != 0 {
		t.Fatalf("exit=%d out=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	after, err := os.ReadFile(manifest)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("manifest changed: err=%v", err)
	}
	s, err := store.Open(filepath.Join(state, "jiractl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.Get(context.Background(), ref, domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}); err != nil {
		t.Fatalf("artifact became unreadable: %v", err)
	}
}
