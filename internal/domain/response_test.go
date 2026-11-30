package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestIssuePreservesNullAbsentAndNumbers(t *testing.T) {
	const source = `{"id":"1","key":"APP-1","assignee":null,"custom_fields":{"customfield_1":9007199254740993}}`
	var issue Issue
	if err := json.Unmarshal([]byte(source), &issue); err != nil {
		t.Fatal(err)
	}
	if _, ok := issue["description"]; ok {
		t.Fatal("unrequested field added")
	}
	if string(issue["assignee"]) != "null" {
		t.Fatal("lost null")
	}
	encoded, err := json.Marshal(issue)
	if err != nil || !strings.Contains(string(encoded), "9007199254740993") {
		t.Fatalf("lost number: %s, %v", encoded, err)
	}
}

func TestUnknownErrorDoesNotExposeSecret(t *testing.T) {
	r := ErrorResponse("cli", "default", errors.New("secret-canary"))
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "secret-canary") || r.Error.Exit != 70 || r.Meta.Complete {
		t.Fatal(string(b))
	}
}
