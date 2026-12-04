// Package application implements command workflows independently of Cobra.
package application

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

type Reader interface {
	Read(context.Context, string, string, url.Values, any, any) error
}

type Session struct {
	Client    Reader
	Store     *store.Store
	Namespace domain.Namespace
	OpenStore func() (*store.Store, error)
}

// RequireStore opens persistence only for workflows that actually use it.
// Call before starting concurrent capture workers; it is invocation-local.
func (s *Session) RequireStore() error {
	if s.Store != nil {
		return nil
	}
	if s.OpenStore == nil {
		return domain.Failure("STORAGE_ERROR", "artifact store is unavailable", 11)
	}
	var err error
	s.Store, err = s.OpenStore()
	return err
}

var brief = []string{"summary", "status", "assignee", "updated"}
var analysis = []string{"summary", "status", "assignee", "updated", "description", "issue_type", "priority", "labels", "components", "fix_versions", "links"}
var sourceNames = map[string]string{"issue_type": "issuetype", "fix_versions": "fixVersions", "links": "issuelinks"}

func Fields(preset, csv string) ([]string, error) {
	if csv == "" {
		switch preset {
		case "", "brief":
			return slices.Clone(brief), nil
		case "analysis":
			return slices.Clone(analysis), nil
		default:
			return nil, domain.Failure("VALIDATION_FAILED", "unknown preset", 2)
		}
	}
	fields := []string{}
	for _, field := range strings.Split(csv, ",") {
		if field == "id" || field == "key" {
			continue
		}
		valid := slices.Contains(analysis, field)
		if strings.HasPrefix(field, "custom_fields.customfield_") {
			_, err := strconv.ParseUint(strings.TrimPrefix(field, "custom_fields.customfield_"), 10, 64)
			valid = err == nil
		}
		if !valid {
			return nil, domain.Failure("VALIDATION_FAILED", "unknown normalized field", 2)
		}
		if !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	return fields, nil
}

func sourceFields(fields []string) string {
	if len(fields) == 0 {
		return "id,key"
	}
	result := []string{}
	for _, f := range fields {
		if name, ok := sourceNames[f]; ok {
			result = append(result, name)
		} else {
			result = append(result, strings.TrimPrefix(f, "custom_fields."))
		}
	}
	return strings.Join(result, ",")
}

type sourceIssue struct {
	ID     string                     `json:"id"`
	Key    string                     `json:"key"`
	Fields map[string]json.RawMessage `json:"fields"`
}

func raw(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

func normalize(src sourceIssue, fields []string) (domain.Issue, map[string]string, error) {
	if src.ID == "" || src.Key == "" {
		return nil, nil, domain.Failure("TRANSPORT_FAILED", "issue response has no identity", 8)
	}
	issue := domain.Issue{"id": raw(src.ID), "key": raw(src.Key)}
	states := map[string]string{}
	custom := map[string]json.RawMessage{}
	for _, f := range fields {
		name := f
		if n, ok := sourceNames[f]; ok {
			name = n
		}
		name = strings.TrimPrefix(name, "custom_fields.")
		value, ok := src.Fields[name]
		if !ok {
			states[f] = "unknown"
			continue
		}
		if strings.HasPrefix(f, "custom_fields.") {
			custom[name] = value
			continue
		}
		if string(value) != "null" {
			switch f {
			case "description":
				var text string
				if json.Unmarshal(value, &text) != nil {
					return nil, nil, domain.Failure("UNSUPPORTED_CAPABILITY", "unsupported description representation", 6)
				}
				value = raw(map[string]string{"format": "unknown", "text": text})
			case "status", "assignee":
				var source map[string]json.RawMessage
				if json.Unmarshal(value, &source) != nil {
					return nil, nil, domain.Failure("TRANSPORT_FAILED", "invalid identity field", 8)
				}
				keys := []string{"id", "name"}
				if f == "assignee" {
					keys = []string{"name", "key"}
				}
				selected := map[string]json.RawMessage{}
				for _, key := range keys {
					if v, ok := source[key]; ok {
						selected[key] = v
					}
				}
				value = raw(selected)
			case "links":
				var err error
				value, err = normalizeLinks(value)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		issue[f] = value
	}
	if len(custom) > 0 {
		issue["custom_fields"] = raw(custom)
	}
	return issue, states, nil
}

func (s *Session) Identity(ctx context.Context) error {
	var user struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	if err := s.Client.Read(ctx, "myself", "", nil, nil, &user); err != nil {
		return err
	}
	if user.Key != "" {
		s.Namespace.Principal = "key:" + user.Key
	} else if user.Name != "" {
		s.Namespace.Principal = "name:" + user.Name
	} else {
		return domain.Failure("PRECONDITION_FAILED", "principal is unavailable", 7)
	}
	return nil
}

func (s *Session) result(command string, data any) domain.Response {
	r := domain.Success(command, s.Namespace.Profile, "jira", data)
	r.Meta.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return r
}

func partial(r *domain.Response) {
	r.Status = "partial"
	r.Meta.Complete = false
	r.Error = domain.Failure("PARTIAL_RESULT", "requested data is incomplete", 9)
}

func (s *Session) Get(ctx context.Context, id string, fields []string) (domain.Response, error) {
	var src sourceIssue
	if err := s.Client.Read(ctx, "issue", id, url.Values{"fields": {sourceFields(fields)}}, nil, &src); err != nil {
		return domain.Response{}, err
	}
	issue, states, err := normalize(src, fields)
	if err != nil {
		return domain.Response{}, err
	}
	r := s.result("issue.get", issue)
	r.Meta.FieldStates = states
	if len(states) > 0 {
		partial(&r)
	}
	return r, nil
}

type searchCursor struct {
	Kind   string
	JQL    string
	Fields []string
	Limit  int
	Offset int
}

var cursorRefPattern = regexp.MustCompile(`^c_[0-9a-f]{32}$`)

func validCursorRef(ref string) bool { return cursorRefPattern.MatchString(ref) }

func validSearchCursor(c searchCursor) bool {
	if c.Kind != "search" || strings.TrimSpace(c.JQL) == "" || c.Offset < 0 || c.Limit < 1 || c.Limit > 100 || len(c.Fields) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, field := range c.Fields {
		parsed, err := Fields("", field)
		if err != nil || len(parsed) != 1 || parsed[0] != field || seen[field] {
			return false
		}
		seen[field] = true
	}
	return true
}

func (s *Session) Search(ctx context.Context, jql string, fields []string, limit int, cursor string) (domain.Response, error) {
	c := searchCursor{Kind: "search", JQL: jql, Fields: fields, Limit: limit}
	if cursor != "" {
		if !validCursorRef(cursor) {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "search cursor mismatch", 11)
		}
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		c = searchCursor{}
		if err := s.Store.Load(ctx, cursor, s.Namespace, &c); err != nil {
			return domain.Response{}, err
		}
		if !validSearchCursor(c) {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "search cursor mismatch", 11)
		}
	}
	var page struct {
		Issues     []sourceIssue `json:"issues"`
		Total      *int          `json:"total"`
		StartAt    *int          `json:"startAt"`
		MaxResults *int          `json:"maxResults"`
	}
	body := map[string]any{"jql": c.JQL, "fields": strings.Split(sourceFields(c.Fields), ","), "startAt": c.Offset, "maxResults": c.Limit}
	if err := s.Client.Read(ctx, "search", "", nil, body, &page); err != nil {
		return domain.Response{}, err
	}
	if len(page.Issues) > c.Limit || (page.StartAt != nil && *page.StartAt != c.Offset) {
		return domain.Response{}, domain.Failure("TRANSPORT_FAILED", "inconsistent search page", 8)
	}
	items := []domain.Issue{}
	fieldStates := map[string]string{}
	incomplete := false
	for _, src := range page.Issues {
		issue, states, err := normalize(src, c.Fields)
		if err != nil {
			return domain.Response{}, err
		}
		items = append(items, issue)
		for field, state := range states {
			fieldStates[src.ID+"."+field] = state
		}
		incomplete = incomplete || len(states) > 0
	}
	p := domain.Pagination{Returned: len(items), Total: page.Total}
	next := c.Offset + len(items)
	endKnown := page.Total != nil && next >= *page.Total
	if !endKnown && len(items) > 0 {
		c.Offset = next
		if s.Namespace.Principal == "" {
			incomplete = true
		} else {
			if err := s.RequireStore(); err != nil {
				return domain.Response{}, err
			}
			ref, err := s.Store.Save(ctx, "c", s.Namespace, c)
			if err != nil {
				return domain.Response{}, err
			}
			p.NextCursor = &ref
		}
	} else if !endKnown {
		incomplete = true
	}
	r := s.result("issues.search", map[string]any{"items": items, "page": p})
	r.Meta.Pagination = &p
	r.Meta.FieldStates = fieldStates
	if incomplete {
		partial(&r)
		if s.Namespace.Principal == "" && !endKnown {
			r.Meta.Warnings = append(r.Meta.Warnings, domain.Warning{Code: "PRINCIPAL_UNAVAILABLE", Message: "page retained; continuation requires a confirmed principal"})
		}
	}
	return r, nil
}

func normalizeLinks(value json.RawMessage) (json.RawMessage, error) {
	if string(value) == "null" {
		return value, nil
	}
	var links []map[string]json.RawMessage
	if json.Unmarshal(value, &links) != nil {
		return nil, domain.Failure("TRANSPORT_FAILED", "invalid issue links", 8)
	}
	out := []map[string]json.RawMessage{}
	for _, link := range links {
		for _, direction := range []string{"inward", "outward"} {
			issue, ok := link[direction+"Issue"]
			if !ok {
				continue
			}
			var linked map[string]json.RawMessage
			if json.Unmarshal(issue, &linked) != nil {
				return nil, domain.Failure("TRANSPORT_FAILED", "invalid linked issue", 8)
			}
			out = append(out, map[string]json.RawMessage{"id": link["id"], "type": link["type"], "direction": raw(direction), "issue": raw(map[string]json.RawMessage{"id": linked["id"], "key": linked["key"]})})
		}
	}
	return raw(out), nil
}
