package change

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	jirahttp "github.com/avitamin/go-jiractl/internal/adapters/http"
	"github.com/avitamin/go-jiractl/internal/changeauth"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

const handoffBody = "Release completed\nСтенд: staging\nВерсия: 1.2.3\nВыкладка: https://deploy.example/releases/123\nChecks passed"

type wireRequest struct {
	method string
	path   string
	query  string
	body   string
}

type jiraFlowServer struct {
	mu                  sync.Mutex
	requests            []wireRequest
	summary             string
	requireSummary      bool
	description         any
	principal           string
	principalName       string
	assignee            any
	issueTypeID         string
	transitionAssignee  *fieldMetadataFixture
	statusID            string
	comments            map[string]string
	nextComment         int
	writes              map[string]int
	dropCommentResponse bool
	dropUpdateResponse  bool
	rejectTransition    bool
	changeConnection    func()
	gateApplyIssueReads bool
	applyIssueReads     int
	applyIssueGate      chan struct{}
}

type fieldMetadataFixture struct {
	Required      bool
	AllowedValues []any
}

func newJiraFlowServer() *jiraFlowServer {
	return &jiraFlowServer{
		summary: "old summary", description: "old description", principal: "automation-owner", principalName: "automation.name", issueTypeID: "100", statusID: "10", comments: map[string]string{}, nextComment: 500,
		writes: map[string]int{}, applyIssueGate: make(chan struct{}),
	}
}

func (s *jiraFlowServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, wireRequest{r.Method, r.URL.Path, r.URL.RawQuery, string(body)})
	s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer synthetic-pat" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/2/myself":
		s.mu.Lock()
		principal := s.principal
		s.mu.Unlock()
		s.mu.Lock()
		principalName := s.principalName
		s.mu.Unlock()
		writeJSON(w, map[string]any{"key": principal, "name": principalName})
	case r.Method == http.MethodGet && (r.URL.Path == "/rest/api/2/issue/APP-1" || r.URL.Path == "/rest/api/2/issue/10001"):
		s.mu.Lock()
		summary, description, statusID, assignee, issueTypeID := s.summary, s.description, s.statusID, s.assignee, s.issueTypeID
		gate := s.gateApplyIssueReads
		if gate {
			s.applyIssueReads++
			if s.applyIssueReads == 2 {
				close(s.applyIssueGate)
			}
		}
		wait := s.applyIssueGate
		s.mu.Unlock()
		if gate {
			<-wait
		}
		writeJSON(w, map[string]any{"id": "10001", "key": "APP-1", "fields": map[string]any{
			"project": map[string]any{"id": "200"}, "status": map[string]any{"id": statusID, "name": statusName(statusID)},
			"issuetype": map[string]any{"id": issueTypeID}, "assignee": assignee, "description": description, "summary": summary,
		}})
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/2/issue/APP-1/editmeta":
		writeJSON(w, map[string]any{"fields": map[string]any{"summary": map[string]any{"required": true, "schema": map[string]any{"type": "string"}, "operations": []string{"set"}}, "description": map[string]any{
			"required": false, "schema": map[string]any{"type": "string"}, "operations": []string{"set"},
		}}})
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/2/issue/APP-1/transitions":
		s.mu.Lock()
		requiresSummary, transitionAssignee := s.requireSummary, s.transitionAssignee
		s.mu.Unlock()
		fields := map[string]any{}
		if requiresSummary {
			fields["summary"] = map[string]any{"required": true, "operations": []string{"set"}, "schema": map[string]any{"type": "string"}}
		}
		if transitionAssignee != nil {
			metadata := map[string]any{"required": transitionAssignee.Required, "operations": []string{"set"}, "schema": map[string]any{"type": "user"}}
			if transitionAssignee.AllowedValues != nil {
				metadata["allowedValues"] = transitionAssignee.AllowedValues
			}
			fields["assignee"] = metadata
		}
		writeJSON(w, map[string]any{"transitions": []any{map[string]any{
			"id": "31", "name": "Deploy", "to": map[string]any{"id": "20", "name": "Deployed"}, "fields": fields,
		}}})
	case r.Method == http.MethodGet && (strings.HasPrefix(r.URL.Path, "/rest/api/2/issue/APP-1/comment/") || strings.HasPrefix(r.URL.Path, "/rest/api/2/issue/10001/comment/")):
		id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		s.mu.Lock()
		text, ok := s.comments[id]
		author := s.principal
		changeConnection := s.changeConnection
		s.changeConnection = nil
		s.mu.Unlock()
		if !ok {
			http.Error(w, `{}`, http.StatusNotFound)
			return
		}
		if changeConnection != nil {
			changeConnection()
		}
		writeJSON(w, map[string]any{"id": id, "body": text, "author": map[string]any{"key": author}})
	case r.Method == http.MethodGet && r.URL.Path == "/rest/api/2/issue/10001/comment":
		s.mu.Lock()
		comments := make([]map[string]any, 0, len(s.comments))
		for id, text := range s.comments {
			comments = append(comments, map[string]any{"id": id, "body": text, "author": map[string]any{"key": s.principal}})
		}
		s.mu.Unlock()
		writeJSON(w, map[string]any{"comments": comments, "total": len(comments), "startAt": 0})
	case r.Method == http.MethodPost && r.URL.Path == "/rest/api/2/issue/10001/comment":
		var payload struct {
			Body string `json:"body"`
		}
		if json.Unmarshal(body, &payload) != nil {
			http.Error(w, `{}`, http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		id := fmt.Sprint(s.nextComment)
		s.nextComment++
		s.comments[id] = payload.Body
		s.writes["comment"]++
		drop := s.dropCommentResponse
		s.mu.Unlock()
		if drop {
			dropConnection(w)
			return
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]any{"id": id})
	case r.Method == http.MethodPut && r.URL.Path == "/rest/api/2/issue/10001":
		var payload struct {
			Fields map[string]any `json:"fields"`
		}
		if json.Unmarshal(body, &payload) != nil {
			http.Error(w, `{}`, http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.description = payload.Fields["description"]
		s.writes["update"]++
		drop := s.dropUpdateResponse
		s.mu.Unlock()
		if drop {
			dropConnection(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == "/rest/api/2/issue/10001/transitions":
		var payload struct {
			Fields map[string]any `json:"fields"`
		}
		if json.Unmarshal(body, &payload) != nil {
			http.Error(w, `{}`, http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if s.rejectTransition {
			s.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"errorMessages": []string{"synthetic transition validation failure"}})
			return
		}
		s.statusID = "20"
		if assignee, sent := payload.Fields["assignee"]; sent {
			s.assignee = assignee
		}
		s.writes["transition"]++
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{}`, http.StatusNotFound)
	}
}

func statusName(id string) string {
	if id == "20" {
		return "Deployed"
	}
	return "Ready"
}

func writeJSON(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }

func dropConnection(w http.ResponseWriter) {
	if hijacker, ok := w.(http.Hijacker); ok {
		conn, _, err := hijacker.Hijack()
		if err == nil {
			_ = conn.Close()
			return
		}
	}
	panic("synthetic TLS server does not support connection hijacking")
}

type flowRig struct {
	t                      *testing.T
	upstream               *jiraFlowServer
	server                 *httptest.Server
	service                *Service
	store                  *store.Store
	storeRoot              string
	now                    time.Time
	ttl                    time.Duration
	connection             [32]byte
	risk                   string
	handoff                bool
	requireMergeRequestURL bool
	takeWork               bool
	issueTypeIDs           []string
	denyRule               bool
	publicKey              ed25519.PublicKey
	privateKey             ed25519.PrivateKey
}

func newFlowRig(t *testing.T) *flowRig {
	t.Helper()
	upstream := newJiraFlowServer()
	server := httptest.NewTLSServer(upstream)
	cert := server.Certificate()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	if _, err := x509.ParseCertificate(cert.Raw); err != nil {
		t.Fatalf("parse synthetic certificate: %v", err)
	}
	root, err := os.MkdirTemp("/tmp", "jiractl-change-flow-")
	if err != nil {
		t.Fatalf("create retained test store: %v", err)
	}
	s, err := store.Open(root, 16<<20)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		server.Close()
	})
	t.Setenv("JIRACTL_FLOW_TEST_PAT", "synthetic-pat")
	profile := config.Profile{Name: "flow", BaseURL: server.URL, Deployment: "server_dc", PATEnv: "JIRACTL_FLOW_TEST_PAT"}
	client, err := jirahttp.NewWriteClient(profile, caPEM)
	if err != nil {
		t.Fatalf("construct guarded write client: %v", err)
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate approval key: %v", err)
	}
	rig := &flowRig{t: t, upstream: upstream, server: server, store: s, storeRoot: root, now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC),
		connection: sha256.Sum256([]byte("synthetic trusted endpoint")), risk: "low", handoff: true, ttl: 15 * time.Minute,
		publicKey: publicKey, privateKey: privateKey,
	}
	rig.service = New(s, profile)
	rig.service.now = func() time.Time { return rig.now }
	rig.service.authority = func() (access, error) {
		connection := rig.connection
		return access{
			ttl:        rig.ttl,
			connection: connection,
			client:     func() (jira, error) { return client, nil },
			rule: func(_, operation, _, _, _ string) (changeauth.Rule, error) {
				if rig.denyRule {
					return changeauth.Rule{}, domain.Failure("POLICY_DENIED", "operation is not authorized", 12)
				}
				return changeauth.Rule{
					Risk: rig.risk, Handoff: operation == "issue.transition" && rig.handoff,
					RequireMergeRequestURL: operation == "issue.transition" && rig.requireMergeRequestURL,
					TakeWork:               operation == "issue.transition" && rig.takeWork,
					IssueTypeIDs: func() []string {
						if operation == "issue.transition" {
							return slices.Clone(rig.issueTypeIDs)
						}
						return nil
					}(),
				}, nil
			},
			approve: func(_ context.Context, _ string, message, _ []byte) ([]byte, error) {
				return ed25519.Sign(rig.privateKey, message), nil
			},
			verify: func(_ string, message, signature []byte) error {
				if !ed25519.Verify(rig.publicKey, message, signature) {
					return domain.Failure("POLICY_DENIED", "approval signature is invalid", 12)
				}
				return nil
			},
		}, nil
	}
	return rig
}

func (r *flowRig) planApprove(op, input string) Plan {
	r.t.Helper()
	p, err := r.service.Plan(context.Background(), op, []byte(input))
	if err != nil {
		r.t.Fatalf("plan %s: %v", op, err)
	}
	approved, err := r.service.Approve(context.Background(), p.Ref)
	if err != nil {
		r.t.Fatalf("approve %s: %v", op, err)
	}
	wantState := "approved"
	if p.trustedLow() {
		wantState = "planned"
	}
	if approved["state"] != wantState || approved["plan_ref"] != p.Ref {
		r.t.Fatalf("unexpected approval: %#v", approved)
	}
	return p
}

// Install an immutable v1 row as a previous binary would, then use the current service.
func (r *flowRig) legacyPlan(op, input string) Plan {
	r.t.Helper()
	ctx := context.Background()
	var in map[string]any
	if err := json.Unmarshal([]byte(input), &in); err != nil {
		r.t.Fatal(err)
	}
	auth, _ := r.service.authority()
	client, identity, err := r.service.live(ctx, auth)
	if err != nil {
		r.t.Fatal(err)
	}
	state, err := client.Observe(ctx, op, in)
	if err != nil {
		r.t.Fatal(err)
	}
	p := Plan{Ref: fmt.Sprintf("p_%032x", len(r.requestsSince(0))), Payload: Payload{Version: planV1, Operation: op, Risk: r.risk, ProjectID: "200", BaseURL: r.server.URL, Principal: identity.Principal, Profile: "flow", Created: r.now, Expires: r.now.Add(r.ttl), Input: in, Expected: state, Concurrency: "best_effort"}}
	p.Digest, err = p.hash()
	if err != nil {
		r.t.Fatal(err)
	}
	raw, _ := canonical(p)
	if err = r.store.SaveChange(ctx, p.Ref, "flow", raw); err != nil {
		r.t.Fatal(err)
	}
	return p
}
func (r *flowRig) legacyApproved(op, input string) Plan {
	p := r.legacyPlan(op, input)
	if _, err := r.service.Approve(context.Background(), p.Ref); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *flowRig) apply(p Plan) map[string]any {
	r.t.Helper()
	receipt, err := r.service.Apply(context.Background(), p.Ref)
	if err != nil {
		r.t.Fatalf("apply %s: %v", p.Payload.Operation, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(receipt, &decoded); err != nil {
		r.t.Fatalf("decode receipt: %v", err)
	}
	if decoded["plan_ref"] != p.Ref || decoded["digest"] != p.Digest || decoded["state"] != "applied" {
		r.t.Fatalf("receipt does not identify the approved plan: %#v", decoded)
	}
	return decoded
}

func (r *flowRig) requestsSince(offset int) []wireRequest {
	r.upstream.mu.Lock()
	defer r.upstream.mu.Unlock()
	return append([]wireRequest(nil), r.upstream.requests[offset:]...)
}

func (r *flowRig) writeCount(kind string) int {
	r.upstream.mu.Lock()
	defer r.upstream.mu.Unlock()
	return r.upstream.writes[kind]
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if got := domain.AsError(err).Code; got != code {
		t.Fatalf("error code = %s, want %s (error %v)", got, code, err)
	}
}

func TestApprovalInterruptionKeepsPlanUnapproved(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		exit int
	}{
		{"interrupt", "INTERRUPTED", 130},
		{"command deadline", "DEADLINE_EXCEEDED", 8},
		{"plan expiry", "PRECONDITION_FAILED", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFlowRig(t)
			r.risk = "medium"
			if tc.name == "plan expiry" {
				r.ttl = 40 * time.Millisecond
			}
			p, err := r.service.Plan(context.Background(), "comment.add", []byte(`{"issue":"APP-1","body":"review","format":"plain"}`))
			if err != nil {
				t.Fatal(err)
			}
			timeout := 5 * time.Second
			if tc.name == "command deadline" {
				timeout = 150 * time.Millisecond
			}
			command, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			authority := r.service.authority
			r.service.authority = func() (access, error) {
				auth, err := authority()
				auth.approve = func(input context.Context, _ string, _, _ []byte) ([]byte, error) {
					if tc.name == "interrupt" {
						cancel()
					}
					<-input.Done()
					return nil, input.Err()
				}
				return auth, err
			}
			_, err = r.service.Approve(command, p.Ref)
			if err == nil || domain.AsError(err).Code != tc.code || domain.AsError(err).Exit != tc.exit {
				t.Fatalf("approve = %v, want %s/%d", err, tc.code, tc.exit)
			}
			record, err := r.store.Change(context.Background(), p.Ref, "flow")
			if err != nil || record.State != "planned" || len(record.Approval) != 0 {
				t.Fatalf("persisted state %q, approval length %d, err %v", record.State, len(record.Approval), err)
			}
		})
	}
}

func TestRuntimeChangeFlow(t *testing.T) {
	t.Run("comment receipt feeds exact handoff transition", func(t *testing.T) {
		r := newFlowRig(t)
		comment := r.legacyApproved("comment.add", `{"issue":"APP-1","body":`+mustJSON(handoffBody)+`,"format":"jira-wiki"}`)
		commentReceipt := r.apply(comment)
		result := commentReceipt["result"].(map[string]any)
		commentID := result["comment_id"].(string)
		transitionInput := fmt.Sprintf(`{"issue":"APP-1","transition_id":"31","handoff":{"comment_plan_ref":%q,"comment_id":%q,"environment":"staging","version":"1.2.3","deployment_url":"https://deploy.example/releases/123"}}`, comment.Ref, commentID)
		transition := r.legacyApproved("issue.transition", transitionInput)
		r.apply(transition)

		if r.writeCount("comment") != 1 || r.writeCount("transition") != 1 {
			t.Fatalf("write counts = comment %d transition %d", r.writeCount("comment"), r.writeCount("transition"))
		}
		requests := r.requestsSince(0)
		if len(requests) != 14 {
			t.Fatalf("wire requests = %d, want 14: %#v", len(requests), requests)
		}
		assertRequest(t, requests[4], http.MethodPost, "/rest/api/2/issue/10001/comment", map[string]any{"body": handoffBody})
		assertRequest(t, requests[13], http.MethodPost, "/rest/api/2/issue/10001/transitions", map[string]any{"transition": map[string]any{"id": "31"}})
		commentReads := 0
		for _, request := range requests {
			if request.method == http.MethodGet && request.path == "/rest/api/2/issue/APP-1/comment/"+commentID {
				commentReads++
			}
		}
		if commentReads != 2 {
			t.Fatalf("handoff comment reads = %d, want 2", commentReads)
		}
	})

	t.Run("description uses exact payload", func(t *testing.T) {
		r := newFlowRig(t)
		p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"new description\ncomplete"}}`)
		r.apply(p)
		requests := r.requestsSince(0)
		if len(requests) != 7 {
			t.Fatalf("wire requests = %d, want 7: %#v", len(requests), requests)
		}
		assertRequest(t, requests[6], http.MethodPut, "/rest/api/2/issue/10001", map[string]any{"fields": map[string]any{"description": "new description\ncomplete"}})
	})

	t.Run("unauthorized expired changed state and missing edge do not write", func(t *testing.T) {
		t.Run("review evidence rule changes after signature", func(t *testing.T) {
			r := newFlowRig(t)
			r.handoff, r.risk = false, "medium"
			original := r.planApprove("issue.transition", `{"issue":"APP-1","transition_id":"31"}`)
			r.requireMergeRequestURL = true
			_, err := r.service.Apply(context.Background(), original.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")

			review := r.planApprove("issue.transition", `{"issue":"APP-1","transition_id":"31","merge_request_url":"https://git.example.invalid/team/project/-/merge_requests/23"}`)
			r.requireMergeRequestURL = false
			_, err = r.service.Apply(context.Background(), review.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("transition") != 0 {
				t.Fatal("a superseded transition rule reached Jira")
			}
		})
		t.Run("unauthorized", func(t *testing.T) {
			r := newFlowRig(t)
			r.denyRule = true
			_, err := r.service.Plan(context.Background(), "comment.add", []byte(`{"issue":"APP-1","body":"x","format":"plain"}`))
			requireCode(t, err, "POLICY_DENIED")
			if r.writeCount("comment") != 0 {
				t.Fatal("unauthorized plan wrote to Jira")
			}
		})
		t.Run("expired", func(t *testing.T) {
			r := newFlowRig(t)
			r.risk = "medium"
			p, err := r.service.Plan(context.Background(), "comment.add", []byte(`{"issue":"APP-1","body":"x","format":"plain"}`))
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "POLICY_DENIED")
			if _, err := r.service.Approve(context.Background(), p.Ref); err != nil {
				t.Fatal(err)
			}
			r.now = p.Payload.Expires
			_, err = r.service.Approve(context.Background(), p.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")
			_, err = r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("comment") != 0 {
				t.Fatal("unapproved or expired comment was submitted")
			}
		})
		t.Run("status changed after transition was signed", func(t *testing.T) {
			r := newFlowRig(t)
			r.handoff = false
			p := r.planApprove("issue.transition", `{"issue":"APP-1","transition_id":"31"}`)
			r.upstream.mu.Lock()
			r.upstream.statusID = "20"
			r.upstream.mu.Unlock()
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("transition") != 0 {
				t.Fatal("transition was repeated from a different status")
			}
		})
		t.Run("shortened policy lifetime invalidates an earlier approval", func(t *testing.T) {
			r := newFlowRig(t)
			r.ttl = 90 * time.Second
			p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"new"}}`)
			if p.Payload.Expires.Sub(p.Payload.Created) != r.ttl {
				t.Fatal("plan did not use the policy lifetime")
			}
			r.ttl = time.Minute
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("update") != 0 {
				t.Fatal("update exceeded current policy lifetime")
			}
		})
		t.Run("changed complete handoff text", func(t *testing.T) {
			r := newFlowRig(t)
			comment := r.legacyApproved("comment.add", `{"issue":"APP-1","body":`+mustJSON(handoffBody)+`,"format":"plain"}`)
			receipt := r.apply(comment)
			id := receipt["result"].(map[string]any)["comment_id"].(string)
			input := fmt.Sprintf(`{"issue":"APP-1","transition_id":"31","handoff":{"comment_plan_ref":%q,"comment_id":%q,"environment":"staging","version":"1.2.3","deployment_url":"https://deploy.example/releases/123"}}`, comment.Ref, id)
			p := r.legacyApproved("issue.transition", input)
			r.upstream.mu.Lock()
			r.upstream.comments[id] = handoffBody + "\nlate edit"
			r.upstream.mu.Unlock()
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("transition") != 0 {
				t.Fatal("changed handoff text submitted transition")
			}
		})
		t.Run("missing handoff edge", func(t *testing.T) {
			r := newFlowRig(t)
			_, err := r.service.Plan(context.Background(), "issue.transition", []byte(`{"issue":"APP-1","transition_id":"31"}`))
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("transition") != 0 {
				t.Fatal("transition without required handoff was submitted")
			}
		})
	})

	t.Run("changed key policy and connection invalidate approval", func(t *testing.T) {
		t.Run("principal", func(t *testing.T) {
			r := newFlowRig(t)
			p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"new"}}`)
			r.upstream.mu.Lock()
			r.upstream.principal = "different-user"
			r.upstream.mu.Unlock()
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "POLICY_DENIED")
			if r.writeCount("update") != 0 {
				t.Fatal("changed principal submitted the signed update")
			}
		})
		t.Run("key", func(t *testing.T) {
			r := newFlowRig(t)
			p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"new"}}`)
			r.publicKey, _, _ = ed25519.GenerateKey(rand.Reader)
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "POLICY_DENIED")
		})
		t.Run("policy", func(t *testing.T) {
			r := newFlowRig(t)
			p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"new"}}`)
			r.risk = "medium"
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "POLICY_DENIED")
		})
		t.Run("connection during verification", func(t *testing.T) {
			r := newFlowRig(t)
			comment := r.legacyApproved("comment.add", `{"issue":"APP-1","body":`+mustJSON(handoffBody)+`,"format":"plain"}`)
			receipt := r.apply(comment)
			id := receipt["result"].(map[string]any)["comment_id"].(string)
			input := fmt.Sprintf(`{"issue":"APP-1","transition_id":"31","handoff":{"comment_plan_ref":%q,"comment_id":%q,"environment":"staging","version":"1.2.3","deployment_url":"https://deploy.example/releases/123"}}`, comment.Ref, id)
			p := r.legacyApproved("issue.transition", input)
			r.upstream.mu.Lock()
			r.upstream.changeConnection = func() { r.connection = sha256.Sum256([]byte("changed trusted endpoint")) }
			r.upstream.mu.Unlock()
			_, err := r.service.Apply(context.Background(), p.Ref)
			requireCode(t, err, "POLICY_DENIED")
			if r.writeCount("transition") != 0 {
				t.Fatal("changed connection submitted transition")
			}
		})
	})

	t.Run("concurrent apply reserves exactly once", func(t *testing.T) {
		r := newFlowRig(t)
		p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"one write"}}`)
		r.upstream.mu.Lock()
		r.upstream.gateApplyIssueReads = true
		r.upstream.mu.Unlock()
		type outcome struct {
			receipt json.RawMessage
			err     error
		}
		start := make(chan struct{})
		out := make(chan outcome, 2)
		for range 2 {
			go func() {
				<-start
				receipt, err := r.service.Apply(context.Background(), p.Ref)
				out <- outcome{receipt, err}
			}()
		}
		close(start)
		first, second := <-out, <-out
		successes := 0
		unknown := 0
		for _, got := range []outcome{first, second} {
			if got.err == nil {
				successes++
			} else if domain.AsError(got.err).Code == "WRITE_OUTCOME_UNKNOWN" {
				unknown++
			} else {
				t.Fatalf("unexpected concurrent apply error: %v", got.err)
			}
		}
		if successes < 1 || successes+unknown != 2 || r.writeCount("update") != 1 {
			t.Fatalf("concurrent results success=%d unknown=%d writes=%d", successes, unknown, r.writeCount("update"))
		}
	})

	t.Run("third party description edit after signing prevents put", func(t *testing.T) {
		r := newFlowRig(t)
		p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"owner replacement"}}`)
		r.upstream.mu.Lock()
		r.upstream.description = "third-party text"
		r.upstream.mu.Unlock()

		_, err := r.service.Apply(context.Background(), p.Ref)
		requireCode(t, err, "PRECONDITION_FAILED")
		if r.writeCount("update") != 0 {
			t.Fatalf("stale signed plan issued %d PUTs", r.writeCount("update"))
		}
		r.upstream.mu.Lock()
		description := r.upstream.description
		r.upstream.mu.Unlock()
		if description != "third-party text" {
			t.Fatalf("third-party description was replaced: %#v", description)
		}
		for _, request := range r.requestsSince(0) {
			if request.method == http.MethodPut {
				t.Fatalf("stale plan reached wire: %#v", request)
			}
		}
	})

	t.Run("rehashed stored plan is denied with original signature", func(t *testing.T) {
		r := newFlowRig(t)
		p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"signed text"}}`)
		record, err := r.store.Change(context.Background(), p.Ref, "flow")
		if err != nil {
			t.Fatalf("read approved ledger record: %v", err)
		}
		var tampered Plan
		if err := json.Unmarshal(record.Plan, &tampered); err != nil {
			t.Fatalf("decode approved plan: %v", err)
		}
		tampered.Payload.Input["fields"].(map[string]any)["description"] = "attacker text"
		tampered.Digest, err = tampered.hash()
		if err != nil {
			t.Fatalf("rehash tampered plan: %v", err)
		}
		tamperedBytes, err := json.Marshal(tampered)
		if err != nil {
			t.Fatalf("encode tampered plan: %v", err)
		}
		ledger, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(r.storeRoot, "manifest.sqlite"))+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatalf("open isolated test ledger: %v", err)
		}
		defer ledger.Close()
		result, err := ledger.Exec(`UPDATE change_ledger SET plan=? WHERE ref=? AND profile=?`, tamperedBytes, p.Ref, "flow")
		if err != nil {
			t.Fatalf("mutate isolated test ledger: %v", err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			t.Fatalf("tampered ledger rows = %d, err = %v", changed, err)
		}

		_, err = r.service.Apply(context.Background(), p.Ref)
		requireCode(t, err, "POLICY_DENIED")
		if r.writeCount("update") != 0 {
			t.Fatalf("tampered signed plan issued %d PUTs", r.writeCount("update"))
		}
	})

	t.Run("lost comment response reconciles without duplicate", func(t *testing.T) {
		r := newFlowRig(t)
		p := r.planApprove("comment.add", `{"issue":"APP-1","body":"published before disconnect","format":"plain"}`)
		r.upstream.mu.Lock()
		r.upstream.dropCommentResponse = true
		r.upstream.mu.Unlock()

		_, err := r.service.Apply(context.Background(), p.Ref)
		requireCode(t, err, "WRITE_OUTCOME_UNKNOWN")
		record, err := r.store.Change(context.Background(), p.Ref, "flow")
		if err != nil || record.State != "outcome_unknown" {
			t.Fatalf("ledger state = %q, err = %v", record.State, err)
		}
		if r.writeCount("comment") != 1 {
			t.Fatalf("comment writes after lost response = %d, want 1", r.writeCount("comment"))
		}
		beforeRetry := len(r.requestsSince(0))
		_, err = r.service.Apply(context.Background(), p.Ref)
		requireCode(t, err, "WRITE_OUTCOME_UNKNOWN")
		if got := len(r.requestsSince(0)); got != beforeRetry {
			t.Fatalf("second apply made %d wire requests", got-beforeRetry)
		}

		beforeReconcile := len(r.requestsSince(0))
		evidence, err := r.service.Reconcile(context.Background(), p.Ref)
		if err != nil {
			t.Fatalf("reconcile comment: %v", err)
		}
		if !reflect.DeepEqual(evidence["matching_comment_ids"], []string{"500"}) || evidence["complete"] != true || evidence["inspected"] != 1 || evidence["authorship_verified"] != false {
			t.Fatalf("unexpected comment reconciliation evidence: %#v", evidence)
		}
		reconcileRequests := r.requestsSince(beforeReconcile)
		if len(reconcileRequests) != 2 || reconcileRequests[0].method != http.MethodGet || reconcileRequests[1].method != http.MethodGet ||
			reconcileRequests[1].path != "/rest/api/2/issue/10001/comment" || reconcileRequests[1].query != "maxResults=50" {
			t.Fatalf("reconcile wire trace = %#v", reconcileRequests)
		}
		if r.writeCount("comment") != 1 {
			t.Fatalf("comment was duplicated: %d writes", r.writeCount("comment"))
		}

		beforeRevocation := len(r.requestsSince(0))
		r.service.authority = func() (access, error) { return access{}, denied("site policy removed") }
		_, err = r.service.Reconcile(context.Background(), p.Ref)
		requireCode(t, err, "POLICY_DENIED")
		recovery := domain.AsError(err).Recovery
		if recovery["action"] != "change.show" || recovery["plan_ref"] != p.Ref || recovery["issue_id"] != "10001" {
			t.Fatalf("missing read-only path for the original issue: %#v", recovery)
		}
		shown, err := r.service.Show(context.Background(), p.Ref)
		if err != nil || shown["state"] != "outcome_unknown" || len(r.requestsSince(beforeRevocation)) != 0 {
			t.Fatalf("local recovery after revocation: state %v, err %v", shown["state"], err)
		}
	})

	t.Run("lost response is not resubmitted and reconcile only reads", func(t *testing.T) {
		r := newFlowRig(t)
		p := r.planApprove("issue.update", `{"issue":"APP-1","fields":{"description":"applied before disconnect"}}`)
		r.upstream.mu.Lock()
		r.upstream.dropUpdateResponse = true
		r.upstream.mu.Unlock()
		_, err := r.service.Apply(context.Background(), p.Ref)
		requireCode(t, err, "WRITE_OUTCOME_UNKNOWN")
		if r.writeCount("update") != 1 {
			t.Fatalf("writes after lost response = %d, want 1", r.writeCount("update"))
		}
		beforeRetry := len(r.requestsSince(0))
		_, err = r.service.Apply(context.Background(), p.Ref)
		requireCode(t, err, "WRITE_OUTCOME_UNKNOWN")
		if afterRetry := len(r.requestsSince(0)); afterRetry != beforeRetry {
			t.Fatalf("second apply made %d wire requests", afterRetry-beforeRetry)
		}
		beforeReconcile := len(r.requestsSince(0))
		evidence, err := r.service.Reconcile(context.Background(), p.Ref)
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if evidence["matches"] != true || evidence["authorship_verified"] != false {
			t.Fatalf("unexpected reconcile evidence: %#v", evidence)
		}
		for _, request := range r.requestsSince(beforeReconcile) {
			if request.method != http.MethodGet {
				t.Fatalf("reconcile used %s %s", request.method, request.path)
			}
		}
		if r.writeCount("update") != 1 {
			t.Fatalf("reconcile resubmitted update: %d writes", r.writeCount("update"))
		}
	})
}

func mustJSON(value string) string {
	b, _ := json.Marshal(value)
	return string(b)
}

func assertRequest(t *testing.T, got wireRequest, method, path string, payload map[string]any) {
	t.Helper()
	if got.method != method || got.path != path {
		t.Fatalf("request = %s %s, want %s %s", got.method, got.path, method, path)
	}
	var actual map[string]any
	if err := json.Unmarshal([]byte(got.body), &actual); err != nil {
		t.Fatalf("decode request body %q: %v", got.body, err)
	}
	if !reflect.DeepEqual(actual, payload) {
		t.Fatalf("payload = %#v, want %#v", actual, payload)
	}
}
