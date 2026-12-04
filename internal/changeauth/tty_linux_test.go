//go:build linux

package changeauth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const ttyHelperEnv = "JIRACTL_CHANGEAUTH_TTY_HELPER"

// TestTTYHelper is re-executed by TestApproveThroughRealTTY. Keeping the
// approval in a child gives it a genuine controlling terminal while the
// parent retains deterministic control of the pseudoterminal input.
func TestTTYHelper(t *testing.T) {
	if os.Getenv(ttyHelperEnv) != "1" {
		return
	}
	resultPath := os.Getenv("JIRACTL_CHANGEAUTH_RESULT")
	keyPath := os.Getenv("JIRACTL_CHANGEAUTH_KEY")
	publicEncoded := os.Getenv("JIRACTL_CHANGEAUTH_PUBLIC")
	public, err := base64.RawStdEncoding.DecodeString(publicEncoded)
	if err != nil || len(public) != ed25519.PublicKeySize {
		writeHelperResult(t, resultPath, []byte("ERROR:invalid synthetic public key"))
		return
	}
	p := &Policy{
		privateKeyPath:   keyPath,
		trustedPublicKey: append(ed25519.PublicKey(nil), public...),
		trustedKeyDigest: sha256.Sum256(public),
		openTerminal:     openTTY,
		readPrivateKey:   readPrivateKey,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if os.Getenv("JIRACTL_TEST_TTY_DEADLINE") == "1" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
	}
	approval, err := p.Approve(
		ctx,
		"medium",
		[]byte("synthetic update APP-1"),
		[]byte("first preview line\nsecond preview line"),
	)
	if err != nil {
		failure := domain.AsError(err)
		writeHelperResult(t, resultPath, []byte("ERROR:"+failure.Code))
		return
	}
	writeHelperResult(t, resultPath, append([]byte("OK\n"), approval...))
}

func TestApproveThroughRealTTY(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	phrase := "synthetic correct phrase"
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "synthetic tty test", []byte(phrase))
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "approval_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("correct phrase signs after full review", func(t *testing.T) {
		captured, result := runPTYApproval(t, keyPath, public, phrase, "")
		if !bytes.HasPrefix(result, []byte("OK\n")) {
			t.Fatalf("expected approval, result=%q, tty=%q", result, captured)
		}
		if !strings.Contains(captured, "Full preview:\r\n| first preview line\r\n| second preview line") &&
			!strings.Contains(captured, "Full preview:\n| first preview line\n| second preview line") {
			t.Fatalf("full multiline preview was not displayed: %q", captured)
		}
		if strings.Contains(captured, phrase) {
			t.Fatalf("passphrase was echoed to the terminal: %q", captured)
		}
		p := &Policy{trustedPublicKey: append(ed25519.PublicKey(nil), public...), trustedKeyDigest: sha256.Sum256(public)}
		if err := p.Verify("medium", []byte("synthetic update APP-1"), result[len("OK\n"):]); err != nil {
			t.Fatalf("verify approval: %v", err)
		}
	})

	t.Run("wrong phrase produces no approval", func(t *testing.T) {
		wrong := "synthetic wrong phrase"
		captured, result := runPTYApproval(t, keyPath, public, wrong, "")
		if string(result) != "ERROR:POLICY_DENIED" {
			t.Fatalf("expected policy denial, result=%q, tty=%q", result, captured)
		}
		if strings.Contains(captured, wrong) {
			t.Fatalf("wrong passphrase was echoed to the terminal: %q", captured)
		}
	})

	t.Run("deadline while reading the confirmation", func(t *testing.T) {
		_, result := runPTYApproval(t, keyPath, public, phrase, "deadline")
		if string(result) != "ERROR:DEADLINE_EXCEEDED" {
			t.Fatalf("terminal deadline: %q", result)
		}
	})

	t.Run("interrupt during password restores echo", func(t *testing.T) {
		captured, result := runPTYApproval(t, keyPath, public, phrase, "interrupt")
		if string(result) != "ERROR:INTERRUPTED" || strings.Contains(captured, phrase) {
			t.Fatalf("terminal interrupt: result=%q tty=%q", result, captured)
		}
	})

	t.Run("redirected stdin is not a terminal approval", func(t *testing.T) {
		resultPath := filepath.Join(t.TempDir(), "result")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := helperCommand(ctx, keyPath, resultPath, public)
		cmd.Stdin = strings.NewReader("yes\n" + phrase + "\n")
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stdout
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Run(); err != nil {
			t.Fatalf("redirected helper: %v, output=%q", err, stdout.String())
		}
		result, err := os.ReadFile(resultPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(result) != "ERROR:POLICY_DENIED" {
			t.Fatalf("redirected stdin created approval: %q", result)
		}
		if strings.Contains(stdout.String(), phrase) {
			t.Fatalf("passphrase appeared on redirected stdout: %q", stdout.String())
		}
	})
}

func runPTYApproval(t *testing.T, keyPath string, public ed25519.PublicKey, phrase, interruption string) (string, []byte) {
	t.Helper()
	master, slave, err := openTestPTY()
	if err != nil {
		t.Skipf("Linux pseudoterminal is unavailable: %v", err)
	}
	defer master.Close()
	defer slave.Close()

	resultPath := filepath.Join(t.TempDir(), "result")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := helperCommand(ctx, keyPath, resultPath, public)
	if interruption == "deadline" {
		cmd.Env = append(cmd.Env, "JIRACTL_TEST_TTY_DEADLINE=1")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start tty helper: %v", err)
	}

	chunks := make(chan []byte, 16)
	go func() {
		defer close(chunks)
		buffer := make([]byte, 1024)
		for {
			n, readErr := master.Read(buffer)
			if n > 0 {
				chunks <- append([]byte(nil), buffer[:n]...)
			}
			if readErr != nil {
				return
			}
		}
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var captured strings.Builder
	waitForTTYOutput(t, chunks, done, &captured, "Type yes to approve:")
	if interruption != "deadline" {
		if _, err := io.WriteString(master, "yes\n"); err != nil {
			t.Fatalf("write confirmation: %v", err)
		}
		waitForTTYOutput(t, chunks, done, &captured, "Key passphrase:")
		requireEcho(t, slave, false)
		if interruption == "interrupt" {
			if _, err := io.WriteString(master, phrase); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
		} else if _, err := io.WriteString(master, phrase+"\n"); err != nil {
			t.Fatalf("write passphrase: %v", err)
		}
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tty helper: %v, output=%q", err, captured.String())
		}
	case <-ctx.Done():
		t.Fatalf("tty helper timed out: %v, output=%q", ctx.Err(), captured.String())
	}
	requireEcho(t, slave, true)
	_ = slave.Close()
	for chunk := range chunks {
		captured.Write(chunk)
	}
	result, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("read helper result: %v, output=%q", err, captured.String())
	}
	return captured.String(), result
}

func helperCommand(ctx context.Context, keyPath, resultPath string, public ed25519.PublicKey) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTTYHelper$")
	cmd.Env = append(os.Environ(),
		ttyHelperEnv+"=1",
		"JIRACTL_CHANGEAUTH_KEY="+keyPath,
		"JIRACTL_CHANGEAUTH_RESULT="+resultPath,
		"JIRACTL_CHANGEAUTH_PUBLIC="+base64.RawStdEncoding.EncodeToString(public),
	)
	return cmd
}

func openTestPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, nil, err
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func waitForTTYOutput(t *testing.T, chunks <-chan []byte, done <-chan error, captured *strings.Builder, needle string) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for !strings.Contains(captured.String(), needle) {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				t.Fatalf("terminal closed before %q, output=%q", needle, captured.String())
			}
			captured.Write(chunk)
		case err := <-done:
			t.Fatalf("helper exited before %q: %v, output=%q", needle, err, captured.String())
		case <-timer.C:
			t.Fatalf("timed out waiting for %q, output=%q", needle, captured.String())
		}
	}
}

func requireEcho(t *testing.T, terminal *os.File, enabled bool) {
	t.Helper()
	state, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("read terminal state: %v", err)
	}
	if (state.Lflag&unix.ECHO != 0) != enabled {
		t.Fatalf("terminal echo should be %v", enabled)
	}
}

func writeHelperResult(t *testing.T, path string, value []byte) {
	t.Helper()
	if err := os.WriteFile(path, value, 0o600); err != nil {
		t.Fatal(err)
	}
}
