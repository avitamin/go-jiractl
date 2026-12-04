// Package testjira provides a deterministic, loopback-only Jira Server wire mock.
package testjira

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCount      = 100
	serverSearchCap   = 7
	serverCommentsCap = 50
	defaultMaxRecords = 4096
	defaultMaxBytes   = 4 << 20
)

type Options struct {
	Listen      string
	ContextPath string
	Token       string
	Count       int
}

type Record struct {
	Method        string
	Path          string
	QueryKeys     []string
	JQLSHA256     string
	StartAt       *int
	MaxResults    *int
	BodyBytes     int
	Authenticated bool
}

type Violation struct {
	Method string
	Path   string
	Reason string
}

type Journal struct {
	Records    []Record
	Violations []Violation
	Complete   bool
}

type Server struct {
	http        *httptest.Server
	contextPath string
	token       string
	corpus      corpus
	closeOnce   sync.Once

	mu         sync.Mutex
	journal    Journal
	journalN   int
	maxRecords int
	maxBytes   int
	faults     []faultSequence
	expected   []expectationState
	lifetime   context.Context
	cancel     context.CancelFunc
}

func Start(opts Options) (*Server, error) {
	if opts.Listen == "" {
		opts.Listen = "127.0.0.1:0"
	}
	if opts.ContextPath != "" && opts.ContextPath != "/jira" {
		return nil, errors.New("context path must be empty or /jira")
	}
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("token must be nonempty")
	}
	host, _, err := net.SplitHostPort(opts.Listen)
	if err != nil {
		return nil, fmt.Errorf("invalid listen address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, errors.New("listen address must use a loopback IP")
	}
	if opts.Count == 0 {
		opts.Count = defaultCount
	}
	if opts.Count < 1 {
		return nil, errors.New("count must be positive")
	}
	listener, err := net.Listen("tcp", opts.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	s := &Server{contextPath: opts.ContextPath, token: opts.Token, corpus: generateCorpus(opts.Count), journal: Journal{Complete: true}, maxRecords: defaultMaxRecords, maxBytes: defaultMaxBytes, lifetime: lifetime, cancel: cancel}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(s.serveHTTP))
	_ = ts.Listener.Close()
	ts.Listener = listener
	certificate, err := loopbackCertificate(ip)
	if err != nil {
		_ = listener.Close()
		cancel()
		return nil, fmt.Errorf("create TLS certificate: %w", err)
	}
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
	ts.Config.BaseContext = func(net.Listener) context.Context { return lifetime }
	ts.Config.ReadHeaderTimeout = 2 * time.Second
	ts.Config.ReadTimeout = 5 * time.Second
	ts.Config.WriteTimeout = 5 * time.Second
	ts.Config.IdleTimeout = 5 * time.Second
	ts.StartTLS()
	s.http = ts
	return s, nil
}

func loopbackCertificate(ip net.IP) (tls.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "jiractl synthetic loopback"},
		NotBefore:             time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses:           []net.IP{append(net.IP(nil), ip...)},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return tls.X509KeyPair(certPEM, keyPEM)
}

func (s *Server) URL() string {
	if s == nil || s.http == nil {
		return ""
	}
	return s.http.URL + s.contextPath
}

func (s *Server) CA() []byte {
	if s == nil || s.http == nil || s.http.Certificate() == nil {
		return nil
	}
	return pemCertificate(s.http.Certificate())
}

func pemCertificate(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

func (s *Server) Close() {
	if s != nil {
		s.closeOnce.Do(func() {
			if s.cancel != nil {
				s.cancel()
			}
			if s.http != nil {
				s.http.CloseClientConnections()
				s.http.Close()
			}
		})
	}
}

func (s *Server) Journal() Journal {
	if s == nil {
		return Journal{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.journal
	j.Records = append([]Record(nil), s.journal.Records...)
	for i := range j.Records {
		j.Records[i].QueryKeys = append([]string(nil), j.Records[i].QueryKeys...)
		j.Records[i].StartAt = cloneInt(j.Records[i].StartAt)
		j.Records[i].MaxResults = cloneInt(j.Records[i].MaxResults)
	}
	j.Violations = append([]Violation(nil), s.journal.Violations...)
	unmet := 0
	for _, expected := range s.expected {
		if expected.remaining > 0 {
			unmet += expected.remaining
		}
	}
	if unmet > 0 {
		j.Complete = false
		j.Violations = append(j.Violations, Violation{Reason: fmt.Sprintf("unmet expectations: %d", unmet)})
	}
	return j
}

func (s *Server) SetScenario(scenario Scenario) error {
	if s == nil {
		return errors.New("nil server")
	}
	expected := make([]expectationState, 0, len(scenario.Expectations))
	for _, item := range scenario.Expectations {
		if item.Match.Method == "" || item.Match.Path == "" || item.Times < 0 {
			return errors.New("expectation requires method, path, and nonnegative times")
		}
		copyItem := item
		copyItem.Match.StartAt = cloneInt(item.Match.StartAt)
		if item.Fields != nil {
			copyItem.Fields = append([]string{}, item.Fields...)
		}
		times := item.Times
		if times == 0 {
			times = 1
		}
		expected = append(expected, expectationState{expectation: copyItem, remaining: times})
	}
	sequences := make([]faultSequence, 0, len(scenario.Faults))
	for _, f := range scenario.Faults {
		if f.Match.Method == "" || f.Match.Path == "" || len(f.Steps) == 0 {
			return errors.New("fault requires method, path, and steps")
		}
		seq := faultSequence{match: f.Match, steps: make([]FaultStep, len(f.Steps))}
		seq.match.StartAt = cloneInt(f.Match.StartAt)
		for i := range f.Steps {
			seq.steps[i] = cloneStep(f.Steps[i])
		}
		sequences = append(sequences, seq)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = sequences
	s.expected = expected
	if scenario.JournalMaxRecords > 0 {
		s.maxRecords = scenario.JournalMaxRecords
	}
	if scenario.JournalMaxBytes > 0 {
		s.maxBytes = scenario.JournalMaxBytes
	}
	return nil
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawPath != "" {
		s.unexpected(w, r, "encoded path aliases are not allowed")
		return
	}
	body, readErr := io.ReadAll(io.LimitReader(r.Body, 16<<20+1))
	if readErr != nil || len(body) > 16<<20 {
		s.unexpected(w, r, "invalid or oversized body")
		return
	}
	meta := requestMeta(r, body, s.token)
	s.record(meta)
	if r.Method == http.MethodGet && len(body) != 0 {
		s.unexpected(w, r, "GET request body is not allowed")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+s.token {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"errorMessages": []string{"authentication required"}, "errors": map[string]any{}})
		return
	}
	eligible := s.faultEligible(r, body)
	if eligible && !s.matchExpectation(r, body) {
		s.unexpected(w, r, "request did not match the finite scenario")
		return
	}
	if eligible {
		if step, ok := s.takeFault(r, body); ok {
			s.applyFault(w, r, step)
			return
		}
	}
	if !strings.HasPrefix(r.URL.Path, s.contextPath+"/rest/api/2/") {
		s.unexpected(w, r, "route or context path is not allowlisted")
		return
	}
	route := strings.TrimPrefix(r.URL.Path, s.contextPath)
	switch {
	case route == "/rest/api/2/serverInfo" && r.Method == http.MethodGet:
		if !onlyQuery(r.URL.Query()) {
			s.unexpected(w, r, "serverInfo does not accept query parameters")
			return
		}
		writeJSON(w, 200, map[string]any{"baseUrl": s.URL(), "version": "8.20.0", "versionNumbers": []int{8, 20, 0}, "deploymentType": "Server", "buildNumber": "820000"})
	case route == "/rest/api/2/myself" && r.Method == http.MethodGet:
		if !onlyQuery(r.URL.Query()) {
			s.unexpected(w, r, "myself does not accept query parameters")
			return
		}
		writeJSON(w, 200, map[string]any{"self": s.URL() + "/rest/api/2/user?username=synthetic", "key": "synthetic-key", "name": "synthetic", "displayName": "Synthetic User", "active": true})
	case route == "/rest/api/2/field" && r.Method == http.MethodGet:
		if !onlyQuery(r.URL.Query()) {
			s.unexpected(w, r, "field does not accept query parameters")
			return
		}
		writeJSON(w, 200, []map[string]any{{"id": "summary", "name": "Summary", "custom": false, "orderable": true, "navigable": true, "searchable": true}, {"id": "customfield_10001", "name": "Nested synthetic", "custom": true, "orderable": true, "navigable": true, "searchable": true, "schema": map[string]any{"type": "any", "custom": "synthetic"}}})
	case route == "/rest/api/2/search" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		s.search(w, r, body)
	case strings.HasPrefix(route, "/rest/api/2/issue/"):
		s.issueRoute(w, r, route)
	default:
		s.unexpected(w, r, "method or route is not allowlisted")
	}
}

func onlyQuery(q url.Values, allowed ...string) bool {
	set := map[string]bool{}
	for _, k := range allowed {
		set[k] = true
	}
	for k, values := range q {
		if !set[k] || len(values) != 1 {
			return false
		}
	}
	return true
}

func (s *Server) issueRoute(w http.ResponseWriter, r *http.Request, route string) {
	if r.Method != http.MethodGet {
		s.unexpected(w, r, "issue route requires GET")
		return
	}
	rest := strings.TrimPrefix(route, "/rest/api/2/issue/")
	comments := strings.HasSuffix(rest, "/comment")
	id := strings.TrimSuffix(rest, "/comment")
	if id == "" || strings.Contains(id, "/") {
		s.unexpected(w, r, "invalid issue route")
		return
	}
	allowed := []string{"fields"}
	if comments {
		allowed = []string{"startAt", "maxResults"}
	}
	if !onlyQuery(r.URL.Query(), allowed...) {
		s.unexpected(w, r, "unexpected issue query")
		return
	}
	issue, found := s.corpus.find(id)
	if !found {
		writeJSON(w, 404, map[string]any{"errorMessages": []string{"Issue does not exist or you do not have permission to see it."}, "errors": map[string]any{}})
		return
	}
	if comments {
		start, maxResults, ok := paging(r.URL.Query(), 0, 50)
		if !ok {
			writeBadRequest(w, "invalid pagination")
			return
		}
		all := s.corpus.comments[id]
		if all == nil {
			all = []map[string]any{}
		}
		capN := min(maxResults, serverCommentsCap)
		end := min(start+capN, len(all))
		if start > len(all) {
			writeBadRequest(w, "startAt is out of range")
			return
		}
		writeJSON(w, 200, map[string]any{"startAt": start, "maxResults": capN, "total": len(all), "comments": all[start:end]})
		return
	}
	fields := splitFields(r.URL.Query().Get("fields"))
	writeJSON(w, 200, projectIssue(issue, fields))
}

type searchRequest struct {
	JQL        string   `json:"jql"`
	StartAt    int      `json:"startAt"`
	MaxResults int      `json:"maxResults"`
	Fields     []string `json:"fields"`
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, body []byte) {
	var req searchRequest
	if r.Method == http.MethodGet {
		if !onlyQuery(r.URL.Query(), "jql", "startAt", "maxResults", "fields") {
			s.unexpected(w, r, "unexpected search query")
			return
		}
		req.JQL = r.URL.Query().Get("jql")
		var ok bool
		req.StartAt, req.MaxResults, ok = paging(r.URL.Query(), 0, 50)
		if !ok {
			writeBadRequest(w, "invalid pagination")
			return
		}
		req.Fields = splitFields(r.URL.Query().Get("fields"))
	} else {
		if len(r.URL.Query()) != 0 {
			s.unexpected(w, r, "POST search does not accept query parameters")
			return
		}
		mediaType, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaErr != nil || strings.ToLower(mediaType) != "application/json" {
			s.unexpected(w, r, "POST search requires application/json")
			return
		}
		if err := decodeSearchRequest(body, &req); err != nil {
			writeBadRequest(w, "invalid search document")
			return
		}
		if req.MaxResults <= 0 || req.StartAt < 0 {
			writeBadRequest(w, "invalid pagination")
			return
		}
	}
	selected, known, invalid := s.catalog(req.JQL)
	if invalid {
		writeBadRequest(w, "invalid JQL")
		return
	}
	if !known {
		writeBadRequest(w, "JQL is not in the synthetic catalog")
		return
	}
	if req.StartAt > len(selected) {
		writeBadRequest(w, "startAt is out of range")
		return
	}
	pageSize := min(req.MaxResults, serverSearchCap)
	end := min(req.StartAt+pageSize, len(selected))
	issues := make([]wireIssue, 0, end-req.StartAt)
	for _, issue := range selected[req.StartAt:end] {
		issues = append(issues, projectIssue(issue, req.Fields))
	}
	writeJSON(w, 200, map[string]any{"startAt": req.StartAt, "maxResults": pageSize, "total": len(selected), "issues": issues})
}

func decodeSearchRequest(body []byte, req *searchRequest) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(req); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("search requires one JSON document")
	}
	var properties map[string]json.RawMessage
	if err := json.Unmarshal(body, &properties); err != nil {
		return err
	}
	for _, name := range []string{"startAt", "maxResults"} {
		if raw, ok := properties[name]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("%s must be an integer", name)
		}
	}
	return nil
}

func (s *Server) catalog(jql string) ([]wireIssue, bool, bool) {
	switch jql {
	case FullJQL:
		return append([]wireIssue(nil), s.corpus.issues...), true, false
	case SubsetJQL:
		out := []wireIssue{}
		for _, id := range []string{"SYN-1", "SYN-42"} {
			if issue, ok := s.corpus.find(id); ok {
				out = append(out, issue)
			}
		}
		return out, true, false
	case EmptyJQL:
		return []wireIssue{}, true, false
	case UnicodeJQL:
		issue, ok := s.corpus.find("SYN-1")
		if !ok {
			return []wireIssue{}, true, false
		}
		return []wireIssue{issue}, true, false
	case LongJQL():
		issue, ok := s.corpus.find("SYN-42")
		if !ok {
			return []wireIssue{}, true, false
		}
		return []wireIssue{issue}, true, false
	case "":
		return append([]wireIssue(nil), s.corpus.issues...), true, false
	case InvalidJQL:
		return nil, false, true
	default:
		return nil, false, false
	}
}

func paging(q url.Values, defaultStart, defaultMax int) (int, int, bool) {
	start, maxResults := defaultStart, defaultMax
	var err error
	if raw, ok := q["startAt"]; ok {
		start, err = strconv.Atoi(raw[0])
		if err != nil {
			return 0, 0, false
		}
	}
	if raw, ok := q["maxResults"]; ok {
		maxResults, err = strconv.Atoi(raw[0])
		if err != nil {
			return 0, 0, false
		}
	}
	return start, maxResults, start >= 0 && maxResults > 0
}

func splitFields(csv string) []string {
	if csv == "" {
		return nil
	}
	return strings.Split(csv, ",")
}

func requestMeta(r *http.Request, body []byte, token string) Record {
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for key := range q {
		keys = append(keys, redact(key, token))
	}
	sort.Strings(keys)
	rec := Record{Method: r.Method, Path: redact(r.URL.Path, token), QueryKeys: keys, BodyBytes: len(body), Authenticated: r.Header.Get("Authorization") == "Bearer "+token}
	jql := q.Get("jql")
	startRaw, maxRaw := q.Get("startAt"), q.Get("maxResults")
	if r.Method == http.MethodPost {
		var doc struct {
			JQL        string `json:"jql"`
			StartAt    *int   `json:"startAt"`
			MaxResults *int   `json:"maxResults"`
		}
		if json.Unmarshal(body, &doc) == nil {
			jql = doc.JQL
			rec.StartAt = doc.StartAt
			rec.MaxResults = doc.MaxResults
		}
	}
	if rec.StartAt == nil && startRaw != "" {
		if n, e := strconv.Atoi(startRaw); e == nil {
			rec.StartAt = &n
		}
	}
	if rec.MaxResults == nil && maxRaw != "" {
		if n, e := strconv.Atoi(maxRaw); e == nil {
			rec.MaxResults = &n
		}
	}
	if jql != "" {
		sum := sha256.Sum256([]byte(jql))
		rec.JQLSHA256 = hex.EncodeToString(sum[:])
	}
	return rec
}

func (s *Server) record(rec Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.journal.Complete {
		return
	}
	encoded, _ := json.Marshal(rec)
	size := len(encoded)
	if len(s.journal.Records) >= s.maxRecords || s.journalN+size > s.maxBytes {
		s.markOverflowLocked()
		return
	}
	s.journal.Records = append(s.journal.Records, rec)
	s.journalN += size
}

func (s *Server) markOverflowLocked() {
	if s.journal.Complete {
		s.journal.Complete = false
		s.appendViolationLocked(Violation{Reason: "journal overflow"})
	}
}

func (s *Server) unexpected(w http.ResponseWriter, r *http.Request, reason string) {
	s.mu.Lock()
	s.appendViolationLocked(Violation{Method: r.Method, Path: redact(r.URL.Path, s.token), Reason: reason})
	s.mu.Unlock()
	writeJSON(w, 501, map[string]any{"errorMessages": []string{"unexpected synthetic request"}, "errors": map[string]any{}})
}

func (s *Server) takeFault(r *http.Request, body []byte) (FaultStep, bool) {
	meta := requestMeta(r, body, s.token)
	var jql string
	if meta.JQLSHA256 != "" {
		q := r.URL.Query()
		jql = q.Get("jql")
		if r.Method == http.MethodPost {
			var d struct {
				JQL string `json:"jql"`
			}
			_ = json.Unmarshal(body, &d)
			jql = d.JQL
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.faults {
		f := &s.faults[i]
		if f.next >= len(f.steps) || f.match.Method != r.Method || f.match.Path != r.URL.Path {
			continue
		}
		if f.match.JQL != "" && f.match.JQL != jql {
			continue
		}
		if f.match.StartAt != nil && (meta.StartAt == nil || *f.match.StartAt != *meta.StartAt) {
			continue
		}
		step := cloneStep(f.steps[f.next])
		f.next++
		return step, true
	}
	return FaultStep{}, false
}

func (s *Server) faultEligible(r *http.Request, body []byte) bool {
	if r.URL.RawPath != "" || (r.Method == http.MethodGet && len(body) != 0) || !strings.HasPrefix(r.URL.Path, s.contextPath+"/rest/api/2/") {
		return false
	}
	route := strings.TrimPrefix(r.URL.Path, s.contextPath)
	switch {
	case route == "/rest/api/2/serverInfo" || route == "/rest/api/2/myself" || route == "/rest/api/2/field":
		return r.Method == http.MethodGet && len(r.URL.Query()) == 0
	case route == "/rest/api/2/search":
		if r.Method == http.MethodGet {
			if !onlyQuery(r.URL.Query(), "jql", "startAt", "maxResults", "fields") {
				return false
			}
			_, _, pageOK := paging(r.URL.Query(), 0, 50)
			_, known, invalid := s.catalog(r.URL.Query().Get("jql"))
			return pageOK && known && !invalid
		}
		if r.Method != http.MethodPost || len(r.URL.Query()) != 0 {
			return false
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || strings.ToLower(mediaType) != "application/json" {
			return false
		}
		var req searchRequest
		if decodeSearchRequest(body, &req) != nil || req.StartAt < 0 || req.MaxResults <= 0 {
			return false
		}
		_, known, invalid := s.catalog(req.JQL)
		return known && !invalid
	case strings.HasPrefix(route, "/rest/api/2/issue/"):
		if r.Method != http.MethodGet {
			return false
		}
		rest := strings.TrimPrefix(route, "/rest/api/2/issue/")
		comments := strings.HasSuffix(rest, "/comment")
		id := strings.TrimSuffix(rest, "/comment")
		if id == "" || strings.Contains(id, "/") {
			return false
		}
		if comments {
			return onlyQuery(r.URL.Query(), "startAt", "maxResults")
		}
		return onlyQuery(r.URL.Query(), "fields")
	default:
		return false
	}
}

func (s *Server) matchExpectation(r *http.Request, body []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.expected) == 0 {
		return true
	}
	meta := requestMeta(r, body, s.token)
	jql, fields := requestValues(r, body)
	for i := range s.expected {
		state := &s.expected[i]
		match := state.expectation.Match
		if state.remaining == 0 || match.Method != r.Method || match.Path != r.URL.Path || (match.JQL != "" && match.JQL != jql) || (match.StartAt != nil && (meta.StartAt == nil || *match.StartAt != *meta.StartAt)) {
			continue
		}
		want := state.expectation.Fields
		if want != nil {
			if state.expectation.FieldsAsSet {
				if !sameStringSet(want, fields) {
					continue
				}
			} else if !slicesEqual(want, fields) {
				continue
			}
		}
		state.remaining--
		return true
	}
	return false
}

func requestValues(r *http.Request, body []byte) (string, []string) {
	if r.Method == http.MethodPost {
		var req searchRequest
		if json.Unmarshal(body, &req) == nil {
			return req.JQL, req.Fields
		}
	}
	return r.URL.Query().Get("jql"), splitFields(r.URL.Query().Get("fields"))
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aa, bb := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(aa)
	sort.Strings(bb)
	return slicesEqual(aa, bb)
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *Server) applyFault(w http.ResponseWriter, r *http.Request, step FaultStep) {
	if step.Delay > 0 {
		select {
		case <-time.After(step.Delay):
		case <-r.Context().Done():
			return
		case <-s.lifetime.Done():
			return
		}
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(s.lifetime, cancel)
	defer func() { stop(); cancel() }()
	if !step.Gate.block(ctx) {
		return
	}
	for k, values := range step.Header {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	status := step.Status
	if status == 0 {
		status = 200
	}
	body := step.Body
	if step.Malformed {
		body = []byte(`{"malformed":`)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	if step.Cutoff > 0 && step.Cutoff < len(body) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = w.Write(body[:step.Cutoff])
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeBadRequest(w http.ResponseWriter, message string) {
	writeJSON(w, 400, map[string]any{"errorMessages": []string{message}, "errors": map[string]any{}})
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func redact(value, token string) string {
	if token == "" {
		return value
	}
	return strings.ReplaceAll(value, token, "[REDACTED]")
}

func (s *Server) appendViolationLocked(v Violation) {
	// Violations have their own finite allowance so overflow itself remains observable.
	var truncated bool
	v.Method, truncated = truncate(v.Method, 32)
	var changed bool
	v.Path, changed = truncate(v.Path, 256)
	truncated = truncated || changed
	v.Reason, changed = truncate(v.Reason, 256)
	truncated = truncated || changed
	encoded, _ := json.Marshal(v)
	size := len(encoded)
	if len(s.journal.Violations) >= 128 || s.journalN+size > s.maxBytes {
		s.journal.Complete = false
		return
	}
	s.journal.Violations = append(s.journal.Violations, v)
	s.journalN += size
	if truncated {
		s.journal.Complete = false
	}
}

func truncate(value string, limit int) (string, bool) {
	if len(value) <= limit {
		return value, false
	}
	return value[:limit], true
}
