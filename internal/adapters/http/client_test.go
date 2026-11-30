package http

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
)

const testPAT = "SYNTHETIC_PAT_CANARY"

func tlsClient(t *testing.T, handler stdhttp.Handler) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	base, err := url.Parse(server.URL + "/jira")
	if err != nil {
		t.Fatal(err)
	}
	client := newClient(base, server.Client(), testPAT)
	client.sleep = func(context.Context, time.Duration) error { return nil }
	client.jitter = func(delay time.Duration) time.Duration { return delay }
	return client, server
}

func TestReadAllowlistedRoutesAndHeaders(t *testing.T) {
	tests := []struct {
		operation, id, wantMethod, wantPath string
		body                                any
	}{
		{operation: "server_info", wantMethod: "GET", wantPath: "/jira/rest/api/2/serverInfo"},
		{operation: "myself", wantMethod: "GET", wantPath: "/jira/rest/api/2/myself"},
		{operation: "search", wantMethod: "GET", wantPath: "/jira/rest/api/2/search"},
		{operation: "search", wantMethod: "POST", wantPath: "/jira/rest/api/2/search", body: map[string]any{"jql": "project = SAFE"}},
		{operation: "issue", id: "SAFE-123", wantMethod: "GET", wantPath: "/jira/rest/api/2/issue/SAFE-123"},
		{operation: "comments", id: "10001", wantMethod: "GET", wantPath: "/jira/rest/api/2/issue/10001/comment"},
		{operation: "fields", wantMethod: "GET", wantPath: "/jira/rest/api/2/field"},
	}
	for _, tc := range tests {
		t.Run(tc.operation+tc.wantMethod, func(t *testing.T) {
			client, server := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				if r.Method != tc.wantMethod || r.URL.Path != tc.wantPath {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if r.URL.Query().Get("expand") != "names" {
					t.Errorf("query = %q", r.URL.RawQuery)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+testPAT {
					t.Errorf("Authorization = %q", got)
				}
				if tc.body != nil {
					payload, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(payload), "project = SAFE") {
						t.Errorf("body = %s", payload)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			defer server.Close()
			var out map[string]bool
			if err := client.Read(context.Background(), tc.operation, tc.id, url.Values{"expand": {"names"}}, tc.body, &out); err != nil {
				t.Fatal(err)
			}
			if !out["ok"] {
				t.Fatalf("response = %#v", out)
			}
		})
	}
}

func TestOperationAllowlistRejectsUnsafeInputsBeforeHTTP(t *testing.T) {
	var calls atomic.Int32
	client, server := tlsClient(t, stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) { calls.Add(1) }))
	defer server.Close()
	for _, tc := range []struct {
		operation, id string
		body          any
	}{
		{operation: "delete", id: "SAFE-1"},
		{operation: "issue", id: "../admin"},
		{operation: "issue", id: "SAFE%2Fadmin"},
		{operation: "comments", id: ""},
		{operation: "myself", id: "unexpected"},
		{operation: "issue", id: "SAFE-1", body: map[string]any{"x": 1}},
	} {
		err := client.Read(context.Background(), tc.operation, tc.id, nil, tc.body, nil)
		var typed *domain.Error
		if !errors.As(err, &typed) || (typed.Exit != 2 && typed.Exit != 6) {
			t.Fatalf("%s/%q: error = %#v", tc.operation, tc.id, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("unsafe operations reached HTTP: %d calls", calls.Load())
	}
}

func TestReadRetriesSafeGETAndPOSTAtMostThreeAttempts(t *testing.T) {
	for _, body := range []any{nil, map[string]string{"jql": "project = SAFE"}} {
		var calls atomic.Int32
		client, server := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			attempt := calls.Add(1)
			if body != nil {
				payload, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(payload), "project = SAFE") {
					t.Error("POST body was not replayed")
				}
			}
			if attempt < 3 {
				w.Header().Set("Retry-After", "999")
				w.WriteHeader(stdhttp.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		}))
		var out map[string]any
		err := client.Read(context.Background(), "search", "", nil, body, &out)
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 3 {
			t.Fatalf("attempts = %d", calls.Load())
		}
	}
}

func TestReadDoesNotRetryAuthenticationOrValidation(t *testing.T) {
	for _, status := range []int{stdhttp.StatusBadRequest, stdhttp.StatusUnauthorized, stdhttp.StatusForbidden, stdhttp.StatusNotFound} {
		var calls atomic.Int32
		client, server := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
			calls.Add(1)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, testPAT+" upstream body")
		}))
		err := client.Read(context.Background(), "myself", "", nil, nil, nil)
		server.Close()
		var typed *domain.Error
		if !errors.As(err, &typed) {
			t.Fatalf("status %d error = %#v", status, err)
		}
		encoded, _ := json.Marshal(typed)
		if strings.Contains(string(encoded), testPAT) {
			t.Fatalf("status %d leaked canary: %s", status, encoded)
		}
		if calls.Load() != 1 {
			t.Fatalf("status %d attempts = %d", status, calls.Load())
		}
	}
}

func TestRetryExhaustionIsTypedAndSanitized(t *testing.T) {
	var calls atomic.Int32
	client, server := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		calls.Add(1)
		w.WriteHeader(stdhttp.StatusTooManyRequests)
		_, _ = io.WriteString(w, testPAT+" do not expose")
	}))
	defer server.Close()
	err := client.Read(context.Background(), "server_info", "", nil, nil, nil)
	var typed *domain.Error
	if !errors.As(err, &typed) || typed.Code != "TRANSPORT_FAILED" || typed.Exit != 8 || !typed.Retryable {
		t.Fatalf("error = %#v", err)
	}
	if strings.Contains(typed.Error(), testPAT) {
		t.Fatal("PAT leaked in error")
	}
	if calls.Load() != maxAttempts {
		t.Fatalf("attempts = %d", calls.Load())
	}
}

func TestReadRejectsHTMLAndOversizedOrMultipleJSON(t *testing.T) {
	responses := []struct{ contentType, body string }{
		{contentType: "text/html", body: "<html>" + testPAT + "</html>"},
		{contentType: "application/json", body: `{}` + `{}`},
		{contentType: "application/json", body: `"` + strings.Repeat("x", maxJSONBytes) + `"`},
	}
	for _, response := range responses {
		client, server := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
			w.Header().Set("Content-Type", response.contentType)
			_, _ = io.WriteString(w, response.body)
		}))
		var out any
		err := client.Read(context.Background(), "myself", "", nil, nil, &out)
		server.Close()
		var typed *domain.Error
		if !errors.As(err, &typed) || typed.Code != "TRANSPORT_FAILED" || strings.Contains(typed.Error(), testPAT) {
			t.Fatalf("error = %#v", err)
		}
	}
}

func TestReadDoesNotFollowRedirect(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewTLSServer(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) { targetCalls.Add(1) }))
	defer target.Close()
	client, source := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		stdhttp.Redirect(w, r, target.URL, stdhttp.StatusFound)
	}))
	defer source.Close()
	err := client.Read(context.Background(), "myself", "", nil, nil, nil)
	if err == nil {
		t.Fatal("redirect unexpectedly succeeded")
	}
	if targetCalls.Load() != 0 {
		t.Fatal("redirect target received request")
	}
}

type blockingTransport struct{}

func (blockingTransport) RoundTrip(r *stdhttp.Request) (*stdhttp.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func TestCallerDeadlineBoundsAllAttempts(t *testing.T) {
	base, _ := url.Parse("https://jira.example.test/jira")
	client := newClient(base, &stdhttp.Client{Transport: blockingTransport{}}, testPAT)
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	err := client.Read(ctx, "myself", "", nil, nil, nil)
	var typed *domain.Error
	if !errors.As(err, &typed) || typed.Code != "DEADLINE_EXCEEDED" || typed.Exit != 8 {
		t.Fatalf("error = %#v", err)
	}
}

func TestReadInterruptDuringRequestAndBackoff(t *testing.T) {
	for _, stage := range []string{"request", "backoff"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client, server := tlsClient(t, stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				if stage == "request" {
					cancel()
					<-r.Context().Done()
					return
				}
				w.WriteHeader(stdhttp.StatusTooManyRequests)
			}))
			defer server.Close()
			client.sleep = func(ctx context.Context, _ time.Duration) error {
				cancel()
				return ctx.Err()
			}
			err := domain.AsError(client.Read(ctx, "myself", "", nil, nil, nil))
			if err.Code != "INTERRUPTED" || err.Exit != 130 || err.Retryable {
				t.Fatalf("cancelled %s: %#v", stage, err)
			}
		})
	}
}

func TestReadTransportRejectsUnresolvedCABundle(t *testing.T) {
	t.Setenv("SYNTHETIC_TEST_PAT", testPAT)
	_, err := New(config.Profile{BaseURL: "https://jira.example.invalid", PATEnv: "SYNTHETIC_TEST_PAT", CABundle: "ca.pem"})
	if err == nil || domain.AsError(err).Code != "PRECONDITION_FAILED" || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("unresolved CA accepted or opened: %v", err)
	}
}

func TestNewValidatesTLSAndReadsPATOnlyAtConstruction(t *testing.T) {
	for _, raw := range []string{
		"http://jira.example.test", "ftp://jira.example.test", "https://user@jira.example.test",
		"https://jira.example.test?x=1", "https://jira.example.test/#fragment", "https://jira.example.test/%2Fescape",
	} {
		if _, err := New(config.Profile{BaseURL: raw, PATEnv: "ABSENT_SYNTHETIC_PAT"}); err == nil {
			t.Fatalf("accepted base URL %q", raw)
		}
	}
	t.Setenv("SYNTHETIC_PAT_ENV", testPAT)
	client, err := New(config.Profile{BaseURL: "https://jira.example.test/context", PATEnv: "SYNTHETIC_PAT_ENV"})
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.client.Transport.(*stdhttp.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("TLS minimum was not configured")
	}
	if client.pat != testPAT {
		t.Fatal("PAT was not read at construction")
	}

	t.Setenv("SYNTHETIC_MISSING_PAT", "")
	_, err = New(config.Profile{BaseURL: "https://jira.example.test", PATEnv: "SYNTHETIC_MISSING_PAT"})
	var typed *domain.Error
	if !errors.As(err, &typed) || typed.Code != "AUTHENTICATION_FAILED" {
		t.Fatalf("missing PAT error = %#v", err)
	}
}

func TestNewUsesCustomCABundle(t *testing.T) {
	server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.URL.Path != "/jira/rest/api/2/serverInfo" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	dir, err := os.MkdirTemp("", "jiractl-t02-ca-")
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(dir, "ca.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caPath, certificate, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNTHETIC_CA_PAT", testPAT)
	client, err := New(config.Profile{BaseURL: server.URL + "/jira", PATEnv: "SYNTHETIC_CA_PAT", CABundle: caPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Read(context.Background(), "server_info", "", nil, nil, &map[string]any{}); err != nil {
		t.Fatal(err)
	}
}
