package application

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"reflect"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/avitamin/go-jiractl/tests/fixtures"
)

type readFake func(context.Context, string, string, url.Values, any, any) error

func (f readFake) Read(ctx context.Context, op, id string, q url.Values, body, out any) error {
	return f(ctx, op, id, q, body, out)
}
func assign(out, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func TestSearchServerCapAndCursor(t *testing.T) {
	dir, err := os.MkdirTemp("", "read-cursor-")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	calls := 0
	client := readFake(func(ctx context.Context, op, id string, q url.Values, body, out any) error {
		if op != "search" {
			t.Fatalf("unexpected op %s", op)
		}
		b := body.(map[string]any)
		if b["maxResults"] != 25 || b["startAt"] != calls*2 {
			t.Fatalf("paging %v", b)
		}
		items := fixtures.Issues(4)[calls*2 : (calls+1)*2]
		calls++
		return assign(out, map[string]any{"issues": items, "startAt": (calls - 1) * 2, "maxResults": 2, "total": 4})
	})
	s := Session{Client: client, Store: st, Namespace: domain.Namespace{Kind: "jira", BaseURL: "https://example.invalid", Profile: "default", Principal: "key:synthetic", SchemaVersion: domain.SchemaVersion}}
	r, err := s.Search(context.Background(), "project = SYN", brief, 25, "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Meta.Pagination.Returned != 2 || r.Meta.Pagination.NextCursor == nil || !r.Meta.Complete {
		t.Fatalf("page %+v", r)
	}
	r, err = s.Search(context.Background(), "", nil, 25, *r.Meta.Pagination.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	if r.Meta.Pagination.Returned != 2 || r.Meta.Pagination.NextCursor != nil || calls != 2 {
		t.Fatalf("last page %+v", r)
	}
}

func TestReadCursorsRejectWrongRefKindAndMalformedContents(t *testing.T) {
	dir, err := os.MkdirTemp("", "strict-cursors-")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ns := domain.Namespace{Kind: "jira", BaseURL: "https://example.invalid", Profile: "default", Principal: "key:synthetic", SchemaVersion: domain.SchemaVersion}
	s := Session{Client: readFake(func(context.Context, string, string, url.Values, any, any) error {
		t.Fatal("invalid cursor reached Jira reader")
		return nil
	}), Store: st, Namespace: ns}

	wrongKind, err := st.Put(context.Background(), ns, []byte(`{"kind":"search","jql":"project=SYN","fields":["summary"],"limit":25}`), domain.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Search(context.Background(), "", nil, 25, wrongKind.Ref); domain.AsError(err).Code != "INVALID_REFERENCE" {
		t.Fatalf("artifact ref accepted as search cursor: %v", err)
	}

	badSearch, err := st.Save(context.Background(), "c", ns, searchCursor{Kind: "search", Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Search(context.Background(), "", nil, 25, badSearch); domain.AsError(err).Code != "INVALID_REFERENCE" {
		t.Fatalf("malformed search cursor accepted: %v", err)
	}

	badSection, err := st.Save(context.Background(), "c", ns, sectionCursor{Kind: "section", ID: "SYN-1", Section: "comments", Offset: -1, Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Section(context.Background(), "SYN-1", "comments", 25, badSection); domain.AsError(err).Code != "INVALID_REFERENCE" {
		t.Fatalf("malformed section cursor accepted: %v", err)
	}

	legacyField, err := st.Save(context.Background(), "c", ns, sectionCursor{Kind: "fields", Limit: 25, Items: []json.RawMessage{json.RawMessage(`{"id":"summary"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FieldSearch(context.Background(), "", 25, legacyField); domain.AsError(err).Code != "INVALID_REFERENCE" {
		t.Fatalf("unbound legacy field cursor accepted: %v", err)
	}
}

func TestMissingFieldPartialAndExplicitNull(t *testing.T) {
	client := readFake(func(ctx context.Context, op, id string, q url.Values, body, out any) error {
		return assign(out, map[string]any{"id": "1", "key": "SYN-1", "fields": map[string]any{"assignee": nil}})
	})
	s := Session{Client: client, Namespace: domain.Namespace{Profile: "default"}}
	r, err := s.Get(context.Background(), "SYN-1", []string{"assignee", "description"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "partial" || r.Error.Exit != 9 || r.Meta.FieldStates["description"] != "unknown" {
		t.Fatalf("%+v", r)
	}
	issue := r.Data.(domain.Issue)
	if string(issue["assignee"]) != "null" {
		t.Fatal("null lost")
	}
	if _, ok := issue["description"]; ok {
		t.Fatal("absent invented")
	}
}

func TestArtifactPointerUnicodeAndLargeNumber(t *testing.T) {
	data := []byte(`{"a/b":{"~value":[9007199254740993,"a🐱б"]}}`)
	v, _, err := SelectJSON(data, "/a~1b/~0value/0", 0, 10, false)
	if err != nil || v != json.Number("9007199254740993") {
		t.Fatalf("%v %v", v, err)
	}
	v, cont, err := SelectJSON(data, "/a~1b/~0value/1", 1, 1, true)
	if err != nil || v != "🐱" || !reflect.DeepEqual(cont["next_char_offset"], 2) {
		t.Fatalf("%v %v %v", v, cont, err)
	}
	for _, p := range []string{"/a~2b", "/a~1b/~0value/01", "/missing"} {
		if _, _, err := SelectJSON(data, p, 0, 1, false); err == nil {
			t.Fatalf("accepted %s", p)
		}
	}
}
