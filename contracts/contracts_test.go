package contracts

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

func schema(t *testing.T, name string) *jsonschema.Resolved {
	t.Helper()
	b, err := Files.ReadFile(name + ".schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	r, err := s.Resolve(&jsonschema.ResolveOptions{
		BaseURI: "file:///" + name + ".schema.json",
		Loader: func(uri *url.URL) (*jsonschema.Schema, error) {
			// All contract references are siblings in the embedded schema directory.
			data, err := Files.ReadFile(filepath.Base(uri.Path))
			if err != nil {
				return nil, err
			}
			var other jsonschema.Schema
			if err := json.Unmarshal(data, &other); err != nil {
				return nil, err
			}
			return &other, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestExamplesMatchSchemas(t *testing.T) {
	cases := map[string]string{
		"issue-get.response.json": "response", "error.response.json": "response",
		"partial.response.json": "response", "spill.response.json": "response",
		"snapshot.manifest.json": "snapshot-manifest", "handoff.json": "handoff",
		"change.plan.json": "change-plan", "update.input.json": "update-input",
	}
	for file, name := range cases {
		t.Run(file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("..", "examples", file))
			if err != nil {
				t.Fatal(err)
			}
			var value any
			if err := json.Unmarshal(b, &value); err != nil {
				t.Fatal(err)
			}
			if err := schema(t, name).Validate(value); err != nil {
				t.Fatal(err)
			}
			if file == "issue-get.response.json" {
				if err := schema(t, "issue").Validate(value.(map[string]any)["data"]); err != nil {
					t.Fatal(err)
				}
			}
			if file == "partial.response.json" {
				if err := schema(t, "snapshot-manifest").Validate(value.(map[string]any)["data"]); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestEnvelopeRejectsFalseCompletenessAndLossySpill(t *testing.T) {
	s := schema(t, "response")
	for _, input := range []string{
		`{"schema_version":"jiractl.v1","command":"issue.get","status":"ok","data":{},"meta":{"source":"jira","profile":"default","complete":false,"delivery":"inline"}}`,
		`{"schema_version":"jiractl.v1","command":"issue.get","status":"partial","data":{},"meta":{"source":"jira","profile":"default","complete":true,"delivery":"inline"}}`,
		`{"schema_version":"jiractl.v1","command":"issue.get","status":"ok","data":{},"meta":{"source":"jira","profile":"default","complete":true,"delivery":"artifact"}}`,
	} {
		var v any
		if err := json.Unmarshal([]byte(input), &v); err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(v); err == nil {
			t.Fatalf("accepted invalid envelope: %s", input)
		}
	}
}

func TestReadOnlyRegistry(t *testing.T) {
	b, err := Files.ReadFile("commands.json")
	if err != nil {
		t.Fatal(err)
	}
	var registry struct {
		Commands []struct{ ID, Stage, Semantics string }
	}
	if err := json.Unmarshal(b, &registry); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	count := 0
	for _, cmd := range registry.Commands {
		if seen[cmd.ID] {
			t.Fatalf("duplicate %s", cmd.ID)
		}
		seen[cmd.ID] = true
		if cmd.Stage == "v0.1" {
			count++
			switch cmd.Semantics {
			case "read", "local", "local_write":
			default:
				t.Fatalf("unsafe v0.1 command %s", cmd.ID)
			}
		}
	}
	if count != 15 {
		t.Fatalf("unexpected v0.1 count: %d", count)
	}
}

func TestFirstWriteSlice(t *testing.T) {
	update := schema(t, "update-input")
	for _, tc := range []struct {
		fields map[string]any
		valid  bool
	}{
		{map[string]any{"description": "новое описание"}, true},
		{map[string]any{"description": nil}, true},
		{map[string]any{}, false},
		{map[string]any{"summary": "другой заголовок"}, true},
		{map[string]any{"description": nil, "assignee": nil}, false},
		{map[string]any{"description": 42.0}, false},
	} {
		err := update.Validate(map[string]any{"issue": "APP-421", "fields": tc.fields})
		if (err == nil) != tc.valid {
			t.Errorf("fields=%v: valid=%t, got %v", tc.fields, tc.valid, err)
		}
	}

	data, err := Files.ReadFile("commands.json")
	if err != nil {
		t.Fatal(err)
	}
	var registry struct {
		Commands []struct {
			ID, Syntax, Stage, Semantics string
			Options                      []string
		}
	}
	if err := json.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	required := map[string]string{"change.approve": "local_write", "change.apply": "jira_write"}
	for _, cmd := range registry.Commands {
		semantics, ok := required[cmd.ID]
		if !ok {
			continue
		}
		if cmd.Stage != "v0.2" || cmd.Semantics != semantics || len(cmd.Options) != 0 {
			t.Errorf("unexpected approval interface: %+v", cmd)
		}
		delete(required, cmd.ID)
	}
	if len(required) > 0 {
		t.Fatalf("missing commands: %v", required)
	}
}

func TestPlanRequiresMatchingOperationInput(t *testing.T) {
	s := schema(t, "change-plan")
	data, err := os.ReadFile(filepath.Join("..", "examples", "change.plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	payload := plan["payload"].(map[string]any)
	comment := map[string]any{"issue": "APP-421", "body": "Готово", "format": "jira-wiki"}
	transition := map[string]any{"issue": "APP-421", "transition_id": "synthetic-transition"}
	review := map[string]any{"issue": "APP-421", "transition_id": "synthetic-review", "merge_request_url": "https://git.example.invalid/team/project/-/merge_requests/42"}
	for _, tc := range []struct {
		op    string
		input any
		valid bool
	}{
		{"comment.add", comment, true},
		{"issue.transition", transition, true},
		{"issue.transition", review, true},
		{"issue.transition", map[string]any{"issue": "APP-421", "transition_id": "synthetic-review", "merge_request_url": "https://git.example.invalid/team/project"}, false},
		{"comment.add", review, false},
		{"issue.update", payload["input"], true},
		{"issue.update", comment, false},
		{"comment.add", transition, false},
		{"issue.transition", comment, false},
		{"issue.create", comment, false},
	} {
		payload["operation"], payload["input"] = tc.op, tc.input
		if err := s.Validate(plan); (err == nil) != tc.valid {
			t.Errorf("%s with %v: valid=%t, got %v", tc.op, tc.input, tc.valid, err)
		}
	}
}

func TestV2PlanRequiresHandoffRules(t *testing.T) {
	s := schema(t, "change-plan")
	data, err := os.ReadFile(filepath.Join("..", "examples", "change.plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	p := plan["payload"].(map[string]any)
	p["schema_version"] = "jiractl.plan.v2"
	p["operation"] = "issue.transition"
	p["expected_state"] = map[string]any{"issue_id": "10421", "from_status_id": "10", "to_status_id": "20"}
	p["input"] = map[string]any{
		"issue": "APP-421", "transition_id": "31",
		"handoff": map[string]any{
			"environment": "stage", "version": "1", "deployment_url": "https://example.invalid/release",
			"comment": map[string]any{"format": "plain", "body": "Стенд: stage\nВерсия: 1\nВыкладка: https://example.invalid/release"},
		},
	}
	p["rules"] = []any{
		map[string]any{"operation": "issue.transition", "from_status_id": "10", "transition_id": "31", "to_status_id": "20", "risk": "medium", "handoff": true, "require_merge_request_url": false},
		map[string]any{"operation": "comment.add", "from_status_id": "", "transition_id": "", "to_status_id": "", "risk": "low", "handoff": false, "require_merge_request_url": false},
	}
	if err := s.Validate(plan); err != nil {
		t.Fatal(err)
	}
	t.Run("v3", func(t *testing.T) {
		rule := p["rules"].([]any)[0].(map[string]any)
		rule["handoff_mode"] = "comment_first"
		p["steps"] = []any{"comment.add", "issue.transition"}
		if s.Validate(plan) == nil {
			t.Fatal("accepted v3 steps under v2")
		}
		p["schema_version"] = "jiractl.plan.v3"
		p["risk"] = "medium"
		if err := s.Validate(plan); err != nil {
			t.Fatal(err)
		}
		p["steps"] = []any{"issue.transition"}
		if s.Validate(plan) == nil {
			t.Fatal("accepted unsigned source for transition-only steps")
		}
		p["resume"] = map[string]any{"plan_ref": "p_0123456789abcdef0123456789abcdef", "comment_id": "123"}
		if err := s.Validate(plan); err != nil {
			t.Fatal(err)
		}
		p["risk"] = "low"
		if s.Validate(plan) == nil {
			t.Fatal("accepted low v3")
		}
	})
	delete(p, "steps")
	delete(p, "resume")
	p["schema_version"] = "jiractl.plan.v2"
	delete(p, "rules")
	if err := s.Validate(plan); err == nil {
		t.Fatal("accepted v2 plan without rules")
	}
}
