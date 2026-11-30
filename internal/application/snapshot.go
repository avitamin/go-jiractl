package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/avitamin/go-jiractl/internal/buildinfo"
	"github.com/avitamin/go-jiractl/internal/domain"
)

// CaptureOptions is the normalized capture scope supplied by the CLI layer.
type CaptureOptions struct {
	JQL         string   `json:"jql,omitempty"`
	Keys        []string `json:"keys,omitempty"`
	MaxIssues   int      `json:"max_issues"`
	Fields      []string `json:"fields"`
	Sections    []string `json:"sections"`
	MaxComments int      `json:"max_comments_per_issue"`
	Concurrency int      `json:"concurrency"`
}

type snapshotBlob struct {
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256"`
}

type snapshotError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type snapshotSection struct {
	Complete bool           `json:"complete"`
	Pages    []snapshotBlob `json:"pages"`
}

type snapshotRecord struct {
	ID            string                     `json:"id"`
	Key           *string                    `json:"key"`
	Complete      bool                       `json:"complete"`
	FetchedAt     *string                    `json:"fetched_at"`
	SourceUpdated *string                    `json:"source_updated"`
	Fields        map[string]string          `json:"fields"`
	Sections      map[string]snapshotSection `json:"sections"`
	Payload       *snapshotBlob              `json:"payload"`
	Errors        []snapshotError            `json:"errors"`
}

type snapshotMember struct {
	ID          string            `json:"id"`
	Key         string            `json:"key,omitempty"`
	Cached      json.RawMessage   `json:"cached,omitempty"`
	FieldStates map[string]string `json:"field_states,omitempty"`
	ObservedAt  string            `json:"observed_at,omitempty"`
}

type runRecord struct {
	Record        snapshotRecord    `json:"record"`
	NextCursor    map[string]string `json:"next_cursor,omitempty"`
	SectionCounts map[string]int    `json:"section_counts,omitempty"`
}

type snapshotRun struct {
	Version           int                  `json:"version"`
	Options           CaptureOptions       `json:"options"`
	InputRef          string               `json:"input_ref"`
	InputSHA256       string               `json:"input_sha256"`
	MembershipRef     string               `json:"membership_ref,omitempty"`
	MembershipSHA256  string               `json:"membership_sha256,omitempty"`
	Members           []snapshotMember     `json:"members"`
	ProcessedKeys     []string             `json:"processed_keys,omitempty"`
	Records           map[string]runRecord `json:"records"`
	SelectionErrors   []snapshotError      `json:"selection_errors,omitempty"`
	SearchCursor      string               `json:"search_cursor,omitempty"`
	SelectionComplete bool                 `json:"selection_complete"`
	LimitedBy         string               `json:"limited_by"`
	StartedAt         string               `json:"started_at"`
}

type snapshotScope struct {
	InputRef         string   `json:"input_ref"`
	InputSHA256      string   `json:"input_sha256"`
	Fields           []string `json:"fields"`
	Sections         []string `json:"sections"`
	MembershipRef    string   `json:"membership_ref"`
	MembershipSHA256 string   `json:"membership_sha256"`
}

type snapshotCounts struct {
	Selected int `json:"selected"`
	Captured int `json:"captured"`
	Failed   int `json:"failed"`
}

type snapshotManifest struct {
	SchemaVersion     string          `json:"schema_version"`
	CLIVersion        string          `json:"cli_version"`
	FirstObservedAt   *string         `json:"first_observed_at"`
	LastObservedAt    *string         `json:"last_observed_at"`
	RecordsSHA256     string          `json:"records_sha256"`
	SnapshotRef       string          `json:"snapshot_ref"`
	RunRef            string          `json:"run_ref"`
	Namespace         snapshotNS      `json:"namespace"`
	StartedAt         string          `json:"started_at"`
	FinishedAt        string          `json:"finished_at"`
	Consistency       string          `json:"consistency"`
	Scope             snapshotScope   `json:"scope"`
	Counts            snapshotCounts  `json:"counts"`
	SelectionComplete bool            `json:"selection_complete"`
	LimitedBy         string          `json:"limited_by"`
	CaptureComplete   bool            `json:"capture_complete"`
	RecordsRef        string          `json:"records_ref"`
	Errors            []snapshotError `json:"errors"`
}

type snapshotNS struct {
	BaseURL   string `json:"base_url"`
	Profile   string `json:"profile"`
	Principal string `json:"principal"`
}

func (s *Session) Capture(ctx context.Context, opts CaptureOptions) (domain.Response, error) {
	if err := validateCapture(opts); err != nil {
		return domain.Response{}, err
	}
	input := map[string]any{"jql": opts.JQL, "keys": opts.Keys}
	inputArtifact, err := s.putJSON(ctx, input)
	if err != nil {
		return domain.Response{}, err
	}
	run := snapshotRun{Version: 1, Options: opts, InputRef: inputArtifact.Ref, InputSHA256: inputArtifact.SHA256,
		Records: map[string]runRecord{}, LimitedBy: "none", StartedAt: now()}
	runRef, revision, err := s.Store.CreateRun(ctx, s.Namespace, &run)
	if err != nil {
		return domain.Response{}, err
	}
	if err := s.enumerate(ctx, runRef, &revision, &run); err != nil {
		return domain.Response{}, checkpointError(err, runRef)
	}
	r, err := s.continueCapture(ctx, runRef, &revision, &run)
	if err != nil {
		return domain.Response{}, checkpointError(err, runRef)
	}
	return r, nil
}

func validateCapture(opts CaptureOptions) error {
	if (strings.TrimSpace(opts.JQL) == "") == (len(opts.Keys) == 0) || opts.MaxIssues < 1 || opts.MaxIssues > 10000 || len(opts.Fields) == 0 {
		return domain.Failure("VALIDATION_FAILED", "invalid snapshot capture scope", 2)
	}
	if opts.MaxComments < 0 || opts.Concurrency < 0 {
		return domain.Failure("VALIDATION_FAILED", "invalid snapshot capture limits", 2)
	}
	for _, section := range opts.Sections {
		if section != "description" && section != "comments" && section != "links" && section != "attachments" {
			return domain.Failure("VALIDATION_FAILED", "unknown section", 2)
		}
	}
	return nil
}

func (s *Session) enumerate(ctx context.Context, runRef string, revision *string, run *snapshotRun) error {
	if run.MembershipRef != "" {
		return nil
	}
	if run.Options.JQL != "" {
		for len(run.Members) < run.Options.MaxIssues {
			remaining := run.Options.MaxIssues - len(run.Members)
			r, err := s.Search(ctx, run.Options.JQL, run.Options.Fields, min(100, run.Options.MaxIssues-len(run.Members)), run.SearchCursor)
			if err != nil {
				return err
			}
			data, ok := r.Data.(map[string]any)
			if !ok {
				return domain.Failure("INTERNAL_ERROR", "invalid search result", 70)
			}
			items, ok := data["items"].([]domain.Issue)
			if !ok {
				return domain.Failure("INTERNAL_ERROR", "invalid search items", 70)
			}
			seen := memberIDs(run.Members)
			newMembers := 0
			pageSeen := maps.Clone(seen)
			for _, issue := range items {
				id, _ := issueIdentity(issue)
				if id != "" && !pageSeen[id] {
					newMembers++
					pageSeen[id] = true
				}
			}
			pageTruncated := newMembers > remaining
			for _, issue := range items {
				if len(run.Members) >= run.Options.MaxIssues {
					break
				}
				id, key := issueIdentity(issue)
				if id == "" || seen[id] {
					continue
				}
				b, _ := json.Marshal(issue)
				rawStates := fieldStates(issue, run.Options.Fields, r.Meta.FieldStates)
				run.Members = append(run.Members, snapshotMember{ID: id, Key: key, Cached: b, FieldStates: rawStates, ObservedAt: r.Meta.ObservedAt})
				seen[id] = true
			}
			run.SearchCursor = ""
			if r.Meta.Pagination != nil && r.Meta.Pagination.NextCursor != nil {
				run.SearchCursor = *r.Meta.Pagination.NextCursor
			}
			if pageTruncated {
				run.SearchCursor = ""
				run.SelectionComplete, run.LimitedBy = false, "user"
			}
			if err := s.updateRun(ctx, runRef, revision, run); err != nil {
				return err
			}
			if pageTruncated {
				break
			}
			if run.SearchCursor == "" {
				run.SelectionComplete, run.LimitedBy = r.Status == "ok", "none"
				if !run.SelectionComplete {
					run.LimitedBy = "source"
				}
				break
			}
		}
		if len(run.Members) >= run.Options.MaxIssues && run.SearchCursor != "" {
			run.SelectionComplete, run.LimitedBy = false, "user"
		}
	} else {
		seenInput := map[string]bool{}
		processedInput := map[string]bool{}
		for _, id := range run.ProcessedKeys {
			processedInput[id] = true
		}
		knownIDs := memberIDs(run.Members)
		uniqueInputs := make([]string, 0, len(run.Options.Keys))
		for _, id := range run.Options.Keys {
			if !seenInput[id] {
				seenInput[id] = true
				uniqueInputs = append(uniqueInputs, id)
			}
		}
		for _, id := range uniqueInputs {
			if processedInput[id] {
				continue
			}
			if len(run.Members) >= run.Options.MaxIssues {
				break
			}
			r, err := s.Get(ctx, id, run.Options.Fields)
			if err != nil {
				if domain.AsError(err).Code == "NOT_FOUND_OR_NOT_VISIBLE" {
					run.ProcessedKeys = append(run.ProcessedKeys, id)
					processedInput[id] = true
					selectionError := snapshotErr(err)
					selectionError.Message = "input key or ID is not found or visible: " + id
					run.SelectionErrors = append(run.SelectionErrors, selectionError)
					if updateErr := s.updateRun(ctx, runRef, revision, run); updateErr != nil {
						return updateErr
					}
					continue
				}
				return err
			}
			issue := r.Data.(domain.Issue)
			actualID, key := issueIdentity(issue)
			if actualID == "" {
				return domain.Failure("TRANSPORT_FAILED", "issue response has no immutable id", 8)
			}
			if !knownIDs[actualID] {
				b, _ := json.Marshal(issue)
				run.Members = append(run.Members, snapshotMember{ID: actualID, Key: key, Cached: b, FieldStates: fieldStates(issue, run.Options.Fields, r.Meta.FieldStates), ObservedAt: r.Meta.ObservedAt})
				knownIDs[actualID] = true
			}
			run.ProcessedKeys = append(run.ProcessedKeys, id)
			processedInput[id] = true
			if err := s.updateRun(ctx, runRef, revision, run); err != nil {
				return err
			}
		}
		run.SelectionComplete, run.LimitedBy = len(run.ProcessedKeys) == len(uniqueInputs) && len(run.SelectionErrors) == 0, "none"
		if len(run.ProcessedKeys) < len(uniqueInputs) {
			run.LimitedBy = "user"
		} else if len(run.SelectionErrors) > 0 {
			run.LimitedBy = "source"
		}
	}
	ids := make([]string, 0, len(run.Members))
	for _, member := range run.Members {
		ids = append(ids, member.ID)
	}
	membership, err := s.putJSON(ctx, ids)
	if err != nil {
		return err
	}
	run.MembershipRef, run.MembershipSHA256, run.SearchCursor = membership.Ref, membership.SHA256, ""
	return s.updateRun(ctx, runRef, revision, run)
}

func (s *Session) Resume(ctx context.Context, runRef string) (domain.Response, error) {
	var run snapshotRun
	revision, err := s.Store.LoadRun(ctx, runRef, s.Namespace, &run)
	if err != nil {
		return domain.Response{}, err
	}
	if run.Version != 1 {
		return domain.Response{}, domain.Failure("INVALID_REFERENCE", "unsupported snapshot run", 11)
	}
	if err := s.enumerate(ctx, runRef, &revision, &run); err != nil {
		return domain.Response{}, checkpointError(err, runRef)
	}
	r, err := s.continueCapture(ctx, runRef, &revision, &run)
	if err == nil {
		r.Command = "snapshot.resume"
	} else {
		err = checkpointError(err, runRef)
	}
	return r, err
}

func (s *Session) continueCapture(ctx context.Context, runRef string, revision *string, run *snapshotRun) (domain.Response, error) {
	type result struct {
		member snapshotMember
		record runRecord
		err    error
	}
	pending := make([]snapshotMember, 0, len(run.Members))
	for _, member := range run.Members {
		if !run.Records[member.ID].Record.Complete {
			pending = append(pending, member)
		}
	}
	workers := run.Options.Concurrency
	if workers < 1 {
		workers = 4
	}
	workers = min(workers, max(1, len(pending)))
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs, results := make(chan snapshotMember, len(pending)), make(chan result, len(pending))
	var stateMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for member := range jobs {
				stateMu.Lock()
				rr := cloneRunRecord(run.Records[member.ID])
				stateMu.Unlock()
				if rr.NextCursor == nil {
					rr.NextCursor = map[string]string{}
				}
				if rr.SectionCounts == nil {
					rr.SectionCounts = map[string]int{}
				}
				err := s.captureIssue(workCtx, runRef, revision, run, member, &rr, &stateMu)
				results <- result{member: member, record: rr, err: err}
			}
		}()
	}
	for _, member := range pending {
		jobs <- member
	}
	close(jobs)
	go func() { wg.Wait(); close(results) }()
	var fatal error
	for completed := range results {
		if completed.err != nil && workCtx.Err() == nil {
			typed := domain.AsError(completed.err)
			if typed.Exit == 7 || typed.Exit == 11 || typed.Exit == 70 {
				fatal = completed.err
				cancel()
			} else {
				completed.record.Record.Errors = append(completed.record.Record.Errors, snapshotErr(completed.err))
			}
		}
		completed.record.Record.Complete = recordComplete(completed.record.Record, run.Options)
		stateMu.Lock()
		run.Records[completed.member.ID] = cloneRunRecord(completed.record)
		if fatal == nil && ctx.Err() == nil {
			if err := s.updateRun(ctx, runRef, revision, run); err != nil {
				fatal = err
				cancel()
			}
		}
		stateMu.Unlock()
	}
	if ctx.Err() != nil {
		stateMu.Lock()
		_ = s.updateRun(context.WithoutCancel(ctx), runRef, revision, run)
		stateMu.Unlock()
		return domain.Response{}, checkpointError(ctx.Err(), runRef)
	}
	if fatal != nil {
		return domain.Response{}, fatal
	}
	return s.finalize(ctx, runRef, revision, run)
}

func (s *Session) captureIssue(ctx context.Context, runRef string, revision *string, run *snapshotRun, member snapshotMember, rr *runRecord, stateMu *sync.Mutex) error {
	if rr.Record.ID == "" {
		rr.Record = snapshotRecord{ID: member.ID, Fields: map[string]string{}, Sections: map[string]snapshotSection{}, Errors: []snapshotError{}}
	}
	rr.Record.Errors = []snapshotError{}
	if rr.Record.Payload == nil || !fieldsComplete(rr.Record.Fields, run.Options.Fields) {
		var issue domain.Issue
		states := member.FieldStates
		observed := ""
		if rr.Record.Payload == nil && len(member.Cached) > 0 && fieldsComplete(member.FieldStates, run.Options.Fields) {
			if json.Unmarshal(member.Cached, &issue) != nil {
				return domain.Failure("STORAGE_ERROR", "cached issue is invalid", 11)
			}
			observed = member.ObservedAt
		} else {
			r, err := s.Get(ctx, member.ID, run.Options.Fields)
			if err != nil {
				return err
			}
			issue = r.Data.(domain.Issue)
			states, observed = r.Meta.FieldStates, r.Meta.ObservedAt
		}
		id, key := issueIdentity(issue)
		if id == "" || id != member.ID {
			return domain.Failure("TRANSPORT_FAILED", "issue identity changed", 8)
		}
		rr.Record.Key = &key
		if key == "" {
			rr.Record.Key = nil
		}
		if observed == "" {
			observed = now()
		}
		rr.Record.FetchedAt = &observed
		if updated := issueString(issue, "updated"); updated != "" {
			rr.Record.SourceUpdated = &updated
		}
		rr.Record.Fields = fieldStates(issue, run.Options.Fields, states)
		payload, err := s.putJSONMeta(ctx, issue, domain.Meta{Source: "snapshot", Profile: s.Namespace.Profile, Complete: fieldsComplete(rr.Record.Fields, run.Options.Fields), Delivery: "inline", ObservedAt: observed, FieldStates: rr.Record.Fields})
		if err != nil {
			return err
		}
		rr.Record.Payload = &payload
	}
	if !fieldsComplete(rr.Record.Fields, run.Options.Fields) {
		rr.Record.Errors = append(rr.Record.Errors, snapshotError{Code: "PARTIAL_RESULT", Message: "requested issue projection is incomplete"})
	}
	for _, section := range run.Options.Sections {
		state := rr.Record.Sections[section]
		if state.Pages == nil {
			state.Pages = []snapshotBlob{}
		}
		if state.Complete {
			continue
		}
		if section == "description" {
			var issue domain.Issue
			if err := s.loadSnapshotBlob(ctx, *rr.Record.Payload, &issue); err != nil {
				return err
			}
			data := map[string]any{"issue_id": member.ID, "issue_key": member.Key, "section": section}
			if value, ok := issue["description"]; ok {
				data["value"] = value
			}
			page, err := s.putJSON(ctx, data)
			if err != nil {
				return err
			}
			state.Pages, state.Complete = append(state.Pages, page), true
			rr.Record.Sections[section] = state
			if err := s.checkpointRecord(ctx, runRef, revision, run, member.ID, *rr, stateMu); err != nil {
				return err
			}
			continue
		}
		for {
			limit := 100
			if section == "comments" {
				cap := run.Options.MaxComments
				if cap == 0 {
					cap = 1000
				}
				if rr.SectionCounts[section] >= cap {
					return domain.Failure("PARTIAL_RESULT", "comment capture limit reached", 9)
				}
				limit = min(limit, cap-rr.SectionCounts[section])
			}
			r, err := s.section(ctx, member.ID, section, limit, rr.NextCursor[section], true)
			if err != nil {
				return err
			}
			page, err := s.putJSONMeta(ctx, r.Data, r.Meta)
			if err != nil {
				return err
			}
			state.Pages = append(state.Pages, page)
			rr.SectionCounts[section] += pageReturned(r.Data)
			delete(rr.NextCursor, section)
			if r.Meta.Pagination == nil || r.Meta.Pagination.NextCursor == nil {
				state.Complete = r.Status == "ok"
			} else {
				rr.NextCursor[section] = *r.Meta.Pagination.NextCursor
			}
			rr.Record.Sections[section] = state
			if err := s.checkpointRecord(ctx, runRef, revision, run, member.ID, *rr, stateMu); err != nil {
				return err
			}
			if state.Complete {
				break
			}
			if rr.NextCursor[section] == "" {
				return domain.Failure("PARTIAL_RESULT", "section is incomplete", 9)
			}
		}
	}
	return nil
}

func (s *Session) checkpointRecord(ctx context.Context, runRef string, revision *string, run *snapshotRun, id string, rr runRecord, stateMu *sync.Mutex) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	run.Records[id] = cloneRunRecord(rr)
	return s.updateRun(ctx, runRef, revision, run)
}

func (s *Session) finalize(ctx context.Context, runRef string, revision *string, run *snapshotRun) (domain.Response, error) {
	records := make([]snapshotRecord, 0, len(run.Members))
	counts := snapshotCounts{Selected: len(run.Members)}
	allErrors := append([]snapshotError{}, run.SelectionErrors...)
	observations := make([]string, 0, len(run.Members))
	for _, member := range run.Members {
		record := run.Records[member.ID].Record
		if record.ID == "" {
			record = snapshotRecord{ID: member.ID, Fields: map[string]string{}, Sections: map[string]snapshotSection{}, Errors: []snapshotError{{Code: "PARTIAL_RESULT", Message: "issue was not captured"}}}
		}
		records = append(records, record)
		if record.Complete {
			counts.Captured++
		} else {
			counts.Failed++
		}
		allErrors = append(allErrors, record.Errors...)
		if record.FetchedAt != nil {
			observations = append(observations, *record.FetchedAt)
		}
	}
	first, last, err := observationBounds(observations)
	if err != nil {
		return domain.Response{}, err
	}
	recordArtifact, err := s.putJSON(ctx, records)
	if err != nil {
		return domain.Response{}, err
	}
	manifest := snapshotManifest{SchemaVersion: "jiractl.snapshot.v1", CLIVersion: buildinfo.Current(), FirstObservedAt: first, LastObservedAt: last,
		RecordsSHA256: recordArtifact.SHA256, RunRef: runRef,
		Namespace: snapshotNS{BaseURL: s.Namespace.BaseURL, Profile: s.Namespace.Profile, Principal: s.Namespace.Principal}, StartedAt: run.StartedAt, FinishedAt: now(),
		Consistency: "best_effort", Scope: snapshotScope{InputRef: run.InputRef, InputSHA256: run.InputSHA256, Fields: append([]string{}, run.Options.Fields...), Sections: append([]string{}, run.Options.Sections...), MembershipRef: run.MembershipRef, MembershipSHA256: run.MembershipSHA256},
		Counts: counts, SelectionComplete: run.SelectionComplete, LimitedBy: run.LimitedBy, CaptureComplete: counts.Failed == 0, RecordsRef: recordArtifact.Ref, Errors: allErrors}
	finish := manifest.CaptureComplete
	ref, nextRevision, err := s.Store.FinalizeRun(ctx, runRef, s.Namespace, *revision, run, finish, func(ref string) (any, error) {
		manifest.SnapshotRef = ref
		return &manifest, nil
	})
	if err != nil {
		return domain.Response{}, err
	}
	*revision = nextRevision
	manifest.SnapshotRef = ref
	r := snapshotResponse("snapshot.create", s.Namespace.Profile, manifest)
	if !manifest.CaptureComplete || manifest.LimitedBy == "source" || len(manifest.Errors) > 0 {
		partial(&r)
	}
	return r, nil
}

func (s *Session) Show(ctx context.Context, ref string) (domain.Response, error) {
	manifest, err := s.loadManifest(ctx, ref)
	if err != nil {
		return domain.Response{}, err
	}
	r := snapshotResponse("snapshot.show", s.Namespace.Profile, manifest)
	if !manifest.CaptureComplete || manifest.LimitedBy == "source" || len(manifest.Errors) > 0 {
		partial(&r)
	}
	return r, nil
}

func (s *Session) SnapshotRead(ctx context.Context, ref, id, section string, fields []string) (domain.Response, error) {
	manifest, err := s.loadManifest(ctx, ref)
	if err != nil {
		return domain.Response{}, err
	}
	if section != "" && len(fields) > 0 {
		return domain.Response{}, domain.Failure("VALIDATION_FAILED", "section and fields are mutually exclusive", 2)
	}
	if section != "" && !slices.Contains(manifest.Scope.Sections, section) && !(section == "description" && slices.Contains(manifest.Scope.Fields, "description")) {
		return domain.Response{}, domain.Failure("VALIDATION_FAILED", "section is outside snapshot scope", 2)
	}
	for _, field := range fields {
		if !slices.Contains(manifest.Scope.Fields, field) {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "field is outside snapshot projection", 2)
		}
	}
	records, err := s.loadRecords(ctx, manifest)
	if err != nil {
		return domain.Response{}, err
	}
	var found *snapshotRecord
	for i := range records {
		if records[i].ID == id || (records[i].Key != nil && *records[i].Key == id) {
			found = &records[i]
			break
		}
	}
	if found == nil {
		return domain.Response{}, domain.Failure("NOT_FOUND_OR_NOT_VISIBLE", "issue is not present in snapshot", 5)
	}
	if found.Payload == nil {
		return domain.Response{}, domain.Failure("PARTIAL_RESULT", "issue payload is unavailable", 9)
	}
	if section == "description" {
		var issue domain.Issue
		if err := s.loadSnapshotBlob(ctx, *found.Payload, &issue); err != nil {
			return domain.Response{}, err
		}
		data := map[string]any{"issue_id": found.ID, "issue_key": found.Key, "section": section}
		if value, ok := issue["description"]; ok {
			data["value"] = value
		}
		r := snapshotResponse("snapshot.read", s.Namespace.Profile, data)
		if state := found.Fields["description"]; state != "available" && state != "null" {
			partial(&r)
			r.Meta.FieldStates = map[string]string{"description": state}
		}
		if found.FetchedAt != nil {
			r.Meta.ObservedAt = *found.FetchedAt
		}
		return r, nil
	}
	if section != "" {
		state := found.Sections[section]
		items := make([]json.RawMessage, 0)
		for _, descriptor := range state.Pages {
			var page struct {
				Items []json.RawMessage `json:"items"`
			}
			if err := s.loadSnapshotBlob(ctx, descriptor, &page); err != nil {
				return domain.Response{}, err
			}
			items = append(items, page.Items...)
		}
		data := map[string]any{"issue_id": found.ID, "issue_key": found.Key, "section": section, "items": items}
		r := snapshotResponse("snapshot.read", s.Namespace.Profile, data)
		if !state.Complete {
			partial(&r)
		}
		return r, nil
	}
	var issue domain.Issue
	if err := s.loadSnapshotBlob(ctx, *found.Payload, &issue); err != nil {
		return domain.Response{}, err
	}
	if len(fields) > 0 {
		projected := domain.Issue{"id": issue["id"], "key": issue["key"]}
		custom := map[string]json.RawMessage{}
		for _, field := range fields {
			if value, ok := issueField(issue, field); ok {
				if strings.HasPrefix(field, "custom_fields.") {
					custom[strings.TrimPrefix(field, "custom_fields.")] = value
				} else {
					projected[field] = value
				}
			}
		}
		if len(custom) > 0 {
			projected["custom_fields"] = raw(custom)
		}
		issue = projected
	}
	r := snapshotResponse("snapshot.read", s.Namespace.Profile, issue)
	requested := fields
	if len(requested) == 0 {
		requested = manifest.Scope.Fields
	}
	for _, field := range requested {
		state := found.Fields[field]
		if state != "available" && state != "null" {
			partial(&r)
			if r.Meta.FieldStates == nil {
				r.Meta.FieldStates = map[string]string{}
			}
			r.Meta.FieldStates[field] = state
		}
	}
	if found.FetchedAt != nil {
		r.Meta.ObservedAt = *found.FetchedAt
	}
	return r, nil
}

func (s *Session) Diff(ctx context.Context, beforeRef, afterRef string, fields []string) (domain.Response, error) {
	before, err := s.loadManifest(ctx, beforeRef)
	if err != nil {
		return domain.Response{}, err
	}
	after, err := s.loadManifest(ctx, afterRef)
	if err != nil {
		return domain.Response{}, err
	}
	if before.Namespace != after.Namespace {
		return domain.Response{}, domain.Failure("INVALID_REFERENCE", "snapshot namespaces differ", 11)
	}
	if before.Scope.InputSHA256 != after.Scope.InputSHA256 {
		return domain.Response{}, domain.Failure("PRECONDITION_FAILED", "snapshot selection inputs differ", 7)
	}
	if len(fields) == 0 {
		fields = slices.Clone(brief)
	}
	for _, field := range fields {
		if !slices.Contains(before.Scope.Fields, field) || !slices.Contains(after.Scope.Fields, field) {
			return domain.Response{}, domain.Failure("VALIDATION_FAILED", "field is outside snapshot projection", 2)
		}
	}
	br, err := s.loadRecords(ctx, before)
	if err != nil {
		return domain.Response{}, err
	}
	ar, err := s.loadRecords(ctx, after)
	if err != nil {
		return domain.Response{}, err
	}
	bm, am := recordMap(br), recordMap(ar)
	ids := map[string]bool{}
	for id := range bm {
		ids[id] = true
	}
	for id := range am {
		ids[id] = true
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	added, removed, changed, unknown := []any{}, []any{}, []any{}, []any{}
	for _, id := range ordered {
		b, bok := bm[id]
		a, aok := am[id]
		if !bok || !aok {
			if !before.SelectionComplete || !after.SelectionComplete || !before.CaptureComplete || !after.CaptureComplete {
				unknown = append(unknown, map[string]any{"id": id, "reason": "incomplete_membership"})
			} else if !bok {
				added = append(added, map[string]any{"id": id, "key": a.Key})
			} else {
				removed = append(removed, map[string]any{"id": id, "key": b.Key})
			}
			continue
		}
		if !b.Complete || !a.Complete || b.Payload == nil || a.Payload == nil {
			unknown = append(unknown, map[string]any{"id": id, "reason": "incomplete_record"})
			continue
		}
		var bi, ai domain.Issue
		if err := s.loadSnapshotBlob(ctx, *b.Payload, &bi); err != nil {
			return domain.Response{}, err
		}
		if err := s.loadSnapshotBlob(ctx, *a.Payload, &ai); err != nil {
			return domain.Response{}, err
		}
		delta := map[string]any{}
		for _, field := range fields {
			bv, bp := issueField(bi, field)
			av, ap := issueField(ai, field)
			if bp != ap || !jsonEqual(bv, av) {
				delta[field] = map[string]any{"before": rawOrNil(bv, bp), "after": rawOrNil(av, ap)}
			}
		}
		if len(delta) > 0 {
			changed = append(changed, map[string]any{"id": id, "key": a.Key, "fields": delta})
		}
	}
	data := map[string]any{"before": beforeRef, "after": afterRef, "fields": fields, "added": added, "removed": removed, "changed": changed, "unknown": unknown}
	r := snapshotResponse("snapshot.diff", s.Namespace.Profile, data)
	if len(unknown) > 0 {
		partial(&r)
	}
	return r, nil
}

func (s *Session) loadManifest(ctx context.Context, ref string) (snapshotManifest, error) {
	var m snapshotManifest
	if err := s.Store.Load(ctx, ref, s.Namespace, &m); err != nil {
		return m, err
	}
	if m.SnapshotRef != ref {
		return m, domain.Failure("INVALID_REFERENCE", "snapshot self reference mismatch", 11)
	}
	if s.Namespace.Principal == "" {
		s.Namespace.Principal = m.Namespace.Principal
	}
	for _, descriptor := range []snapshotBlob{{Ref: m.Scope.InputRef, SHA256: m.Scope.InputSHA256}, {Ref: m.Scope.MembershipRef, SHA256: m.Scope.MembershipSHA256}, {Ref: m.RecordsRef, SHA256: m.RecordsSHA256}} {
		if _, _, err := s.verifiedBlob(ctx, descriptor); err != nil {
			return m, err
		}
	}
	return m, nil
}
func (s *Session) loadRecords(ctx context.Context, m snapshotManifest) ([]snapshotRecord, error) {
	var records []snapshotRecord
	if err := s.Store.Load(ctx, m.RecordsRef, s.Namespace, &records); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(records)
	if digest(b) != m.RecordsSHA256 {
		return nil, domain.Failure("STORAGE_ERROR", "snapshot record checksum mismatch", 11)
	}
	return records, nil
}
func (s *Session) putJSON(ctx context.Context, value any) (snapshotBlob, error) {
	return s.putJSONMeta(ctx, value, domain.Meta{Source: "snapshot", Profile: s.Namespace.Profile, Complete: true, Delivery: "inline"})
}

func (s *Session) putJSONMeta(ctx context.Context, value any, meta domain.Meta) (snapshotBlob, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return snapshotBlob{}, domain.Failure("INTERNAL_ERROR", "snapshot encoding failed", 70)
	}
	a, err := s.Store.Put(ctx, s.Namespace, b, meta)
	if err != nil {
		return snapshotBlob{}, err
	}
	return snapshotBlob{Ref: a.Ref, SHA256: a.SHA256}, nil
}

func (s *Session) verifiedBlob(ctx context.Context, descriptor snapshotBlob) ([]byte, domain.Meta, error) {
	b, meta, err := s.Store.Get(ctx, descriptor.Ref, s.Namespace)
	if err != nil {
		return nil, meta, err
	}
	if digest(b) != descriptor.SHA256 {
		return nil, meta, domain.Failure("STORAGE_ERROR", "snapshot descriptor checksum mismatch", 11)
	}
	return b, meta, nil
}

func (s *Session) loadSnapshotBlob(ctx context.Context, descriptor snapshotBlob, out any) error {
	b, _, err := s.verifiedBlob(ctx, descriptor)
	if err != nil {
		return err
	}
	if out == nil || json.Unmarshal(b, out) != nil {
		return domain.Failure("STORAGE_ERROR", "snapshot payload is invalid", 11)
	}
	return nil
}
func snapshotResponse(command, profile string, data any) domain.Response {
	r := domain.Success(command, profile, "snapshot", data)
	r.Meta.ObservedAt = now()
	return r
}
func checkpointError(err error, runRef string) error {
	e := domain.AsError(err)
	if err == context.Canceled || err == context.DeadlineExceeded {
		e = domain.Failure("DEADLINE_EXCEEDED", "snapshot capture interrupted", 8)
		if err == context.Canceled {
			e = domain.Failure("INTERRUPTED", "snapshot capture interrupted", 130)
		}
		e.Retryable = true
	}
	recovery := map[string]any{}
	for key, value := range e.Recovery {
		recovery[key] = value
	}
	recovery["run_ref"] = runRef
	e.Recovery = recovery
	return e
}

func observationBounds(values []string) (*string, *string, error) {
	var first, last *string
	var firstTime, lastTime time.Time
	for _, value := range values {
		observed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return nil, nil, domain.Failure("STORAGE_ERROR", "snapshot observation time is invalid", 11)
		}
		if first == nil || observed.Before(firstTime) {
			copy := value
			first, firstTime = &copy, observed
		}
		if last == nil || observed.After(lastTime) {
			copy := value
			last, lastTime = &copy, observed
		}
	}
	return first, last, nil
}

func (s *Session) updateRun(ctx context.Context, runRef string, revision *string, run *snapshotRun) error {
	next, err := s.Store.UpdateRun(ctx, runRef, s.Namespace, *revision, run)
	if err != nil {
		return err
	}
	*revision = next
	return nil
}

func cloneRunRecord(in runRecord) runRecord {
	out := in
	out.NextCursor = cloneStringMap(in.NextCursor)
	out.SectionCounts = cloneIntMap(in.SectionCounts)
	out.Record.Fields = cloneStringMap(in.Record.Fields)
	if in.Record.Errors != nil {
		out.Record.Errors = append([]snapshotError{}, in.Record.Errors...)
	}
	out.Record.Sections = make(map[string]snapshotSection, len(in.Record.Sections))
	for name, section := range in.Record.Sections {
		if section.Pages != nil {
			section.Pages = append([]snapshotBlob{}, section.Pages...)
		}
		out.Record.Sections[name] = section
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneIntMap(in map[string]int) map[string]int {
	if in == nil {
		return nil
	}
	out := make(map[string]int, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
func snapshotErr(err error) snapshotError {
	e := domain.AsError(err)
	return snapshotError{Code: e.Code, Message: e.Message, Retryable: e.Retryable}
}
func memberIDs(ms []snapshotMember) map[string]bool {
	out := map[string]bool{}
	for _, m := range ms {
		out[m.ID] = true
	}
	return out
}
func issueIdentity(issue domain.Issue) (string, string) {
	return issueString(issue, "id"), issueString(issue, "key")
}
func issueString(issue domain.Issue, key string) string {
	var s string
	_ = json.Unmarshal(issue[key], &s)
	return s
}
func fieldStates(issue domain.Issue, fields []string, known map[string]string) map[string]string {
	out := map[string]string{}
	id := issueString(issue, "id")
	for _, f := range fields {
		state, ok := known[id+"."+f]
		if !ok {
			state, ok = known[f]
		}
		if ok {
			out[f] = state
			continue
		}
		v, ok := issueField(issue, f)
		if !ok {
			out[f] = "unknown"
		} else if string(v) == "null" {
			out[f] = "null"
		} else {
			out[f] = "available"
		}
	}
	return out
}
func issueField(issue domain.Issue, field string) (json.RawMessage, bool) {
	if !strings.HasPrefix(field, "custom_fields.") {
		v, ok := issue[field]
		return v, ok
	}
	var custom map[string]json.RawMessage
	if json.Unmarshal(issue["custom_fields"], &custom) != nil {
		return nil, false
	}
	v, ok := custom[strings.TrimPrefix(field, "custom_fields.")]
	return v, ok
}
func recordComplete(r snapshotRecord, opts CaptureOptions) bool {
	if r.Payload == nil {
		return false
	}
	if !fieldsComplete(r.Fields, opts.Fields) {
		return false
	}
	for _, section := range opts.Sections {
		if !r.Sections[section].Complete {
			return false
		}
	}
	return true
}

func fieldsComplete(states map[string]string, fields []string) bool {
	for _, field := range fields {
		if states[field] != "available" && states[field] != "null" {
			return false
		}
	}
	return true
}
func pageReturned(data any) int {
	m, ok := data.(map[string]any)
	if !ok {
		return 0
	}
	p, ok := m["page"].(domain.Pagination)
	if !ok {
		return 0
	}
	return p.Returned
}
func recordMap(records []snapshotRecord) map[string]snapshotRecord {
	m := map[string]snapshotRecord{}
	for _, r := range records {
		m[r.ID] = r
	}
	return m
}
func jsonEqual(a, b json.RawMessage) bool { return string(a) == string(b) }
func rawOrNil(v json.RawMessage, present bool) any {
	if !present {
		return nil
	}
	var x any
	_ = json.Unmarshal(v, &x)
	return x
}
func digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func now() string            { return time.Now().UTC().Format(time.RFC3339Nano) }
