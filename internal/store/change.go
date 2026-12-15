package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/avitamin/go-jiractl/internal/domain"
)

// A plan includes the input and the complete values read from Jira before the change.
const maxChangePlanBytes = 64 << 20
const maxChangeBytes = 1 << 20
const maxChangeBaselineBytes = 1 << 20
const maxChangeReceiptBytes = 16 << 10
const maxChangeCommentIDBytes = 255
const maxChangeStepBytes = len("transition_sending")
const changeRowOverheadBytes = 512

var changeRefPattern = regexp.MustCompile(`^p_[0-9a-f]{32}$`)
var commentIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

type ChangeRecord struct {
	Ref       string
	Profile   string
	State     string
	Plan      []byte
	Approval  []byte
	Baseline  []byte
	Receipt   []byte
	CommentID string
	Step      string
}

func initializeChanges(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS change_ledger (
		ref TEXT PRIMARY KEY,
		profile TEXT NOT NULL,
		state TEXT NOT NULL CHECK(state IN ('planned','approved','applying','applied','failed','outcome_unknown')),
		plan BLOB NOT NULL CHECK(length(plan) BETWEEN 1 AND 67108864),
		approval BLOB CHECK(approval IS NULL OR length(approval) BETWEEN 1 AND 1048576),
		baseline BLOB CHECK(baseline IS NULL OR length(baseline) BETWEEN 1 AND 1048576),
		receipt BLOB CHECK(receipt IS NULL OR length(receipt) <= 16384),
		comment_id TEXT CHECK(comment_id IS NULL OR length(comment_id) BETWEEN 1 AND 255),
		step TEXT CHECK(step IS NULL OR step IN ('comment_sending','comment_saved','transition_sending','superseded')),
		workflow_reserve BLOB CHECK(workflow_reserve IS NULL OR length(workflow_reserve) <= 273)
	)`)
	if err != nil {
		return openError("initialize_change_ledger", err)
	}
	return ensureChangeWorkflowColumns(db)
}

func ensureChangeWorkflowColumns(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return openError("initialize_change_ledger", err)
	}
	defer tx.Rollback()
	rows, err := tx.Query(`PRAGMA table_info(change_ledger)`)
	if err != nil {
		return openError("initialize_change_ledger", err)
	}
	found := map[string]bool{}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return openError("initialize_change_ledger", err)
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return openError("initialize_change_ledger", err)
	}
	if err := rows.Close(); err != nil {
		return openError("initialize_change_ledger", err)
	}
	for _, column := range []struct{ name, ddl string }{
		{"baseline", `ALTER TABLE change_ledger ADD COLUMN baseline BLOB CHECK(baseline IS NULL OR length(baseline) BETWEEN 1 AND 1048576)`},
		{"comment_id", `ALTER TABLE change_ledger ADD COLUMN comment_id TEXT CHECK(comment_id IS NULL OR length(comment_id) BETWEEN 1 AND 255)`},
		{"step", `ALTER TABLE change_ledger ADD COLUMN step TEXT CHECK(step IS NULL OR step IN ('comment_sending','comment_saved','transition_sending','superseded'))`},
		{"workflow_reserve", `ALTER TABLE change_ledger ADD COLUMN workflow_reserve BLOB CHECK(workflow_reserve IS NULL OR length(workflow_reserve) <= 273)`},
	} {
		if !found[column.name] {
			if _, err := tx.Exec(column.ddl); err != nil {
				return openError("initialize_change_ledger", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return openError("initialize_change_ledger", err)
	}
	return nil
}

func (s *Store) SaveChange(ctx context.Context, ref, profile string, plan []byte) error {
	if !validChangeIdentity(ref, profile) {
		return invalidReference()
	}
	if len(plan) == 0 || len(plan) > maxChangePlanBytes {
		return changePrecondition("plan_size", "stored change plan must contain at most 64 MiB")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return openError("save_change", err)
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_ledger WHERE ref=?`, ref).Scan(&exists); err != nil {
		return openError("save_change", err)
	}
	if exists != 0 {
		return changePrecondition("duplicate_ref", "change reference already exists")
	}
	used, err := changeLedgerUsage(ctx, tx)
	if err != nil {
		return err
	}
	if !fitsQuota(s.quota, used, changeRowOverheadBytes+int64(len(plan))) {
		return changeQuotaError()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO change_ledger(ref,profile,state,plan) VALUES(?,?,'planned',?)`, ref, profile, plan)
	if isConstraintError(err) {
		return changePrecondition("duplicate_ref", "change reference already exists")
	}
	if err != nil {
		return openError("save_change", err)
	}
	if err := tx.Commit(); err != nil {
		return openError("save_change", err)
	}
	return nil
}

func (s *Store) Change(ctx context.Context, ref, profile string) (ChangeRecord, error) {
	if !validChangeIdentity(ref, profile) {
		return ChangeRecord{}, invalidReference()
	}
	return s.change(ctx, ref, profile)
}

func (s *Store) change(ctx context.Context, ref, profile string) (ChangeRecord, error) {
	var rec ChangeRecord
	var approval, baseline, receipt []byte
	var commentID, step sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT ref,profile,state,plan,approval,baseline,receipt,comment_id,step FROM change_ledger WHERE ref=? AND profile=?`, ref, profile).
		Scan(&rec.Ref, &rec.Profile, &rec.State, &rec.Plan, &approval, &baseline, &receipt, &commentID, &step)
	if errors.Is(err, sql.ErrNoRows) {
		return ChangeRecord{}, invalidReference()
	}
	if err != nil {
		return ChangeRecord{}, openError("read_change", err)
	}
	rec.Approval = approval
	rec.Baseline = baseline
	rec.CommentID = commentID.String
	rec.Step = step.String
	// applying reserves physical space with a zero-filled placeholder, not a
	// receipt. Keep that implementation detail out of the domain record.
	if rec.State != "applying" {
		rec.Receipt = receipt
	}
	return rec, nil
}

func (s *Store) ApproveChange(ctx context.Context, ref, profile string, plan, approval []byte) error {
	if f := domain.ContextError(ctx.Err()); f != nil {
		return f
	}
	if !validChangeIdentity(ref, profile) {
		return invalidReference()
	}
	if len(plan) == 0 || len(plan) > maxChangePlanBytes || len(approval) == 0 || len(approval) > maxChangeBytes {
		return changePrecondition("approval_size", "stored plan or approval size is outside its limit")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return openError("approve_change", err)
	}
	defer tx.Rollback()
	var previousBytes int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(length(approval),0) FROM change_ledger
		WHERE ref=? AND profile=? AND plan=? AND state IN ('planned','approved')`, ref, profile, plan).Scan(&previousBytes)
	if errors.Is(err, sql.ErrNoRows) {
		tx.Rollback()
		return s.approveChangeConflict(ctx, ref, profile, plan)
	}
	if err != nil {
		return openError("approve_change", err)
	}
	used, err := changeLedgerUsage(ctx, tx)
	if err != nil {
		return err
	}
	additional := int64(len(approval)) - previousBytes
	if additional > 0 && !fitsQuota(s.quota, used, additional) {
		return changeQuotaError()
	}
	result, err := tx.ExecContext(ctx, `UPDATE change_ledger SET state='approved',approval=?
		WHERE ref=? AND profile=? AND plan=? AND state IN ('planned','approved')`, approval, ref, profile, plan)
	if err != nil {
		return openError("approve_change", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("approve_change", err)
	} else if changed == 1 {
		if err := tx.Commit(); err != nil {
			if f := domain.ContextError(ctx.Err()); f != nil {
				return f
			}
			return openError("approve_change", err)
		}
		return nil
	}
	return changePrecondition("change_conflict", "change state changed concurrently")
}

func (s *Store) approveChangeConflict(ctx context.Context, ref, profile string, plan []byte) error {
	rec, err := s.change(ctx, ref, profile)
	if err != nil {
		return err
	}
	if !bytes.Equal(rec.Plan, plan) {
		return changePrecondition("plan_mismatch", "stored change plan is immutable")
	}
	return claimedChangeError(rec.State)
}

func (s *Store) ReserveChange(ctx context.Context, rec ChangeRecord, baseline []byte) error {
	if !validChangeIdentity(rec.Ref, rec.Profile) {
		return invalidReference()
	}
	if len(rec.Plan) == 0 || len(rec.Plan) > maxChangePlanBytes || len(rec.Approval) > maxChangeBytes || len(baseline) > maxChangeBaselineBytes {
		return changePrecondition("reservation_input", "only a bounded eligible change and baseline can be reserved")
	}
	if !eligibleChangeReservation(rec) {
		return changePrecondition("reservation_plan_ineligible", "stored plan state, version, risk, or protected fields do not permit reservation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return openError("reserve_change", err)
	}
	defer tx.Rollback()
	resumed := rec.Step == "comment_saved" && rec.CommentID != ""
	if resumed {
		baseline = rec.Baseline
	}
	var previousReceiptBytes, previousBaselineBytes, previousWorkflowBytes, previousStepBytes int64
	var storedStep, storedCommentID sql.NullString
	query := `SELECT COALESCE(length(receipt),0),COALESCE(length(baseline),0),COALESCE(length(workflow_reserve),0),COALESCE(length(step),0),step,comment_id FROM change_ledger
		WHERE ref=? AND profile=? AND state=? AND plan=? AND approval=?`
	args := []any{rec.Ref, rec.Profile, rec.State, rec.Plan, rec.Approval}
	if rec.State == "planned" {
		query = `SELECT COALESCE(length(receipt),0),COALESCE(length(baseline),0),COALESCE(length(workflow_reserve),0),COALESCE(length(step),0),step,comment_id FROM change_ledger
			WHERE ref=? AND profile=? AND state='planned' AND plan=? AND approval IS NULL`
		args = []any{rec.Ref, rec.Profile, rec.Plan}
	}
	err = tx.QueryRowContext(ctx, query, args...).Scan(&previousReceiptBytes, &previousBaselineBytes, &previousWorkflowBytes, &previousStepBytes, &storedStep, &storedCommentID)
	if errors.Is(err, sql.ErrNoRows) {
		tx.Rollback()
		return s.reserveChangeConflict(ctx, rec)
	}
	if err != nil {
		return openError("reserve_change", err)
	}
	if storedStep.String != rec.Step || storedCommentID.String != rec.CommentID {
		return changePrecondition("change_conflict", "change workflow state changed concurrently")
	}
	used, err := changeLedgerUsage(ctx, tx)
	if err != nil {
		return err
	}
	nextStep := any(nil)
	workflowReserveBytes := 0
	if isCommentFirstPlan(rec.Plan) {
		nextStep = "comment_sending"
		workflowReserveBytes = maxChangeCommentIDBytes + maxChangeStepBytes - len("comment_sending")
	}
	if resumed {
		nextStep = "comment_saved"
		workflowReserveBytes = maxChangeStepBytes - len("comment_saved")
	}
	stepBytes := 0
	if value, ok := nextStep.(string); ok {
		stepBytes = len(value)
	}
	additional := int64(maxChangeReceiptBytes+len(baseline)+workflowReserveBytes+stepBytes) - previousReceiptBytes - previousBaselineBytes - previousWorkflowBytes - previousStepBytes
	if additional > 0 && !fitsQuota(s.quota, used, additional) {
		return changeQuotaError()
	}
	update := `UPDATE change_ledger SET state='applying',receipt=zeroblob(?),baseline=?,step=?,workflow_reserve=zeroblob(?)
		WHERE ref=? AND profile=? AND state=? AND plan=? AND approval=? AND step IS ? AND comment_id IS ?`
	updateArgs := []any{maxChangeReceiptBytes, nullableBytes(baseline), nextStep, workflowReserveBytes, rec.Ref, rec.Profile, rec.State, rec.Plan, rec.Approval, nullableString(rec.Step), nullableString(rec.CommentID)}
	if rec.State == "planned" {
		update = `UPDATE change_ledger SET state='applying',receipt=zeroblob(?),baseline=?,step=?,workflow_reserve=zeroblob(?)
			WHERE ref=? AND profile=? AND state='planned' AND plan=? AND approval IS NULL AND step IS ? AND comment_id IS ?`
		updateArgs = []any{maxChangeReceiptBytes, nullableBytes(baseline), nextStep, workflowReserveBytes, rec.Ref, rec.Profile, rec.Plan, nullableString(rec.Step), nullableString(rec.CommentID)}
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return openError("reserve_change", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("reserve_change", err)
	} else if changed == 1 {
		if err := tx.Commit(); err != nil {
			return openError("reserve_change", err)
		}
		return nil
	}
	return changePrecondition("change_conflict", "change state changed concurrently")
}

type changePlanReservation struct {
	Payload struct {
		Version   string `json:"schema_version"`
		Risk      string `json:"risk"`
		Operation string `json:"operation"`
		Input     struct {
			Fields map[string]json.RawMessage `json:"fields"`
		} `json:"input"`
	} `json:"payload"`
}

func isCommentFirstPlan(plan []byte) bool {
	var p changePlanReservation
	return json.Unmarshal(plan, &p) == nil && p.Payload.Version == "jiractl.plan.v3" && p.Payload.Risk == "medium" && p.Payload.Operation == "issue.transition"
}

func eligibleChangeReservation(rec ChangeRecord) bool {
	var plan changePlanReservation
	if err := json.Unmarshal(rec.Plan, &plan); err != nil {
		return false
	}
	protected := false
	for _, field := range []string{"summary", "description"} {
		_, protectedField := plan.Payload.Input.Fields[field]
		protected = protected || protectedField
	}
	switch rec.State {
	case "planned":
		return len(rec.Approval) == 0 && plan.Payload.Version == "jiractl.plan.v2" && plan.Payload.Risk == "low" && !protected
	case "approved":
		if len(rec.Approval) == 0 || (plan.Payload.Version != "jiractl.plan.v1" && plan.Payload.Version != "jiractl.plan.v2" && plan.Payload.Version != "jiractl.plan.v3") {
			return false
		}
		if plan.Payload.Version == "jiractl.plan.v2" && plan.Payload.Risk == "low" {
			return false
		}
		if plan.Payload.Version == "jiractl.plan.v1" && plan.Payload.Risk == "low" && protected {
			return false
		}
		if plan.Payload.Version == "jiractl.plan.v3" {
			return plan.Payload.Risk == "medium" && plan.Payload.Operation == "issue.transition" && (rec.Step == "" && rec.CommentID == "" || rec.Step == "comment_saved" && rec.CommentID != "")
		}
		return plan.Payload.Risk == "low" || plan.Payload.Risk == "medium"
	default:
		return false
	}
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Store) reserveChangeConflict(ctx context.Context, rec ChangeRecord) error {
	stored, err := s.change(ctx, rec.Ref, rec.Profile)
	if err != nil {
		return err
	}
	if !bytes.Equal(stored.Plan, rec.Plan) {
		return changePrecondition("plan_mismatch", "stored change plan is immutable")
	}
	if stored.State == "approved" && !bytes.Equal(stored.Approval, rec.Approval) {
		failure := domain.Failure("POLICY_DENIED", "change approval does not match", 12)
		failure.Details = map[string]any{"reason": "approval_mismatch"}
		return failure
	}
	return claimedChangeError(stored.State)
}

// RecordComment durably records the ID returned by Jira before a transition may
// be claimed. The exact stored plan and approval are part of the CAS boundary.
func (s *Store) RecordComment(ctx context.Context, rec ChangeRecord, commentID string) error {
	if !validChangeIdentity(rec.Ref, rec.Profile) || !commentIDPattern.MatchString(commentID) {
		return invalidReference()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE change_ledger SET comment_id=?,step='comment_saved',workflow_reserve=zeroblob(?)
		WHERE ref=? AND profile=? AND state='applying' AND step='comment_sending'
		AND plan=? AND approval=? AND comment_id IS NULL`, commentID, maxChangeStepBytes-len("comment_saved"), rec.Ref, rec.Profile, rec.Plan, rec.Approval)
	if err != nil {
		return openError("record_change_comment", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("record_change_comment", err)
	} else if changed == 1 {
		return nil
	}
	return workflowStepConflict(ctx, s, rec.Ref, rec.Profile)
}

// ClaimTransition grants exactly one caller permission to send the transition
// after the comment has been durably recorded and verified.
func (s *Store) ClaimTransition(ctx context.Context, rec ChangeRecord) error {
	if !validChangeIdentity(rec.Ref, rec.Profile) {
		return invalidReference()
	}
	if !commentIDPattern.MatchString(rec.CommentID) {
		return workflowStepConflict(ctx, s, rec.Ref, rec.Profile)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE change_ledger SET step='transition_sending',workflow_reserve=NULL
		WHERE ref=? AND profile=? AND state='applying' AND step='comment_saved'
		AND plan=? AND approval=? AND comment_id=?`, rec.Ref, rec.Profile, rec.Plan, rec.Approval, rec.CommentID)
	if err != nil {
		return openError("claim_change_transition", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("claim_change_transition", err)
	} else if changed == 1 {
		return nil
	}
	return workflowStepConflict(ctx, s, rec.Ref, rec.Profile)
}

// ReleaseUnsentTransition releases only a local claim for which the caller has
// not attempted the Jira request. Once SendChange is called, this method must
// not be used because the remote outcome may be unknown.
func (s *Store) ReleaseUnsentTransition(ctx context.Context, rec ChangeRecord) error {
	if !validChangeIdentity(rec.Ref, rec.Profile) {
		return invalidReference()
	}
	if !commentIDPattern.MatchString(rec.CommentID) {
		return workflowStepConflict(ctx, s, rec.Ref, rec.Profile)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE change_ledger SET step='comment_saved',workflow_reserve=zeroblob(?)
		WHERE ref=? AND profile=? AND state='applying' AND step='transition_sending'
		AND plan=? AND approval=? AND comment_id=?`, maxChangeStepBytes-len("comment_saved"), rec.Ref, rec.Profile, rec.Plan, rec.Approval, rec.CommentID)
	if err != nil {
		return openError("release_change_transition", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("release_change_transition", err)
	} else if changed == 1 {
		return nil
	}
	return workflowStepConflict(ctx, s, rec.Ref, rec.Profile)
}

func workflowStepConflict(ctx context.Context, s *Store, ref, profile string) error {
	rec, err := s.change(ctx, ref, profile)
	if err != nil {
		return err
	}
	failure := domain.Failure("PRECONDITION_FAILED", "change workflow step changed concurrently", 7)
	failure.Details = map[string]any{"reason": "workflow_step_conflict", "state": rec.State, "step": rec.Step}
	return failure
}

// ResumeChange creates a new unsigned plan that reuses only a comment already
// recorded by this ledger. It also supports chains where a resumed plan expires
// before it is approved or reserved.
func (s *Store) ResumeChange(ctx context.Context, old ChangeRecord, ref string, plan []byte) error {
	if !validChangeIdentity(old.Ref, old.Profile) || !validChangeIdentity(ref, old.Profile) || old.Ref == ref ||
		len(plan) == 0 || len(plan) > maxChangePlanBytes || !isCommentFirstPlan(plan) ||
		old.Step != "comment_saved" || !commentIDPattern.MatchString(old.CommentID) || len(old.Baseline) > maxChangeBaselineBytes ||
		(old.State != "applying" && old.State != "planned" && old.State != "approved") {
		return changePrecondition("resume_ineligible", "only a verified comment-first workflow can be resumed")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return openError("resume_change", err)
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM change_ledger WHERE ref=?`, ref).Scan(&exists); err != nil {
		return openError("resume_change", err)
	}
	if exists != 0 {
		return changePrecondition("duplicate_ref", "change reference already exists")
	}
	query := `UPDATE change_ledger SET state='failed',step='superseded',receipt=NULL,workflow_reserve=NULL
		WHERE ref=? AND profile=? AND state=? AND plan=? AND step='comment_saved' AND comment_id=?`
	args := []any{old.Ref, old.Profile, old.State, old.Plan, old.CommentID}
	if old.State == "approved" || old.State == "applying" {
		query += ` AND approval=?`
		args = append(args, old.Approval)
	} else {
		query += ` AND approval IS NULL`
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return openError("resume_change", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("resume_change", err)
	} else if changed != 1 {
		return changePrecondition("change_conflict", "change workflow state changed concurrently")
	}
	used, err := changeLedgerUsage(ctx, tx)
	if err != nil {
		return err
	}
	additional := int64(changeRowOverheadBytes + len(plan) + len(old.Baseline) + len(old.CommentID) + len("comment_saved"))
	if !fitsQuota(s.quota, used, additional) {
		return changeQuotaError()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO change_ledger(ref,profile,state,plan,baseline,comment_id,step)
		VALUES(?,?,'planned',?,?,?,'comment_saved')`, ref, old.Profile, plan, nullableBytes(old.Baseline), old.CommentID)
	if err != nil {
		if isConstraintError(err) {
			return changePrecondition("duplicate_ref", "change reference already exists")
		}
		return openError("resume_change", err)
	}
	if err := tx.Commit(); err != nil {
		return openError("resume_change", err)
	}
	return nil
}

func (s *Store) FinishChange(ctx context.Context, ref, profile, state string, receipt []byte) error {
	if !validChangeIdentity(ref, profile) {
		return invalidReference()
	}
	if state != "applied" && state != "failed" && state != "outcome_unknown" {
		return changePrecondition("terminal_state", "change terminal state is invalid")
	}
	if len(receipt) > maxChangeReceiptBytes {
		return changePrecondition("receipt_size", "change receipt must contain at most 16 KiB")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE change_ledger SET state=?,receipt=?,workflow_reserve=NULL WHERE ref=? AND profile=? AND state='applying'`, state, receipt, ref, profile)
	if err != nil {
		return openError("finish_change", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return openError("finish_change", err)
	} else if changed == 1 {
		return nil
	}
	rec, err := s.change(ctx, ref, profile)
	if err != nil {
		return err
	}
	return claimedChangeError(rec.State)
}

func validChangeIdentity(ref, profile string) bool {
	return changeRefPattern.MatchString(ref) && profile != "" && len(profile) <= 255
}

func changePrecondition(reason, message string) error {
	failure := domain.Failure("PRECONDITION_FAILED", message, 7)
	failure.Details = map[string]any{"reason": reason}
	return failure
}

func changeLedgerUsage(ctx context.Context, tx *sql.Tx) (int64, error) {
	var used int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(plan)+COALESCE(length(approval),0)+COALESCE(length(baseline),0)+COALESCE(length(receipt),0)+COALESCE(length(comment_id),0)+COALESCE(length(step),0)+COALESCE(length(workflow_reserve),0)+?),0)
		FROM change_ledger`, changeRowOverheadBytes).Scan(&used)
	if err != nil || used < 0 {
		return 0, openError("check_change_quota", err)
	}
	return used, nil
}

func changeQuotaError() error {
	failure := domain.Failure("STORAGE_ERROR", "change ledger quota exceeded", 11)
	failure.Details = map[string]any{"reason": "change_quota_exceeded"}
	return failure
}

func claimedChangeError(state string) error {
	reason := "already_claimed"
	message := "change submission is already claimed"
	if state == "applied" {
		reason = "already_applied"
		message = "change was already applied"
	}
	failure := domain.Failure("PRECONDITION_FAILED", message, 7)
	failure.Details = map[string]any{"reason": reason, "state": state}
	return failure
}

func isConstraintError(err error) bool {
	var sqliteErr interface{ Code() int }
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == 19
}
