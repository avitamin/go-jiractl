package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These checks exercise the generated launcher and real child environment,
// rather than replacing the production CLI with a handler or mock executable.
func TestManualLauncher(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir, err := preservedDirectory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("preserved launcher evidence: %s", dir)
	for _, name := range []string{"jiractl", "jira-mock"} {
		cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, name), "../"+name)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, output)
		}
	}
	credential := []byte("synthetic-test-pat-from-environment")
	server := exec.CommandContext(ctx, filepath.Join(dir, "jira-mock"), "--jiractl", filepath.Join(dir, "jiractl"))
	server.Env = append(os.Environ(), "MOCK_JIRA_PERSONAL_TOKEN="+string(credential))
	pipe, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var serverErr cappedOutput
	server.Stderr = &serverErr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = server.Process.Kill()
			_ = server.Wait()
		}
	}()
	reader := bufio.NewReader(io.LimitReader(pipe, 32768))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		_ = server.Process.Kill()
		_ = server.Wait()
		waited = true
		t.Fatalf("startup: %v; stderr: %s", err, serverErr.String())
	}
	var s session
	if json.Unmarshal(line, &s) != nil || !strings.HasPrefix(s.URL, "https://127.0.0.1:") || !strings.HasSuffix(s.URL, "/jira") {
		t.Fatal("invalid ready metadata")
	}
	t.Logf("preserved manual session: %s", s.Directory)
	for _, name := range []string{"config.toml", "session.json", "ca.pem"} {
		info, err := os.Stat(filepath.Join(s.Directory, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("private session file permissions: %s", name)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Directory, "credential")); !os.IsNotExist(err) {
		t.Fatalf("credential file must not exist: %v", err)
	}
	for n, args := range [][]string{{"doctor", "--probe"}, {"issue", "get", "SYN-1", "--fields", "summary"}, {"issues", "search", "--jql", "project = SYN ORDER BY key ASC"}, {"--profile", "default", "doctor"}, {"--config=/nonexistent", "doctor"}} {
		cmd := exec.CommandContext(ctx, s.Launcher, args...)
		cmd.Env = []string{
			"JIRA_TOKEN=unrelated-synthetic-canary",
			"JIRACTL_PROFILES_MOCK_BASE_URL=https://127.0.0.1:1",
			"JIRACTL_PROFILE=unrelated",
			"HTTPS_PROXY=http://127.0.0.1:1", "https_proxy=http://127.0.0.1:1",
			"ALL_PROXY=http://127.0.0.1:1", "MOCK_JIRA_PERSONAL_TOKEN=" + string(credential),
			"XDG_STATE_HOME=/nonexistent-state", "HOME=/nonexistent-home",
		}
		var out, errout cappedOutput
		cmd.Stdout, cmd.Stderr = &out, &errout
		runErr := cmd.Run()
		want := 0
		if n >= 3 {
			want = 2
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || out.overflow || errout.overflow {
			t.Fatalf("launcher case %d exit: %v", n, runErr)
		}
		if bytes.Contains(out.Bytes(), credential) || bytes.Contains(errout.Bytes(), credential) || bytes.Contains(out.Bytes(), []byte("unrelated-synthetic-canary")) {
			t.Fatal("credential leaked in launcher output")
		}
		if want == 0 {
			var envelope struct {
				Status string          `json:"status"`
				Data   json.RawMessage `json:"data"`
				Meta   struct {
					Profile string `json:"profile"`
				} `json:"meta"`
			}
			if out.Len() > 8192 || !bytes.HasSuffix(out.Bytes(), []byte{'\n'}) || json.Unmarshal(out.Bytes(), &envelope) != nil || envelope.Status != "ok" || envelope.Meta.Profile != "mock" || errout.Len() != 0 {
				t.Fatalf("unexpected launcher envelope in case %d", n)
			}
			if n == 0 {
				var doctor struct {
					IdentityAvailable bool                                  `json:"identity_available"`
					ServerInfo        struct{ Version, BuildNumber string } `json:"server_info"`
					Search            struct {
						State string `json:"state"`
					} `json:"search"`
				}
				if json.Unmarshal(envelope.Data, &doctor) != nil || !doctor.IdentityAvailable || doctor.ServerInfo.Version == "" || doctor.ServerInfo.BuildNumber == "" || doctor.Search.State != "available" {
					t.Fatal("doctor must confirm identity, server metadata and search")
				}
			}
		}
		if err := writeNew(filepath.Join(dir, "case-"+string(rune('0'+n))+".stdout"), out.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	remaining, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	err = server.Wait()
	waited = true
	if err != nil || serverErr.Len() != 0 || serverErr.overflow || bytes.Contains(remaining, credential) {
		t.Fatalf("server shutdown failed: %v", err)
	}
	journal, err := os.ReadFile(filepath.Join(s.Directory, "journal.json"))
	if err != nil || !json.Valid(journal) || bytes.Contains(journal, credential) {
		t.Fatal("missing or unsafe final journal")
	}
}

func TestServerRequiresEnvironmentPAT(t *testing.T) {
	t.Setenv("MOCK_JIRA_PERSONAL_TOKEN", "")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute(context.Background(), []string{"--jiractl", binary}, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("exit=%d, want 1", code)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "MOCK_JIRA_PERSONAL_TOKEN environment variable is required") {
		t.Fatal("missing PAT must fail before starting the server")
	}
}

type cappedOutput struct {
	bytes.Buffer
	overflow bool
}

func (b *cappedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 32768 {
		b.overflow = true
		return 0, io.ErrShortWrite
	}
	return b.Buffer.Write(p)
}
