package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/avitamin/go-jiractl/internal/domain"
)

// A plan includes the input and the complete values read from Jira before the change.
const maxChangePlanBytes = 64 << 20
const maxChangeBytes = 1 << 20
const maxChangeReceiptBytes = 16 << 10
const changeRowOverheadBytes = 512

var changeRefPattern = regexp.MustCompile(`^p_[0-9a-f]{32}$`)

type ChangeRecord struct {
	Ref      string
	Profile  string
	State    string
	Plan     []byte
	Approval []byte
	Receipt  []byte
}

func initializeChanges(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS change_ledger (
		ref TEXT PRIMARY KEY,
		profile TEXT NOT NULL,
		state TEXT NOT NULL CHECK(state IN ('planned','approved','applying','applied','failed','outcome_unknown')),
		plan BLOB NOT NULL CHECK(length(plan) BETWEEN 1 AND 67108864),
		approval BLOB CHECK(approval IS NULL OR length(approval) BETWEEN 1 AND 1048576),
		receipt BLOB CHECK(receipt IS NULL OR length(receipt) <= 16384)
	)`)
	if err != nil {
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
	var approval, receipt []byte
	err := s.db.QueryRowContext(ctx, `SELECT ref,profile,state,plan,approval,receipt FROM change_ledger WHERE ref=? AND profile=?`, ref, profile).
		Scan(&rec.Ref, &rec.Profile, &rec.State, &rec.Plan, &approval, &receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return ChangeRecord{}, invalidReference()
	}
	if err != nil {
		return ChangeRecord{}, openError("read_change", err)
	}
	rec.Approval = approval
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

func (s *Store) ReserveChange(ctx context.Context, rec ChangeRecord) error {
	if !validChangeIdentity(rec.Ref, rec.Profile) {
		return invalidReference()
	}
	if rec.State != "approved" || len(rec.Plan) == 0 || len(rec.Plan) > maxChangePlanBytes || len(rec.Approval) == 0 || len(rec.Approval) > maxChangeBytes {
		return changePrecondition("reservation_input", "only an approved bounded change can be reserved")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return openError("reserve_change", err)
	}
	defer tx.Rollback()
	var previousReceiptBytes int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(length(receipt),0) FROM change_ledger
		WHERE ref=? AND profile=? AND state='approved' AND plan=? AND approval=?`, rec.Ref, rec.Profile, rec.Plan, rec.Approval).Scan(&previousReceiptBytes)
	if errors.Is(err, sql.ErrNoRows) {
		tx.Rollback()
		return s.reserveChangeConflict(ctx, rec)
	}
	if err != nil {
		return openError("reserve_change", err)
	}
	used, err := changeLedgerUsage(ctx, tx)
	if err != nil {
		return err
	}
	additional := int64(maxChangeReceiptBytes) - previousReceiptBytes
	if additional > 0 && !fitsQuota(s.quota, used, additional) {
		return changeQuotaError()
	}
	result, err := tx.ExecContext(ctx, `UPDATE change_ledger SET state='applying',receipt=zeroblob(?)
		WHERE ref=? AND profile=? AND state='approved' AND plan=? AND approval=?`, maxChangeReceiptBytes, rec.Ref, rec.Profile, rec.Plan, rec.Approval)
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
	result, err := s.db.ExecContext(ctx, `UPDATE change_ledger SET state=?,receipt=? WHERE ref=? AND profile=? AND state='applying'`, state, receipt, ref, profile)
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
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(plan)+COALESCE(length(approval),0)+COALESCE(length(receipt),0)+?),0)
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
