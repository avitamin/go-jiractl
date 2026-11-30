package change

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"time"

	jirahttp "github.com/avitamin/go-jiractl/internal/adapters/http"
	"github.com/avitamin/go-jiractl/internal/application"
	"github.com/avitamin/go-jiractl/internal/changeauth"
	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

type jira interface {
	application.Reader
	Observe(context.Context, string, map[string]any) (map[string]any, error)
	SendChange(context.Context, string, string, map[string]any) (map[string]any, error)
}

type access struct {
	ttl        time.Duration
	rule       func(string, string, string, string, string) (changeauth.Rule, error)
	approve    func(context.Context, string, []byte, []byte) ([]byte, error)
	verify     func(string, []byte, []byte) error
	client     func() (jira, error)
	connection [32]byte
}

type Service struct {
	store     *store.Store
	profile   config.Profile
	authority func() (access, error)
	now       func() time.Time
}

func New(s *store.Store, profile config.Profile) *Service {
	return &Service{store: s, profile: profile, now: time.Now, authority: func() (access, error) {
		policy, err := changeauth.Load()
		if err != nil {
			return access{}, err
		}
		site, err := policy.Site(profile.BaseURL)
		if err != nil {
			return access{}, err
		}
		// Working profile only selects an existing site. The transport uses
		// exclusively the credential source and TLS roots of that trusted site.
		trusted := config.Profile{Name: profile.Name, BaseURL: site.BaseURL, Deployment: "server_dc", PATEnv: site.PATEnv}
		connection := sha256.New()
		for _, value := range []string{site.BaseURL, site.PATEnv} {
			connection.Write([]byte(value))
			connection.Write([]byte{0})
		}
		connection.Write(site.CAPEM)
		var fingerprint [32]byte
		copy(fingerprint[:], connection.Sum(nil))
		return access{ttl: policy.PlanTTL, rule: site.Rule, approve: policy.Approve, verify: policy.Verify,
			client: func() (jira, error) { return jirahttp.NewWriteClient(trusted, site.CAPEM) }, connection: fingerprint}, nil
	}}
}

func (s *Service) live(ctx context.Context, auth access) (jira, string, error) {
	client, err := auth.client()
	if err != nil {
		return nil, "", err
	}
	session := application.Session{Client: client}
	if err := session.Identity(ctx); err != nil {
		return nil, "", err
	}
	return client, session.Namespace.Principal, nil
}

func (s *Service) Plan(ctx context.Context, op string, raw []byte) (Plan, error) {
	input, err := ParseInput(op, raw)
	if err != nil {
		return Plan{}, err
	}
	auth, err := s.authority()
	if err != nil {
		return Plan{}, err
	}
	client, principal, err := s.live(ctx, auth)
	if err != nil {
		return Plan{}, err
	}
	state, err := client.Observe(ctx, op, input)
	if err != nil {
		return Plan{}, err
	}
	if str(state, "issue_id") == "" || str(state, "issue_key") == "" || str(state, "project_id") == "" {
		return Plan{}, stale("issue or project identity is unavailable")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return Plan{}, err
	}
	now := s.now().UTC()
	p := Plan{Ref: "p_" + hex.EncodeToString(id[:]), Payload: Payload{
		Version: "jiractl.plan.v1", Operation: op, ProjectID: str(state, "project_id"), BaseURL: s.profile.BaseURL,
		Principal: principal, Profile: s.profile.Name, Created: now, Expires: now.Add(auth.ttl), Input: input,
		Expected: state, Concurrency: "best_effort"}}
	rule, err := s.ruleFor(ctx, p, auth)
	if err != nil {
		return Plan{}, err
	}
	p.Payload.Risk = rule.Risk
	p.Digest, err = p.hash()
	if err != nil {
		return Plan{}, err
	}
	planBytes, err := canonical(p)
	if err != nil {
		return Plan{}, err
	}
	if err := s.store.SaveChange(ctx, p.Ref, s.profile.Name, planBytes); err != nil {
		return Plan{}, err
	}
	return p, nil
}

func (s *Service) load(ctx context.Context, ref string) (store.ChangeRecord, Plan, error) {
	rec, err := s.store.Change(ctx, ref, s.profile.Name)
	if err != nil {
		return rec, Plan{}, err
	}
	var p Plan
	dec := json.NewDecoder(bytes.NewReader(rec.Plan))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return rec, p, denied("stored plan is invalid")
	}
	hash, err := p.hash()
	if err != nil || p.Ref != ref || p.Payload.Profile != s.profile.Name || p.Payload.BaseURL != s.profile.BaseURL || p.Digest != hash || p.Payload.Version != "jiractl.plan.v1" {
		return rec, p, denied("plan identity, profile, target or digest mismatch")
	}
	return rec, p, nil
}

func (s *Service) ruleFor(ctx context.Context, p Plan, auth access) (changeauth.Rule, error) {
	state, in := p.Payload.Expected, p.Payload.Input
	if p.Payload.ProjectID == "" || p.Payload.ProjectID != str(state, "project_id") || str(state, "issue_id") == "" {
		return changeauth.Rule{}, denied("plan project and observed target must match")
	}
	rule, err := auth.rule(p.Payload.ProjectID, p.Payload.Operation, str(state, "from_status_id"), str(in, "transition_id"), str(state, "to_status_id"))
	if err != nil {
		return rule, err
	}
	if rule.Risk != "low" && rule.Risk != "medium" {
		return rule, denied("unknown confirmation level")
	}
	_, hasMergeRequest := in["merge_request_url"]
	if rule.RequireMergeRequestURL && !hasMergeRequest {
		return rule, stale("this transition requires merge_request_url from the GitLab merge request for this issue")
	}
	if hasMergeRequest && !rule.RequireMergeRequestURL {
		return rule, stale("the selected transition has no merge request URL rule")
	}
	handoff, provided := in["handoff"].(map[string]any)
	if rule.Handoff && !provided {
		return rule, stale("this transition requires a published handoff comment")
	}
	if provided {
		rec, comment, err := s.load(ctx, str(handoff, "comment_plan_ref"))
		if err != nil {
			return rule, err
		}
		var receipt struct {
			Result map[string]any `json:"result"`
		}
		body, present := state["comment_body"].(string)
		if rec.State != "applied" || comment.Payload.Operation != "comment.add" || comment.Payload.Principal != p.Payload.Principal ||
			comment.Payload.ProjectID != p.Payload.ProjectID || str(comment.Payload.Expected, "issue_id") != str(state, "issue_id") ||
			json.Unmarshal(rec.Receipt, &receipt) != nil || str(receipt.Result, "comment_id") != str(handoff, "comment_id") ||
			!present || body != str(comment.Payload.Input, "body") || !sameVisibility(comment.Payload.Input["visibility"], state["comment_visibility"]) {
			return rule, stale("handoff must match the confirmed comment, its issue and its complete published text")
		}
	}
	return rule, nil
}

func (s *Service) current(ctx context.Context, p Plan, auth access) error {
	now := s.now()
	if now.Before(p.Payload.Created) || !now.Before(p.Payload.Expires) || p.Payload.Expires.After(p.Payload.Created.Add(auth.ttl)) {
		return stale("plan expired or has an invalid validity interval; prepare a new plan")
	}
	rule, err := s.ruleFor(ctx, p, auth)
	if err != nil {
		return err
	}
	if rule.Risk != p.Payload.Risk {
		return denied("confirmation level changed; prepare a new plan")
	}
	return nil
}

func (s *Service) Show(ctx context.Context, ref string) (map[string]any, error) {
	rec, p, err := s.load(ctx, ref)
	if err != nil {
		return nil, err
	}
	return map[string]any{"plan": p, "state": rec.State}, nil
}

func (s *Service) Approve(ctx context.Context, ref string) (map[string]any, error) {
	rec, p, err := s.load(ctx, ref)
	if err != nil {
		return nil, err
	}
	if rec.State != "planned" && rec.State != "approved" {
		return nil, stale("plan is no longer available for approval")
	}
	auth, err := s.authority()
	if err != nil {
		return nil, err
	}
	if err := s.current(ctx, p, auth); err != nil {
		return nil, err
	}
	display, err := p.preview()
	if err != nil {
		return nil, err
	}
	// Human input must end when either the command or the plan expires.
	expired := stale("plan expired before approval; prepare a new plan")
	inputCtx, stop := context.WithTimeoutCause(ctx, p.Payload.Expires.Sub(s.now()), expired)
	defer stop()
	token, err := auth.approve(inputCtx, p.Payload.Risk, p.message(), display)
	if errors.Is(context.Cause(inputCtx), expired) {
		return nil, expired
	}
	if f := domain.ContextError(ctx.Err()); f != nil {
		return nil, f
	}
	if err != nil {
		return nil, err
	}
	// The user may have spent time reviewing the plan or changed policy.
	auth, err = s.authority()
	if err != nil {
		return nil, err
	}
	if err := s.current(ctx, p, auth); err != nil {
		return nil, err
	}
	if err := auth.verify(p.Payload.Risk, p.message(), token); err != nil {
		return nil, err
	}
	if err := s.store.ApproveChange(ctx, ref, s.profile.Name, rec.Plan, token); err != nil {
		return nil, err
	}
	return map[string]any{"plan_ref": ref, "risk": p.Payload.Risk, "state": "approved", "expires_at": p.Payload.Expires}, nil
}

func uncertain(ref string) error {
	e := domain.Failure("WRITE_OUTCOME_UNKNOWN", "a request may already have been sent; check the result before taking further action", 10)
	e.Recovery = map[string]any{"action": "change.reconcile", "plan_ref": ref,
		"hint": "If the site policy was removed, use change show to find the issue and compare it using the same Jira site and principal with read access."}
	return e
}

func previous(rec store.ChangeRecord) (json.RawMessage, error) {
	switch rec.State {
	case "applied":
		if !json.Valid(rec.Receipt) {
			return nil, domain.Failure("STORAGE_ERROR", "stored receipt is unreadable; this plan cannot be sent again", 11)
		}
		return json.RawMessage(rec.Receipt), nil
	case "applying", "outcome_unknown":
		return nil, uncertain(rec.Ref)
	case "failed":
		return nil, stale("previous dispatch failed; this plan cannot be sent again")
	default:
		e := domain.Failure("POLICY_DENIED", "the owner must approve this exact plan in their terminal", 12)
		e.Recovery = map[string]any{"action": "change.approve", "actor": "owner", "plan_ref": rec.Ref}
		return nil, e
	}
}

func (s *Service) preflight(ctx context.Context, rec store.ChangeRecord, p Plan) (jira, error) {
	auth, err := s.authority()
	if err != nil {
		return nil, err
	}
	if err := s.current(ctx, p, auth); err != nil {
		return nil, err
	}
	if err := auth.verify(p.Payload.Risk, p.message(), rec.Approval); err != nil {
		return nil, err
	}
	client, principal, err := s.live(ctx, auth)
	if err != nil {
		return nil, err
	}
	if principal != p.Payload.Principal {
		return nil, denied("Jira principal changed")
	}
	observed, err := client.Observe(ctx, p.Payload.Operation, p.Payload.Input)
	if err != nil {
		return nil, err
	}
	before, err := canonical(p.Payload.Expected)
	if err != nil {
		return nil, err
	}
	after, err := canonical(observed)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(before, after) {
		return nil, stale("issue, metadata or handoff changed; prepare a new plan")
	}
	fresh, err := s.authority()
	if err != nil {
		return nil, err
	}
	if fresh.connection != auth.connection {
		return nil, denied("trusted connection settings changed during verification")
	}
	if err := s.current(ctx, p, fresh); err != nil {
		return nil, err
	}
	if err := fresh.verify(p.Payload.Risk, p.message(), rec.Approval); err != nil {
		return nil, err
	}
	return client, nil
}

func (s *Service) onClaimConflict(ctx context.Context, ref string, cause error) (json.RawMessage, error) {
	// A competing apply may have completed while this caller read Jira.
	latest, err := s.store.Change(ctx, ref, s.profile.Name)
	if err == nil && latest.State != "approved" {
		return previous(latest)
	}
	return nil, cause
}

func (s *Service) Apply(ctx context.Context, ref string) (json.RawMessage, error) {
	rec, p, err := s.load(ctx, ref)
	if err != nil {
		return nil, err
	}
	if rec.State != "approved" {
		return previous(rec)
	}
	client, err := s.preflight(ctx, rec, p)
	if err != nil {
		return s.onClaimConflict(ctx, ref, err)
	}
	if err := s.store.ReserveChange(ctx, rec); err != nil {
		return s.onClaimConflict(ctx, ref, err)
	}
	// Always address the verified immutable Jira ID on the wire, including
	// when the owner prepared the plan using its human-readable issue key.
	wireInput := maps.Clone(p.Payload.Input)
	issueID := str(p.Payload.Expected, "issue_id")
	wireInput["issue"] = issueID
	var result map[string]any
	var sendErr error
	if !s.now().Before(p.Payload.Expires) {
		sendErr = stale("plan expired before dispatch")
	} else if ctx.Err() != nil {
		sendErr = stale("operation cancelled before dispatch")
	} else {
		result, sendErr = client.SendChange(ctx, p.Payload.Operation, issueID, wireInput)
	}
	// Persist the final state even if the send exhausted the caller's deadline.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if sendErr != nil {
		state := "outcome_unknown"
		e := domain.AsError(sendErr)
		switch e.Code {
		case "FORBIDDEN", "AUTHENTICATION_FAILED", "NOT_FOUND_OR_NOT_VISIBLE", "VALIDATION_FAILED", "INVALID_ARGUMENT", "PRECONDITION_FAILED":
			state = "failed"
		}
		if err := s.store.FinishChange(finish, ref, s.profile.Name, state, nil); err != nil || state == "outcome_unknown" {
			return nil, uncertain(ref)
		}
		return nil, sendErr
	}
	receipt, err := json.Marshal(map[string]any{"plan_ref": ref, "digest": p.Digest, "operation": p.Payload.Operation, "issue_id": issueID,
		"state": "applied", "concurrency_guarantee": p.Payload.Concurrency, "result": result})
	if err != nil {
		return nil, uncertain(ref)
	}
	if err := s.store.FinishChange(finish, ref, s.profile.Name, "applied", receipt); err != nil {
		return nil, uncertain(ref)
	}
	return receipt, nil
}

func (s *Service) Reconcile(ctx context.Context, ref string) (map[string]any, error) {
	rec, p, err := s.load(ctx, ref)
	if err != nil {
		return nil, err
	}
	auth, err := s.authority()
	if err != nil {
		f := *domain.AsError(err)
		f.Recovery = map[string]any{"action": "change.show", "plan_ref": ref,
			"issue_id": str(p.Payload.Expected, "issue_id"),
			"hint":     "Read the saved plan with change show. Use the same Jira site and principal with read access to compare issue get fields or issue section comments."}
		return nil, &f
	}
	client, principal, err := s.live(ctx, auth)
	if err != nil {
		return nil, err
	}
	if principal != p.Payload.Principal {
		return nil, denied("Jira principal changed")
	}
	id := str(p.Payload.Expected, "issue_id")
	evidence := map[string]any{"plan_ref": ref, "state": rec.State, "issue_id": id, "authorship_verified": false}
	if p.Payload.Operation == "comment.add" {
		var page struct {
			Comments []struct {
				ID, Body   string
				Visibility any
			}
			Total *int
		}
		if err := client.Read(ctx, "comments", id, url.Values{"maxResults": {"50"}}, nil, &page); err != nil {
			return nil, err
		}
		ids := []string{}
		for _, c := range page.Comments {
			if c.ID != "" && c.Body == str(p.Payload.Input, "body") && sameVisibility(p.Payload.Input["visibility"], c.Visibility) {
				ids = append(ids, c.ID)
			}
		}
		evidence["matching_comment_ids"] = ids
		evidence["inspected"] = len(page.Comments)
		evidence["complete"] = page.Total != nil && *page.Total == len(page.Comments)
		return evidence, nil
	}
	field := "description"
	if p.Payload.Operation == "issue.transition" {
		field = "status"
	}
	var issue struct {
		ID     string
		Fields map[string]json.RawMessage
	}
	if err := client.Read(ctx, "issue", id, url.Values{"fields": {field}}, nil, &issue); err != nil {
		return nil, err
	}
	if issue.ID != id {
		return nil, stale("read returned a different issue")
	}
	raw, ok := issue.Fields[field]
	if !ok {
		return nil, stale("requested field was absent")
	}
	if field == "status" {
		var status struct{ ID string }
		if json.Unmarshal(raw, &status) != nil || status.ID == "" {
			return nil, stale("current status unavailable")
		}
		evidence["observed_status_id"] = status.ID
		evidence["matches"] = status.ID == str(p.Payload.Expected, "to_status_id")
	} else {
		var value *string
		if json.Unmarshal(raw, &value) != nil {
			return nil, stale("current description unavailable")
		}
		fields, ok := p.Payload.Input["fields"].(map[string]any)
		if !ok {
			return nil, denied("stored description input is invalid")
		}
		wanted, _ := canonical(fields["description"])
		got, _ := canonical(value)
		evidence["matches"] = bytes.Equal(got, wanted)
	}
	return evidence, nil
}

func sameVisibility(requested, observed any) bool {
	want, _ := requested.(map[string]any)
	got, isObject := observed.(map[string]any)
	if len(want) == 0 {
		return observed == nil || (isObject && len(got) == 0)
	}
	return str(want, "type") != "" && str(want, "type") == str(got, "type") && str(want, "value") == str(got, "value")
}

func (s *Service) Namespace(ctx context.Context, ref string) (domain.Namespace, error) {
	_, p, err := s.load(ctx, ref)
	if err != nil {
		return domain.Namespace{}, err
	}
	return domain.Namespace{Kind: "jira", Profile: p.Payload.Profile, BaseURL: p.Payload.BaseURL, Principal: p.Payload.Principal, SchemaVersion: domain.SchemaVersion}, nil
}
