package change

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestCanonicalPlanDigestMatchesPublishedExample(t *testing.T) {
	data, err := os.ReadFile("../../../examples/change.plan.json")
	if err != nil {
		t.Fatal(err)
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	digest, err := p.hash()
	if err != nil || digest != p.Digest {
		t.Fatalf("digest=%s err=%v; expected %s", digest, err, p.Digest)
	}
	value := map[string]any{"z": "<>&\u2028\u2029🌐\x00\n", "a": json.Number("9007199254740999")}
	got, err := canonical(value)
	want := `{"a":9007199254740999,"z":"<>&` + "\u2028\u2029" + `🌐\u0000\n"}`
	if err != nil || string(got) != want {
		t.Fatalf("canonical encoding: %q, %v", got, err)
	}
}

func TestPlanRejectsAmbiguousJSONAndPreservesText(t *testing.T) {
	for _, bad := range []string{
		`{"issue":"A","issue":"B","fields":{"description":null}}`,
		`{"issue":"A","fields":{"description":null,"description":"text"}}`,
		`{"issue":"A","fields":{"description":"\uD834"}}`,
		`{"issue":"A","fields":{"description":"\uDD1E"}}`,
		`{"issue":"A","fields":{"description":null}} {}`,
		`{"issue":"A","fields":{"assignee":"hidden extra change","description":null}}`,
		`{"issue":"A","fields":{"description":42}}`,
	} {
		if _, err := ParseInput("issue.update", []byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	input, err := ParseInput("issue.update", []byte(`{"issue":"A","fields":{"description":"\uD834\uDD1E \\ud800  \n"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := input["fields"].(map[string]any)["description"]; got != "𝄞 \\ud800  \n" {
		t.Fatalf("text changed: %q", got)
	}
}

func TestApprovalPreviewIncludesActualOldAndNewText(t *testing.T) {
	p := Plan{Payload: Payload{Operation: "issue.update", Expected: map[string]any{"description": "first\nremove me"},
		Input: map[string]any{"fields": map[string]any{"description": "first\nadded"}}}}
	preview, err := p.preview()
	if err != nil || !bytes.Contains(preview, []byte(`- "remove me"`)) || !bytes.Contains(preview, []byte(`+ "added"`)) {
		t.Fatalf("unexpected preview: %q, %v", preview, err)
	}
}

func TestSignedReviewMessageBindsTheMergeRequestURL(t *testing.T) {
	const mr = "https://git.example.invalid/team/project/-/merge_requests/1"
	p := Plan{Ref: "review", Payload: Payload{Operation: "issue.transition", Risk: "medium",
		Input: map[string]any{"issue": "APP-1", "transition_id": "31", "merge_request_url": mr}}}
	var err error
	p.Digest, err = p.hash()
	if err != nil {
		t.Fatal(err)
	}
	message := p.message()
	preview, err := p.preview()
	if err != nil || !bytes.Contains(preview, []byte(`GitLab merge request reported by agent: "`+mr+`"`)) {
		t.Fatalf("missing MR evidence: %s, %v", preview, err)
	}
	p.Payload.Input["merge_request_url"] = "https://git.example.invalid/team/project/-/merge_requests/2"
	p.Digest, err = p.hash()
	if err != nil || bytes.Equal(message, p.message()) {
		t.Fatalf("changing the MR did not change the signed message: %v", err)
	}
}

func TestTransitionReviewShowsExactEdgeFieldsAndPublishedComment(t *testing.T) {
	p := Plan{Payload: Payload{Operation: "issue.transition", Input: map[string]any{
		"transition_id": "31", "fields": map[string]any{"resolution": map[string]any{"id": "6"}},
		"handoff": map[string]any{"environment": "qa", "version": "v5", "deployment_url": "https://deploy.example.invalid/5"},
	}, Expected: map[string]any{
		"from_status_name": "Open", "from_status_id": "1", "to_status_name": "Review", "to_status_id": "2",
		"transition_name": "Submit", "comment_id": "71", "comment_body": "First line\nSecond line",
	}}}
	preview, err := p.preview()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`From "Open" ("1") via "Submit" ("31") to "Review" ("2")`,
		"Required fields:\n", `"id": "6"`, `environment "qa", version "v5", URL "https://deploy.example.invalid/5"`,
		"Published Jira comment \"71\" checked by jiractl:\n  \"First line\"\n  \"Second line\"",
	} {
		if !bytes.Contains(preview, []byte(want)) {
			t.Errorf("missing %q in preview", want)
		}
	}
}

func TestV2InputBoundaries(t *testing.T) {
	for _, valid := range []string{`{"issue":"A","fields":{"summary":"same"}}`, `{"issue":"A","fields":{"summary":"same","description":null}}`} {
		if _, err := ParseInput("issue.update", []byte(valid)); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{`{"issue":"A","fields":{}}`, `{"issue":"A","fields":{"summary":""}}`, `{"issue":"A","fields":{"summary":null}}`} {
		if _, err := ParseInput("issue.update", []byte(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	qa, err := ParseInput("issue.transition", []byte(qaInput()))
	if err != nil {
		t.Fatal(err)
	}
	qa["handoff"].(map[string]any)["comment_id"] = "11"
	raw, _ := json.Marshal(qa)
	if _, err = ParseInput("issue.transition", raw); err == nil {
		t.Fatal("accepted mixed v1/v2 handoff")
	}
	delete(qa["handoff"].(map[string]any), "comment_id")
	qa["update"] = map[string]any{}
	raw, _ = json.Marshal(qa)
	if _, err = ParseInput("issue.transition", raw); err == nil {
		t.Fatal("accepted raw update")
	}
}

func TestProtectedTransitionSignatureBindsPreviousValue(t *testing.T) {
	p := Plan{Ref: "example", Payload: Payload{Version: planV2, Operation: "issue.transition", Risk: "medium", Input: map[string]any{"fields": map[string]any{"summary": "unchanged", "description": nil}}, Expected: map[string]any{"summary": "unchanged", "description": "previous"}}}
	raw, err := p.preview()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- summary:\n- \"unchanged\"", "+ summary:\n+ \"unchanged\"", "- description:\n- \"previous\"", "+ description:\n+ null"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Error(want)
		}
	}
	digest, _ := p.hash()
	p.Payload.Expected["summary"] = "earlier"
	altered, _ := p.hash()
	if altered == digest {
		t.Fatal("previous summary not bound")
	}
}
