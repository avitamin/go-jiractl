package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/avitamin/go-jiractl/internal/testenv"
)

func artifactTestConfig(t *testing.T, dir, profile, baseURL string) string {
	t.Helper()
	path := filepath.Join(dir, "artifact-config.toml")
	contents := fmt.Sprintf("[profiles.%q]\nbase_url=%q\ndeployment='server_dc'\npat_env='SYNTHETIC_PAT'\n", profile, baseURL)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func artifactTestPut(t *testing.T, state string, ns domain.Namespace, value any) string {
	t.Helper()
	s, err := store.Open(filepath.Join(state, "jiractl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Put(context.Background(), ns, data, domain.Meta{Profile: ns.Profile, Source: ns.Kind, Complete: true, Delivery: "artifact"})
	if closeErr := s.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return a.Ref
}

func TestArtifactReadKeepsLocalNamespaceWithConfiguredProfile(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	profile := "strict"
	configPath := artifactTestConfig(t, state, profile, "https://selected.invalid/jira")
	ref := artifactTestPut(t, state, domain.Namespace{Kind: "local", Profile: profile, SchemaVersion: domain.SchemaVersion}, map[string]any{"schema": strings.Repeat("x", 4000)})

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"--config", configPath, "--profile", profile, "artifact", "read", ref, "--pointer", "/schema", "--char-limit", "20"}, &stdout, &stderr)
	var response domain.Response
	if code != 0 || json.Unmarshal(stdout.Bytes(), &response) != nil || response.Data != strings.Repeat("x", 20) || stderr.Len() != 0 {
		t.Fatalf("exit=%d out=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestArtifactReadRejectsForeignJiraNamespaceAndProfile(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	configPath := artifactTestConfig(t, state, "strict", "https://selected.invalid/jira")
	foreignInstance := artifactTestPut(t, state, domain.Namespace{Kind: "jira", Profile: "strict", BaseURL: "https://foreign.invalid/jira", Principal: "key:synthetic", SchemaVersion: domain.SchemaVersion}, map[string]any{"value": "foreign"})
	foreignProfile := artifactTestPut(t, state, domain.Namespace{Kind: "jira", Profile: "other", BaseURL: "https://selected.invalid/jira", Principal: "key:synthetic", SchemaVersion: domain.SchemaVersion}, map[string]any{"value": "foreign"})

	for _, ref := range []string{foreignInstance, foreignProfile} {
		var stdout, stderr bytes.Buffer
		code := Execute([]string{"--config", configPath, "--profile", "strict", "artifact", "read", ref}, &stdout, &stderr)
		var response domain.Response
		if code != 11 || json.Unmarshal(stdout.Bytes(), &response) != nil || response.Error == nil || response.Error.Code != "INVALID_REFERENCE" || stderr.Len() != 0 {
			t.Fatalf("ref=%s exit=%d out=%s stderr=%s", ref, code, stdout.String(), stderr.String())
		}
	}
}

func TestArtifactReadLongPointerReturnsBoundedBudgetError(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	key := strings.Repeat("p", 700)
	ref := artifactTestPut(t, state, domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}, map[string]any{key: "ab"})

	var stdout, stderr bytes.Buffer
	code := Execute([]string{"--max-bytes", "1024", "artifact", "read", ref, "--pointer", "/" + key, "--char-limit", "1"}, &stdout, &stderr)
	var response domain.Response
	if code != 7 || len(stdout.Bytes()) > 1024 || json.Unmarshal(stdout.Bytes(), &response) != nil || response.Error == nil || response.Error.Code != "OUTPUT_BUDGET_EXCEEDED" {
		t.Fatalf("exit=%d bytes=%d out=%s stderr=%s", code, len(stdout.Bytes()), stdout.String(), stderr.String())
	}
	hint, _ := response.Error.Recovery["hint"].(string)
	if strings.Contains(hint, key) || !strings.Contains(hint, "increase --max-bytes") {
		t.Fatalf("hint is not bounded and actionable: %q", hint)
	}
}
