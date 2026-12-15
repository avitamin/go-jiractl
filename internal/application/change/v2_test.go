package change

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/changeauth"
	"github.com/avitamin/go-jiractl/internal/domain"
)

func qaInput() string {
	return `{"issue":"APP-1","transition_id":"31","handoff":{"environment":"staging","version":"1.2.3","deployment_url":"https://deploy.example/releases/123","comment":{"format":"plain","body":` + mustJSON(handoffBody) + `}}}`
}

func TestTakeWorkDerivesAssignmentAndReconcilesSameTransition(t *testing.T) {
	r := newFlowRig(t)
	r.handoff = false
	r.takeWork = true
	r.issueTypeIDs = []string{"100"}
	r.upstream.transitionAssignee = &fieldMetadataFixture{}

	p, err := r.service.Plan(context.Background(), "issue.transition", []byte(`{"issue":"APP-1","transition_id":"31"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, supplied := p.Payload.Input["fields"]; supplied {
		t.Fatalf("caller input was rewritten: %#v", p.Payload.Input)
	}
	if !reflect.DeepEqual(p.Payload.Expected["assignee_before"], nil) ||
		!reflect.DeepEqual(p.Payload.Expected["derived_assignee"], map[string]any{"name": "automation.name"}) {
		t.Fatalf("derived ownership was not pinned: %#v", p.Payload.Expected)
	}
	r.apply(p)
	requests := r.requestsSince(0)
	var transition wireRequest
	for _, request := range requests {
		if request.method == http.MethodPost && strings.HasSuffix(request.path, "/transitions") {
			transition = request
		}
	}
	var payload map[string]any
	if transition.body == "" || json.Unmarshal([]byte(transition.body), &payload) != nil ||
		!reflect.DeepEqual(payload["fields"], map[string]any{"assignee": map[string]any{"name": "automation.name"}}) {
		t.Fatalf("transition payload = %s", transition.body)
	}
	evidence, err := r.service.Reconcile(context.Background(), p.Ref)
	if err != nil || evidence["status_matches"] != true || evidence["assignee_matches"] != true || evidence["matches"] != true {
		t.Fatalf("evidence=%#v err=%v", evidence, err)
	}
}

func TestTakeWorkOwnAssignmentDoesNotRequireOptionalScreenField(t *testing.T) {
	r := newFlowRig(t)
	r.handoff = false
	r.takeWork = true
	r.upstream.assignee = map[string]any{"key": "automation-owner", "name": "automation.name", "displayName": "Synthetic"}
	p, err := r.service.Plan(context.Background(), "issue.transition", []byte(`{"issue":"APP-1","transition_id":"31"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, derived := p.Payload.Expected["derived_assignee"]; derived {
		t.Fatalf("unchanged owner should not be resent: %#v", p.Payload.Expected)
	}
	r.apply(p)
	for _, request := range r.requestsSince(0) {
		if request.method == http.MethodPost && strings.HasSuffix(request.path, "/transitions") && strings.Contains(request.body, "assignee") {
			t.Fatalf("unchanged owner was sent: %s", request.body)
		}
	}
}

func TestTakeWorkRequiredAssigneeAndPreflightOwnershipChange(t *testing.T) {
	r := newFlowRig(t)
	r.handoff = false
	r.takeWork = true
	r.upstream.transitionAssignee = &fieldMetadataFixture{Required: true, AllowedValues: []any{map[string]any{"name": "automation.name"}}}
	r.upstream.assignee = map[string]any{"key": "automation-owner", "name": "automation.name"}
	p, err := r.service.Plan(context.Background(), "issue.transition", []byte(`{"issue":"APP-1","transition_id":"31"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Payload.Expected["derived_assignee"], map[string]any{"name": "automation.name"}) {
		t.Fatalf("required assignee was not derived: %#v", p.Payload.Expected)
	}
	r.upstream.mu.Lock()
	r.upstream.assignee = map[string]any{"key": "other", "name": "other.name"}
	r.upstream.mu.Unlock()
	_, err = r.service.Apply(context.Background(), p.Ref)
	requireCode(t, err, "PRECONDITION_FAILED")
	if recovery := domain.AsError(err).Recovery; recovery == nil || recovery["issue_key"] != "APP-1" || r.writeCount("transition") != 0 {
		t.Fatalf("missing ownership recovery or unexpected write: %#v", recovery)
	}
}

func TestLowReviewRequiresCurrentOwnerAndRejectsCallerAssignee(t *testing.T) {
	r := newFlowRig(t)
	r.handoff = false
	r.risk = "low"
	r.requireMergeRequestURL = true
	r.upstream.assignee = map[string]any{"key": "automation-owner", "name": "automation.name"}
	base := `{"issue":"APP-1","transition_id":"31","merge_request_url":"https://git.example/group/project/-/merge_requests/1"}`
	if _, err := r.service.Plan(context.Background(), "issue.transition", []byte(base)); err != nil {
		t.Fatal(err)
	}
	withAssignee := `{"issue":"APP-1","transition_id":"31","merge_request_url":"https://git.example/group/project/-/merge_requests/1","fields":{"assignee":{"name":"other.name"}}}`
	_, err := r.service.Plan(context.Background(), "issue.transition", []byte(withAssignee))
	requireCode(t, err, "PRECONDITION_FAILED")
	r.upstream.mu.Lock()
	r.upstream.assignee = nil
	r.upstream.mu.Unlock()
	_, err = r.service.Plan(context.Background(), "issue.transition", []byte(base))
	requireCode(t, err, "PRECONDITION_FAILED")
}

func TestTransitionIssueTypeScopeMismatchIsPolicyDenied(t *testing.T) {
	r := newFlowRig(t)
	r.handoff = false
	r.issueTypeIDs = []string{"200"}
	_, err := r.service.Plan(context.Background(), "issue.transition", []byte(`{"issue":"APP-1","transition_id":"31"}`))
	requireCode(t, err, "POLICY_DENIED")
}

type observationReader struct {
	jira
	read func(context.Context, string, string, url.Values, any, any) error
}

func (r observationReader) Read(ctx context.Context, op, id string, q url.Values, payload, out any) error {
	return r.read(ctx, op, id, q, payload, out)
}

func replaceAccess(r *flowRig, edit func(*access)) {
	previous := r.service.authority
	r.service.authority = func() (access, error) { a, err := previous(); edit(&a); return a, err }
}
func respond(out, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func TestQACommentDifference(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, want string
		ids        []string
	}{
		{"edited_old", "first_observed", []string{"12"}}, {"two_new", "multiple_matches", []string{"12", "13"}},
		{"author", "no_match", []string{}}, {"visibility", "no_match", []string{}}, {"missing", "no_match", []string{}},
		{"partial_before", "incomplete_baseline", []string{"12"}}, {"partial_after", "incomplete_read", []string{"12"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFlowRig(t)
			after := false
			replaceAccess(r, func(a *access) {
				original, _ := a.client()
				wrapped := observationReader{jira: original, read: func(ctx context.Context, op, id string, q url.Values, body, out any) error {
					if op != "comments" {
						return original.Read(ctx, op, id, q, body, out)
					}
					comment := func(id, body string) map[string]any {
						return map[string]any{"id": id, "body": body, "author": map[string]any{"key": "automation-owner"}}
					}
					comments := []map[string]any{comment("10", handoffBody), comment("11", "different")}
					if after {
						comments[1]["body"] = handoffBody
						if tc.name != "missing" {
							c := comment("12", handoffBody)
							switch tc.name {
							case "author":
								c["author"] = map[string]any{"key": "other"}
							case "visibility":
								c["visibility"] = map[string]any{"type": "role", "value": "qa"}
							}
							comments = append(comments, c)
							if tc.name == "two_new" {
								comments = append(comments, comment("13", handoffBody))
							}
						}
					}
					total := len(comments)
					if (!after && tc.name == "partial_before") || (after && tc.name == "partial_after") {
						total++
					}
					offset := 0
					if q.Get("startAt") != "" {
						offset = len(comments)
						comments = nil
						total++
					} // Moving total while fetching the next page.
					return respond(out, map[string]any{"startAt": offset, "total": total, "comments": comments})
				}}
				a.client = func() (jira, error) { return wrapped, nil }
			})
			p := r.planApprove("issue.transition", qaInput())
			r.apply(p)
			after = true
			evidence, err := r.service.Reconcile(ctx, p.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if evidence["comment_observation"] != tc.want || !reflect.DeepEqual(evidence["matching_comment_ids"], tc.ids) || evidence["authorship_verified"] != false {
				t.Fatalf("%#v", evidence)
			}
			if evidence["status_matches"] != true || evidence["matches"] != (tc.want == "first_observed") {
				t.Fatalf("status_matches=%v matches=%v observation=%s", evidence["status_matches"], evidence["matches"], tc.want)
			}
			_, unique := evidence["first_observed_comment_id"]
			if unique != (tc.want == "first_observed") {
				t.Fatalf("unique ID: %#v", evidence)
			}
		})
	}
}

func TestV2ApplicableRuleChange(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"comment_risk", "revoke_comment", "elsewhere"} {
		t.Run(mode, func(t *testing.T) {
			r := newFlowRig(t)
			r.risk = "medium"
			commentRules := map[string]string{"200": "low", "other": "low"}
			replaceAccess(r, func(a *access) {
				original := a.rule
				a.rule = func(project, op, from, edge, to string) (changeauth.Rule, error) {
					if op != "comment.add" {
						return original(project, op, from, edge, to)
					}
					if from != "" || edge != "" || to != "" {
						t.Fatal("wrong comment permission scope")
					}
					risk, ok := commentRules[project]
					if !ok {
						return changeauth.Rule{}, denied("comment permission revoked")
					}
					return changeauth.Rule{Risk: risk}, nil
				}
			})
			p := r.planApprove("issue.transition", qaInput())
			switch mode {
			case "elsewhere":
				commentRules["other"] = "medium"
			case "revoke_comment":
				delete(commentRules, "200")
			case "comment_risk":
				commentRules["200"] = "medium"
			}
			_, err := r.service.Apply(ctx, p.Ref)
			if mode == "elsewhere" {
				if err != nil || r.writeCount("transition") != 1 {
					t.Fatal(err)
				}
				return
			}
			requireCode(t, err, "POLICY_DENIED")
			if r.writeCount("transition") != 0 {
				t.Fatal("policy change allowed send")
			}
		})
	}
}

func TestV2HandoffRequiresCommentPermissionAtPlan(t *testing.T) {
	ctx := context.Background()
	r := newFlowRig(t) // Low-risk transition with handoff enabled.
	commentAllowed := false
	replaceAccess(r, func(a *access) {
		original := a.rule
		a.rule = func(project, op, from, edge, to string) (changeauth.Rule, error) {
			if op != "comment.add" {
				return original(project, op, from, edge, to)
			}
			if !commentAllowed {
				return changeauth.Rule{}, denied("comment permission missing")
			}
			return changeauth.Rule{Risk: "medium"}, nil
		}
	})
	_, err := r.service.Plan(ctx, "issue.transition", []byte(qaInput()))
	requireCode(t, err, "POLICY_DENIED")
	commentAllowed = true
	p, err := r.service.Plan(ctx, "issue.transition", []byte(qaInput()))
	if err != nil || p.Payload.Risk != "medium" {
		t.Fatalf("handoff risk: %v, err: %v", p.Payload.Risk, err)
	}
	_, err = r.service.Apply(ctx, p.Ref)
	requireCode(t, err, "POLICY_DENIED")
	if r.writeCount("transition") != 0 {
		t.Fatal("unsigned compound plan sent to Jira")
	}
}

func TestLegacyDispatchMatrix(t *testing.T) {
	ctx := context.Background()
	r := newFlowRig(t)
	old := r.legacyPlan("comment.add", `{"issue":"APP-1","format":"plain","body":"old"}`)
	if _, err := r.service.Show(ctx, old.Ref); err != nil {
		t.Fatal(err)
	}
	_, err := r.service.Apply(ctx, old.Ref)
	requireCode(t, err, "POLICY_DENIED")
	if _, err = r.service.Approve(ctx, old.Ref); err != nil {
		t.Fatal(err)
	}
	first := r.apply(old)
	again := r.apply(old)
	if !reflect.DeepEqual(first, again) || r.writeCount("comment") != 1 {
		t.Fatal("v1 receipt replay failed")
	}
	if _, err = r.service.Reconcile(ctx, old.Ref); err != nil {
		t.Fatal(err)
	}
	protected := r.legacyPlan("issue.update", `{"issue":"APP-1","fields":{"description":"old description"}}`)
	rec, _ := r.store.Change(ctx, protected.Ref, "flow")
	if err = r.store.ApproveChange(ctx, protected.Ref, "flow", rec.Plan, []byte("legacy-low")); err != nil {
		t.Fatal(err)
	}
	_, err = r.service.Apply(ctx, protected.Ref)
	requireCode(t, err, "POLICY_DENIED")
	r.risk = "medium"
	signed := r.legacyApproved("issue.update", `{"issue":"APP-1","fields":{"description":"new"}}`)
	r.apply(signed)
	if r.writeCount("update") != 1 {
		t.Fatal("v1 medium dispatch count")
	}
}

func TestReconcileEverySentField(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		got         map[string]any
		checks      map[string]string
	}{
		{"summary_wrong", `{"summary":"expected"}`, map[string]any{"summary": "other", "description": nil}, map[string]string{"summary": "mismatch"}},
		{"partial_match", `{"summary":"expected","description":null}`, map[string]any{"summary": "other", "description": nil}, map[string]string{"summary": "mismatch", "description": "match"}},
		{"absent", `{"description":null}`, map[string]any{}, map[string]string{"description": "absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFlowRig(t)
			replaceAccess(r, func(a *access) {
				original, _ := a.client()
				a.client = func() (jira, error) {
					return observationReader{jira: original, read: func(ctx context.Context, op, id string, q url.Values, b, out any) error {
						if op == "issue" && id == "10001" {
							return respond(out, map[string]any{"id": id, "fields": tc.got})
						}
						return original.Read(ctx, op, id, q, b, out)
					}}, nil
				}
			})
			p := r.planApprove("issue.update", `{"issue":"APP-1","fields":`+tc.input+`}`)
			evidence, err := r.service.Reconcile(context.Background(), p.Ref)
			if err != nil || evidence["matches"] != false || !reflect.DeepEqual(evidence["fields"], tc.checks) {
				t.Fatalf("evidence=%v err=%v", evidence, err)
			}
		})
	}
}

func TestQAResendingProtectedSummary(t *testing.T) {
	for _, changed := range []bool{false, true} {
		r := newFlowRig(t)
		r.upstream.requireSummary = true
		var in map[string]any
		json.Unmarshal([]byte(qaInput()), &in)
		in["fields"] = map[string]any{"summary": "old summary"}
		raw, _ := json.Marshal(in)
		ctx := context.Background()
		p, err := r.service.Plan(ctx, "issue.transition", raw)
		if err != nil || p.Payload.Risk != "medium" {
			t.Fatalf("risk=%s err=%v", p.Payload.Risk, err)
		}
		_, err = r.service.Apply(ctx, p.Ref)
		requireCode(t, err, "POLICY_DENIED")
		if _, err = r.service.Approve(ctx, p.Ref); err != nil {
			t.Fatal(err)
		}
		if changed {
			r.upstream.mu.Lock()
			r.upstream.summary = "third-party"
			r.upstream.mu.Unlock()
		}
		_, err = r.service.Apply(ctx, p.Ref)
		if changed {
			requireCode(t, err, "PRECONDITION_FAILED")
			if r.writeCount("transition") != 0 {
				t.Fatal("overwrote third-party summary")
			}
		} else if err != nil || r.writeCount("transition") != 1 || r.writeCount("comment") != 0 {
			t.Fatalf("compound apply: %v", err)
		}
	}
}

func TestScanCommentsPagination(t *testing.T) {
	for _, mode := range []string{"complete", "bad_offset", "budget"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			r := observationReader{read: func(ctx context.Context, op, id string, q url.Values, _ any, out any) error {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 15*time.Second || op != "comments" || id != "10001" || q.Get("maxResults") != "50" {
					t.Fatal("unbounded or incorrect read")
				}
				offset := calls
				calls++
				if offset > 0 && q.Get("startAt") != strconv.Itoa(offset) {
					t.Fatal(q)
				}
				total := 2
				if mode == "budget" {
					total = 100
				}
				start := offset
				if mode == "bad_offset" && offset == 1 {
					start = 0
				}
				return respond(out, map[string]any{"startAt": start, "total": total, "comments": []any{map[string]any{"id": strconv.Itoa(offset), "author": map[string]string{"name": "legacy"}, "body": "ok"}}})
			}}
			found := scanComments(context.Background(), r, "10001", map[string]any{"body": "ok"}, "name:legacy", map[string]bool{"0": true})
			switch mode {
			case "complete":
				if !found.Baseline.Complete || !reflect.DeepEqual(found.Matches, []string{"1"}) {
					t.Fatal(found)
				}
			case "bad_offset":
				if found.Baseline.Complete || found.Baseline.Reason != "pagination_changed_or_missing" {
					t.Fatal(found)
				}
			case "budget":
				if found.Baseline.Complete || calls != 20 || found.Baseline.Reason != "page_budget" {
					t.Fatal(found)
				}
			}
		})
	}
}
func TestExpiredDuringBaselineNeverClaims(t *testing.T) {
	r := newFlowRig(t)
	p := r.planApprove("issue.transition", qaInput())
	replaceAccess(r, func(a *access) {
		original, _ := a.client()
		a.client = func() (jira, error) {
			return observationReader{jira: original, read: func(ctx context.Context, op, id string, q url.Values, b, out any) error {
				err := original.Read(ctx, op, id, q, b, out)
				if op == "comments" {
					r.now = p.Payload.Expires
				}
				return err
			}}, nil
		}
	})
	_, err := r.service.Apply(context.Background(), p.Ref)
	requireCode(t, err, "PRECONDITION_FAILED")
	rec, err := r.store.Change(context.Background(), p.Ref, "flow")
	if err != nil || rec.State != "planned" || rec.Baseline != nil || r.writeCount("transition") != 0 {
		t.Fatalf("%s %v", rec.State, err)
	}
}
