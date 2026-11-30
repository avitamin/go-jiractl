package testjira

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

//go:embed testdata/*.json
var wireFixtures embed.FS

const testToken = "synthetic-secret-canary"

func startTestServer(t *testing.T, contextPath string, count int) *Server {
	t.Helper()
	s, err := Start(Options{ContextPath: contextPath, Token: testToken, Count: count})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func trustedClient(t *testing.T, s *Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(s.CA()) {
		t.Fatal("CA is not valid PEM")
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}}
}

func request(t *testing.T, client *http.Client, method, rawURL string, body []byte, contentType string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return resp, b
}

func TestJMA01DeterministicCorpusAndWireManifest(t *testing.T) {
	a, b := generateCorpus(100), generateCorpus(100)
	if a.digest() != b.digest() || len(a.issues) != 100 || a.issues[0].Key != "SYN-1" || a.issues[99].Key != "SYN-100" {
		t.Fatalf("corpus is not deterministic: %s %s", a.digest(), b.digest())
	}
	sourceLimit := generateCorpus(500)
	if len(sourceLimit.issues) != 500 || sourceLimit.issues[499].Key != "SYN-500" {
		t.Fatalf("source-limit corpus mismatch: %d", len(sourceLimit.issues))
	}
	var description string
	if err := json.Unmarshal(a.issues[0].Fields["description"], &description); err != nil || len([]byte(description)) < 64<<10 {
		t.Fatalf("large UTF-8 description missing: len=%d err=%v", len([]byte(description)), err)
	}
	if len(a.comments["SYN-42"]) != 137 {
		t.Fatalf("comment corpus mismatch: %d", len(a.comments["SYN-42"]))
	}
	manifestBytes, err := wireFixtures.ReadFile("testdata/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Revision int               `json:"revision"`
		Hashes   map[string]string `json:"hashes"`
		CaseIDs  []string          `json:"case_ids"`
		Basis    string            `json:"basis"`
		Gaps     []string          `json:"gaps"`
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Revision != 1 || !slices.Contains(manifest.CaseIDs, "JM-A01") || manifest.Basis == "" || len(manifest.Gaps) == 0 {
		t.Fatalf("incomplete manifest: %+v", manifest)
	}
	for name, want := range manifest.Hashes {
		content, err := wireFixtures.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(content)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s hash = %s, want %s", name, got, want)
		}
	}
}

func TestJMA02RoutesKeysIDsAndContextPaths(t *testing.T) {
	for _, contextPath := range []string{"", "/jira"} {
		t.Run("context="+contextPath, func(t *testing.T) {
			s := startTestServer(t, contextPath, 100)
			client := trustedClient(t, s)
			paths := []string{"/rest/api/2/serverInfo", "/rest/api/2/myself", "/rest/api/2/field", "/rest/api/2/issue/SYN-1?fields=summary", "/rest/api/2/issue/10001?fields=summary", "/rest/api/2/issue/SYN-42/comment?startAt=0&maxResults=100"}
			for _, path := range paths {
				resp, body := request(t, client, http.MethodGet, s.URL()+path, nil, "")
				if resp.StatusCode != 200 || !json.Valid(body) {
					t.Fatalf("%s: status=%d body=%s", path, resp.StatusCode, body)
				}
			}
			post := []byte(fmt.Sprintf(`{"jql":%q,"fields":["id"],"startAt":0,"maxResults":1}`, FullJQL))
			resp, _ := request(t, client, http.MethodPost, s.URL()+"/rest/api/2/search", post, "application/json")
			if resp.StatusCode != 200 || len(s.Journal().Violations) != 0 {
				t.Fatalf("POST search or journal mismatch: %d %+v", resp.StatusCode, s.Journal())
			}
		})
	}
	for _, tc := range []Options{{Listen: "0.0.0.0:0", Token: testToken}, {ContextPath: "/other", Token: testToken}, {Token: ""}, {Token: testToken, Count: -1}} {
		if s, err := Start(tc); err == nil {
			s.Close()
			t.Fatalf("invalid options accepted: %+v", tc)
		}
	}
	nondefault, err := Start(Options{Listen: "127.0.0.2:0", Token: testToken})
	if err != nil {
		t.Fatalf("nondefault loopback rejected: %v", err)
	}
	defer nondefault.Close()
	resp, _ := request(t, trustedClient(t, nondefault), http.MethodGet, nondefault.URL()+"/rest/api/2/serverInfo", nil, "")
	if resp.StatusCode != 200 {
		t.Fatalf("nondefault loopback TLS status=%d", resp.StatusCode)
	}
}

func TestJMA03UnexpectedAndExpectedNotFound(t *testing.T) {
	s := startTestServer(t, "/jira", 100)
	client := trustedClient(t, s)
	resp, _ := request(t, client, http.MethodGet, s.URL()+"/rest/api/2/issue/SYN-999?fields=summary", nil, "")
	if resp.StatusCode != 404 || len(s.Journal().Violations) != 0 {
		t.Fatalf("matched 404 became violation: status=%d journal=%+v", resp.StatusCode, s.Journal())
	}
	unauthenticated, err := client.Get(s.URL() + "/rest/api/2/myself")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthenticated.Body.Close()
	if unauthenticated.StatusCode != 401 || len(s.Journal().Violations) != 0 {
		t.Fatalf("expected auth failure became violation: status=%d journal=%+v", unauthenticated.StatusCode, s.Journal())
	}
	resp, _ = request(t, client, http.MethodDelete, s.URL()+"/rest/api/2/issue/SYN-1", nil, "")
	if resp.StatusCode != 501 || len(s.Journal().Violations) != 1 {
		t.Fatalf("unexpected request not detected: status=%d journal=%+v", resp.StatusCode, s.Journal())
	}
	resp, _ = request(t, client, http.MethodGet, s.URL()+"/rest/api/2/issue/SYN-999?unexpected=1", nil, "")
	if resp.StatusCode != 501 || len(s.Journal().Violations) != 2 {
		t.Fatal("missing issue must not conceal an unexpected query")
	}

	expected := startTestServer(t, "", 100)
	wantStart := 0
	if err := expected.SetScenario(Scenario{Expectations: []Expectation{{Match: Matcher{Method: http.MethodPost, Path: "/rest/api/2/search", JQL: FullJQL, StartAt: &wantStart}, Fields: []string{"summary", "id"}, FieldsAsSet: true}}}); err != nil {
		t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"fields":["id","summary"],"maxResults":1,"jql":%q,"startAt":0}`, FullJQL))
	resp, _ = request(t, trustedClient(t, expected), http.MethodPost, expected.URL()+"/rest/api/2/search", body, "application/json")
	if resp.StatusCode != 200 || !expected.Journal().Complete {
		t.Fatalf("explicit fields-set expectation mismatch: status=%d journal=%+v", resp.StatusCode, expected.Journal())
	}
	emptyFields := startTestServer(t, "", 100)
	if err := emptyFields.SetScenario(Scenario{Expectations: []Expectation{{Match: Matcher{Method: http.MethodGet, Path: "/rest/api/2/issue/SYN-1"}, Fields: []string{}}}}); err != nil {
		t.Fatal(err)
	}
	resp, _ = request(t, trustedClient(t, emptyFields), http.MethodGet, emptyFields.URL()+"/rest/api/2/issue/SYN-1?fields=summary", nil, "")
	if resp.StatusCode != 501 {
		t.Fatalf("explicit empty fields expectation acted as wildcard: %d", resp.StatusCode)
	}
}

func TestJMA04StrictJQLCatalogAndJSONMatching(t *testing.T) {
	s := startTestServer(t, "", 100)
	client := trustedClient(t, s)
	queries := []struct {
		jql    string
		status int
	}{{FullJQL, 200}, {SubsetJQL, 200}, {EmptyJQL, 200}, {UnicodeJQL, 200}, {LongJQL(), 200}, {InvalidJQL, 400}, {"project = UNKNOWN", 400}}
	for _, tc := range queries {
		body := []byte(fmt.Sprintf(`{"maxResults":2,"fields":["id","key"],"jql":%q,"startAt":0}`, tc.jql))
		resp, _ := request(t, client, http.MethodPost, s.URL()+"/rest/api/2/search", body, "application/json; charset=utf-8")
		if resp.StatusCode != tc.status {
			t.Errorf("jql %q status=%d want=%d", tc.jql, resp.StatusCode, tc.status)
		}
	}
	badType := []byte(fmt.Sprintf(`{"jql":%q,"fields":[],"startAt":"0","maxResults":1}`, FullJQL))
	resp, _ := request(t, client, http.MethodPost, s.URL()+"/rest/api/2/search", badType, "application/json")
	if resp.StatusCode != 400 {
		t.Fatalf("typed pagination accepted: %d", resp.StatusCode)
	}
	resp, _ = request(t, client, http.MethodPost, s.URL()+"/rest/api/2/search", []byte(`{}`), "application/jsonp")
	if resp.StatusCode != 501 {
		t.Fatalf("non-JSON content type accepted: %d", resp.StatusCode)
	}
	nullStart := []byte(fmt.Sprintf(`{"jql":%q,"fields":[],"startAt":null,"maxResults":1}`, FullJQL))
	resp, _ = request(t, client, http.MethodPost, s.URL()+"/rest/api/2/search", nullStart, "application/json")
	if resp.StatusCode != 400 {
		t.Fatalf("null integer accepted: %d", resp.StatusCode)
	}
}

func TestJMA05ProjectionPreservesWireTypes(t *testing.T) {
	s := startTestServer(t, "", 100)
	client := trustedClient(t, s)
	fields := "description,customfield_10000,customfield_10001,customfield_10002,not_present"
	resp, body := request(t, client, http.MethodGet, s.URL()+"/rest/api/2/issue/SYN-1?fields="+fields, nil, "")
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	var issue struct {
		Fields map[string]json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(body, &issue); err != nil {
		t.Fatal(err)
	}
	if string(issue.Fields["customfield_10000"]) != "null" || string(issue.Fields["customfield_10002"]) != "9007199254740993" {
		t.Fatalf("wire values changed: %s %s", issue.Fields["customfield_10000"], issue.Fields["customfield_10002"])
	}
	if _, ok := issue.Fields["not_present"]; ok || !bytes.Contains(issue.Fields["customfield_10001"], []byte(`"nested"`)) {
		t.Fatalf("absent/nested projection mismatch: %s", body)
	}
}

func TestJMA06GETPOSTPaginationUsesServerCap(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			s := startTestServer(t, "/jira", 100)
			client := trustedClient(t, s)
			ids := []string{}
			for start := 0; ; {
				var rawURL string
				var body []byte
				contentType := ""
				if method == http.MethodGet {
					rawURL = s.URL() + "/rest/api/2/search?jql=" + url.QueryEscape(FullJQL) + "&fields=id,key&startAt=" + strconv.Itoa(start) + "&maxResults=25"
				} else {
					rawURL = s.URL() + "/rest/api/2/search"
					body = []byte(fmt.Sprintf(`{"jql":%q,"fields":["id","key"],"startAt":%d,"maxResults":25}`, FullJQL, start))
					contentType = "application/json"
				}
				resp, responseBody := request(t, client, method, rawURL, body, contentType)
				if resp.StatusCode != 200 {
					t.Fatalf("start=%d status=%d body=%s", start, resp.StatusCode, responseBody)
				}
				var page struct {
					StartAt, MaxResults, Total int
					Issues                     []struct {
						ID string `json:"id"`
					} `json:"issues"`
				}
				if err := json.Unmarshal(responseBody, &page); err != nil {
					t.Fatal(err)
				}
				if page.StartAt != start || page.MaxResults != 7 || len(page.Issues) > 7 || page.Total != 100 {
					t.Fatalf("incoherent page: %+v", page)
				}
				for _, issue := range page.Issues {
					ids = append(ids, issue.ID)
				}
				start += len(page.Issues)
				if start >= page.Total {
					break
				}
			}
			if len(ids) != 100 || len(s.Journal().Records) != 15 {
				t.Fatalf("traversal ids=%d requests=%d", len(ids), len(s.Journal().Records))
			}
			seen := map[string]bool{}
			for _, id := range ids {
				if seen[id] {
					t.Fatalf("duplicate %s", id)
				}
				seen[id] = true
			}
		})
	}
}

func TestJMA07ConcurrentFaultsAndInstancesAreIsolated(t *testing.T) {
	s1 := startTestServer(t, "", 100)
	s2 := startTestServer(t, "", 100)
	path := "/rest/api/2/myself"
	if err := s1.SetScenario(Scenario{Faults: []Fault{{Match: Matcher{Method: http.MethodGet, Path: path}, Steps: []FaultStep{{Status: 429, Header: http.Header{"Retry-After": {"1"}}, Body: []byte(`{"errorMessages":["retry"]}`)}, {Malformed: true}}}}}); err != nil {
		t.Fatal(err)
	}
	c1, c2 := trustedClient(t, s1), trustedClient(t, s2)
	resp, _ := request(t, c1, http.MethodGet, s1.URL()+path, nil, "")
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "1" {
		t.Fatalf("first fault mismatch: %d", resp.StatusCode)
	}
	resp, body := request(t, c1, http.MethodGet, s1.URL()+path, nil, "")
	if resp.StatusCode != 200 || json.Valid(body) {
		t.Fatalf("malformed fault mismatch: %d %q", resp.StatusCode, body)
	}
	resp, _ = request(t, c2, http.MethodGet, s2.URL()+path, nil, "")
	if resp.StatusCode != 200 {
		t.Fatalf("fault leaked to second instance: %d", resp.StatusCode)
	}
	if err := s2.SetScenario(Scenario{Faults: []Fault{{Match: Matcher{Method: http.MethodGet, Path: path}, Steps: []FaultStep{{Status: 429}, {Status: 503}}}}}); err != nil {
		t.Fatal(err)
	}
	request(t, c2, http.MethodGet, s2.URL()+"/rest/api/2/field", nil, "")
	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, s2.URL()+path, nil)
			req.Header.Set("Authorization", "Bearer "+testToken)
			resp, err := c2.Do(req)
			if err != nil {
				statuses <- 0
				return
			}
			statuses <- resp.StatusCode
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
	close(statuses)
	got := []int{}
	for status := range statuses {
		got = append(got, status)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{429, 503}) {
		t.Fatalf("concurrent fault outcomes=%v", got)
	}
	if len(s2.Journal().Records) != 4 {
		t.Fatalf("concurrent journal records=%d", len(s2.Journal().Records))
	}
}

func TestJMA08JournalOverflowAndCanaryRedaction(t *testing.T) {
	s := startTestServer(t, "", 100)
	if err := s.SetScenario(Scenario{JournalMaxRecords: 1, JournalMaxBytes: 2048}); err != nil {
		t.Fatal(err)
	}
	client := trustedClient(t, s)
	request(t, client, http.MethodGet, s.URL()+"/rest/api/2/issue/"+testToken+"?"+testToken+"=1", nil, "")
	request(t, client, http.MethodGet, s.URL()+"/rest/api/2/myself", nil, "")
	j := s.Journal()
	encoded, _ := json.Marshal(j)
	if j.Complete || len(j.Records) != 1 || !slices.ContainsFunc(j.Violations, func(v Violation) bool { return v.Reason == "journal overflow" }) {
		t.Fatalf("overflow not retained: %+v", j)
	}
	if bytes.Contains(encoded, []byte(testToken)) {
		t.Fatal("token leaked in journal")
	}

	copyServer := startTestServer(t, "", 100)
	copyClient := trustedClient(t, copyServer)
	body := []byte(fmt.Sprintf(`{"jql":%q,"fields":["id"],"startAt":0,"maxResults":1}`, FullJQL))
	request(t, copyClient, http.MethodPost, copyServer.URL()+"/rest/api/2/search", body, "application/json")
	copyOne := copyServer.Journal()
	*copyOne.Records[0].StartAt = 99
	copyOne.Records[0].QueryKeys = append(copyOne.Records[0].QueryKeys, "mutated")
	copyTwo := copyServer.Journal()
	if *copyTwo.Records[0].StartAt != 0 || slices.Contains(copyTwo.Records[0].QueryKeys, "mutated") {
		t.Fatal("journal outward copy mutated server state")
	}
}

func TestJMA09BlockedHandlerCancelsAndWaits(t *testing.T) {
	s := startTestServer(t, "", 100)
	gate := NewGate()
	if err := s.SetScenario(Scenario{Faults: []Fault{{Match: Matcher{Method: http.MethodGet, Path: "/rest/api/2/myself"}, Steps: []FaultStep{{Gate: gate, Body: []byte(`{}`)}}}}}); err != nil {
		t.Fatal(err)
	}
	client := trustedClient(t, s)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequest(http.MethodGet, s.URL()+"/rest/api/2/myself", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, _ := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(s.Journal().Records) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := gate.Wait(ctx); err != nil {
		t.Fatalf("handler did not finish: %v", err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("client did not finish")
	}
	gate.Release()
	s.Close()

	slow := startTestServer(t, "", 100)
	slowClient := trustedClient(t, slow)
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequest(http.MethodPost, slow.URL()+"/rest/api/2/search", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		resp, _ := slowClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()
	time.Sleep(20 * time.Millisecond)
	closeDone := make(chan struct{})
	go func() { defer close(closeDone); slow.Close() }()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("server Close hung on partial request body")
	}
	_ = writer.CloseWithError(context.Canceled)
	select {
	case <-slowDone:
	case <-time.After(time.Second):
		t.Fatal("client did not finish after synthetic request body closed")
	}
}

func TestJMA10NoRuntimeMockOrStandaloneModuleDependency(t *testing.T) {
	root := filepath.Clean("../..")
	cmd := exec.Command("go", "list", "-deps", "./cmd/jiractl")
	cmd.Dir = root
	deps, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list runtime graph: %v", err)
	}
	if bytes.Contains(deps, []byte("github.com/avitamin/go-jiractl/internal/testjira")) {
		t.Fatal("runtime graph imports internal/testjira")
	}
	if _, err := os.Stat(filepath.Join(root, "internal", "testjira", "go.mod")); !os.IsNotExist(err) {
		t.Fatalf("standalone go.mod exists or stat failed: %v", err)
	}
}
