package change

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"testing"

	"github.com/avitamin/go-jiractl/internal/changeauth"
	"github.com/avitamin/go-jiractl/internal/domain"
)

func useCommentFirst(r *flowRig) {
	r.risk = "medium"
	r.upstream.assignee = map[string]any{"key": r.upstream.principal, "name": r.upstream.principalName}
	replaceAccess(r, func(a *access) {
		orig := a.rule
		a.rule = func(project, op, from, id, to string) (changeauth.Rule, error) {
			rule, err := orig(project, op, from, id, to)
			if op == "issue.transition" {
				rule.HandoffMode = commentFirst
			}
			return rule, err
		}
	})
}

func afterComment(r *flowRig, fn func()) {
	r.service.authority = recoveryAuthority(r.service.authority, func(next jira) jira {
		return &recoveryJira{jira: next, send: func(ctx context.Context, op, id string, input map[string]any) (map[string]any, error) {
			result, err := next.SendChange(ctx, op, id, input)
			if op == "comment.add" && err == nil {
				fn()
			}
			return result, err
		}}
	})
}

func TestCommentFirstResumeWithSavedID(t *testing.T) {
	ctx := context.Background()
	r := newFlowRig(t)
	useCommentFirst(r)
	original := r.service.authority
	p := r.planApprove("issue.transition", qaInput())
	if _, err := r.service.Resume(ctx, p.Ref); err == nil {
		t.Fatal("resumed without a published comment")
	}
	afterComment(r, func() { r.now = p.Payload.Expires })
	if _, err := r.service.Apply(ctx, p.Ref); err == nil {
		t.Fatal("expired plan sent transition")
	}
	_, svc := reopenRecoveryService(t, r, original)
	rec, err := r.store.Change(ctx, p.Ref, "flow")
	if err != nil || rec.Step != "comment_saved" || rec.CommentID != "500" || recoveryTransitionPOSTs(r) != 0 {
		t.Fatalf("comment not saved: %s %s %v", rec.Step, rec.CommentID, err)
	}
	resumed, err := svc.Resume(ctx, p.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Payload.Resume.CommentID != "500" || !slices.Equal(resumed.Payload.Steps, []string{"issue.transition"}) || resumed.Digest == p.Digest {
		t.Fatal("missing transition-only signed scope")
	}
	if _, err = svc.Resume(ctx, p.Ref); err == nil {
		t.Fatal("resumed twice")
	}
	if _, err = svc.Apply(ctx, resumed.Ref); err == nil {
		t.Fatal("inherited approval")
	}
	if _, err = svc.Approve(ctx, resumed.Ref); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Apply(ctx, resumed.Ref); err != nil {
		t.Fatal(err)
	}
	r.upstream.mu.Lock()
	r.upstream.assignee = map[string]any{"key": "qa-tester"}
	r.upstream.mu.Unlock()
	ev, err := svc.Reconcile(ctx, resumed.Ref)
	if err != nil || ev["matches"] != true || ev["comment_verified"] != true || r.writeCount("comment") != 1 || recoveryTransitionPOSTs(r) != 1 {
		t.Fatalf("resume: %#v %v", ev, err)
	}
}

func TestCommentFirstInterruptedBeforeTransition(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"restart", "removed", "edited", "assignment", "policy", "status", "transition_rejected", "comment_unknown", "transition_unknown", "comment_rejected"} {
		t.Run(mode, func(t *testing.T) {
			r := newFlowRig(t)
			useCommentFirst(r)
			original := r.service.authority
			p := r.planApprove("issue.transition", qaInput())
			afterComment(r, func() {
				r.upstream.mu.Lock()
				defer r.upstream.mu.Unlock()
				switch mode {
				case "restart", "policy":
					r.denyRule = true
				case "removed":
					delete(r.upstream.comments, "500")
				case "edited":
					r.upstream.comments["500"] = "changed"
				case "assignment":
					r.upstream.assignee = map[string]any{"key": "other"}
				case "status":
					r.upstream.statusID = "20"
				case "transition_rejected":
					r.upstream.rejectTransition = true
				}
			})
			r.upstream.dropCommentResponse = mode == "comment_unknown"
			if mode == "transition_unknown" || mode == "comment_rejected" {
				r.service.authority = recoveryAuthority(r.service.authority, func(next jira) jira {
					return &recoveryJira{jira: next, send: func(ctx context.Context, op, id string, input map[string]any) (map[string]any, error) {
						if mode == "comment_rejected" {
							return nil, domain.Failure("FORBIDDEN", "comment denied", 4)
						}
						result, err := next.SendChange(ctx, op, id, input)
						if op == "issue.transition" && err == nil {
							return nil, uncertain(p.Ref)
						}
						return result, err
					}}
				})
			}
			if _, err := r.service.Apply(ctx, p.Ref); err == nil {
				t.Fatal("unexpected successful apply")
			}
			if mode == "restart" {
				r.denyRule = false
			}
			_, svc := reopenRecoveryService(t, r, original)
			_, err := svc.Apply(ctx, p.Ref)
			if (err == nil) != (mode == "restart") {
				t.Fatalf("restart error: %v", err)
			}
			if mode == "transition_unknown" || mode == "comment_unknown" {
				if domain.AsError(err).Exit != 10 {
					t.Fatalf("not unknown: %v", err)
				}
				r.now = p.Payload.Expires
				if _, err := svc.Resume(ctx, p.Ref); err == nil {
					t.Fatal("resumed unknown outcome")
				}
				ev, err := svc.Reconcile(ctx, p.Ref)
				if err != nil || ev["matches"] != false {
					t.Fatalf("uncertain verdict: %#v, %v", ev, err)
				}
			}
			wantComments, wantTransitions := 1, 0
			if mode == "restart" || mode == "transition_unknown" || mode == "transition_rejected" {
				wantTransitions = 1
			}
			if mode == "comment_rejected" {
				wantComments = 0
			}
			if r.writeCount("comment") != wantComments || recoveryTransitionPOSTs(r) != wantTransitions {
				t.Fatalf("writes comment=%d transition=%d", r.writeCount("comment"), recoveryTransitionPOSTs(r))
			}
		})
	}
}

func TestCommentFirstGuards(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"incomplete", "mode_changed", "mandatory", "unsigned", "reverse_mode"} {
		t.Run(mode, func(t *testing.T) {
			r := newFlowRig(t)
			r.risk = "medium"
			base := r.service.authority
			if mode != "reverse_mode" {
				useCommentFirst(r)
			}
			if mode == "mandatory" {
				err := constrainTransition(map[string]any{}, map[string]any{"comment_required_on_screen": true}, changeauth.Rule{HandoffMode: commentFirst})
				if err == nil {
					t.Fatal("accepted required comment")
				}
				return
			}
			p, err := r.service.Plan(ctx, "issue.transition", []byte(qaInput()))
			if err != nil {
				t.Fatal(err)
			}
			if mode != "unsigned" {
				if _, err = r.service.Approve(ctx, p.Ref); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "mode_changed":
				r.service.authority = base
			case "reverse_mode":
				useCommentFirst(r)
			case "incomplete":
				r.service.authority = recoveryAuthority(r.service.authority, func(next jira) jira {
					return &recoveryJira{jira: next, read: func(ctx context.Context, op, id string, q url.Values, body, out any) error {
						if op == "comments" {
							return json.Unmarshal([]byte(`{"total":1,"startAt":0,"comments":[]}`), out)
						}
						return next.Read(ctx, op, id, q, body, out)
					}}
				})
			}
			if _, err = r.service.Apply(ctx, p.Ref); err == nil || r.writeCount("comment") != 0 || recoveryTransitionPOSTs(r) != 0 {
				t.Fatal("unsafe dispatch")
			}
		})
	}
}

func TestCommentFirstConcurrentApply(t *testing.T) {
	r := newFlowRig(t)
	useCommentFirst(r)
	p := r.planApprove("issue.transition", qaInput())
	r.upstream.gateApplyIssueReads = true
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := r.service.Apply(context.Background(), p.Ref); results <- err }()
	}
	a, b := <-results, <-results
	if a != nil && b != nil {
		t.Fatalf("both failed: %v, %v", a, b)
	}
	if r.writeCount("comment") != 1 || recoveryTransitionPOSTs(r) != 1 {
		t.Fatal("duplicate dispatch")
	}
}
