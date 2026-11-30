package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/avitamin/go-jiractl/internal/testenv"
)

func TestLinkedVersion(t *testing.T) {
	// Build with the original Go environment; isolate only the CLI under test.
	buildEnv := os.Environ()
	dir := testenv.Isolate(t)
	name := "jiractl-test-binary"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(dir, name)
	build := exec.Command("go", "build", "-ldflags", "-X github.com/avitamin/go-jiractl/internal/buildinfo.Version=1.2.3-test", "-o", binary, ".")
	build.Env = buildEnv
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	for _, arg := range []string{"version", "--version"} {
		cmd := exec.Command(binary, arg)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v: %s", arg, err, stderr.String())
		}
		if string(stdout) != "jiractl 1.2.3-test\n" || stderr.Len() != 0 {
			t.Fatalf("stdout=%q stderr=%q", stdout, stderr.String())
		}
	}
	for _, args := range [][]string{{"describe", "issue.get"}, {"unknown"}} {
		cmd := exec.Command(binary, args...)
		var out, errout bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errout
		err := cmd.Run()
		expected := 0
		if args[0] == "unknown" {
			expected = 2
		}
		if cmd.ProcessState.ExitCode() != expected || !json.Valid(out.Bytes()) || errout.Len() != 0 {
			t.Fatalf("product subprocess %v: %v out=%s stderr=%s", args, err, out.String(), errout.String())
		}
	}
}
