package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/testjira"
)

const (
	stdoutLimit = 32768
	stderrLimit = 8192
	testJQL     = "project = SYN ORDER BY key ASC"
)

var (
	binaryPath string
	buildDir   string
)

func TestMain(m *testing.M) {
	var err error
	buildDir, err = preservedTempDir("jiractl-e2e-build")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create preserved build directory:", err)
		os.Exit(1)
	}
	binaryPath = filepath.Join(buildDir, "jiractl")
	cmd := exec.Command("go", "build", "-ldflags", "-X github.com/avitamin/go-jiractl/internal/buildinfo.Version=e2e", "-o", binaryPath, "./cmd/jiractl")
	cmd.Dir = repositoryRoot()
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build e2e binary:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestBasicSubprocessE2E(t *testing.T) {
	token := syntheticToken(t)
	server, err := testjira.Start(testjira.Options{Listen: "127.0.0.1:0", ContextPath: "/jira", Token: token, Count: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })

	h := newHarness(t, server.URL(), server.CA(), token)
	t.Cleanup(func() { h.assertNoToken(t, token) })
	t.Cleanup(func() {
		server.Close()
		journal := server.Journal()
		data, err := json.MarshalIndent(journal, "", "  ")
		if err != nil {
			t.Errorf("encode journal: %v", err)
		} else {
			redacted := bytes.ReplaceAll(data, []byte(token), []byte("[REDACTED]"))
			if err := os.WriteFile(filepath.Join(h.caseDir, "journal.json"), redacted, 0600); err != nil {
				t.Errorf("save journal: %v", err)
			}
			if !bytes.Equal(data, redacted) {
				t.Error("synthetic token leaked in in-memory journal")
			}
		}
		assertJournal(t, journal)
	})

	t.Run("describe artifact with a configured Jira profile", func(t *testing.T) {
		before := len(server.Journal().Records)
		described := h.runWithBudget(t, 0, 1024, "describe", "issue.get", "--section", "output").require(t, 0, "describe", "ok", 1024)
		if described.Artifact == nil {
			t.Fatal("expected the output schema to be available by reference")
		}
		ref := described.Artifact.Ref
		read := h.run(t, 0, "artifact", "read", ref, "--pointer", "/data_model").require(t, 0, "artifact.read", "ok", 8192)
		var model string
		decodeData(t, read, &model)
		if model != "Issue" {
			t.Fatalf("data_model = %q", model)
		}
		if runtime.GOOS == "linux" {
			target := filepath.Join(h.caseDir, "issue-output.json")
			h.run(t, 0, "artifact", "export", ref, "--out", target).require(t, 0, "artifact.export", "ok", 8192)
			data, err := os.ReadFile(target)
			var exported struct {
				DataModel string `json:"data_model"`
			}
			if err != nil || json.Unmarshal(data, &exported) != nil || exported.DataModel != model {
				t.Fatalf("export did not match the description: %v", err)
			}
		}
		if len(server.Journal().Records) != before {
			t.Fatal("offline artifact commands contacted Jira")
		}
	})

	t.Run("doctor probe", func(t *testing.T) {
		before := server.Journal()
		result := h.run(t, 0, "doctor", "--probe")
		envelope := result.require(t, 0, "doctor", "ok", 8192)
		var data struct {
			IdentityAvailable bool `json:"identity_available"`
			ServerInfo        struct {
				Version     string `json:"version"`
				BuildNumber string `json:"buildNumber"`
			} `json:"server_info"`
			Search struct {
				State string `json:"state"`
			} `json:"search"`
		}
		decodeData(t, envelope, &data)
		if !data.IdentityAvailable || data.ServerInfo.Version == "" || data.ServerInfo.BuildNumber == "" || data.Search.State != "available" {
			t.Fatalf("doctor did not prove all probes: %+v", data)
		}
		records := server.Journal().Records[len(before.Records):]
		for _, path := range []string{"/jira/rest/api/2/myself", "/jira/rest/api/2/serverInfo", "/jira/rest/api/2/search"} {
			if countRecords(records, "", path) != 1 {
				t.Fatalf("doctor path %q count mismatch: %+v", path, records)
			}
		}
	})

	t.Run("issue get", func(t *testing.T) {
		result := h.run(t, 0, "issue", "get", "SYN-42")
		envelope := result.require(t, 0, "issue.get", "ok", 8192)
		var issue struct {
			ID  string `json:"id"`
			Key string `json:"key"`
		}
		decodeData(t, envelope, &issue)
		if issue.ID == "" || issue.Key != "SYN-42" {
			t.Fatalf("unexpected issue identity: %+v", issue)
		}
	})

	t.Run("search follows server cap without duplicates", func(t *testing.T) {
		before := server.Journal()
		seen := map[string]bool{}
		cursor := ""
		pages := 0
		for {
			args := []string{"issues", "search", "--jql", testJQL, "--limit", "25"}
			if cursor != "" {
				args = []string{"issues", "search", "--cursor", cursor}
			}
			result := h.run(t, 0, args...)
			envelope := result.require(t, 0, "issues.search", "ok", 8192)
			var page struct {
				Items []struct {
					ID  string `json:"id"`
					Key string `json:"key"`
				} `json:"items"`
				Page struct {
					NextCursor *string `json:"next_cursor"`
				} `json:"page"`
			}
			decodeData(t, envelope, &page)
			pages++
			for _, issue := range page.Items {
				if issue.ID == "" || issue.Key == "" || seen[issue.ID] {
					t.Fatalf("missing or duplicate identity on page %d: %+v", pages, issue)
				}
				seen[issue.ID] = true
			}
			if page.Page.NextCursor == nil {
				break
			}
			cursor = *page.Page.NextCursor
			if pages > 15 {
				t.Fatal("search continuation exceeded expected 15 data pages")
			}
		}
		if pages != 15 || len(seen) != 100 {
			t.Fatalf("search traversal: pages=%d unique=%d, want pages=15 unique=100", pages, len(seen))
		}
		after := server.Journal()
		if got := countRecords(after.Records[len(before.Records):], "POST", "/jira/rest/api/2/search"); got != 15 {
			t.Fatalf("search data-page requests=%d, want 15", got)
		}
	})

	t.Run("comments continuation", func(t *testing.T) {
		cursor := ""
		count := 0
		pages := 0
		seen := map[string]bool{}
		for {
			args := []string{"issue", "section", "SYN-42", "comments", "--limit", "50"}
			if cursor != "" {
				args = []string{"issue", "section", "SYN-42", "comments", "--cursor", cursor}
			}
			result := h.run(t, 0, args...)
			envelope := result.require(t, 0, "issue.section", "ok", 8192)
			var page struct {
				Items []json.RawMessage `json:"items"`
				Page  struct {
					NextCursor *string `json:"next_cursor"`
				} `json:"page"`
			}
			decodeEnvelopeData(t, h, envelope, &page)
			count += len(page.Items)
			for _, raw := range page.Items {
				var comment struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(raw, &comment) != nil || comment.ID == "" || seen[comment.ID] {
					t.Fatalf("missing or duplicate comment identity: %s", raw)
				}
				seen[comment.ID] = true
			}
			pages++
			if page.Page.NextCursor == nil {
				break
			}
			cursor = *page.Page.NextCursor
			if pages > 3 {
				t.Fatal("comment continuation exceeded expected three pages")
			}
		}
		if pages != 3 || count != 137 || len(seen) != 137 {
			t.Fatalf("comment traversal: pages=%d comments=%d unique=%d, want pages=3 comments=137 unique=137", pages, count, len(seen))
		}
	})

	t.Run("fields search", func(t *testing.T) {
		result := h.run(t, 0, "fields", "search", "--query", "summary")
		envelope := result.require(t, 0, "fields.search", "ok", 8192)
		var page struct {
			Items []json.RawMessage `json:"items"`
		}
		decodeData(t, envelope, &page)
		if len(page.Items) == 0 {
			t.Fatal("expected at least one summary field")
		}
	})

	t.Run("oversized description spills losslessly", func(t *testing.T) {
		result := h.runWithBudget(t, 0, 1024, "issue", "section", "SYN-1", "description")
		envelope := result.require(t, 0, "issue.section", "ok", 1024)
		if envelope.Artifact == nil || !bytes.Equal(envelope.Data, []byte("null")) || envelope.Meta.Delivery != "artifact" {
			t.Fatalf("expected artifact delivery, got data=%s artifact=%+v delivery=%q", envelope.Data, envelope.Artifact, envelope.Meta.Delivery)
		}
		blob := h.artifactBytes(t, envelope)
		if int64(len(blob)) != envelope.Artifact.Bytes || !utf8.Valid(blob) {
			t.Fatalf("invalid spilled blob: bytes=%d declared=%d utf8=%v", len(blob), envelope.Artifact.Bytes, utf8.Valid(blob))
		}
		sum := sha256.Sum256(blob)
		if hex.EncodeToString(sum[:]) != envelope.Artifact.SHA256 {
			t.Fatal("spilled blob SHA-256 does not match its descriptor")
		}
		var section struct {
			Value struct {
				Text string `json:"text"`
			} `json:"value"`
		}
		if err := json.Unmarshal(blob, &section); err != nil {
			t.Fatalf("decode spilled description: %v", err)
		}
		expected := "Кириллица, Қазақша, emoji 🐱\nwiki *bold* and {{literal}}\n" + strings.Repeat("0123456789abcdef", 4096)
		if section.Value.Text != expected {
			t.Fatalf("spilled description differs from deterministic corpus: got=%d want=%d bytes", len(section.Value.Text), len(expected))
		}
		var reconstructed strings.Builder
		offset := 0
		for chunks := 0; ; chunks++ {
			if chunks >= 8 {
				t.Fatal("artifact reconstruction exceeded bounded chunk count")
			}
			read := h.runWithBudget(t, 0, 32768, "artifact", "read", envelope.Artifact.Ref, "--pointer", "/value/text", "--char-offset", strconv.Itoa(offset), "--char-limit", "20000")
			chunkEnvelope := read.require(t, 0, "artifact.read", "ok", 32768)
			var chunk string
			decodeData(t, chunkEnvelope, &chunk)
			reconstructed.WriteString(chunk)
			var responseMeta struct {
				Meta struct {
					Continuation struct {
						Next *int `json:"next_char_offset"`
					} `json:"continuation"`
				} `json:"meta"`
			}
			if json.Unmarshal(read.stdout, &responseMeta) != nil {
				t.Fatal("decode artifact continuation")
			}
			if responseMeta.Meta.Continuation.Next == nil {
				break
			}
			if *responseMeta.Meta.Continuation.Next <= offset || *responseMeta.Meta.Continuation.Next > utf8.RuneCountInString(expected) || reconstructed.Len() > len(expected) {
				t.Fatal("artifact continuation did not make bounded progress")
			}
			offset = *responseMeta.Meta.Continuation.Next
		}
		if reconstructed.String() != expected {
			t.Fatalf("artifact continuation was not lossless: got=%d want=%d bytes", reconstructed.Len(), len(expected))
		}
	})

	var keySnapshot, querySnapshot string
	t.Run("snapshot create from keys and query", func(t *testing.T) {
		keys := filepath.Join(h.caseDir, "keys.txt")
		if err := os.WriteFile(keys, []byte("SYN-1\nSYN-42\nSYN-42\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		keyResult := h.run(t, 0, "snapshot", "create", "--keys-file", keys, "--fields", "summary")
		keyEnvelope := keyResult.require(t, 0, "snapshot.create", "ok", 8192)
		keySnapshot = snapshotRef(t, keyEnvelope, 2)

		query := filepath.Join(h.caseDir, "query.jql")
		if err := os.WriteFile(query, []byte(testJQL+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		queryResult := h.run(t, 0, "snapshot", "create", "--jql-file", query, "--max-issues", "100")
		queryEnvelope := queryResult.require(t, 0, "snapshot.create", "ok", 8192)
		querySnapshot = snapshotRef(t, queryEnvelope, 100)
	})

	server.Close()
	t.Run("snapshot show and read succeed after mock stopped", func(t *testing.T) {
		before := len(server.Journal().Records)
		show := h.run(t, 0, "snapshot", "show", querySnapshot)
		show.require(t, 0, "snapshot.show", "ok", 8192)
		read := h.run(t, 0, "snapshot", "read", keySnapshot, "--issue", "SYN-42")
		envelope := read.require(t, 0, "snapshot.read", "ok", 8192)
		var issue struct {
			Key string `json:"key"`
		}
		decodeData(t, envelope, &issue)
		if issue.Key != "SYN-42" {
			t.Fatalf("unexpected offline snapshot issue: %+v", issue)
		}
		if after := len(server.Journal().Records); after != before {
			t.Fatalf("stopped mock observed unexpected records: before=%d after=%d", before, after)
		}
	})

}

func TestSafeCredentialAndTrustFailures(t *testing.T) {
	token := syntheticToken(t)
	server, err := testjira.Start(testjira.Options{Token: token, Count: 100})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	t.Cleanup(func() { assertJournal(t, server.Journal()) })

	t.Run("missing credential", func(t *testing.T) {
		h := newHarness(t, server.URL(), server.CA(), "")
		t.Cleanup(func() { h.assertNoToken(t, token) })
		result := h.run(t, 3, "issue", "get", "SYN-1")
		result.require(t, 3, "issue.get", "error", 8192)
		h.assertNoToken(t, token)
	})

	t.Run("untrusted CA", func(t *testing.T) {
		h := newHarness(t, server.URL(), nil, token)
		t.Cleanup(func() { h.assertNoToken(t, token) })
		result := h.run(t, 8, "issue", "get", "SYN-1")
		result.require(t, 8, "issue.get", "error", 8192)
		h.assertNoToken(t, token)
	})

}

func TestInterruptedHTTPReadReturns130(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sending os.Interrupt to a child requires POSIX signals")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requested := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case requested <- struct{}{}:
		case <-ctx.Done():
		}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	h := newHarness(t, server.URL, ca, syntheticToken(t))
	cmd := exec.CommandContext(ctx, binaryPath, "--config", h.config, "--profile", "e2e", "issue", "get", "SYN-1")
	cmd.Env = []string{"XDG_STATE_HOME=" + h.stateDir, "SYNTHETIC_PAT=" + h.token}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requested:
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		_ = cmd.Wait()
		t.Fatal("the client did not reach the synthetic Jira server")
	}
	err := cmd.Wait()
	result := commandResult{stdout: stdout.Bytes(), stderr: stderr.Bytes(), exit: exitCode(err), err: err}
	result.require(t, 130, "issue.get", "error", 8192)
	var response domain.Response
	if json.Unmarshal(result.stdout, &response) != nil || response.Error == nil || response.Error.Code != "INTERRUPTED" {
		t.Fatal("expected an INTERRUPTED envelope")
	}
}

type harness struct {
	t        *testing.T
	caseDir  string
	stateDir string
	config   string
	token    string
	mu       sync.Mutex
	runCount int
}

func newHarness(t *testing.T, baseURL string, ca []byte, token string) *harness {
	t.Helper()
	caseDir, err := preservedTempDir("jiractl-e2e-case")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(caseDir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	caPath := ""
	if len(ca) > 0 {
		caPath = filepath.Join(caseDir, "ca.pem")
		if err := os.WriteFile(caPath, ca, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(caseDir, "config.toml")
	config := "[profiles.e2e]\n" +
		"base_url = " + strconv.Quote(baseURL) + "\n" +
		"deployment = \"server_dc\"\n" +
		"pat_env = \"SYNTHETIC_PAT\"\n" +
		"ca_bundle = " + strconv.Quote(caPath) + "\n" +
		"read_concurrency = 4\n"
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, caseDir: caseDir, stateDir: stateDir, config: configPath, token: token}
}

type commandResult struct {
	stdout []byte
	stderr []byte
	exit   int
	err    error
}

func (h *harness) run(t *testing.T, wantExit int, args ...string) commandResult {
	t.Helper()
	return h.runWithBudget(t, wantExit, 8192, args...)
}

func (h *harness) runWithBudget(t *testing.T, wantExit, budget int, args ...string) commandResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	fullArgs := append([]string{"--config", h.config, "--profile", "e2e", "--max-bytes", strconv.Itoa(budget)}, args...)
	cmd := exec.CommandContext(ctx, binaryPath, fullArgs...)
	cmd.Dir = h.caseDir
	cmd.Env = []string{"LANG=C.UTF-8", "XDG_STATE_HOME=" + h.stateDir}
	if h.token != "" {
		cmd.Env = append(cmd.Env, "SYNTHETIC_PAT="+h.token)
	}
	stdout, stderr := &limitedBuffer{limit: stdoutLimit, cancel: cancel}, &limitedBuffer{limit: stderrLimit, cancel: cancel}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Start()
	if err == nil {
		err = cmd.Wait()
	}
	exit := exitCode(err)
	result := commandResult{stdout: stdout.Bytes(), stderr: stderr.Bytes(), exit: exit, err: err}
	h.saveEvidence(t, fullArgs, result)
	if h.token != "" && (bytes.Contains(result.stdout, []byte(h.token)) || bytes.Contains(result.stderr, []byte(h.token))) {
		t.Fatal("synthetic token leaked into process output")
	}
	if ctx.Err() != nil {
		t.Fatalf("command deadline exceeded: %v; stdout_bytes=%d stderr_bytes=%d", args, len(result.stdout), len(result.stderr))
	}
	if stdout.Overflow() || stderr.Overflow() {
		t.Fatalf("bounded process capture overflow: stdout=%v stderr=%v", stdout.Overflow(), stderr.Overflow())
	}
	if exit != wantExit {
		t.Fatalf("exit=%d want=%d err=%v stdout_bytes=%d stderr_bytes=%d", exit, wantExit, err, len(result.stdout), len(result.stderr))
	}
	return result
}

type limitedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.overflow = true
		if b.cancel != nil {
			b.cancel()
		}
		return 0, errors.New("capture limit exceeded")
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.overflow = true
		if b.cancel != nil {
			b.cancel()
		}
		return remaining, errors.New("capture limit exceeded")
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

func (b *limitedBuffer) Overflow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.overflow
}

type envelope struct {
	SchemaVersion string          `json:"schema_version"`
	Command       string          `json:"command"`
	Status        string          `json:"status"`
	Data          json.RawMessage `json:"data"`
	Meta          struct {
		Delivery string `json:"delivery"`
	} `json:"meta"`
	Artifact *struct {
		Ref    string `json:"ref"`
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
	} `json:"artifact,omitempty"`
}

func (r commandResult) require(t *testing.T, exit int, command, status string, budget int) envelope {
	t.Helper()
	if r.exit != exit || len(r.stderr) != 0 {
		t.Fatalf("unexpected process result: exit=%d stderr_bytes=%d err=%v", r.exit, len(r.stderr), r.err)
	}
	if len(r.stdout) > budget || len(r.stdout) == 0 || r.stdout[len(r.stdout)-1] != '\n' || bytes.Count(r.stdout, []byte{'\n'}) != 1 {
		t.Fatalf("stdout is not one bounded JSON line: bytes=%d budget=%d", len(r.stdout), budget)
	}
	decoder := json.NewDecoder(bytes.NewReader(r.stdout))
	var got envelope
	if err := decoder.Decode(&got); err != nil {
		t.Fatalf("decode envelope: %v; stdout_bytes=%d", err, len(r.stdout))
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout contains a second JSON value: %v", err)
	}
	if got.SchemaVersion != "jiractl.v1" || got.Command != command || got.Status != status {
		t.Fatalf("unexpected envelope: schema=%q command=%q status=%q", got.SchemaVersion, got.Command, got.Status)
	}
	return got
}

func decodeData(t *testing.T, e envelope, target any) {
	t.Helper()
	if len(e.Data) == 0 || bytes.Equal(e.Data, []byte("null")) {
		t.Fatal("expected inline data")
	}
	if err := json.Unmarshal(e.Data, target); err != nil {
		t.Fatalf("decode data: %v", err)
	}
}

func decodeEnvelopeData(t *testing.T, h *harness, e envelope, target any) {
	t.Helper()
	data := e.Data
	if bytes.Equal(data, []byte("null")) && e.Artifact != nil {
		data = h.artifactBytes(t, e)
	}
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		t.Fatal("expected delivered data")
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("decode delivered data: %v", err)
	}
}

func (h *harness) artifactBytes(t *testing.T, e envelope) []byte {
	t.Helper()
	if e.Artifact == nil || e.Artifact.SHA256 == "" {
		t.Fatal("artifact descriptor is missing")
	}
	blobPath := filepath.Join(h.stateDir, "jiractl", "blobs", e.Artifact.SHA256)
	blob, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read spilled blob %s: %v", blobPath, err)
	}
	return blob
}

func snapshotRef(t *testing.T, e envelope, selected int) string {
	t.Helper()
	var manifest struct {
		SnapshotRef string `json:"snapshot_ref"`
		Counts      struct {
			Selected int `json:"selected"`
		} `json:"counts"`
	}
	decodeData(t, e, &manifest)
	if manifest.SnapshotRef == "" || manifest.Counts.Selected != selected {
		t.Fatalf("unexpected snapshot manifest: ref=%q selected=%d want=%d", manifest.SnapshotRef, manifest.Counts.Selected, selected)
	}
	return manifest.SnapshotRef
}

func assertJournal(t *testing.T, journal testjira.Journal) {
	t.Helper()
	if !journal.Complete || len(journal.Violations) != 0 {
		t.Fatalf("incomplete or violated Jira mock journal: complete=%v violations=%d records=%d", journal.Complete, len(journal.Violations), len(journal.Records))
	}
	for _, record := range journal.Records {
		if !record.Authenticated {
			t.Fatalf("mock recorded an unauthenticated request: %+v", record)
		}
		if record.Method != "GET" && !(record.Method == "POST" && strings.HasSuffix(record.Path, "/rest/api/2/search")) {
			t.Fatalf("unexpected journal record: %+v", record)
		}
		if !strings.HasPrefix(record.Path, "/jira/rest/api/2/") && !strings.HasPrefix(record.Path, "/rest/api/2/") {
			t.Fatalf("request escaped Jira read routes: %+v", record)
		}
	}
}

func (h *harness) assertNoToken(t *testing.T, token string) {
	t.Helper()
	if token == "" {
		return
	}
	var leaks []string
	err := filepath.WalkDir(h.caseDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(token)) {
			leaks = append(leaks, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan preserved case directory: %v", err)
	}
	if len(leaks) > 0 {
		t.Fatalf("synthetic token leaked into files: %v", leaks)
	}
}

func (h *harness) saveEvidence(t *testing.T, args []string, result commandResult) {
	t.Helper()
	h.mu.Lock()
	h.runCount++
	n := h.runCount
	h.mu.Unlock()
	redact := func(data []byte) string {
		if h.token == "" {
			return string(data)
		}
		return strings.ReplaceAll(string(data), h.token, "[REDACTED]")
	}
	evidence := map[string]any{
		"args":         args,
		"exit":         result.exit,
		"stdout":       redact(result.stdout),
		"stderr":       redact(result.stderr),
		"stdout_bytes": len(result.stdout),
		"stderr_bytes": len(result.stderr),
	}
	data, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		t.Fatalf("encode sanitized command evidence: %v", err)
	}
	path := filepath.Join(h.caseDir, fmt.Sprintf("command-%03d.json", n))
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatalf("save sanitized command evidence: %v", err)
	}
}

func countRecords(records []testjira.Record, method, path string) int {
	count := 0
	for _, record := range records {
		if (method == "" || record.Method == method) && record.Path == path {
			count++
		}
	}
	return count
}

func preservedTempDir(prefix string) (string, error) {
	cmd := exec.Command("mktemp", "-d", "/tmp/"+prefix+"-XXXXXXXX")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	path := strings.TrimSpace(string(out))
	if !strings.HasPrefix(path, "/tmp/"+prefix+"-") {
		return "", fmt.Errorf("mktemp returned unexpected path")
	}
	return path, nil
}

func syntheticToken(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return "synthetic-e2e-" + hex.EncodeToString(raw)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func repositoryRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}
