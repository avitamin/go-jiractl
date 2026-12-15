package change

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/avitamin/go-jiractl/internal/store"
)

// v3 is exclusively a signed two-step transition, or its transition-only continuation.
func (p Plan) validSteps(rec store.ChangeRecord) bool {
	v := p.Payload
	if v.Version != planV3 {
		return (v.Version == planV1 || v.Version == planV2) && v.Steps == nil && v.Resume == nil && rec.Step == "" && rec.CommentID == "" && (len(v.Rules) == 0 || v.Rules[0].HandoffMode == "")
	}
	if v.Operation != "issue.transition" || v.Risk != "medium" || len(v.Rules) != 2 || v.Rules[0].HandoffMode != commentFirst || !v.Rules[0].Handoff || v.Rules[1].Operation != "comment.add" || p.handoffComment() == nil {
		return false
	}
	if v.Resume != nil {
		return v.Resume.Ref != "" && v.Resume.CommentID != "" && v.Resume.CommentID == rec.CommentID && slices.Equal(v.Steps, []string{"issue.transition"})
	}
	return slices.Equal(v.Steps, []string{"comment.add", "issue.transition"})
}

func (s *Service) describeSteps(out map[string]any, rec store.ChangeRecord, p Plan) {
	if rec.Step == "comment_saved" {
		out["next_action"] = "change.apply"
		if !s.now().Before(p.Payload.Expires) {
			out["next_action"] = "change.plan --resume"
		} else if rec.State == "planned" {
			out["next_action"] = "change.approve"
		}
	} else if rec.State == "applying" || rec.State == "outcome_unknown" {
		out["next_action"] = "change.reconcile"
	}
	out["handoff_mode"] = commentFirst
	out["comment_state"], out["transition_state"] = "pending", "pending"
	if rec.CommentID != "" {
		out["comment_id"], out["comment_status_code"], out["comment_state"] = rec.CommentID, 201, "published"
	}
	switch rec.Step {
	case "comment_sending", "transition_sending":
		key := "comment_state"
		if rec.Step == "transition_sending" {
			key = "transition_state"
		}
		out[key] = rec.State
	case "superseded":
		out["transition_state"] = "superseded"
	}
	if rec.State == "applied" {
		out["transition_state"], out["transition_status_code"] = "applied", 204
	}
}

func verifySavedComment(ctx context.Context, client jira, rec store.ChangeRecord, p Plan) error {
	var baseline commentBaseline
	if json.Unmarshal(rec.Baseline, &baseline) != nil || !baseline.Complete || baseline.IDs == nil || slices.Contains(baseline.IDs, rec.CommentID) {
		return stale("cannot verify a new comment against the saved baseline")
	}
	return client.VerifyComment(ctx, str(p.Payload.Expected, "issue_id"), rec.CommentID, p.Payload.Principal, p.handoffComment())
}

// Resume only transfers a known published comment. Never infer an ID from matching text.
func (s *Service) Resume(ctx context.Context, ref string) (Plan, error) {
	rec, p, err := s.load(ctx, ref)
	if err != nil {
		return Plan{}, err
	}
	if p.Payload.Version != planV3 || rec.Step != "comment_saved" || rec.CommentID == "" || s.now().Before(p.Payload.Expires) {
		return Plan{}, stale("resume requires an expired comment_first plan with a saved comment and an unsent transition")
	}
	auth, err := s.authority()
	if err != nil {
		return Plan{}, err
	}
	if rec.State == "applying" || rec.State == "approved" {
		if err := verifyApproval(auth, p, rec.Approval); err != nil {
			return Plan{}, err
		}
	} else if rec.State != "planned" || p.Payload.Resume == nil {
		return Plan{}, stale("cannot resume this dispatch")
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return Plan{}, err
	}
	p.Ref = "p_" + hex.EncodeToString(id[:])
	p.Payload.Created = s.now().UTC()
	p.Payload.Expires = p.Payload.Created.Add(auth.ttl)
	p.Payload.Steps = []string{"issue.transition"}
	p.Payload.Resume = &continuation{Ref: ref, CommentID: rec.CommentID}
	if err = s.current(ctx, p, auth); err != nil {
		return Plan{}, err
	}
	client, err := s.checkTarget(ctx, auth, p)
	if err != nil {
		return Plan{}, err
	}
	if err = verifySavedComment(ctx, client, rec, p); err != nil {
		return Plan{}, err
	}
	p.Digest, err = p.hash()
	if err != nil {
		return Plan{}, err
	}
	raw, err := canonical(p)
	if err != nil {
		return Plan{}, err
	}
	if err = s.store.ResumeChange(ctx, rec, p.Ref, raw); err != nil {
		return Plan{}, err
	}
	return p, nil
}

func (s *Service) applyHandoff(ctx context.Context, rec store.ChangeRecord, p Plan) (json.RawMessage, error) {
	if rec.State != "approved" && !(rec.State == "applying" && rec.Step == "comment_saved") {
		return previous(rec)
	}
	if rec.CommentID == "" {
		if rec.State != "approved" || rec.Step != "" || p.Payload.Resume != nil {
			return nil, uncertain(rec.Ref)
		}
		client, err := s.preflight(ctx, rec, p)
		if err != nil {
			return s.onClaimConflict(ctx, rec.Ref, err)
		}
		issue := str(p.Payload.Expected, "issue_id")
		scan := scanComments(ctx, client, issue, nil, p.Payload.Principal, nil)
		if !scan.Baseline.Complete {
			return nil, stale("incomplete comment baseline; nothing sent")
		}
		baseline, err := json.Marshal(scan.Baseline)
		if err != nil {
			return nil, err
		}
		client, err = s.preflight(ctx, rec, p)
		if err != nil {
			return s.onClaimConflict(ctx, rec.Ref, err)
		}
		if err = s.store.ReserveChange(ctx, rec, baseline); err != nil {
			return s.onClaimConflict(ctx, rec.Ref, err)
		}
		comment := maps.Clone(p.handoffComment())
		comment["issue"] = issue
		if !s.now().Before(p.Payload.Expires) || ctx.Err() != nil {
			return nil, s.handoffFailure(ctx, rec, "comment", stale("plan expired or cancelled before publishing the comment"))
		}
		result, err := client.SendChange(ctx, "comment.add", issue, comment)
		if err != nil {
			return nil, s.handoffFailure(ctx, rec, "comment", err)
		}
		id := str(result, "comment_id")
		if id == "" || str(result, "issue_id") != issue {
			return nil, uncertain(rec.Ref)
		}
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = s.store.RecordComment(finish, rec, id)
		cancel()
		if err != nil {
			return nil, uncertain(rec.Ref)
		}
		rec.CommentID, rec.Baseline, rec.Step, rec.State = id, baseline, "comment_saved", "applying"
	}
	if rec.Step != "comment_saved" || (rec.State == "approved" && p.Payload.Resume == nil) {
		return nil, uncertain(rec.Ref)
	}
	client, err := s.preflight(ctx, rec, p)
	if err != nil {
		f := *domain.AsError(err)
		action := "change.reconcile"
		if !s.now().Before(p.Payload.Expires) {
			action = "change.plan --resume"
		}
		f.Recovery = map[string]any{"action": action, "plan_ref": rec.Ref, "comment_id": rec.CommentID, "hint": "Comment already published. Do not post it again. Check the saved plan and transition state."}
		return nil, &f
	}
	if rec.State == "approved" {
		if err = s.store.ReserveChange(ctx, rec, rec.Baseline); err != nil {
			return s.onClaimConflict(ctx, rec.Ref, err)
		}
		rec.State = "applying"
	}
	if err = s.store.ClaimTransition(ctx, rec); err != nil {
		return s.onClaimConflict(ctx, rec.Ref, err)
	}
	input := maps.Clone(p.Payload.Input)
	delete(input, "handoff")
	input["issue"] = str(p.Payload.Expected, "issue_id")
	// The claim can block on another SQLite writer. Only a locally proven
	// non-send can be released. Never release after entering SendChange.
	if !s.now().Before(p.Payload.Expires) || ctx.Err() != nil {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.store.ReleaseUnsentTransition(finish, rec); err != nil {
			return nil, uncertain(rec.Ref)
		}
		return nil, stale("transition not sent; comment already saved. Check change show and use change plan --resume after expiry")
	}
	result, err := client.SendChange(ctx, "issue.transition", str(p.Payload.Expected, "issue_id"), input)
	if err != nil {
		return nil, s.handoffFailure(ctx, rec, "transition", err)
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	receipt, err := json.Marshal(map[string]any{
		"plan_ref": p.Ref, "digest": p.Digest, "operation": p.Payload.Operation, "issue_id": input["issue"],
		"state": "applied", "concurrency_guarantee": p.Payload.Concurrency, "result": result,
		"handoff_mode": commentFirst, "comment_id": rec.CommentID, "comment_verified": true,
		"comment_status_code": 201, "transition_status_code": 204,
		"comment_state": "published", "transition_state": "applied",
	})
	if err != nil || s.store.FinishChange(finish, rec.Ref, rec.Profile, "applied", receipt) != nil {
		return nil, uncertain(rec.Ref)
	}
	return receipt, nil
}

func (s *Service) handoffFailure(ctx context.Context, rec store.ChangeRecord, step string, cause error) error {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	state := "outcome_unknown"
	f := *domain.AsError(cause)
	switch f.Code {
	case "FORBIDDEN", "AUTHENTICATION_FAILED", "NOT_FOUND_OR_NOT_VISIBLE", "VALIDATION_FAILED", "INVALID_ARGUMENT", "PRECONDITION_FAILED":
		state = "failed"
	}
	if err := s.store.FinishChange(finish, rec.Ref, rec.Profile, state, nil); err != nil || state == "outcome_unknown" {
		f = *domain.AsError(uncertain(rec.Ref))
	}
	f.Details = map[string]any{"step": step, "comment_id": rec.CommentID, "plan_ref": rec.Ref}
	return &f
}
