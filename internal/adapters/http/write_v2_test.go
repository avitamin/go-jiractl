package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestObserveUpdatePreservesProtectedFieldsExactly(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jira/rest/api/2/issue/SAFE-1":
			if got := r.URL.Query().Get("fields"); got != "project,summary,description" {
				t.Errorf("fields = %q", got)
			}
			writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"},"summary":"old summary","description":null}}`)
		case "/jira/rest/api/2/issue/SAFE-1/editmeta":
			writeJSON(t, w, `{"fields":{"summary":{"required":true,"schema":{"type":"string"},"operations":["set"]},"description":{"required":false,"schema":{"type":"string"},"operations":["set"]}}}`)
		default:
			t.Fatalf("unexpected request: %s", r.URL.RequestURI())
		}
	}))
	defer server.Close()

	client := writeClientForServer(t, server)
	observed, err := client.Observe(context.Background(), "issue.update", map[string]any{
		"issue":  "SAFE-1",
		"fields": map[string]any{"summary": "new summary", "description": "new description"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if observed["summary"] != "old summary" {
		t.Fatalf("summary = %#v", observed["summary"])
	}
	if description, present := observed["description"]; !present || description != nil {
		t.Fatalf("description = %#v, present = %v", description, present)
	}
}

func TestObserveAndSendInlineHandoffUsesOneTransitionPost(t *testing.T) {
	const body = "Проверено\nСтенд: stage\nВерсия: 1.2.3\nВыкладка: https://deploy.example.test/1.2.3"
	var posts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jira/rest/api/2/issue/SAFE-1":
			writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"},"status":{"id":"1","name":"Open"},"summary":"old"}}`)
		case "/jira/rest/api/2/issue/SAFE-1/transitions":
			writeJSON(t, w, `{"transitions":[{"id":"31","name":"Ready for QA","to":{"id":"5","name":"QA"},"fields":{"summary":{"required":true,"schema":{"type":"string"},"operations":["set"]},"comment":{"required":true,"schema":{"type":"any"},"operations":["add"]}}}]}`)
		case "/jira/rest/api/2/project/101/role":
			writeJSON(t, w, `{"Developers":"https://jira.example.test/rest/api/2/project/101/role/10002"}`)
		case "/jira/rest/api/2/issue/10001/transitions":
			posts.Add(1)
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{
				"transition": map[string]any{"id": "31"},
				"fields":     map[string]any{"summary": "old"},
				"update": map[string]any{"comment": []any{map[string]any{"add": map[string]any{
					"body": body, "visibility": map[string]any{"type": "role", "value": "Developers"},
				}}}},
			}
			if !jsonEqual(got, want) {
				t.Fatalf("payload = %#v, want %#v", got, want)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
		}
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	input := map[string]any{
		"issue": "SAFE-1", "transition_id": "31", "fields": map[string]any{"summary": "old"},
		"handoff": map[string]any{
			"environment": "stage", "version": "1.2.3", "deployment_url": "https://deploy.example.test/1.2.3",
			"comment": map[string]any{"body": body, "format": "plain", "visibility": map[string]any{"type": "role", "value": "Developers"}},
		},
	}
	observed, err := client.Observe(context.Background(), "issue.transition", input)
	if err != nil {
		t.Fatal(err)
	}
	if observed["summary"] != "old" || observed["comment_body"] != body {
		t.Fatalf("observed = %#v", observed)
	}
	input["issue"] = "10001"
	result, err := client.SendChange(context.Background(), "issue.transition", "10001", input)
	if err != nil {
		t.Fatal(err)
	}
	if result["status_code"] != http.StatusNoContent || posts.Load() != 1 {
		t.Fatalf("result = %#v, posts = %d", result, posts.Load())
	}
}

func TestObserveInlineHandoffReportsRequiredCommentField(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        bool
	}{
		{name: "required", field: `"comment":{"required":true,"schema":{"type":"any"},"operations":["add"]}`, want: true},
		{name: "optional", field: `"comment":{"required":false,"schema":{"type":"any"},"operations":["add"]}`},
		{name: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/jira/rest/api/2/issue/SAFE-1":
					writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"},"status":{"id":"1","name":"Open"}}}`)
				case "/jira/rest/api/2/issue/SAFE-1/transitions":
					fields := "{}"
					if tc.field != "" {
						fields = "{" + tc.field + "}"
					}
					writeJSON(t, w, `{"transitions":[{"id":"31","name":"Ready","to":{"id":"5","name":"QA"},"fields":`+fields+`}]}`)
				default:
					t.Fatalf("unexpected request: %s", r.URL.RequestURI())
				}
			}))
			defer server.Close()
			client := writeClientForServer(t, server)
			body := "Стенд: test\nВерсия: 1\nВыкладка: https://deploy.example.test/1"
			observed, err := client.Observe(context.Background(), "issue.transition", map[string]any{"issue": "SAFE-1", "transition_id": "31", "handoff": map[string]any{"environment": "test", "version": "1", "deployment_url": "https://deploy.example.test/1", "comment": map[string]any{"body": body, "format": "plain"}}})
			if err != nil {
				t.Fatal(err)
			}
			got, present := observed["comment_required_on_screen"]
			if present != tc.want || (present && got != true) {
				t.Fatalf("observed = %#v", observed)
			}
		})
	}
}

func TestVerifyCommentReadsExactIssueScopedComment(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jira/rest/api/2/issue/10001/comment/9001" {
			t.Fatalf("unexpected request: %s", r.URL.RequestURI())
		}
		writeJSON(t, w, `{"id":"9001","body":"line one\r\nline two","author":{"key":"owner-key","name":"owner-name"},"visibility":{"type":"role","value":"Developers"}}`)
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	want := map[string]any{"body": "line one\nline two", "visibility": map[string]any{"type": "role", "value": "Developers"}}
	if err := client.VerifyComment(context.Background(), "10001", "9001", "key:owner-key", want); err != nil {
		t.Fatal(err)
	}
	if err := client.VerifyComment(context.Background(), "10001", "9001", "name:owner-name", want); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, principal string
		comment         map[string]any
	}{
		{name: "author", principal: "key:other", comment: want},
		{name: "body", principal: "key:owner-key", comment: map[string]any{"body": "different", "visibility": want["visibility"]}},
		{name: "visibility", principal: "key:owner-key", comment: map[string]any{"body": "line one\nline two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertDomainError(t, client.VerifyComment(context.Background(), "10001", "9001", tc.principal, tc.comment), "PRECONDITION_FAILED", 7)
		})
	}
}

func TestObserveInlineHandoffRejectsJoinedEvidenceBeforeWrite(t *testing.T) {
	const body = "Стенд: stage Версия: 1.2.3 Выкладка: https://deploy.example.test/1.2.3"
	var posts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch r.URL.Path {
		case "/jira/rest/api/2/issue/SAFE-1":
			writeJSON(t, w, `{"id":"10001","key":"SAFE-1","fields":{"project":{"id":"101"},"status":{"id":"1","name":"Open"}}}`)
		case "/jira/rest/api/2/issue/SAFE-1/transitions":
			writeJSON(t, w, `{"transitions":[{"id":"31","name":"Ready for QA","to":{"id":"5","name":"QA"},"fields":{}}]}`)
		default:
			t.Fatalf("unexpected request: %s", r.URL.RequestURI())
		}
	}))
	defer server.Close()
	client := writeClientForServer(t, server)
	input := map[string]any{"issue": "SAFE-1", "transition_id": "31", "handoff": map[string]any{
		"environment": "stage", "version": "1.2.3", "deployment_url": "https://deploy.example.test/1.2.3",
		"comment": map[string]any{"body": body, "format": "plain"},
	}}
	_, err := client.Observe(context.Background(), "issue.transition", input)
	assertDomainError(t, err, "PRECONDITION_FAILED", 7)
	_, err = client.SendChange(context.Background(), "issue.transition", "SAFE-1", input)
	assertDomainError(t, err, "PRECONDITION_FAILED", 7)
	if posts.Load() != 0 {
		t.Fatalf("invalid handoff reached HTTP: %d", posts.Load())
	}
}

func TestInlineHandoffRejectsCredentialsInAdditionalDeploymentLineBeforeHTTP(t *testing.T) {
	const body = "Стенд: stage\nВерсия: 1.2.3\nВыкладка: https://deploy.example.test/1.2.3\nВыкладка: https://user:synthetic@deploy.example.test/other"
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := writeClientForServer(t, server)
	input := map[string]any{"issue": "SAFE-1", "transition_id": "31", "handoff": map[string]any{
		"environment": "stage", "version": "1.2.3", "deployment_url": "https://deploy.example.test/1.2.3",
		"comment": map[string]any{"body": body, "format": "plain"},
	}}

	_, err := client.Observe(context.Background(), "issue.transition", input)
	assertDomainError(t, err, "INVALID_ARGUMENT", 2)
	_, err = client.SendChange(context.Background(), "issue.transition", "SAFE-1", input)
	assertDomainError(t, err, "INVALID_ARGUMENT", 2)
	if requests.Load() != 0 {
		t.Fatalf("invalid inline handoff reached HTTP: %d", requests.Load())
	}
}
