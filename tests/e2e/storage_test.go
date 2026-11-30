package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/testjira"
)

func requireDebugLine(t *testing.T, diagnostics string, r domain.Response, exit int) {
	t.Helper()
	result := "OK"
	if r.Error != nil {
		result = r.Error.Code
	}
	prefix := fmt.Sprintf("jiractl debug command=%s result=%s exit=%d elapsed_ms=", r.Command, result, exit)
	elapsed, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(diagnostics, prefix), "\n"), 10, 64)
	if err != nil || diagnostics != fmt.Sprintf("%s%d\n", prefix, elapsed) {
		t.Fatal("expected one debug line with command, result, exit and elapsed time")
	}
}

func TestStorageReadOnlySubprocess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX permissions enforced for a non-root user")
	}
	token := syntheticToken(t)
	server, err := testjira.Start(testjira.Options{Listen: "127.0.0.1:0", ContextPath: "/jira", Token: token, Count: 42})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	h := newHarness(t, server.URL(), server.CA(), token)
	home := filepath.Join(h.caseDir, "private-home-canary")
	state := filepath.Join(home, ".local", "state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0500); err != nil {
		t.Fatal(err)
	}
	run := func(want int, env []string, args ...string) domain.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binaryPath, append([]string{"--config", h.config, "--profile", "e2e", "--debug"}, args...)...)
		cmd.Env = append([]string{"HOME=" + home, "SYNTHETIC_PAT=" + token}, env...)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err := cmd.Run()
		if exitCode(err) != want {
			t.Fatalf("exit=%d want=%d output=%s", exitCode(err), want, out.String())
		}
		var r domain.Response
		if json.Unmarshal(out.Bytes(), &r) != nil {
			t.Fatal("invalid envelope")
		}
		requireDebugLine(t, stderr.String(), r, want)
		for _, secret := range []string{token, home, h.stateDir} {
			if strings.Contains(out.String()+stderr.String(), secret) {
				t.Fatal("secret or storage path leaked")
			}
		}
		return r
	}
	for _, args := range [][]string{
		{"issue", "get", "SYN-42", "--preset", "analysis"},
		{"issues", "search", "--jql", testjira.SubsetJQL, "--limit", "100", "--fields", "summary"},
		{"issue", "section", "SYN-42", "description"},
		{"fields", "search", "--query", "summary"},
	} {
		if r := run(0, nil, args...); r.Status != "ok" || r.Meta.Delivery != "inline" {
			t.Fatalf("unexpected result: %+v", r)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "jiractl")); !os.IsNotExist(err) {
		t.Fatal("inline read touched state")
	}
	spill := run(11, nil, "--max-bytes", "1024", "issue", "get", "SYN-1", "--fields", "description")
	if spill.Error == nil || spill.Error.Code != "STORAGE_ERROR" || spill.Error.Recovery["hint"] == nil {
		t.Fatal("spill must require secure storage")
	}
	// A continuation really needs persistence. The same command must recover
	// with an explicitly selected writable state directory.
	args := []string{"issues", "search", "--jql", testJQL, "--limit", "1", "--fields", "summary"}
	r := run(11, nil, args...)
	if r.Status != "error" || r.Error == nil || r.Error.Code != "STORAGE_ERROR" || r.Error.Details["reason"] != "permission_denied" || r.Error.Recovery["hint"] == nil {
		t.Fatalf("missing safe storage diagnosis: %+v", r.Error)
	}
	r = run(0, []string{"XDG_STATE_HOME=" + h.stateDir}, args...)
	if r.Meta.Pagination == nil || r.Meta.Pagination.NextCursor == nil {
		t.Fatal("missing persisted cursor")
	}
	r = run(0, []string{"XDG_STATE_HOME=" + h.stateDir}, "issues", "search", "--cursor", *r.Meta.Pagination.NextCursor)
	if r.Status != "ok" {
		t.Fatal("secure existing store cannot be reopened")
	}
	// Missing credentials fail before any filesystem fallback or network call.
	r = run(3, []string{"SYNTHETIC_PAT="}, "issue", "get", "SYN-1")
	if r.Error == nil || r.Error.Code != "AUTHENTICATION_FAILED" {
		t.Fatal("missing credential classification")
	}
}

// This optional Linux integration test exercises real EROFS, not chmod-based
// DAC denial. Unit/subprocess tests above remain portable without bubblewrap.
func TestStorageReadOnlyMount(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux read-only mounts")
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bubblewrap is unavailable")
	}
	probe := exec.Command(bwrap, "--ro-bind", "/", "/", "--", "/bin/true")
	if output, err := probe.CombinedOutput(); err != nil {
		t.Skipf("read-only namespace unavailable: %s", output)
	}
	token := syntheticToken(t)
	server, err := testjira.Start(testjira.Options{Listen: "127.0.0.1:0", ContextPath: "/jira", Token: token, Count: 42})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	h := newHarness(t, server.URL(), server.CA(), token)
	created := h.runWithBudget(t, 0, 1024, "issue", "get", "SYN-1", "--fields", "description").require(t, 0, "issue.get", "ok", 1024)
	if created.Artifact == nil {
		t.Fatal("expected artifact fixture")
	}
	for _, tt := range []struct {
		args   []string
		exit   int
		status string
	}{
		{[]string{"issue", "get", "SYN-42", "--preset", "analysis"}, 0, "ok"},
		{[]string{"artifact", "read", created.Artifact.Ref, "--pointer", "/description/text", "--char-limit", "10"}, 0, "ok"},
		{[]string{"issues", "search", "--jql", testJQL, "--limit", "1", "--fields", "summary"}, 11, "error"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		args := []string{"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--die-with-parent", "--clearenv", "--setenv", "XDG_STATE_HOME", h.stateDir, "--setenv", "SYNTHETIC_PAT", token, "--", binaryPath, "--config", h.config, "--profile", "e2e", "--debug"}
		cmd := exec.CommandContext(ctx, bwrap, append(args, tt.args...)...)
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err := cmd.Run()
		cancel()
		var r domain.Response
		if exitCode(err) != tt.exit || json.Unmarshal(out.Bytes(), &r) != nil || r.Status != tt.status {
			t.Fatalf("read-only mount: exit=%d stdout=%s stderr=%s", exitCode(err), out.String(), stderr.String())
		}
		requireDebugLine(t, stderr.String(), r, tt.exit)
		if tt.exit == 11 && (r.Error == nil || r.Error.Details["reason"] != "read_only_filesystem" || r.Error.Recovery["hint"] == nil) {
			t.Fatalf("missing EROFS diagnosis: %+v", r.Error)
		}
		if strings.Contains(out.String(), token) || strings.Contains(out.String(), h.stateDir) {
			t.Fatal("secret or state path leaked")
		}
	}
}
