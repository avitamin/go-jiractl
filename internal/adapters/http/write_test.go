package http

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
)

func writeClientForServer(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	t.Setenv("SYNTHETIC_WRITE_PAT", testPAT)
	client, err := NewWriteClient(config.Profile{
		BaseURL: server.URL + "/jira", Deployment: "server_dc", PATEnv: "SYNTHETIC_WRITE_PAT",
	}, certificate)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func writeJSON(t *testing.T, w stdhttp.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func TestNewWriteClientUsesOnlyExplicitTrustAndNoProxy(t *testing.T) {
	server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.URL.Path != "/jira/rest/api/2/issue/SAFE-1/editmeta" {
			t.Errorf("path = %q", r.URL.Path)
		}
		writeJSON(t, w, `{"fields":{}}`)
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	transport, ok := client.client.Transport.(*stdhttp.Transport)
	if !ok || transport.Proxy != nil || !transport.DisableKeepAlives || transport.TLSClientConfig == nil || transport.TLSClientConfig.RootCAs == nil {
		t.Fatal("write transport did not isolate proxy and trust roots")
	}
	var metadata editMetadata
	if err := client.ChangeMetadata(context.Background(), "edit", "SAFE-1", &metadata); err != nil {
		t.Fatal(err)
	}

	profile := config.Profile{BaseURL: server.URL, Deployment: "server_dc", PATEnv: "SYNTHETIC_WRITE_PAT"}
	for _, ca := range [][]byte{nil, []byte("not a certificate")} {
		if _, err := NewWriteClient(profile, ca); err == nil {
			t.Fatal("accepted missing or invalid write trust roots")
		}
	}
	profile.Deployment = "cloud"
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if _, err := NewWriteClient(profile, certificate); err == nil {
		t.Fatal("accepted a non-server_dc write profile")
	}
}

func TestObserveUpdatePreservesCurrentExplicitNullAndValidatesEditMetadata(t *testing.T) {
	var paths []string
	server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/jira/rest/api/2/issue/SAFE-1":
			writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"},"status":{"id":"1","name":"Open"},"description":null}}`)
		case "/jira/rest/api/2/issue/SAFE-1/editmeta":
			writeJSON(t, w, `{"fields":{"description":{"required":false,"schema":{"type":"string"},"operations":["set"]}}}`)
		default:
			t.Fatalf("unexpected request: %s", r.URL.RequestURI())
		}
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	observed, err := client.Observe(context.Background(), "issue.update", map[string]any{
		"issue": "SAFE-1", "fields": map[string]any{"description": "replacement"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if observed["issue_id"] != "10001" || observed["issue_key"] != "SAFE-1" || observed["project_id"] != "101" {
		t.Fatalf("identity = %#v", observed)
	}
	if value, present := observed["description"]; !present || value != nil {
		t.Fatalf("description null was not preserved: %#v", observed)
	}
	if len(observed) != 4 {
		t.Fatalf("legacy update expected-state keys changed: %#v", observed)
	}
	if len(paths) != 2 || !strings.Contains(paths[0], "fields=project%2Cdescription") || paths[1] != "/jira/rest/api/2/issue/SAFE-1/editmeta" {
		t.Fatalf("paths = %#v", paths)
	}
}

func TestObserveTransitionValidatesMetadataAndExactHandoffLines(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/jira/rest/api/2/issue/SAFE-1":
			writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"},"status":{"id":"1","name":"Open"},"description":"old"}}`)
		case "/jira/rest/api/2/issue/SAFE-1/transitions":
			if r.URL.Query().Get("expand") != "transitions.fields" {
				t.Errorf("expand = %q", r.URL.Query().Get("expand"))
			}
			writeJSON(t, w, `{"transitions":[{"id":"31","name":"Ready for QA","to":{"id":"5","name":"QA"},"fields":{"resolution":{"required":true,"schema":{"type":"resolution"},"operations":["set"],"allowedValues":[{"id":"1","name":"Fixed"}]}}}]}`)
		case "/jira/rest/api/2/issue/SAFE-1/comment/9001":
			writeJSON(t, w, `{"id":"9001","body":"Проверено\nСтенд: stage\nВерсия: 1.2.3\nВыкладка: https://deploy.example.test/1.2.3","visibility":{"type":"role","value":"Developers"}}`)
		default:
			t.Fatalf("unexpected request: %s", r.URL.RequestURI())
		}
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	input := map[string]any{
		"issue": "SAFE-1", "transition_id": "31", "fields": map[string]any{"resolution": map[string]any{"id": "1"}},
		"handoff": map[string]any{
			"comment_id": "9001", "comment_plan_ref": "p_0123456789abcdef0123456789abcdef",
			"environment": "stage", "version": "1.2.3", "deployment_url": "https://deploy.example.test/1.2.3",
		},
	}
	observed, err := client.Observe(context.Background(), "issue.transition", input)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"issue_id": "10001", "issue_key": "SAFE-1", "project_id": "101",
		"from_status_id": "1", "from_status_name": "Open", "to_status_id": "5", "to_status_name": "QA",
		"transition_name": "Ready for QA", "comment_id": "9001",
	} {
		if observed[key] != want {
			t.Fatalf("%s = %#v, want %#v", key, observed[key], want)
		}
	}
	if observed["comment_body"] != "Проверено\nСтенд: stage\nВерсия: 1.2.3\nВыкладка: https://deploy.example.test/1.2.3" {
		t.Fatalf("comment_body = %#v", observed["comment_body"])
	}
	visibility, ok := observed["comment_visibility"].(map[string]any)
	if !ok || visibility["type"] != "role" || visibility["value"] != "Developers" {
		t.Fatalf("comment_visibility = %#v", observed["comment_visibility"])
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d", calls.Load())
	}
	if len(observed) != 11 {
		t.Fatalf("legacy handoff expected-state keys changed: %#v", observed)
	}
}

func TestObserveTransitionRejectsSubstringHandoffEvidence(t *testing.T) {
	server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		switch r.URL.Path {
		case "/jira/rest/api/2/issue/SAFE-1":
			writeJSON(t, w, `{"id":"1","key":"SAFE-1","fields":{"project":{"id":"2"},"status":{"id":"3","name":"Open"},"description":null}}`)
		case "/jira/rest/api/2/issue/SAFE-1/transitions":
			writeJSON(t, w, `{"transitions":[{"id":"31","name":"QA","to":{"id":"5","name":"QA"},"fields":{}}]}`)
		case "/jira/rest/api/2/issue/SAFE-1/comment/9":
			writeJSON(t, w, `{"id":"9","body":"Стенд: stage-old\nВерсия: 1.2.30\nВыкладка: https://deploy.example.test/1.2.3-extra"}`)
		}
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	_, err := client.Observe(context.Background(), "issue.transition", map[string]any{
		"issue": "SAFE-1", "transition_id": "31",
		"handoff": map[string]any{"comment_id": "9", "comment_plan_ref": "p_1", "environment": "stage", "version": "1.2.3", "deployment_url": "https://deploy.example.test/1.2.3"},
	})
	assertDomainError(t, err, "PRECONDITION_FAILED", 7)
}

func TestObserveUpdateRejectsUnsafeDescriptionMetadata(t *testing.T) {
	tests := []struct {
		name, metadata string
		description    any
	}{
		{name: "required cannot clear", metadata: `{"required":true,"schema":{"type":"string"},"operations":["set"]}`, description: nil},
		{name: "missing schema type", metadata: `{"required":false,"schema":{},"operations":["set"]}`, description: "replacement"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				switch r.URL.Path {
				case "/jira/rest/api/2/issue/SAFE-1":
					writeJSON(t, w, `{"id":"1","key":"SAFE-1","fields":{"project":{"id":"2"},"description":"old"}}`)
				case "/jira/rest/api/2/issue/SAFE-1/editmeta":
					writeJSON(t, w, `{"fields":{"description":`+tc.metadata+`}}`)
				}
			}))
			defer server.Close()
			client := writeClientForServer(t, server)
			_, err := client.Observe(context.Background(), "issue.update", map[string]any{
				"issue": "SAFE-1", "fields": map[string]any{"description": tc.description},
			})
			assertDomainError(t, err, "PRECONDITION_FAILED", 7)
		})
	}
}

func TestObserveCommentMakesDefaultAndVerifiedVisibilityExplicit(t *testing.T) {
	tests := []struct {
		name       string
		visibility map[string]any
		checkPath  string
		response   string
		wantError  bool
	}{
		{name: "default"},
		{name: "exact role", visibility: map[string]any{"type": "role", "value": "Developers"}, checkPath: "/jira/rest/api/2/project/101/role", response: `{"Developers":"https://jira.example.test/rest/api/2/project/101/role/10002"}`},
		{name: "exact group", visibility: map[string]any{"type": "group", "value": "jira-users"}, checkPath: "/jira/rest/api/2/group/member", response: `{"values":[],"startAt":0,"maxResults":1,"total":0}`},
		{name: "missing role", visibility: map[string]any{"type": "role", "value": "Missing"}, checkPath: "/jira/rest/api/2/project/101/role", response: `{"Developers":"https://jira.example.test/rest/api/2/project/101/role/10002"}`, wantError: true},
		{name: "inaccessible group", visibility: map[string]any{"type": "group", "value": "private"}, checkPath: "/jira/rest/api/2/group/member", wantError: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				requests = append(requests, r.URL.RequestURI())
				if r.URL.Path == "/jira/rest/api/2/issue/SAFE-1" {
					if r.URL.Query().Get("fields") != "project" {
						t.Errorf("fields = %q", r.URL.Query().Get("fields"))
					}
					writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"}}}`)
					return
				}
				if r.URL.Path != tc.checkPath {
					t.Fatalf("unexpected request: %s", r.URL.RequestURI())
				}
				if tc.visibility != nil && tc.visibility["type"] == "group" && r.URL.Query().Get("groupname") != tc.visibility["value"] {
					t.Errorf("groupname = %q", r.URL.Query().Get("groupname"))
				}
				if tc.response == "" {
					w.WriteHeader(stdhttp.StatusForbidden)
					return
				}
				writeJSON(t, w, tc.response)
			}))
			defer server.Close()
			client := writeClientForServer(t, server)
			input := map[string]any{"issue": "SAFE-1", "body": "full body", "format": "plain"}
			if tc.visibility != nil {
				input["visibility"] = tc.visibility
			}
			observed, err := client.Observe(context.Background(), "comment.add", input)
			if tc.wantError {
				assertDomainError(t, err, "PRECONDITION_FAILED", 7)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if observed["comment_body"] != "full body" {
				t.Fatalf("comment_body = %#v", observed["comment_body"])
			}
			visibility, present := observed["comment_visibility"]
			if !present || !jsonEqual(visibility, tc.visibility) {
				t.Fatalf("comment_visibility = %#v, want %#v", visibility, tc.visibility)
			}
			wantRequests := 1
			if tc.visibility != nil {
				wantRequests = 2
			}
			if len(requests) != wantRequests {
				t.Fatalf("requests = %#v", requests)
			}
		})
	}
}

func TestObserveTransitionRejectsDuplicateOrUnexpandedMetadata(t *testing.T) {
	for _, tc := range []struct{ name, transitions string }{
		{name: "duplicate ids", transitions: `[{"id":"31","name":"QA","to":{"id":"5","name":"QA"},"fields":{}},{"id":"31","name":"QA duplicate","to":{"id":"5","name":"QA"},"fields":{}}]`},
		{name: "fields missing", transitions: `[{"id":"31","name":"QA","to":{"id":"5","name":"QA"}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				if r.URL.Path == "/jira/rest/api/2/issue/SAFE-1" {
					writeJSON(t, w, `{"id":"1","key":"SAFE-1","fields":{"project":{"id":"2"},"status":{"id":"3","name":"Open"}}}`)
					return
				}
				writeJSON(t, w, `{"transitions":`+tc.transitions+`}`)
			}))
			defer server.Close()
			client := writeClientForServer(t, server)
			_, err := client.Observe(context.Background(), "issue.transition", map[string]any{"issue": "SAFE-1", "transition_id": "31"})
			assertDomainError(t, err, "PRECONDITION_FAILED", 7)
		})
	}
}

func TestTransitionMetadataFailsClosed(t *testing.T) {
	valid := fieldMetadata{Required: true, Schema: fieldSchema{Type: "option"}, Operations: []string{"set"}, AllowedValues: []any{map[string]any{"id": "1"}}}
	tests := []struct {
		name   string
		values map[string]any
		meta   map[string]fieldMetadata
	}{
		{name: "missing required", values: map[string]any{}, meta: map[string]fieldMetadata{"resolution": valid}},
		{name: "not on screen", values: map[string]any{"other": "x"}, meta: map[string]fieldMetadata{}},
		{name: "operation unsupported", values: map[string]any{"resolution": map[string]any{"id": "1"}}, meta: map[string]fieldMetadata{"resolution": {Required: true, Schema: fieldSchema{Type: "option"}, Operations: []string{"add"}}}},
		{name: "value unsupported", values: map[string]any{"resolution": map[string]any{"id": "2"}}, meta: map[string]fieldMetadata{"resolution": valid}},
		{name: "schema unsupported", values: map[string]any{"x": "y"}, meta: map[string]fieldMetadata{"x": {Schema: fieldSchema{Type: "unknown"}, Operations: []string{"set"}}}},
		{name: "optional field supplied", values: map[string]any{"x": "y"}, meta: map[string]fieldMetadata{"x": {Schema: fieldSchema{Type: "string"}, Operations: []string{"set"}}}},
		{name: "blank schema", values: map[string]any{"x": "y"}, meta: map[string]fieldMetadata{"x": {Required: true, Operations: []string{"set"}}}},
		{name: "any schema", values: map[string]any{"x": "y"}, meta: map[string]fieldMetadata{"x": {Required: true, Schema: fieldSchema{Type: "any"}, Operations: []string{"set"}}}},
		{name: "fractional json number", values: map[string]any{"x": json.Number("1.5")}, meta: map[string]fieldMetadata{"x": {Required: true, Schema: fieldSchema{Type: "integer"}, Operations: []string{"set"}}}},
		{name: "empty required string", values: map[string]any{"x": " "}, meta: map[string]fieldMetadata{"x": {Required: true, Schema: fieldSchema{Type: "string"}, Operations: []string{"set"}}}},
		{name: "empty required array", values: map[string]any{"x": []any{}}, meta: map[string]fieldMetadata{"x": {Required: true, Schema: fieldSchema{Type: "array", Items: "string"}, Operations: []string{"set"}}}},
		{name: "conflicting option ids", values: map[string]any{"resolution": map[string]any{"id": "2"}}, meta: map[string]fieldMetadata{"resolution": {Required: true, Schema: fieldSchema{Type: "resolution"}, Operations: []string{"set"}, AllowedValues: []any{map[string]any{"id": "1", "name": "Fixed"}}}}},
		{name: "non ids only option", values: map[string]any{"resolution": map[string]any{"id": "1", "name": "Fixed"}}, meta: map[string]fieldMetadata{"resolution": valid}},
		{name: "explicit empty allowed values", values: map[string]any{"resolution": map[string]any{"id": "1"}}, meta: map[string]fieldMetadata{"resolution": {Required: true, Schema: fieldSchema{Type: "resolution"}, Operations: []string{"set"}, AllowedValues: []any{}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertDomainError(t, validateTransitionFields(tc.values, tc.meta), "PRECONDITION_FAILED", 7)
		})
	}
	if err := validateTransitionFields(map[string]any{"x": "free"}, map[string]fieldMetadata{"x": {Required: true, Schema: fieldSchema{Type: "string"}, Operations: []string{"set"}, AllowedValues: nil}}); err != nil {
		t.Fatalf("absent allowedValues should be unrestricted: %v", err)
	}
	assertDomainError(t, validateVisibility(map[string]any{"type": "user", "value": "someone"}), "PRECONDITION_FAILED", 7)
}

func TestWireFieldMetadataKeepsRequiredAndNumericChoicesExact(t *testing.T) {
	var field fieldMetadata
	for _, raw := range []string{`{}`, `{"required":null}`} {
		if err := json.Unmarshal([]byte(raw), &field); err == nil {
			t.Fatalf("accepted incomplete metadata %s", raw)
		}
	}
	const raw = `{"required":true,"schema":{"type":"integer"},"operations":["set"],"allowedValues":[9007199254740993]}`
	if err := json.Unmarshal([]byte(raw), &field); err != nil {
		t.Fatal(err)
	}
	metadata := map[string]fieldMetadata{"count": field}
	if err := validateTransitionFields(map[string]any{"count": json.Number("9007199254740993")}, metadata); err != nil {
		t.Fatal(err)
	}
	assertDomainError(t, validateTransitionFields(map[string]any{"count": json.Number("9007199254740992")}, metadata), "PRECONDITION_FAILED", 7)
}

func TestTransitionMergeRequestURL(t *testing.T) {
	for _, tc := range []struct {
		url   any
		valid bool
	}{
		{"https://git.example.invalid/team/project/-/merge_requests/2", true},
		{"https://git.example.invalid:9443/gitlab/group/sub-group/project/merge_requests/42", true},
		{"https://git.example.invalid/team/project/-/merge_requests/2/", true},
		{"", false},
		{nil, false},
		{"http://git.example.invalid/team/project/-/merge_requests/2", false},
		{"https://git.example.invalid/project/-/merge_requests/2", false},
		{"https://git.example.invalid/team/project/-/issues/2", false},
		{"https://git.example.invalid/team/project/-/merge_requests/0", false},
		{"https://git.example.invalid/team/project/-/merge_requests/2/diffs", false},
		{"https://user@git.example.invalid/team/project/-/merge_requests/2", false},
		{"https://git.example.invalid/team/project/-/merge_requests/2?view=1", false},
		{"https://git.example.invalid/team/project/-/merge_requests/2#note", false},
	} {
		_, _, _, err := transitionInput(map[string]any{"issue": "APP-1", "transition_id": "31", "merge_request_url": tc.url})
		if (err == nil) != tc.valid {
			t.Errorf("merge_request_url = %v, valid = %v, got %v", tc.url, tc.valid, err)
		}
	}
}

func TestSendChangeUsesFixedRoutesRestrictedPayloadsAndOneAttempt(t *testing.T) {
	tests := []struct {
		name, operation, method, path, response string
		status                                  int
		input                                   map[string]any
		want                                    map[string]any
	}{
		{name: "comment", operation: "comment.add", method: "POST", path: "/jira/rest/api/2/issue/10001/comment", status: 201, response: `{"id":"9001"}`,
			input: map[string]any{"issue": "10001", "body": "full body", "format": "jira-wiki", "visibility": map[string]any{"type": "group", "value": "jira-users"}},
			want:  map[string]any{"body": "full body", "visibility": map[string]any{"type": "group", "value": "jira-users"}}},
		{name: "update", operation: "issue.update", method: "PUT", path: "/jira/rest/api/2/issue/10001", status: 204,
			input: map[string]any{"issue": "10001", "fields": map[string]any{"description": nil}},
			want:  map[string]any{"fields": map[string]any{"description": nil}}},
		{name: "transition", operation: "issue.transition", method: "POST", path: "/jira/rest/api/2/issue/10001/transitions", status: 204,
			input: map[string]any{"issue": "10001", "transition_id": "31", "fields": map[string]any{"resolution": map[string]any{"id": "1"}}, "handoff": map[string]any{"comment_id": "9", "comment_plan_ref": "p_1", "environment": "stage", "version": "1", "deployment_url": "https://deploy.example.test/1"}},
			want:  map[string]any{"transition": map[string]any{"id": "31"}, "fields": map[string]any{"resolution": map[string]any{"id": "1"}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				calls.Add(1)
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if !jsonEqual(payload, tc.want) {
					t.Errorf("payload = %#v, want %#v", payload, tc.want)
				}
				if tc.response != "" {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(tc.status)
				if tc.response != "" {
					_, _ = io.WriteString(w, tc.response)
				}
			}))
			defer server.Close()
			client := writeClientForServer(t, server)
			result, err := client.SendChange(context.Background(), tc.operation, "10001", tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d", calls.Load())
			}
			if result["issue_id"] != "10001" {
				t.Fatalf("result = %#v", result)
			}
			if tc.operation == "comment.add" && result["comment_id"] != "9001" {
				t.Fatalf("comment result = %#v", result)
			}
		})
	}
}

func TestSendChangeNeverRetriesAmbiguousOutcome(t *testing.T) {
	for _, response := range []struct {
		status int
		body   string
	}{
		{status: 503},
		{status: 201, body: `{}`},
	} {
		var calls atomic.Int32
		server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
			calls.Add(1)
			if response.body != "" {
				writeJSON(t, w, response.body)
				return
			}
			w.WriteHeader(response.status)
		}))
		client := writeClientForServer(t, server)
		_, err := client.SendChange(context.Background(), "comment.add", "10001", map[string]any{
			"issue": "10001", "body": "body", "format": "plain",
		})
		server.Close()
		assertDomainError(t, err, "WRITE_OUTCOME_UNKNOWN", 10)
		if calls.Load() != 1 {
			t.Fatalf("attempts = %d", calls.Load())
		}
	}
}

func TestSendChangeRejectsUnsupportedOrMismatchedInputBeforeHTTP(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) { calls.Add(1) }))
	defer server.Close()
	client := writeClientForServer(t, server)
	_, err := client.SendChange(context.Background(), "delete", "10001", map[string]any{"issue": "10001"})
	assertDomainError(t, err, "UNSUPPORTED_CAPABILITY", 6)
	_, err = client.SendChange(context.Background(), "issue.update", "10001", map[string]any{"issue": "10002", "fields": map[string]any{"description": "x"}})
	assertDomainError(t, err, "PRECONDITION_FAILED", 7)
	if calls.Load() != 0 {
		t.Fatalf("invalid input reached HTTP: %d", calls.Load())
	}
}

func TestGeneralReadClientCannotSendWrites(t *testing.T) {
	var calls atomic.Int32
	client, server := tlsClient(t, stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) { calls.Add(1) }))
	defer server.Close()
	_, err := client.SendChange(context.Background(), "comment.add", "10001", map[string]any{"issue": "10001", "body": "body", "format": "plain"})
	assertDomainError(t, err, "PRECONDITION_FAILED", 7)
	if calls.Load() != 0 {
		t.Fatalf("general read client sent a write: %d", calls.Load())
	}
}

func assertDomainError(t *testing.T, err error, code string, exit int) {
	t.Helper()
	var typed *domain.Error
	if !errors.As(err, &typed) || typed.Code != code || typed.Exit != exit {
		t.Fatalf("error = %#v, want %s exit %d", err, code, exit)
	}
}

func jsonEqual(got, want any) bool {
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	return string(gotJSON) == string(wantJSON)
}

func TestHandoffRejectsURLCredentialsBeforePublication(t *testing.T) {
	const link = "https://user:synthetic@deploy.example.test/version"
	if err := validateCommentInput(map[string]any{"issue": "APP-1", "format": "plain", "body": "Выкладка: " + link}); err == nil {
		t.Fatal("accepted deployment credentials for publication")
	}
	if _, _, _, err := transitionInput(map[string]any{"issue": "APP-1", "transition_id": "31", "handoff": map[string]any{
		"environment": "stage", "version": "1", "deployment_url": link, "comment_id": "9", "comment_plan_ref": "p_0123456789abcdef0123456789abcdef",
	}}); err == nil {
		t.Fatal("accepted credentials as deployment evidence")
	}
}
