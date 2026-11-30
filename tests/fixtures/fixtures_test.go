package fixtures

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestIssuesDeterministicAndCount(t *testing.T) {
	a, b := Issues(6), Issues(6)
	if len(a) != 6 || !reflect.DeepEqual(a, b) {
		t.Fatalf("corpus is not deterministic or has wrong count")
	}
	if got := Issues(0); len(got) != 0 {
		t.Fatalf("Issues(0) = %d records", len(got))
	}
	if got := Issues(-1); len(got) != 0 {
		t.Fatalf("Issues(-1) = %d records", len(got))
	}
}

func TestIssuesExceptionalFacts(t *testing.T) {
	issue := Issues(3)[0]
	fields := issue["fields"].(map[string]any)
	if fields["assignee"] != nil {
		t.Fatal("expected a null assignee")
	}
	description := fields["description"].(map[string]any)["text"].(string)
	if !strings.Contains(description, "🙂") || len([]rune(description)) < 1000 {
		t.Fatal("expected long multibyte description")
	}
	if got, ok := fields["customfield_10001"].(json.Number); !ok || got.String() != "90071992547409931234567890" {
		t.Fatalf("unexpected oversized custom field: %#v", fields["customfield_10001"])
	}
	if len(fields["issuelinks"].([]any)) != 1 || len(fields["attachment"].([]any)) != 1 {
		t.Fatal("missing link or attachment metadata")
	}
}

func TestCommentsDeterministicAndCount(t *testing.T) {
	if !reflect.DeepEqual(Comments("SYN-7", 2), Comments("SYN-7", 2)) {
		t.Fatal("comments are not deterministic")
	}
	if len(Comments("SYN-7", 0)) != 0 {
		t.Fatal("Comments(0) is not empty")
	}
}
