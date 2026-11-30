package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/avitamin/go-jiractl/contracts"
	"github.com/avitamin/go-jiractl/internal/buildinfo"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
	"github.com/google/jsonschema-go/jsonschema"
)

type snapshotReader struct {
	issues            []sourceIssue
	searchCalls       int
	issueCalls        map[string]int
	commentStarts     []int
	failCommentAt     map[int]int
	commentsTotal     int
	commentEntered    chan struct{}
	commentRelease    chan struct{}
	mu                sync.Mutex
	activeComments    int
	maxActiveComments int
}

func (f *snapshotReader) Read(ctx context.Context, operation, id string, query url.Values, body, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch operation {
	case "search":
		f.searchCalls++
		request := body.(map[string]any)
		start := request["startAt"].(int)
		limit := request["maxResults"].(int)
		end := min(start+limit, len(f.issues))
		return copyJSON(map[string]any{"issues": f.issues[start:end], "total": len(f.issues), "startAt": start, "maxResults": limit}, out)
	case "issue":
		f.mu.Lock()
		if f.issueCalls == nil {
			f.issueCalls = map[string]int{}
		}
		f.issueCalls[id]++
		f.mu.Unlock()
		for _, issue := range f.issues {
			if issue.ID == id || issue.Key == id {
				return copyJSON(issue, out)
			}
		}
		return domain.Failure("NOT_FOUND_OR_NOT_VISIBLE", "synthetic issue missing", 5)
	case "comments":
		start, _ := strconv.Atoi(query.Get("startAt"))
		limit, _ := strconv.Atoi(query.Get("maxResults"))
		f.mu.Lock()
		f.commentStarts = append(f.commentStarts, start)
		if f.failCommentAt[start] > 0 {
			f.failCommentAt[start]--
			f.mu.Unlock()
			return domain.Failure("TRANSPORT_FAILED", "synthetic page fault", 8)
		}
		f.mu.Unlock()
		if f.commentEntered != nil {
			f.mu.Lock()
			f.activeComments++
			if f.activeComments > f.maxActiveComments {
				f.maxActiveComments = f.activeComments
			}
			f.mu.Unlock()
			f.commentEntered <- struct{}{}
			<-f.commentRelease
			f.mu.Lock()
			f.activeComments--
			f.mu.Unlock()
		}
		total := f.commentsTotal
		if total == 0 {
			total = 150
		}
		end := min(start+limit, total)
		comments := make([]map[string]any, 0, end-start)
		for i := start; i < end; i++ {
			comments = append(comments, map[string]any{"id": strconv.Itoa(i + 1), "body": "synthetic"})
		}
		return copyJSON(map[string]any{"comments": comments, "total": total, "startAt": start}, out)
	default:
		return domain.Failure("INTERNAL_ERROR", "unexpected synthetic operation", 70)
	}
}

func copyJSON(value, out any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func snapshotIssues(n int) []sourceIssue {
	issues := make([]sourceIssue, 0, n)
	for i := 1; i <= n; i++ {
		issues = append(issues, sourceIssue{ID: strconv.Itoa(10000 + i), Key: "SYN-" + strconv.Itoa(i), Fields: map[string]json.RawMessage{
			"summary": raw("Issue " + strconv.Itoa(i)), "updated": raw("2026-09-06T00:00:00Z"),
		}})
	}
	return issues
}

func snapshotSession(t *testing.T, reader Reader) (*Session, *store.Store) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "jiractl-snapshot-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("retained test directory: %s", dir)
	st, err := store.Open(dir, 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ns := domain.Namespace{Kind: "jira", BaseURL: "https://jira.invalid", Profile: "test", Principal: "key:synthetic", SchemaVersion: domain.SchemaVersion}
	return &Session{Client: reader, Store: st, Namespace: ns}, st
}

func TestSnapshotUsesResolvedCLIVersion(t *testing.T) {
	original := buildinfo.Version
	buildinfo.Version = ""
	t.Cleanup(func() { buildinfo.Version = original })

	reader := &snapshotReader{issues: snapshotIssues(1)}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{JQL: "project = SYN", MaxIssues: 1, Fields: []string{"summary", "updated"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Data.(snapshotManifest).CLIVersion; got != "dev" {
		t.Fatalf("cli_version = %q, want dev", got)
	}
}

func TestSnapshotCaptureHundredReusesSearchProjectionAndPersistsIntegrity(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(100)}
	session, st := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{JQL: "project = SYN", MaxIssues: 100, Fields: []string{"summary", "updated"}, MaxComments: 1000, Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	encoded, encodeErr := json.Marshal(r)
	if encodeErr != nil || len(encoded)+1 > 2048 {
		t.Fatalf("100-issue summary exceeds target: %d bytes, %v", len(encoded)+1, encodeErr)
	}
	t.Logf("synthetic capture: selected=100 search_requests=%d issue_requests=%d envelope_bytes=%d", reader.searchCalls, len(reader.issueCalls), len(encoded)+1)
	validateSnapshotSchema(t, "snapshot-manifest", manifest)
	if r.Status != "ok" || !manifest.SelectionComplete || !manifest.CaptureComplete || manifest.Counts != (snapshotCounts{Selected: 100, Captured: 100}) {
		t.Fatalf("unexpected capture: status=%s manifest=%+v", r.Status, manifest)
	}
	if reader.searchCalls != 1 || len(reader.issueCalls) != 0 {
		t.Fatalf("search projection was refetched: search=%d issue=%v", reader.searchCalls, reader.issueCalls)
	}
	stored, _, err := st.Get(context.Background(), manifest.SnapshotRef, session.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	var persisted snapshotManifest
	if json.Unmarshal(stored, &persisted) != nil || persisted.SnapshotRef != manifest.SnapshotRef {
		t.Fatalf("manifest self reference not persisted: %s", stored)
	}
	for _, descriptor := range []snapshotBlob{{manifest.Scope.InputRef, manifest.Scope.InputSHA256}, {manifest.Scope.MembershipRef, manifest.Scope.MembershipSHA256}, {manifest.RecordsRef, manifest.RecordsSHA256}} {
		data, _, e := st.Get(context.Background(), descriptor.Ref, session.Namespace)
		if e != nil || digest(data) != descriptor.SHA256 {
			t.Fatalf("broken descriptor %+v: %v", descriptor, e)
		}
	}
	records, err := session.loadRecords(context.Background(), manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		validateSnapshotSchema(t, "snapshot-record", record)
	}
	shown, err := session.Show(context.Background(), manifest.SnapshotRef)
	if err != nil || shown.Data.(snapshotManifest).SnapshotRef != manifest.SnapshotRef {
		t.Fatalf("show: %+v %v", shown, err)
	}
	read, err := session.SnapshotRead(context.Background(), manifest.SnapshotRef, "SYN-50", "", []string{"summary"})
	if err != nil || issueString(read.Data.(domain.Issue), "summary") != "Issue 50" {
		t.Fatalf("read: %+v %v", read, err)
	}
}

func TestSnapshotDescriptionAndCustomProjectionOffline(t *testing.T) {
	reader := &snapshotReader{issues: []sourceIssue{{ID: "10001", Key: "SYN-1", Fields: map[string]json.RawMessage{"description": raw("🐱 description"), "customfield_10001": json.RawMessage("9007199254740993")}}}}
	s, _ := snapshotSession(t, reader)
	r, err := s.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 1, Fields: []string{"description", "custom_fields.customfield_10001"}})
	if err != nil {
		t.Fatal(err)
	}
	m := r.Data.(snapshotManifest)
	s.Client = nil
	s.Namespace.Principal = ""
	section, err := s.SnapshotRead(context.Background(), m.SnapshotRef, "SYN-1", "description", nil)
	if err != nil || section.Status != "ok" {
		t.Fatalf("description: %+v %v", section, err)
	}
	projected, err := s.SnapshotRead(context.Background(), m.SnapshotRef, "SYN-1", "", []string{"custom_fields.customfield_10001"})
	if err != nil {
		t.Fatal(err)
	}
	issue := projected.Data.(domain.Issue)
	if _, flat := issue["custom_fields.customfield_10001"]; flat {
		t.Fatal("custom field flattened")
	}
	value, ok := issueField(issue, "custom_fields.customfield_10001")
	if !ok || string(value) != "9007199254740993" {
		t.Fatalf("large number lost: %s", value)
	}
}

func TestSnapshotRecordPreservesNullAndMarksUnknownFieldPartial(t *testing.T) {
	issue := sourceIssue{ID: "10001", Key: "SYN-1", Fields: map[string]json.RawMessage{"summary": raw(nil)}}
	reader := &snapshotReader{issues: []sourceIssue{issue}}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 1, Fields: []string{"summary", "updated"}})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	if r.Status != "partial" || manifest.CaptureComplete {
		t.Fatalf("missing field declared complete: %+v", r)
	}
	records, err := session.loadRecords(context.Background(), manifest)
	if err != nil {
		t.Fatal(err)
	}
	record := records[0]
	validateSnapshotSchema(t, "snapshot-record", record)
	if record.Fields["summary"] != "null" || record.Fields["updated"] != "unknown" || record.Complete || len(record.Errors) == 0 {
		t.Fatalf("field states lost: %+v", record)
	}
	var payload domain.Issue
	if err := session.loadSnapshotBlob(context.Background(), *record.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload["summary"]) != "null" {
		t.Fatalf("null changed: %s", payload["summary"])
	}
}

func TestSnapshotPartialPageFaultResumesWithoutRefetchingCompletedPage(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(1), failCommentAt: map[int]int{100: 1}}
	session, _ := snapshotSession(t, reader)
	first, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Sections: []string{"comments"}, MaxComments: 200, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	partialManifest := first.Data.(snapshotManifest)
	if first.Status != "partial" || partialManifest.CaptureComplete || partialManifest.Counts.Failed != 1 {
		t.Fatalf("expected partial: %+v", first)
	}
	resumed, err := session.Resume(context.Background(), partialManifest.RunRef)
	if err != nil {
		t.Fatal(err)
	}
	manifest := resumed.Data.(snapshotManifest)
	if resumed.Status != "ok" || !manifest.CaptureComplete || manifest.SnapshotRef == partialManifest.SnapshotRef {
		t.Fatalf("resume: %+v", resumed)
	}
	want := []int{0, 100, 100}
	if len(reader.commentStarts) != len(want) {
		t.Fatalf("comment calls: %v", reader.commentStarts)
	}
	for i := range want {
		if reader.commentStarts[i] != want[i] {
			t.Fatalf("completed page refetched: %v", reader.commentStarts)
		}
	}
	records, err := session.loadRecords(context.Background(), manifest)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || len(records[0].Sections["comments"].Pages) != 2 || !records[0].Sections["comments"].Complete {
		t.Fatalf("bad resumed record: %+v", records)
	}
}

func TestSnapshotDiffUsesImmutableIDAndMarksPartialMembershipUnknown(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(2)}
	session, _ := snapshotSession(t, reader)
	beforeResponse, err := session.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 1, Fields: []string{"summary", "updated"}})
	if err != nil {
		t.Fatal(err)
	}
	reader.issues[0].Fields["summary"] = raw("Changed")
	afterResponse, err := session.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 2, Fields: []string{"summary", "updated"}})
	if err != nil {
		t.Fatal(err)
	}
	before, after := beforeResponse.Data.(snapshotManifest), afterResponse.Data.(snapshotManifest)
	diff, err := session.Diff(context.Background(), before.SnapshotRef, after.SnapshotRef, []string{"summary"})
	if err != nil {
		t.Fatal(err)
	}
	data := diff.Data.(map[string]any)
	if diff.Status != "partial" || len(data["changed"].([]any)) != 1 || len(data["unknown"].([]any)) != 1 || len(data["added"].([]any)) != 0 {
		t.Fatalf("unsafe diff: %+v", diff)
	}
}

func TestSnapshotDiffRejectsDifferentInputScopes(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(2)}
	s, _ := snapshotSession(t, reader)
	a, err := s.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary"}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-2"}, MaxIssues: 1, Fields: []string{"summary"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Diff(context.Background(), a.Data.(snapshotManifest).SnapshotRef, b.Data.(snapshotManifest).SnapshotRef, []string{"summary"}); err == nil {
		t.Fatal("different selection scopes compared")
	}
}

func TestSnapshotUnknownSelectionIsPartialAndResumeIdentity(t *testing.T) {
	calls := 0
	reader := readFake(func(ctx context.Context, op, id string, q url.Values, body, out any) error {
		if op != "search" {
			t.Fatalf("unexpected %s", op)
		}
		calls++
		items := []sourceIssue{}
		if calls == 1 {
			items = snapshotIssues(1)
		}
		return assign(out, map[string]any{"issues": items, "startAt": calls - 1})
	})
	dir, err := os.MkdirTemp("", "source-retention-")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Session{Client: reader, Store: st, Namespace: domain.Namespace{Kind: "jira", BaseURL: "https://example.invalid", Profile: "default", Principal: "key:synthetic", SchemaVersion: domain.SchemaVersion}}
	r, err := s.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 100, Fields: []string{"summary"}})
	if err != nil {
		t.Fatal(err)
	}
	m := r.Data.(snapshotManifest)
	if r.Status != "partial" || r.Meta.Complete || m.LimitedBy != "source" {
		t.Fatalf("source incomplete accepted: %+v", r)
	}
	shown, err := s.Show(context.Background(), m.SnapshotRef)
	if err != nil || shown.Status != "partial" {
		t.Fatalf("show %v %v", shown, err)
	}
	resumed, err := s.Resume(context.Background(), m.RunRef)
	if err != nil || resumed.Command != "snapshot.resume" {
		t.Fatalf("resume identity %v %v", resumed, err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "manifest.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var expires int64
	if err := db.QueryRow(`SELECT expires_at FROM artifacts WHERE ref=?`, m.RunRef).Scan(&expires); err != nil || expires == 0 {
		t.Fatal("source-finalized run must expire", err)
	}
}

func TestSnapshotCaptureHonorsConcurrencyBound(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(2), commentsTotal: 1, commentEntered: make(chan struct{}, 2), commentRelease: make(chan struct{}, 2)}
	session, _ := snapshotSession(t, reader)
	done := make(chan error, 1)
	go func() {
		_, err := session.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 2, Fields: []string{"summary", "updated"}, Sections: []string{"comments"}, MaxComments: 10, Concurrency: 2})
		done <- err
	}()
	<-reader.commentEntered
	<-reader.commentEntered
	reader.commentRelease <- struct{}{}
	reader.commentRelease <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reader.mu.Lock()
	maxActive := reader.maxActiveComments
	reader.mu.Unlock()
	if maxActive != 2 {
		t.Fatalf("concurrency setting ignored: max=%d", maxActive)
	}
}

func TestSnapshotFieldStatesUsePerIssueSearchPaths(t *testing.T) {
	issue := domain.Issue{"id": raw("10001"), "key": raw("SYN-1"), "summary": raw("present")}
	states := fieldStates(issue, []string{"summary", "updated"}, map[string]string{"10001.summary": "unavailable", "10001.updated": "not_authorized"})
	if states["summary"] != "unavailable" || states["updated"] != "not_authorized" {
		t.Fatalf("per-item states lost: %v", states)
	}
}

func validateSnapshotSchema(t *testing.T, name string, value any) {
	t.Helper()
	b, err := contracts.Files.ReadFile(name + ".schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(encoded, &generic); err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(generic); err != nil {
		t.Fatalf("%s schema: %v\n%s", name, err, encoded)
	}
}
