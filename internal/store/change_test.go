package store

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
)

const testChangeRef = "p_0123456789abcdef0123456789abcdef"

func TestChangeLedgerPersistsImmutablePlanByProfile(t *testing.T) {
	root := testRoot(t)
	ctx := context.Background()
	plan := []byte(`{"operation":"issue.update"}`)
	s, err := Open(root, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveChange(ctx, testChangeRef, "one", plan); err != nil {
		t.Fatal(err)
	}
	plan[0] = 'x'
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(root, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, err := s.Change(ctx, testChangeRef, "one")
	if err != nil || rec.State != "planned" || string(rec.Plan) != `{"operation":"issue.update"}` {
		t.Fatalf("persisted change: %+v %v", rec, err)
	}
	if _, err := s.Change(ctx, testChangeRef, "two"); code(err) != "INVALID_REFERENCE" {
		t.Fatalf("profile leaked: %v", err)
	}
	if err := s.SaveChange(ctx, testChangeRef, "two", []byte(`{}`)); changeReason(err) != "duplicate_ref" {
		t.Fatalf("duplicate ref accepted: %v", err)
	}
	if err := s.SaveChange(ctx, "p_bad", "one", []byte(`{}`)); code(err) != "INVALID_REFERENCE" {
		t.Fatalf("invalid ref accepted: %v", err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "one", []byte(`{}`), []byte(`approval`)); changeReason(err) != "plan_mismatch" {
		t.Fatalf("changed plan accepted: %v", err)
	}
}

func TestChangeLedgerConcurrentReserveAcrossStores(t *testing.T) {
	root := testRoot(t)
	ctx := context.Background()
	first, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	plan, approval := []byte(`{"target":"APP-1"}`), []byte(`signed`)
	if err := first.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := first.ApproveChange(ctx, testChangeRef, "default", plan, approval); err != nil {
		t.Fatal(err)
	}
	rec, err := first.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, current := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			<-start
			errs <- s.ReserveChange(ctx, rec)
		}(current)
	}
	close(start)
	wg.Wait()
	close(errs)
	success, claimed := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			success++
		case code(err) == "PRECONDITION_FAILED" && changeReason(err) == "already_claimed":
			claimed++
		default:
			t.Fatalf("unexpected reserve result: %v", err)
		}
	}
	if success != 1 || claimed != 1 {
		t.Fatalf("success=%d claimed=%d", success, claimed)
	}
	stored, err := second.Change(ctx, testChangeRef, "default")
	if err != nil || stored.State != "applying" {
		t.Fatalf("durable reservation: %+v %v", stored, err)
	}
	var reservedBytes int
	if err := second.db.QueryRowContext(ctx, `SELECT length(receipt) FROM change_ledger WHERE ref=?`, testChangeRef).Scan(&reservedBytes); err != nil || reservedBytes != maxChangeReceiptBytes {
		t.Fatalf("durable receipt reservation: bytes=%d err=%v", reservedBytes, err)
	}
}

func TestChangeLedgerTerminalStatesCannotReplay(t *testing.T) {
	for _, terminal := range []string{"applied", "failed", "outcome_unknown"} {
		t.Run(terminal, func(t *testing.T) {
			s, err := Open(testRoot(t), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := context.Background()
			plan, approval, receipt := []byte(`{"target":"APP-1"}`), []byte(`signed`), []byte(`{"attempt":1}`)
			if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
				t.Fatal(err)
			}
			if err := s.ApproveChange(ctx, testChangeRef, "default", plan, approval); err != nil {
				t.Fatal(err)
			}
			rec, err := s.Change(ctx, testChangeRef, "default")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.ReserveChange(ctx, rec); err != nil {
				t.Fatal(err)
			}
			if err := s.FinishChange(ctx, rec.Ref, rec.Profile, terminal, receipt); err != nil {
				t.Fatal(err)
			}
			if err := s.ReserveChange(ctx, rec); changeReason(err) != map[bool]string{true: "already_applied", false: "already_claimed"}[terminal == "applied"] {
				t.Fatalf("replay reserve: %v", err)
			}
			if err := s.ApproveChange(ctx, rec.Ref, rec.Profile, plan, approval); changeReason(err) != map[bool]string{true: "already_applied", false: "already_claimed"}[terminal == "applied"] {
				t.Fatalf("replay approve: %v", err)
			}
			stored, err := s.Change(ctx, rec.Ref, rec.Profile)
			if err != nil || stored.State != terminal || !bytes.Equal(stored.Receipt, receipt) {
				t.Fatalf("terminal record: %+v %v", stored, err)
			}
		})
	}
}

func TestChangeLedgerQuotaDeniesReservationBeforeApplying(t *testing.T) {
	ctx := context.Background()
	plan, approval := []byte(`{"target":"APP-1"}`), []byte(`signed`)
	quota := int64(changeRowOverheadBytes + len(plan) + len(approval) + maxChangeReceiptBytes - 1)
	s, err := Open(testRoot(t), quota)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "default", plan, approval); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveChange(ctx, rec); code(err) != "STORAGE_ERROR" || changeReason(err) != "change_quota_exceeded" {
		t.Fatalf("reservation quota: %v", err)
	}
	stored, err := s.Change(ctx, testChangeRef, "default")
	if err != nil || stored.State != "approved" || stored.Receipt != nil {
		t.Fatalf("quota failure changed record: %+v %v", stored, err)
	}
}

func TestChangeLedgerQuotaReservationIsAtomicAcrossStores(t *testing.T) {
	ctx := context.Background()
	root := testRoot(t)
	plan, approval := []byte(`{"target":"APP-1"}`), []byte(`signed`)
	quota := int64(2*(changeRowOverheadBytes+len(plan)+len(approval)) + maxChangeReceiptBytes)
	first, err := Open(root, quota)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(root, quota)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	refs := []string{testChangeRef, "p_fedcba9876543210fedcba9876543210"}
	records := make([]ChangeRecord, len(refs))
	for i, ref := range refs {
		if err := first.SaveChange(ctx, ref, "default", plan); err != nil {
			t.Fatal(err)
		}
		if err := first.ApproveChange(ctx, ref, "default", plan, approval); err != nil {
			t.Fatal(err)
		}
		records[i], err = first.Change(ctx, ref, "default")
		if err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i, current := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store, rec ChangeRecord) {
			defer wg.Done()
			<-start
			errs <- s.ReserveChange(ctx, rec)
		}(current, records[i])
	}
	close(start)
	wg.Wait()
	close(errs)
	success, full := 0, 0
	for err := range errs {
		if err == nil {
			success++
		} else if code(err) == "STORAGE_ERROR" && changeReason(err) == "change_quota_exceeded" {
			full++
		} else {
			t.Fatalf("unexpected reservation result: %v", err)
		}
	}
	if success != 1 || full != 1 {
		t.Fatalf("success=%d full=%d", success, full)
	}
	states := map[string]int{}
	for _, ref := range refs {
		rec, err := first.Change(ctx, ref, "default")
		if err != nil {
			t.Fatal(err)
		}
		states[rec.State]++
	}
	if states["applying"] != 1 || states["approved"] != 1 {
		t.Fatalf("states after quota race: %#v", states)
	}
}

func TestChangeLedgerRetainsTerminalRowsAgainstQuota(t *testing.T) {
	ctx := context.Background()
	plan, approval := []byte(`{"target":"APP-1"}`), []byte(`signed`)
	receipt := bytes.Repeat([]byte{'r'}, maxChangeReceiptBytes)
	secondPlan := []byte(`{"target":"APP-2"}`)
	quota := int64(changeRowOverheadBytes + len(plan) + len(approval) + len(receipt) + changeRowOverheadBytes + len(secondPlan) - 1)
	s, err := Open(testRoot(t), quota)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "default", plan, approval); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveChange(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, rec.Ref, rec.Profile, "outcome_unknown", receipt); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveChange(ctx, "p_fedcba9876543210fedcba9876543210", "default", secondPlan); code(err) != "STORAGE_ERROR" || changeReason(err) != "change_quota_exceeded" {
		t.Fatalf("terminal row did not retain quota: %v", err)
	}
	stored, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || stored.State != "outcome_unknown" || !bytes.Equal(stored.Receipt, receipt) {
		t.Fatalf("terminal row was not retained: %+v %v", stored, err)
	}
}

func TestChangeLedgerOversizeReceiptLeavesApplyingNonReplayable(t *testing.T) {
	ctx := context.Background()
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan, approval := []byte(`{"target":"APP-1"}`), []byte(`signed`)
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "default", plan, approval); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveChange(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, rec.Ref, rec.Profile, "applied", make([]byte, maxChangeReceiptBytes+1)); changeReason(err) != "receipt_size" {
		t.Fatalf("oversize receipt accepted: %v", err)
	}
	stored, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || stored.State != "applying" || stored.Receipt != nil {
		t.Fatalf("oversize failure changed applying state: %+v %v", stored, err)
	}
	if err := s.ReserveChange(ctx, rec); changeReason(err) != "already_claimed" {
		t.Fatalf("applying change replayed: %v", err)
	}
}

func changeReason(err error) string {
	var failure *domain.Error
	if !errors.As(err, &failure) || failure.Details == nil {
		return ""
	}
	reason, _ := failure.Details["reason"].(string)
	return reason
}
