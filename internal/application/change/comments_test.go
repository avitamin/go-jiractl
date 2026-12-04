package change

import (
	"context"
	"net/url"
	"reflect"
	"testing"
)

func TestScanCommentsKeepsKnownMatchButCannotClaimCompletenessWithUnknownAuthor(t *testing.T) {
	reader := observationReader{read: func(_ context.Context, operation, id string, _ url.Values, _ any, out any) error {
		if operation != "comments" || id != "10001" {
			t.Fatalf("unexpected read %s %s", operation, id)
		}
		return respond(out, map[string]any{
			"startAt": 0,
			"total":   2,
			"comments": []any{
				map[string]any{"id": "12", "author": map[string]any{"name": "alice"}, "body": "ready"},
				map[string]any{"id": "13", "author": map[string]any{}, "body": "ready"},
			},
		})
	}}

	scan := scanComments(context.Background(), reader, "10001", map[string]any{"body": "ready"}, "name:alice", nil)
	if scan.Baseline.Complete || scan.Baseline.Reason != "comment_author_missing" {
		t.Fatalf("baseline = %#v", scan.Baseline)
	}
	if !reflect.DeepEqual(scan.Matches, []string{"12"}) || !scan.AuthorIncomplete {
		t.Fatalf("scan = %#v", scan)
	}
}

func TestScanCommentsUsesPrincipalNamespaceWhenAuthorHasKeyAndName(t *testing.T) {
	reader := observationReader{read: func(_ context.Context, _ string, _ string, _ url.Values, _ any, out any) error {
		return respond(out, map[string]any{
			"startAt": 0,
			"total":   1,
			"comments": []any{
				map[string]any{"id": "12", "author": map[string]any{"key": "account-7", "name": "alice"}, "body": "ready"},
			},
		})
	}}

	for _, tc := range []struct {
		principal string
		want      []string
	}{
		{principal: "name:alice", want: []string{"12"}},
		{principal: "key:account-7", want: []string{"12"}},
		{principal: "name:bob", want: []string{}},
		{principal: "key:account-8", want: []string{}},
	} {
		t.Run(tc.principal, func(t *testing.T) {
			scan := scanComments(context.Background(), reader, "10001", map[string]any{"body": "ready"}, tc.principal, nil)
			if !scan.Baseline.Complete || scan.Baseline.Reason != "" || !reflect.DeepEqual(scan.Matches, tc.want) || scan.AuthorIncomplete {
				t.Fatalf("scan = %#v", scan)
			}
		})
	}
}

func TestReconcileDoesNotClaimUniqueCommentWhenAuthorIsIncomplete(t *testing.T) {
	r := newFlowRig(t)
	afterApply := false
	replaceAccess(r, func(a *access) {
		original, _ := a.client()
		wrapped := observationReader{jira: original, read: func(ctx context.Context, operation, id string, query url.Values, body, out any) error {
			if operation != "comments" {
				return original.Read(ctx, operation, id, query, body, out)
			}
			comments := []any{}
			if afterApply {
				comments = []any{
					map[string]any{"id": "12", "author": map[string]any{"key": "automation-owner"}, "body": handoffBody},
					map[string]any{"id": "13", "author": map[string]any{}, "body": handoffBody},
				}
			}
			return respond(out, map[string]any{"startAt": 0, "total": len(comments), "comments": comments})
		}}
		a.client = func() (jira, error) { return wrapped, nil }
	})

	plan := r.planApprove("issue.transition", qaInput())
	r.apply(plan)
	afterApply = true
	evidence, err := r.service.Reconcile(context.Background(), plan.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if evidence["comment_observation"] != "incomplete_read" || evidence["complete"] != false || evidence["scan_reason"] != "comment_author_missing" {
		t.Fatalf("evidence = %#v", evidence)
	}
	if !reflect.DeepEqual(evidence["matching_comment_ids"], []string{"12"}) {
		t.Fatalf("known matches = %#v", evidence["matching_comment_ids"])
	}
	if _, exists := evidence["first_observed_comment_id"]; exists {
		t.Fatalf("unexpected unique ID: %#v", evidence)
	}
}
