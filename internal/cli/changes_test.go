package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/avitamin/go-jiractl/internal/testenv"
)

func TestReconcileIncompleteEvidenceProducesPartialResult(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence map[string]any
		partial  bool
	}{
		{name: "issue read failed", evidence: map[string]any{"status_read_error": "TRANSPORT_FAILED"}, partial: true},
		{name: "assignee read failed", evidence: map[string]any{"status_matches": true, "assignee_read_error": "missing_assignee"}, partial: true},
		{name: "identity read failed", evidence: map[string]any{"comment_observation": "read_unavailable"}, partial: true},
		{name: "comment scan incomplete", evidence: map[string]any{"comment_observation": "incomplete_read"}, partial: true},
		{name: "baseline incomplete", evidence: map[string]any{"comment_observation": "incomplete_baseline"}, partial: true},
		{name: "standalone comment scan failed without baseline", evidence: map[string]any{"comment_observation": "no_baseline", "complete": false}, partial: true},
		{name: "compound handoff lost baseline", evidence: map[string]any{"comment_observation": "no_baseline", "complete": true, "observed_status_id": "20"}, partial: true},
		{name: "standalone comment fully read without baseline", evidence: map[string]any{"comment_observation": "no_baseline", "complete": true}, partial: false},
		{name: "mismatch observed", evidence: map[string]any{"matches": false}, partial: false},
		{name: "comment absent after full read", evidence: map[string]any{"comment_observation": "no_match", "complete": true}, partial: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := reconcileResponse("change.reconcile", "default", tc.evidence)
			if got := r.Status == "partial"; got != tc.partial {
				t.Fatalf("status=%q evidence=%#v", r.Status, tc.evidence)
			}
			if tc.partial && (r.Error == nil || r.Error.Code != "PARTIAL_RESULT" || r.Error.Exit != 9 || r.Meta.Complete) {
				t.Fatalf("partial response=%#v", r)
			}
		})
	}
}

func TestWritePreviewCommandDiscovery(t *testing.T) {
	testenv.Isolate(t)
	var out, stderr bytes.Buffer
	if exit := Execute([]string{"describe", "change.approve"}, &out, &stderr); exit != 0 {
		t.Fatalf("describe: %d, %s", exit, stderr.String())
	}
	var r struct {
		Data struct{ Availability, Semantics string }
	}
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	want := "planned"
	if writePreview {
		want = "implemented"
	}
	if r.Data.Availability != want || r.Data.Semantics != "local_write" {
		t.Fatalf("approve discovery: %+v", r)
	}
	out.Reset()
	if exit := Execute([]string{"change", "approve", "--help"}, &out, &stderr); writePreview && (exit != 0 || !bytes.Contains(out.Bytes(), []byte("PLAN_REF"))) {
		t.Fatalf("approval help: %d %s", exit, out.String())
	}
}

func TestWorkingConfigCannotGrantWrites(t *testing.T) {
	dir := testenv.Isolate(t)
	t.Setenv("XDG_STATE_HOME", dir)
	profile := filepath.Join(dir, "work.toml")
	err := os.WriteFile(profile, []byte(`[profiles.default]
base_url="https://unconfigured.invalid/guarded-write-test"
deployment="server_dc"
pat_env="SYNTHETIC_WRITE_CANARY"
write_enabled=true
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("JIRACTL_WRITE_POLICY", profile)
	t.Setenv("JIRACTL_PROFILES_DEFAULT_WRITE_ENABLED", "true")
	input := filepath.Join(dir, "comment.json")
	if err := os.WriteFile(input, []byte(`{"issue":"TEST-42","body":"Synthetic","format":"plain"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	exit := Execute([]string{"--config", profile, "change", "plan", "--operation", "comment.add", "--input", input}, &out, &stderr)
	want := 2
	if writePreview {
		want = 12
	}
	if exit != want {
		t.Fatalf("expected %d, got %d, %s", want, exit, out.String())
	}
	if out.String() == "" || !json.Valid(out.Bytes()) {
		t.Fatalf("expected bounded JSON error: %q", out.String())
	}
	out.Reset()
	if exit := Execute([]string{"--config", profile, "change", "apply", "p_0123456789abcdef0123456789abcdef", "--approve", "known-digest"}, &out, &stderr); exit != 2 {
		t.Fatalf("obsolete approval flag accepted, exit %d", exit)
	}
}
