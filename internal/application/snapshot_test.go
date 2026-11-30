package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
	commentLimits     []int
	failCommentAt     map[int]int
	issueErrors       map[string]error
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
		issueErr := f.issueErrors[id]
		f.mu.Unlock()
		if issueErr != nil {
			return issueErr
		}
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
		f.commentLimits = append(f.commentLimits, limit)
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

func TestSnapshotJQLLimitInsideServerPageIsPartial(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(175)}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 150, Fields: []string{"summary", "updated"}, Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	if r.Status != "ok" || manifest.Counts.Selected != 150 || manifest.SelectionComplete || manifest.LimitedBy != "user" {
		t.Fatalf("truncated membership declared complete: %+v", manifest)
	}
}

func TestSnapshotCommentCapRestrictsResumedPage(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(1), commentsTotal: 175}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Sections: []string{"comments"}, MaxComments: 150, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	if r.Status != "partial" || manifest.CaptureComplete || manifest.Counts.Failed != 1 {
		t.Fatalf("comment cap declared complete: %+v", r)
	}
	reader.mu.Lock()
	starts, limits := append([]int(nil), reader.commentStarts...), append([]int(nil), reader.commentLimits...)
	reader.mu.Unlock()
	if !slices.Equal(starts, []int{0, 100}) || !slices.Equal(limits, []int{100, 50}) {
		t.Fatalf("comment paging starts=%v limits=%v", starts, limits)
	}
	records, err := session.loadRecords(context.Background(), manifest)
	if err != nil {
		t.Fatal(err)
	}
	if records[0].Sections["comments"].Complete || len(records[0].Sections["comments"].Pages) != 2 {
		t.Fatalf("comment section completeness: %+v", records[0])
	}
	read, err := session.SnapshotRead(context.Background(), manifest.SnapshotRef, "SYN-1", "comments", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(read.Data.(map[string]any)["items"].([]json.RawMessage)); got != 150 {
		t.Fatalf("captured comments = %d, want 150", got)
	}
}

func TestSnapshotUnavailableKeyContinuesWithoutInventingID(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(2)}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1", "SYN-MISSING", "SYN-2"}, MaxIssues: 3, Fields: []string{"summary", "updated"}, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	if r.Status != "partial" || manifest.SelectionComplete || manifest.LimitedBy != "source" || manifest.Counts.Selected != 2 || manifest.Counts.Captured != 2 {
		t.Fatalf("unavailable key result: %+v", r)
	}
	if len(manifest.Errors) != 1 || manifest.Errors[0].Code != "NOT_FOUND_OR_NOT_VISIBLE" {
		t.Fatalf("typed selection error missing: %+v", manifest.Errors)
	}
	if reader.issueCalls["SYN-2"] != 1 {
		t.Fatalf("enumeration stopped before later key: %v", reader.issueCalls)
	}
}

func TestSnapshotUnavailableKeyBeforeUserCapRemainsPartial(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(2)}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-MISSING", "SYN-1", "SYN-2"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	if r.Status != "partial" || manifest.SelectionComplete || manifest.LimitedBy != "user" || !manifest.CaptureComplete || manifest.Counts != (snapshotCounts{Selected: 1, Captured: 1}) {
		t.Fatalf("missing key hidden by user cap: %+v", r)
	}
	if len(manifest.Errors) != 1 || manifest.Errors[0].Code != "NOT_FOUND_OR_NOT_VISIBLE" || reader.issueCalls["SYN-2"] != 0 {
		t.Fatalf("selection errors=%+v calls=%v", manifest.Errors, reader.issueCalls)
	}
	shown, err := session.Show(context.Background(), manifest.SnapshotRef)
	if err != nil || shown.Status != "partial" || shown.Error == nil || shown.Error.Code != "PARTIAL_RESULT" {
		t.Fatalf("show hid selection error: %+v %v", shown, err)
	}
}

func TestSnapshotProfileAuthenticationFailureStopsWithRunRef(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(2), issueErrors: map[string]error{"SYN-1": domain.Failure("AUTHENTICATION_FAILED", "synthetic auth failure", 3)}}
	session, _ := snapshotSession(t, reader)
	_, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1", "SYN-2"}, MaxIssues: 2, Fields: []string{"summary"}, Concurrency: 1})
	if err == nil {
		t.Fatal("authentication failure accepted")
	}
	typed := domain.AsError(err)
	if typed.Code != "AUTHENTICATION_FAILED" || typed.Recovery["run_ref"] == "" || reader.issueCalls["SYN-2"] != 0 {
		t.Fatalf("authentication failure changed or treated per-key: %+v calls=%v", typed, reader.issueCalls)
	}
}

func TestSnapshotTwoResumesKeepCompletedPages(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(1), failCommentAt: map[int]int{100: 2}}
	session, _ := snapshotSession(t, reader)
	first, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Sections: []string{"comments"}, MaxComments: 200, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	second, err := session.Resume(context.Background(), first.Data.(snapshotManifest).RunRef)
	if err != nil || second.Status != "partial" {
		t.Fatalf("first resume: %+v %v", second, err)
	}
	third, err := session.Resume(context.Background(), first.Data.(snapshotManifest).RunRef)
	if err != nil || third.Status != "ok" {
		t.Fatalf("second resume: %+v %v", third, err)
	}
	if !slices.Equal(reader.commentStarts, []int{0, 100, 100, 100}) {
		t.Fatalf("completed page refetched: %v", reader.commentStarts)
	}
}

func TestSnapshotConcurrentResumesRejectStaleCheckpoint(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(1), failCommentAt: map[int]int{100: 1}}
	session, _ := snapshotSession(t, reader)
	first, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Sections: []string{"comments"}, MaxComments: 200, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	runRef := first.Data.(snapshotManifest).RunRef
	reader.commentEntered = make(chan struct{}, 2)
	reader.commentRelease = make(chan struct{}, 2)
	type outcome struct {
		response domain.Response
		err      error
	}
	outcomes := make(chan outcome, 2)
	for range 2 {
		go func() {
			r, resumeErr := session.Resume(context.Background(), runRef)
			outcomes <- outcome{response: r, err: resumeErr}
		}()
	}
	<-reader.commentEntered
	<-reader.commentEntered
	reader.commentRelease <- struct{}{}
	reader.commentRelease <- struct{}{}
	var successes, conflicts int
	for range 2 {
		result := <-outcomes
		if result.err == nil && result.response.Status == "ok" {
			successes++
		} else if domain.AsError(result.err).Code == "PRECONDITION_FAILED" {
			conflicts++
		} else {
			t.Fatalf("unexpected resume outcome: %+v %v", result.response, result.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
}

func TestSnapshotFullyCheckpointedConcurrentResumesUseFinalizationCAS(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(1)}
	session, st := snapshotSession(t, reader)
	created, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	runRef := created.Data.(snapshotManifest).RunRef
	var runA, runB snapshotRun
	revisionA, err := st.LoadRun(context.Background(), runRef, session.Namespace, &runA)
	if err != nil {
		t.Fatal(err)
	}
	revisionB, err := st.LoadRun(context.Background(), runRef, session.Namespace, &runB)
	if err != nil {
		t.Fatal(err)
	}
	if revisionA != revisionB {
		t.Fatalf("callers did not start from one revision: %q != %q", revisionA, revisionB)
	}
	type outcome struct {
		response domain.Response
		err      error
	}
	outcomes := make(chan outcome, 2)
	go func() {
		r, finalizeErr := session.continueCapture(context.Background(), runRef, &revisionA, &runA)
		outcomes <- outcome{response: r, err: finalizeErr}
	}()
	go func() {
		r, finalizeErr := session.continueCapture(context.Background(), runRef, &revisionB, &runB)
		outcomes <- outcome{response: r, err: finalizeErr}
	}()
	var successes, conflicts int
	for range 2 {
		result := <-outcomes
		if result.err == nil && result.response.Status == "ok" {
			successes++
		} else if domain.AsError(result.err).Code == "PRECONDITION_FAILED" {
			conflicts++
		} else {
			t.Fatalf("unexpected finalize outcome: %+v %v", result.response, result.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
}

func TestSnapshotSequentialResumesCreateImmutableManifests(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(1)}
	session, _ := snapshotSession(t, reader)
	created, err := session.Capture(context.Background(), CaptureOptions{Keys: []string{"SYN-1"}, MaxIssues: 1, Fields: []string{"summary", "updated"}, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	first := created.Data.(snapshotManifest)
	resumedOnce, err := session.Resume(context.Background(), first.RunRef)
	if err != nil {
		t.Fatal(err)
	}
	second := resumedOnce.Data.(snapshotManifest)
	resumedTwice, err := session.Resume(context.Background(), first.RunRef)
	if err != nil {
		t.Fatal(err)
	}
	third := resumedTwice.Data.(snapshotManifest)
	if first.SnapshotRef == second.SnapshotRef || first.SnapshotRef == third.SnapshotRef || second.SnapshotRef == third.SnapshotRef {
		t.Fatalf("resume reused immutable snapshot refs: %q %q %q", first.SnapshotRef, second.SnapshotRef, third.SnapshotRef)
	}
	for _, ref := range []string{first.SnapshotRef, second.SnapshotRef, third.SnapshotRef} {
		shown, showErr := session.Show(context.Background(), ref)
		if showErr != nil || shown.Data.(snapshotManifest).SnapshotRef != ref {
			t.Fatalf("manifest %s unavailable: %+v %v", ref, shown, showErr)
		}
	}
}

func TestSnapshotConcurrentMultiPageWorkers(t *testing.T) {
	reader := &snapshotReader{issues: snapshotIssues(4), commentsTotal: 175}
	session, _ := snapshotSession(t, reader)
	r, err := session.Capture(context.Background(), CaptureOptions{JQL: "project=SYN", MaxIssues: 4, Fields: []string{"summary", "updated"}, Sections: []string{"comments"}, MaxComments: 200, Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	manifest := r.Data.(snapshotManifest)
	if r.Status != "ok" || !manifest.CaptureComplete {
		t.Fatalf("multi-page capture: %+v", r)
	}
	records, err := session.loadRecords(context.Background(), manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if !record.Complete || len(record.Sections["comments"].Pages) != 2 {
			t.Fatalf("lost worker progress: %+v", record)
		}
	}
}

func TestObservationBoundsCompareTimestamps(t *testing.T) {
	first, last, err := observationBounds([]string{"2026-01-01T00:00:00.1Z", "2026-01-01T00:00:00.12Z"})
	if err != nil {
		t.Fatal(err)
	}
	if *first != "2026-01-01T00:00:00.1Z" || *last != "2026-01-01T00:00:00.12Z" {
		t.Fatalf("bounds first=%s last=%s", *first, *last)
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
