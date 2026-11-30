package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/avitamin/go-jiractl/internal/testenv"
)

func putLocalArtifact(t *testing.T, state string, data any, meta domain.Meta) string {
	t.Helper()
	s, err := store.Open(filepath.Join(state, "jiractl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Put(context.Background(), domain.Namespace{Kind: "local", Profile: "default", SchemaVersion: domain.SchemaVersion}, b, meta)
	if closeErr := s.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return a.Ref
}

func TestParseJSONAndSecretSafety(t *testing.T) {
	testenv.Isolate(t)
	for _, args := range [][]string{{"unknown"}, {"--pat", "SYNTHETIC_SECRET_CANARY"}, {"--profile", "", "unknown"}, {"--max-bytes", "1", "describe", "issue.get"}, {"--format", "invalid", "describe", "issue.get"}} {
		var out, errout bytes.Buffer
		code := Execute(args, &out, &errout)
		var r domain.Response
		if code != 2 || json.Unmarshal(out.Bytes(), &r) != nil || r.Status != "error" || r.Meta.Profile == "" || errout.Len() != 0 || strings.Contains(out.String(), "SYNTHETIC_SECRET_CANARY") {
			t.Fatalf("%v: exit=%d out=%s stderr=%s", args, code, out.String(), errout.String())
		}
	}
}

func TestDebugUsesOnlyCommandAndResultMetadata(t *testing.T) {
	testenv.Isolate(t)
	const canary = "private-argument-not-for-stderr"
	for _, tc := range []struct {
		arg, result string
		exit        int
	}{
		{"issue.get", "OK", 0}, {canary, "VALIDATION_FAILED", 2},
	} {
		var out, diagnostics bytes.Buffer
		exit := Execute([]string{"--debug", "describe", tc.arg}, &out, &diagnostics)
		line := diagnostics.String()
		if exit != tc.exit || !json.Valid(out.Bytes()) ||
			!strings.Contains(line, "command=describe result="+tc.result+" exit="+strconv.Itoa(tc.exit)) ||
			strings.Contains(line, canary) || strings.Count(line, "\n") != 1 {
			t.Fatalf("exit=%d debug=%q", exit, line)
		}
	}
}

func TestParseErrorsGiveSafeActionableRecovery(t *testing.T) {
	testenv.Isolate(t)
	tests := []struct {
		args    []string
		message string
		hint    string
	}{
		{[]string{"brief"}, `unknown command "brief"`, "jiractl issue get KEY --preset brief"},
		{[]string{"issue", "get", "SYN-1", "--sections", "summary,description"}, `unknown flag "--sections" for "issue get"`, "jiractl issue section KEY description"},
		{[]string{"issue", "get", "SYN-1", "--unknown-secret-value"}, `unknown flag for "issue get"`, "jiractl issue get KEY_OR_ID [flags]"},
		{[]string{"--max-bytes", "1023", "describe", "artifact.read"}, "--max-bytes must be between 1024 and 32768", "jiractl --max-bytes 1024 describe COMMAND_ID"},
	}
	for _, tt := range tests {
		var out, errout bytes.Buffer
		code := Execute(tt.args, &out, &errout)
		var r domain.Response
		if code != 2 || json.Unmarshal(out.Bytes(), &r) != nil || r.Error == nil {
			t.Fatalf("%v: exit=%d out=%s stderr=%s", tt.args, code, out.String(), errout.String())
		}
		if r.Error.Message != tt.message || r.Error.Recovery["hint"] != tt.hint {
			t.Fatalf("%v: message=%q recovery=%v", tt.args, r.Error.Message, r.Error.Recovery)
		}
	}
}

func TestHelpExplainsCommandsAndArtifactFlow(t *testing.T) {
	testenv.Isolate(t)
	var out, errout bytes.Buffer
	if code := Execute([]string{"--help"}, &out, &errout); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errout.String())
	}
	for _, want := range []string{
		"issue        Read one issue or one issue section",
		"artifact     Read or export locally stored results",
		"--max-bytes int          Maximum JSON stdout bytes (1024..32768)",
		"jiractl issue section KEY comments",
		"jiractl artifact read REF --pointer /items --offset 0 --limit 10",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help does not contain %q:\n%s", want, out.String())
		}
	}
}

func TestMaxBytesBoundaries(t *testing.T) {
	testenv.Isolate(t)
	for _, tt := range []struct {
		budget string
		code   int
	}{{"1023", 2}, {"1024", 0}, {"32768", 0}, {"32769", 2}} {
		var out, errout bytes.Buffer
		code := Execute([]string{"--max-bytes", tt.budget, "describe", "artifact.read"}, &out, &errout)
		if code != tt.code || errout.Len() != 0 {
			t.Fatalf("budget=%s exit=%d out=%s stderr=%s", tt.budget, code, out.String(), errout.String())
		}
	}
}

func TestArtifactReadReportsDeliveredArrayAndNextCommand(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	total := 9
	items := make([]map[string]string, total)
	for n := range items {
		items[n] = map[string]string{"id": fmt.Sprintf("%d", n), "body": strings.Repeat(string(rune('a'+n)), 350)}
	}
	ref := putLocalArtifact(t, state, map[string]any{"items": items}, domain.Meta{
		Source: "jira", Profile: "default", Complete: true, Delivery: "artifact",
		Pagination: &domain.Pagination{Returned: total, Total: &total},
	})

	var out, errout bytes.Buffer
	code := Execute([]string{"--max-bytes", "1024", "artifact", "read", ref, "--pointer", "/items", "--offset", "0", "--limit", "9"}, &out, &errout)
	var r domain.Response
	if code != 0 || json.Unmarshal(out.Bytes(), &r) != nil || len(out.Bytes()) > 1024 {
		t.Fatalf("exit=%d bytes=%d out=%s stderr=%s", code, len(out.Bytes()), out.String(), errout.String())
	}
	delivered, ok := r.Data.([]any)
	if !ok || len(delivered) == 0 || len(delivered) >= total {
		t.Fatalf("data=%T %#v", r.Data, r.Data)
	}
	if r.Meta.Pagination == nil || r.Meta.Pagination.Returned != len(delivered) || r.Meta.Pagination.Total == nil || *r.Meta.Pagination.Total != total {
		t.Fatalf("pagination=%+v delivered=%d", r.Meta.Pagination, len(delivered))
	}
	if r.Meta.SourcePagination == nil || r.Meta.SourcePagination.Returned != total {
		t.Fatalf("source_pagination=%+v", r.Meta.SourcePagination)
	}
	next, ok := r.Meta.Continuation["next_offset"].(float64)
	if !ok || int(next) != len(delivered) {
		t.Fatalf("continuation=%v", r.Meta.Continuation)
	}
	want := fmt.Sprintf("jiractl --max-bytes 1024 artifact read %s --pointer /items --offset %d --limit %d", ref, len(delivered), len(delivered))
	if r.Meta.Hint != want {
		t.Fatalf("hint=%q want=%q", r.Meta.Hint, want)
	}
	seen := map[string]bool{}
	offset := 0
	for {
		out.Reset()
		errout.Reset()
		code = Execute([]string{"--max-bytes", "1024", "artifact", "read", ref, "--pointer", "/items", "--offset", strconv.Itoa(offset), "--limit", "9"}, &out, &errout)
		r = domain.Response{}
		if code != 0 || json.Unmarshal(out.Bytes(), &r) != nil {
			t.Fatalf("offset=%d exit=%d out=%s stderr=%s", offset, code, out.String(), errout.String())
		}
		page := r.Data.([]any)
		for _, raw := range page {
			id := raw.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate id=%s", id)
			}
			seen[id] = true
		}
		next, ok := r.Meta.Continuation["next_offset"].(float64)
		if !ok {
			break
		}
		offset = int(next)
	}
	if len(seen) != total {
		t.Fatalf("collected=%d want=%d", len(seen), total)
	}
}

func TestArtifactReadOversizedElementReturnsActionableError(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	ref := putLocalArtifact(t, state, map[string]any{"items": []any{map[string]any{"id": "1", "body": strings.Repeat("🐱", 3000)}}}, domain.Meta{
		Source: "jira", Profile: "default", Complete: true, Delivery: "artifact",
	})
	var out, errout bytes.Buffer
	code := Execute([]string{"--max-bytes", "1024", "artifact", "read", ref, "--pointer", "/items/0"}, &out, &errout)
	var r domain.Response
	if code != 7 || json.Unmarshal(out.Bytes(), &r) != nil || r.Error == nil || r.Error.Code != "OUTPUT_BUDGET_EXCEEDED" || r.Data != nil {
		t.Fatalf("exit=%d out=%s stderr=%s", code, out.String(), errout.String())
	}
	want := fmt.Sprintf("jiractl --max-bytes 1024 artifact read %s --pointer /items/0/body --char-offset 0 --char-limit 2000", ref)
	if r.Error.Recovery["hint"] != want {
		t.Fatalf("recovery=%v want=%q", r.Error.Recovery, want)
	}
}

func TestArtifactHintQuotesSelectedProfile(t *testing.T) {
	state := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", state)
	profile := "team ops"
	s, err := store.Open(filepath.Join(state, "jiractl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"items": []string{strings.Repeat("a", 600), strings.Repeat("b", 600)}})
	a, err := s.Put(context.Background(), domain.Namespace{Kind: "local", Profile: profile, SchemaVersion: domain.SchemaVersion}, data, domain.Meta{Profile: profile, Complete: true, Delivery: "artifact"})
	_ = s.Close()
	if err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	code := Execute([]string{"--profile", profile, "--max-bytes", "1024", "artifact", "read", a.Ref, "--pointer", "/items", "--limit", "2"}, &out, &errout)
	var r domain.Response
	if code != 0 || json.Unmarshal(out.Bytes(), &r) != nil {
		t.Fatalf("exit=%d out=%s stderr=%s", code, out.String(), errout.String())
	}
	if !strings.Contains(r.Meta.Hint, "--profile 'team ops'") {
		t.Fatalf("hint=%q", r.Meta.Hint)
	}
}

func TestIssueGetTLSAndLosslessSpill(t *testing.T) {
	dir := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("SYNTHETIC_PAT", "canary-token-for-test")
	long := strings.Repeat("Привет 世界 🐱 ", 1500)
	requests := []string{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer canary-token-for-test" {
			t.Error("missing auth")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/context/rest/api/2/myself":
			fmt.Fprint(w, `{"key":"synthetic"}`)
		case "/context/rest/api/2/issue/SYN-1":
			if strings.Contains(r.URL.RawQuery, "*all") {
				t.Error("requested all fields")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "10001", "key": "SYN-1", "fields": map[string]any{"summary": "test", "status": map[string]string{"id": "1", "name": "Open"}, "assignee": nil, "updated": "2026-09-06T00:00:00Z", "description": long}})
		default:
			http.Error(w, "unexpected route", 500)
		}
	}))
	defer server.Close()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "config.toml")
	text := fmt.Sprintf("[profiles.default]\nbase_url=%q\ndeployment='server_dc'\npat_env='SYNTHETIC_PAT'\nca_bundle=%q\n", server.URL+"/context", ca)
	if err := os.WriteFile(cfg, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	code := Execute([]string{"--config", cfg, "--max-bytes", "1024", "issue", "get", "SYN-1", "--fields", "description,assignee"}, &out, &errout)
	var result domain.Response
	if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil || result.Artifact == nil || len(out.Bytes()) > 1024 || errout.Len() > 0 {
		t.Fatalf("exit %d out %s err %s", code, out.String(), errout.String())
	}
	wantHint := fmt.Sprintf("jiractl --config %s --max-bytes 1024 artifact read %s --pointer /description/text --char-offset 0 --char-limit 2000", cfg, result.Artifact.Ref)
	if result.Meta.Hint != wantHint {
		t.Fatalf("spill hint=%q want=%q", result.Meta.Hint, wantHint)
	}
	if strings.Contains(out.String(), "canary-token") {
		t.Fatal("secret leak")
	}
	if len(requests) != 2 {
		t.Fatalf("requests=%v", requests)
	}
	// Offline targeted read needs neither network nor PAT.
	t.Setenv("SYNTHETIC_PAT", "")
	out.Reset()
	errout.Reset()
	code = Execute([]string{"--config", cfg, "--max-bytes", "1024", "artifact", "read", result.Artifact.Ref, "--pointer", "/description/text", "--char-limit", "100000"}, &out, &errout)
	var chunk struct {
		Data string
		Meta struct{ Continuation map[string]any }
	}
	if code != 0 || json.Unmarshal(out.Bytes(), &chunk) != nil || !strings.HasPrefix(long, chunk.Data) || chunk.Data == "" || len(out.Bytes()) > 1024 || len(requests) != 2 {
		t.Fatalf("offline chunk: exit %d %s", code, out.String())
	}
	if chunk.Meta.Continuation["next_char_offset"] == nil {
		t.Fatal("lost continuation")
	}
}
