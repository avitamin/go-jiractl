// jira-mock runs the synthetic Jira fixture server for local development.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/avitamin/go-jiractl/internal/testjira"
)

type session struct {
	URL       string `json:"url"`
	Directory string `json:"directory"`
	Launcher  string `json:"launcher"`
	Binary    string `json:"binary"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := execute(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(code)
}

func execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "cli" {
		return invokeCLI(ctx, args[1:], stdin, stdout, stderr)
	}
	if err := serve(ctx, args, stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(stderr, "jira-mock:", err)
		return 1
	}
	return 0
}

func serve(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("jira-mock", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", "127.0.0.1:0", "Loopback IP:port (0 chooses a free port)")
	contextPath := flags.String("context-path", "/jira", "Empty or /jira")
	binary := flags.String("jiractl", "build/jiractl", "Path to the built jiractl executable")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	absBinary, err := filepath.Abs(*binary)
	if err != nil {
		return errors.New("cannot resolve jiractl path")
	}
	info, err := os.Stat(absBinary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return errors.New("jiractl executable unavailable; run make build")
	}
	self, err := os.Executable()
	if err != nil {
		return errors.New("cannot resolve launcher executable")
	}
	token, ok := os.LookupEnv("MOCK_JIRA_PERSONAL_TOKEN")
	if !ok || strings.TrimSpace(token) == "" {
		return errors.New("MOCK_JIRA_PERSONAL_TOKEN environment variable is required")
	}
	server, err := testjira.Start(testjira.Options{Listen: *listen, ContextPath: *contextPath, Token: token, Count: 100})
	if err != nil {
		return err
	}
	defer server.Close()
	dir, err := preservedDirectory(ctx)
	if err != nil {
		return err
	}
	s := session{URL: server.URL(), Directory: dir, Launcher: filepath.Join(dir, "jiractl"), Binary: absBinary}
	if err := writeSession(s, self, server.CA()); err != nil {
		return fmt.Errorf("session setup failed; files retained in %s: %w", dir, err)
	}
	if err := json.NewEncoder(stdout).Encode(s); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Ready. Run in another terminal:\n  %s doctor --probe\n  %s issue get SYN-1\n  %s issues search --jql 'project = SYN ORDER BY key ASC'\nStop: Ctrl+C. Files are retained in %s\n", shellQuote(s.Launcher), shellQuote(s.Launcher), shellQuote(s.Launcher), dir)
	<-ctx.Done()
	server.Close()
	journal := server.Journal()
	data, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return errors.New("cannot encode final journal")
	}
	if err := writeNew(filepath.Join(dir, "journal.json"), append(data, '\n'), 0600); err != nil {
		return err
	}
	if !journal.Complete || len(journal.Violations) != 0 {
		return fmt.Errorf("mock stopped with incomplete or violated journal; inspect %s", filepath.Join(dir, "journal.json"))
	}
	return nil
}

func preservedDirectory(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "mktemp", "-d", "/tmp/jira-mock.XXXXXXXX")
	b, err := cmd.Output()
	if err != nil {
		return "", errors.New("cannot create preserved /tmp directory with mktemp")
	}
	dir := strings.TrimSpace(string(b))
	if !filepath.IsAbs(dir) || filepath.Dir(dir) != "/tmp" || !strings.HasPrefix(filepath.Base(dir), "jira-mock.") {
		return "", errors.New("mktemp returned an unexpected directory")
	}
	return dir, nil
}

func writeSession(s session, self string, ca []byte) error {
	for _, name := range []string{"state", "home", "config"} {
		if err := os.Mkdir(filepath.Join(s.Directory, name), 0700); err != nil {
			return err
		}
	}
	config := fmt.Sprintf("profile = \"mock\"\n\n[profiles.mock]\nbase_url = %q\ndeployment = \"server_dc\"\npat_env = \"MOCK_JIRA_PERSONAL_TOKEN\"\nca_bundle = %q\n", s.URL, filepath.Join(s.Directory, "ca.pem"))
	metadata, err := json.Marshal(s)
	if err != nil {
		return err
	}
	files := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"config.toml", []byte(config), 0600},
		{"ca.pem", ca, 0600},
		{"session.json", append(metadata, '\n'), 0600},
		{"jiractl", []byte("#!/bin/sh\nexec " + shellQuote(self) + " cli --session " + shellQuote(s.Directory) + " -- \"$@\"\n"), 0700},
	}
	for _, f := range files {
		if err := writeNew(filepath.Join(s.Directory, f.name), f.data, f.mode); err != nil {
			return err
		}
	}
	return nil
}

func writeNew(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	return errors.Join(writeErr, closeErr)
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func invokeCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("jira-mock cli", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("session", "", "Preserved mock session directory")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if !filepath.IsAbs(*dir) || flags.NArg() == 0 {
		fmt.Fprintln(stderr, "jira-mock cli: absolute --session and CLI arguments required")
		return 2
	}
	for _, arg := range flags.Args() {
		if arg == "--config" || arg == "--profile" || strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "--profile=") {
			fmt.Fprintln(stderr, "jira-mock cli: config and profile are fixed by the mock session")
			return 2
		}
	}
	data, err := os.ReadFile(filepath.Join(*dir, "session.json"))
	var s session
	if err != nil || json.Unmarshal(data, &s) != nil || !filepath.IsAbs(s.Binary) || s.Directory != filepath.Clean(*dir) {
		fmt.Fprintln(stderr, "jira-mock cli: invalid session metadata")
		return 2
	}
	token, ok := os.LookupEnv("MOCK_JIRA_PERSONAL_TOKEN")
	if !ok || strings.TrimSpace(token) == "" {
		fmt.Fprintln(stderr, "jira-mock cli: MOCK_JIRA_PERSONAL_TOKEN environment variable is required")
		return 2
	}
	cmd := exec.CommandContext(ctx, s.Binary, append([]string{"--config", filepath.Join(*dir, "config.toml")}, flags.Args()...)...)
	cmd.Env = []string{
		"HOME=" + filepath.Join(*dir, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(*dir, "config"),
		"XDG_STATE_HOME=" + filepath.Join(*dir, "state"),
		"TMPDIR=" + *dir,
		"MOCK_JIRA_PERSONAL_TOKEN=" + token,
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			return exit.ExitCode()
		}
		fmt.Fprintln(stderr, "jira-mock cli: child failed or was interrupted")
		return 1
	}
	return 0
}
