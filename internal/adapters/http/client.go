// Package http implements the fixed Jira read and guarded write operations.
package http

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	stdhttp "net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
)

const (
	maxAttempts     = 3
	requestDeadline = 60 * time.Second
	maxRetryDelay   = 5 * time.Second
	maxJSONBytes    = 16 << 20
)

func safeIdentifier(id string) bool {
	if id == "" || id == "." || id == ".." || !utf8.ValidString(id) || strings.ContainsAny(id, "/\\%") {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

type sleepFunc func(context.Context, time.Duration) error

// Client permits writes only when constructed with the system policy's trust roots.
type Client struct {
	base         *url.URL
	client       *stdhttp.Client
	pat          string
	writeCapable bool
	sleep        sleepFunc
	jitter       func(time.Duration) time.Duration
}

// New constructs a production TLS transport and reads the configured PAT.
// Resolve deliberately does not read the secret; this is its first access.
func New(profile config.Profile) (*Client, error) {
	base, err := validateBaseURL(profile.BaseURL)
	if err != nil {
		return nil, err
	}
	if profile.PATEnv == "" {
		return nil, domain.Failure("PRECONDITION_FAILED", "PAT environment variable is not configured", 7)
	}
	pat, ok := os.LookupEnv(profile.PATEnv)
	if !ok || strings.TrimSpace(pat) == "" {
		return nil, domain.Failure("AUTHENTICATION_FAILED", "PAT is unavailable", 3)
	}

	transport := stdhttp.DefaultTransport.(*stdhttp.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if profile.CABundle != "" {
		if !filepath.IsAbs(profile.CABundle) {
			return nil, domain.Failure("PRECONDITION_FAILED", "custom CA bundle path must be absolute", 7)
		}
		pem, readErr := os.ReadFile(filepath.Clean(profile.CABundle))
		if readErr != nil {
			return nil, domain.Failure("PRECONDITION_FAILED", "custom CA bundle could not be read", 7)
		}
		roots, rootsErr := x509.SystemCertPool()
		if rootsErr != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, domain.Failure("PRECONDITION_FAILED", "custom CA bundle is invalid", 7)
		}
		transport.TLSClientConfig.RootCAs = roots
	}
	hc := &stdhttp.Client{
		Transport: transport,
		CheckRedirect: func(*stdhttp.Request, []*stdhttp.Request) error {
			return stdhttp.ErrUseLastResponse
		},
	}
	return newClient(base, hc, pat), nil
}

// newClient is intentionally package-private so synthetic TLS tests can inject
// an httptest client without adding an insecure runtime option.
func newClient(base *url.URL, hc *stdhttp.Client, pat string) *Client {
	copyClient := *hc
	copyClient.CheckRedirect = func(*stdhttp.Request, []*stdhttp.Request) error {
		return stdhttp.ErrUseLastResponse
	}
	return &Client{base: base, client: &copyClient, pat: pat, sleep: sleepContext, jitter: randomJitter}
}

func validateBaseURL(raw string) (*url.URL, error) {
	base, err := url.Parse(raw)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil ||
		base.RawQuery != "" || base.Fragment != "" || base.Opaque != "" || base.RawPath != "" {
		return nil, domain.Failure("PRECONDITION_FAILED", "base_url must be an HTTPS URL without credentials, query, or fragment", 7)
	}
	base.Path = strings.TrimRight(base.Path, "/")
	return base, nil
}

// Read executes one allowlisted Jira read operation. POST is allowed only for
// search, which is semantically a read and therefore safe for bounded retries.
func (c *Client) Read(ctx context.Context, operation string, id string, query url.Values, body any, out any) error {
	method, endpoint, err := operationRoute(operation, id, body != nil)
	if err != nil {
		return err
	}
	if c == nil || c.base == nil || c.client == nil {
		return domain.Failure("PRECONDITION_FAILED", "HTTP client is not configured", 7)
	}
	var encodedBody []byte
	if body != nil {
		encodedBody, err = json.Marshal(body)
		if err != nil {
			return domain.Failure("INVALID_ARGUMENT", "request body is not valid JSON", 2)
		}
	}
	return c.readRoute(ctx, method, endpoint, query, encodedBody, out)
}

// Callers resolve a fixed route and validate every path segment first.
// The common retry loop is used only by semantically read-only requests.
func (c *Client) readRoute(ctx context.Context, method, endpoint string, query url.Values, encodedBody []byte, out any) error {
	requestURL := *c.base
	requestURL.Path = c.base.Path + endpoint
	requestURL.RawQuery = query.Encode()

	bounded := ctx
	cancel := func() {}
	if _, ok := ctx.Deadline(); !ok {
		bounded, cancel = context.WithTimeout(ctx, requestDeadline)
	}
	defer cancel()
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		response, requestErr := c.do(bounded, method, requestURL.String(), encodedBody)
		if requestErr != nil {
			if bounded.Err() != nil {
				return domain.ContextError(bounded.Err())
			}
			if attempt == maxAttempts {
				return retryExhausted("transport failed after bounded retry")
			}
			if err := c.sleep(bounded, c.jitter(backoff(attempt, ""))); err != nil {
				return domain.AsError(err)
			}
			continue
		}

		if retryableStatus(response.StatusCode) {
			retryAfter := response.Header.Get("Retry-After")
			drainAndClose(response.Body)
			if attempt == maxAttempts {
				return retryExhausted("upstream service unavailable after bounded retry")
			}
			if err := c.sleep(bounded, c.jitter(backoff(attempt, retryAfter))); err != nil {
				return domain.AsError(err)
			}
			continue
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			drainAndClose(response.Body)
			return statusError(response.StatusCode)
		}
		if out == nil {
			drainAndClose(response.Body)
			if f := domain.ContextError(bounded.Err()); f != nil {
				return f
			}
			return nil
		}
		contentType := strings.ToLower(response.Header.Get("Content-Type"))
		if !strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "+json") {
			drainAndClose(response.Body)
			return domain.Failure("TRANSPORT_FAILED", "upstream response was not JSON", 8)
		}
		decodeErr := decodeBoundedJSON(response.Body, out)
		response.Body.Close()
		if decodeErr != nil {
			if f := domain.ContextError(bounded.Err()); f != nil {
				return f
			}
			return domain.Failure("TRANSPORT_FAILED", "upstream returned invalid or oversized JSON", 8)
		}
		return nil
	}
	return retryExhausted("transport failed after bounded retry")
}

func operationRoute(operation, id string, hasBody bool) (string, string, error) {
	requireNoID := func() error {
		if id != "" {
			return domain.Failure("INVALID_ARGUMENT", "operation does not accept an id", 2)
		}
		return nil
	}
	if operation != "search" && hasBody {
		return "", "", domain.Failure("INVALID_ARGUMENT", "request body is allowed only for search", 2)
	}
	switch operation {
	case "server_info":
		if err := requireNoID(); err != nil {
			return "", "", err
		}
		return stdhttp.MethodGet, "/rest/api/2/serverInfo", nil
	case "myself":
		if err := requireNoID(); err != nil {
			return "", "", err
		}
		return stdhttp.MethodGet, "/rest/api/2/myself", nil
	case "search":
		if err := requireNoID(); err != nil {
			return "", "", err
		}
		if hasBody {
			return stdhttp.MethodPost, "/rest/api/2/search", nil
		}
		return stdhttp.MethodGet, "/rest/api/2/search", nil
	case "fields":
		if err := requireNoID(); err != nil {
			return "", "", err
		}
		return stdhttp.MethodGet, "/rest/api/2/field", nil
	case "group_members":
		if err := requireNoID(); err != nil {
			return "", "", err
		}
		return stdhttp.MethodGet, "/rest/api/2/group/member", nil
	case "project_roles":
		if !safeIdentifier(id) {
			return "", "", domain.Failure("INVALID_ARGUMENT", "project id is invalid", 2)
		}
		return stdhttp.MethodGet, "/rest/api/2/project/" + id + "/role", nil
	case "issue", "comments", "editmeta", "transitions":
		if !safeIdentifier(id) {
			return "", "", domain.Failure("INVALID_ARGUMENT", "issue id is invalid", 2)
		}
		endpoint := "/rest/api/2/issue/" + id
		switch operation {
		case "comments":
			endpoint += "/comment"
		case "editmeta":
			endpoint += "/editmeta"
		case "transitions":
			endpoint += "/transitions"
		}
		return stdhttp.MethodGet, endpoint, nil
	default:
		return "", "", domain.Failure("UNSUPPORTED_CAPABILITY", "HTTP operation is not allowlisted", 6)
	}
}

func (c *Client) do(ctx context.Context, method, rawURL string, body []byte) (*stdhttp.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := stdhttp.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.pat)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.client.Do(req)
}

func statusError(status int) *domain.Error {
	switch status {
	case stdhttp.StatusUnauthorized:
		return domain.Failure("AUTHENTICATION_FAILED", "Jira authentication failed", 3)
	case stdhttp.StatusForbidden:
		return domain.Failure("FORBIDDEN", "Jira denied the read operation", 4)
	case stdhttp.StatusNotFound:
		return domain.Failure("NOT_FOUND_OR_NOT_VISIBLE", "resource was not found or is not visible", 5)
	case stdhttp.StatusBadRequest, stdhttp.StatusUnprocessableEntity:
		return domain.Failure("INVALID_ARGUMENT", "Jira rejected the read parameters", 2)
	default:
		return domain.Failure("TRANSPORT_FAILED", "Jira returned an unexpected status", 8)
	}
}

func retryExhausted(message string) *domain.Error {
	err := domain.Failure("TRANSPORT_FAILED", message, 8)
	err.Retryable = true
	err.Recovery = map[string]any{"kind": "backoff"}
	return err
}

func retryableStatus(status int) bool {
	switch status {
	case stdhttp.StatusRequestTimeout, stdhttp.StatusTooManyRequests,
		stdhttp.StatusInternalServerError, stdhttp.StatusBadGateway,
		stdhttp.StatusServiceUnavailable, stdhttp.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func backoff(attempt int, retryAfter string) time.Duration {
	if retryAfter != "" {
		if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds >= 0 {
			return clampDelay(time.Duration(seconds) * time.Second)
		}
		if when, err := stdhttp.ParseTime(retryAfter); err == nil {
			return clampDelay(time.Until(when))
		}
	}
	return clampDelay(100 * time.Millisecond * time.Duration(1<<(attempt-1)))
}

func clampDelay(delay time.Duration) time.Duration {
	if delay < 0 {
		return 0
	}
	if delay > maxRetryDelay {
		return maxRetryDelay
	}
	return delay
}

func randomJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return 0
	}
	var raw uint64
	if err := binary.Read(rand.Reader, binary.LittleEndian, &raw); err != nil {
		return delay
	}
	// Add up to 25%, then clamp again to keep Retry-After sane.
	return clampDelay(delay + time.Duration(raw%uint64(delay/4+1)))
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func drainAndClose(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, 4096)
	_ = body.Close()
}

func decodeBoundedJSON(body io.Reader, out any) error {
	limited := &io.LimitedReader{R: body, N: maxJSONBytes + 1}
	decoder := json.NewDecoder(limited)
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	err := decoder.Decode(&extra)
	if !errors.Is(err, io.EOF) {
		return errors.New("multiple JSON values")
	}
	if limited.N <= 0 {
		return errors.New("JSON response exceeds limit")
	}
	return nil
}
