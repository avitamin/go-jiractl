package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/avitamin/go-jiractl/internal/testenv"
)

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
