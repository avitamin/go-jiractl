package application

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"github.com/avitamin/go-jiractl/internal/domain"
)

type sectionCursor struct {
	Kind    string
	ID      string
	Section string
	Query   *string
	Offset  int
	Limit   int
	Items   []json.RawMessage
}

func (s *Session) Section(ctx context.Context, id, section string, limit int, cursor string) (domain.Response, error) {
	return s.section(ctx, id, section, limit, cursor, false)
}

func (s *Session) section(ctx context.Context, id, section string, limit int, cursor string, restrictLimit bool) (domain.Response, error) {
	if section == "description" {
		r, err := s.Get(ctx, id, []string{"description"})
		if err != nil {
			return r, err
		}
		issue := r.Data.(domain.Issue)
		r.Command = "issue.section"
		data := map[string]any{"issue_id": issue["id"], "issue_key": issue["key"], "section": section}
		if v, ok := issue["description"]; ok {
			data["value"] = v
		}
		r.Data = data
		return r, nil
	}
	if section != "comments" && section != "links" && section != "attachments" {
		return domain.Response{}, domain.Failure("VALIDATION_FAILED", "unknown section", 2)
	}
	c := sectionCursor{Kind: "section", ID: id, Section: section, Limit: limit}
	if cursor != "" {
		if !validCursorRef(cursor) {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "section cursor mismatch", 11)
		}
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		c = sectionCursor{}
		if err := s.Store.Load(ctx, cursor, s.Namespace, &c); err != nil {
			return domain.Response{}, err
		}
		collectionCursorValid := c.Section == "comments" && c.Items == nil || (c.Section == "links" || c.Section == "attachments") && c.Items != nil && c.Offset <= len(c.Items)
		if c.Kind != "section" || c.ID == "" || c.ID != id || c.Section != section || c.Query != nil || c.Offset < 0 || c.Limit < 1 || c.Limit > 100 || !collectionCursorValid {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "section cursor mismatch", 11)
		}
		if restrictLimit && limit > 0 && limit < c.Limit {
			c.Limit = limit
		}
	}
	// Resolve identity separately; embedded comment arrays are never treated as complete.
	var issue sourceIssue
	field := "id"
	if section == "links" {
		field = "issuelinks"
	}
	if section == "attachments" {
		field = "attachment"
	}
	if err := s.Client.Read(ctx, "issue", id, url.Values{"fields": {field}}, nil, &issue); err != nil {
		return domain.Response{}, err
	}
	if issue.ID == "" || issue.Key == "" {
		return domain.Response{}, domain.Failure("TRANSPORT_FAILED", "missing issue identity", 8)
	}
	var items []json.RawMessage
	var total *int
	if section == "comments" {
		var page struct {
			Comments []json.RawMessage `json:"comments"`
			Total    *int              `json:"total"`
			StartAt  *int              `json:"startAt"`
		}
		q := url.Values{"startAt": {strconv.Itoa(c.Offset)}, "maxResults": {strconv.Itoa(c.Limit)}}
		if err := s.Client.Read(ctx, "comments", id, q, nil, &page); err != nil {
			return domain.Response{}, err
		}
		if len(page.Comments) > c.Limit || (page.StartAt != nil && *page.StartAt != c.Offset) {
			return domain.Response{}, domain.Failure("TRANSPORT_FAILED", "inconsistent comments page", 8)
		}
		items, total = page.Comments, page.Total
	} else {
		if cursor == "" {
			value, ok := issue.Fields[field]
			if !ok {
				r := s.result("issue.section", map[string]any{"issue_id": issue.ID, "issue_key": issue.Key, "section": section})
				r.Meta.FieldStates = map[string]string{section: "unknown"}
				partial(&r)
				return r, nil
			}
			if string(value) == "null" {
				return s.result("issue.section", map[string]any{"issue_id": issue.ID, "issue_key": issue.Key, "section": section, "items": nil, "page": domain.Pagination{Returned: 0}}), nil
			}
			if section == "links" {
				var err error
				value, err = normalizeLinks(value)
				if err != nil {
					return domain.Response{}, err
				}
			}
			if json.Unmarshal(value, &c.Items) != nil {
				return domain.Response{}, domain.Failure("TRANSPORT_FAILED", "invalid collection", 8)
			}
		}
		n := len(c.Items)
		total = &n
		if c.Offset > n {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "invalid collection offset", 11)
		}
		items = c.Items[c.Offset:min(c.Offset+c.Limit, n)]
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	p := domain.Pagination{Returned: len(items), Total: total}
	next := c.Offset + len(items)
	end := total != nil && next >= *total
	if !end && len(items) > 0 && s.Namespace.Principal != "" {
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		c.Offset = next
		ref, err := s.Store.Save(ctx, "c", s.Namespace, c)
		if err != nil {
			return domain.Response{}, err
		}
		p.NextCursor = &ref
	}
	r := s.result("issue.section", map[string]any{"issue_id": issue.ID, "issue_key": issue.Key, "section": section, "items": items, "page": p})
	r.Meta.Pagination = &p
	if !end && (len(items) == 0 || s.Namespace.Principal == "") {
		partial(&r)
		if s.Namespace.Principal == "" {
			r.Meta.Warnings = []domain.Warning{{Code: "PRINCIPAL_UNAVAILABLE", Message: "page retained; continuation requires a confirmed principal"}}
		}
	}
	return r, nil
}

func (s *Session) FieldSearch(ctx context.Context, query string, limit int, cursor string) (domain.Response, error) {
	c := sectionCursor{Kind: "fields", Query: &query, Limit: limit}
	if cursor != "" {
		if !validCursorRef(cursor) {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "field cursor mismatch", 11)
		}
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		c = sectionCursor{}
		if err := s.Store.Load(ctx, cursor, s.Namespace, &c); err != nil {
			return domain.Response{}, err
		}
		if c.Kind != "fields" || c.Query == nil || c.ID != "" || c.Section != "" || c.Items == nil || c.Offset < 0 || c.Offset > len(c.Items) || c.Limit < 1 || c.Limit > 100 {
			return domain.Response{}, domain.Failure("INVALID_REFERENCE", "field cursor mismatch", 11)
		}
	} else {
		var all []json.RawMessage
		if err := s.Client.Read(ctx, "fields", "", nil, nil, &all); err != nil {
			return domain.Response{}, err
		}
		for _, item := range all {
			var f struct{ ID, Name string }
			if json.Unmarshal(item, &f) != nil || f.ID == "" {
				return domain.Response{}, domain.Failure("TRANSPORT_FAILED", "invalid field metadata", 8)
			}
			if strings.Contains(strings.ToLower(f.ID+" "+f.Name), strings.ToLower(query)) {
				c.Items = append(c.Items, item)
			}
		}
	}
	n := len(c.Items)
	if c.Offset < 0 || c.Offset > n || c.Limit < 1 {
		return domain.Response{}, domain.Failure("INVALID_REFERENCE", "invalid field cursor", 11)
	}
	items := c.Items[c.Offset:min(c.Offset+c.Limit, n)]
	if items == nil {
		items = []json.RawMessage{}
	}
	p := domain.Pagination{Returned: len(items), Total: &n}
	c.Offset += len(items)
	if c.Offset < n && s.Namespace.Principal != "" {
		if err := s.RequireStore(); err != nil {
			return domain.Response{}, err
		}
		ref, err := s.Store.Save(ctx, "c", s.Namespace, c)
		if err != nil {
			return domain.Response{}, err
		}
		p.NextCursor = &ref
	}
	r := s.result("fields.search", map[string]any{"items": items, "page": p})
	r.Meta.Pagination = &p
	if c.Offset < n && s.Namespace.Principal == "" {
		partial(&r)
		r.Meta.Warnings = []domain.Warning{{Code: "PRINCIPAL_UNAVAILABLE", Message: "page retained; continuation requires a confirmed principal"}}
	}
	return r, nil
}
