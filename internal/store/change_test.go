package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/avitamin/go-jiractl/internal/domain"
)

const testChangeRef = "p_0123456789abcdef0123456789abcdef"

func testPlan(version, risk, operation string, protected bool) []byte {
	fields := `{}`
	if protected {
		fields = `{"description":"changed"}`
	}
	return []byte(`{"payload":{"schema_version":"` + version + `","risk":"` + risk + `","operation":"` + operation + `","input":{"fields":` + fields + `}}}`)
}

func TestChangeLedgerPersistsImmutablePlanByProfile(t *testing.T) {
	root := testRoot(t)
	ctx := context.Background()
	plan := testPlan("jiractl.plan.v1", "medium", "issue.update", true)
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
	if err != nil || rec.State != "planned" || !bytes.Equal(rec.Plan, testPlan("jiractl.plan.v1", "medium", "issue.update", true)) {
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

func TestChangeLedgerMigratesExistingSchemaWithoutBaseline(t *testing.T) {
	root := testRoot(t)
	dbPath := filepath.Join(root, "manifest.sqlite")
	f, err := os.OpenFile(dbPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE change_ledger (
		ref TEXT PRIMARY KEY,
		profile TEXT NOT NULL,
		state TEXT NOT NULL CHECK(state IN ('planned','approved','applying','applied','failed','outcome_unknown')),
		plan BLOB NOT NULL CHECK(length(plan) BETWEEN 1 AND 67108864),
		approval BLOB CHECK(approval IS NULL OR length(approval) BETWEEN 1 AND 1048576),
		receipt BLOB CHECK(receipt IS NULL OR length(receipt) <= 16384)
	)`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	plan, approval := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`)
	if _, err := db.Exec(`INSERT INTO change_ledger(ref,profile,state,plan,approval) VALUES(?,?,'approved',?,?)`, testChangeRef, "default", plan, approval); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, err := s.Change(context.Background(), testChangeRef, "default")
	if err != nil || rec.State != "approved" || rec.Baseline != nil {
		t.Fatalf("migrated record: %+v %v", rec, err)
	}
	if err := s.ReserveChange(context.Background(), rec, nil); err != nil {
		t.Fatalf("reserve migrated v1 plan: %v", err)
	}
}

func TestChangeLedgerMigratesWorkflowColumns(t *testing.T) {
	root := testRoot(t)
	dbPath := filepath.Join(root, "manifest.sqlite")
	f, err := os.OpenFile(dbPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE change_ledger (
		ref TEXT PRIMARY KEY, profile TEXT NOT NULL,
		state TEXT NOT NULL CHECK(state IN ('planned','approved','applying','applied','failed','outcome_unknown')),
		plan BLOB NOT NULL, approval BLOB, baseline BLOB, receipt BLOB)`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO change_ledger(ref,profile,state,plan,receipt) VALUES(?,?,'applied',?,?)`, testChangeRef, "default", []byte(`{}`), []byte(`{"status_code":204}`)); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec, err := s.Change(context.Background(), testChangeRef, "default")
	if err != nil || rec.Step != "" || rec.CommentID != "" || rec.State != "applied" || string(rec.Receipt) != `{"status_code":204}` {
		t.Fatalf("migrated workflow record: %+v %v", rec, err)
	}
}

func TestCommentFirstQuotaIncludesBothReceipts(t *testing.T) {
	ctx := context.Background()
	plan := testPlan("jiractl.plan.v3", "medium", "issue.transition", false)
	approval, baseline := []byte("signed"), []byte(`{"ids":[],"complete":true}`)
	minimum := int64(changeRowOverheadBytes + len(plan) + len(approval) + len(baseline) + maxChangeReceiptBytes + maxChangeCommentIDBytes + maxChangeStepBytes)
	s, err := Open(testRoot(t), minimum-1)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err = s.ApproveChange(ctx, testChangeRef, "default", plan, approval); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ReserveChange(ctx, rec, baseline); changeReason(err) != "change_quota_exceeded" {
		t.Fatalf("unsafe reservation: %v", err)
	}
	s.quota = minimum
	if err = s.ReserveChange(ctx, rec, baseline); err != nil {
		t.Fatal(err)
	}
	rec.CommentID = string(bytes.Repeat([]byte{'1'}, maxChangeCommentIDBytes))
	if err = s.RecordComment(ctx, rec, rec.CommentID); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(context.Context, ChangeRecord) error{s.ClaimTransition, s.ReleaseUnsentTransition} {
		if err = step(ctx, rec); err != nil {
			t.Fatal(err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		used, err := changeLedgerUsage(ctx, tx)
		tx.Rollback()
		if err != nil || used != minimum {
			t.Fatalf("reserved %d want %d: %v", used, minimum, err)
		}
	}
}

func TestCommentFirstWorkflowPersistsEachClaim(t *testing.T) {
	ctx := context.Background()
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := testPlan("jiractl.plan.v3", "medium", "issue.transition", false)
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "default", plan, []byte("signed")); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	baseline := []byte(`{"ids":["10"],"complete":true}`)
	if err := s.ReserveChange(ctx, rec, baseline); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || claimed.State != "applying" || claimed.Step != "comment_sending" || !bytes.Equal(claimed.Baseline, baseline) {
		t.Fatalf("comment claim: %+v %v", claimed, err)
	}
	if err := s.RecordComment(ctx, claimed, "501"); err != nil {
		t.Fatal(err)
	}
	commented, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || commented.Step != "comment_saved" || commented.CommentID != "501" {
		t.Fatalf("saved comment: %+v %v", commented, err)
	}
	if err := s.ClaimTransition(ctx, commented); err != nil {
		t.Fatal(err)
	}
	transition, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || transition.Step != "transition_sending" || transition.CommentID != "501" {
		t.Fatalf("transition claim: %+v %v", transition, err)
	}
	if err := s.FinishChange(ctx, rec.Ref, rec.Profile, "applied", []byte(`{"status_code":204}`)); err != nil {
		t.Fatal(err)
	}
	finished, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || finished.State != "applied" || finished.Step != "transition_sending" || finished.CommentID != "501" {
		t.Fatalf("finished workflow: %+v %v", finished, err)
	}
}

func TestCommentFirstWorkflowClaimsAreCompareAndSwap(t *testing.T) {
	ctx := context.Background()
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := testPlan("jiractl.plan.v3", "medium", "issue.transition", false)
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "default", plan, []byte("signed")); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.Change(ctx, testChangeRef, "default")
	if err := s.ReserveChange(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	claimed, _ := s.Change(ctx, rec.Ref, rec.Profile)
	if err := s.ClaimTransition(ctx, claimed); changeReason(err) != "workflow_step_conflict" {
		t.Fatalf("transition skipped comment verification: %v", err)
	}
	if err := s.RecordComment(ctx, claimed, "501"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordComment(ctx, claimed, "502"); changeReason(err) != "workflow_step_conflict" {
		t.Fatalf("comment replay accepted: %v", err)
	}
	commented, _ := s.Change(ctx, rec.Ref, rec.Profile)
	if err := s.ClaimTransition(ctx, commented); err != nil {
		t.Fatal(err)
	}
	transition, _ := s.Change(ctx, rec.Ref, rec.Profile)
	if err := s.ReleaseUnsentTransition(ctx, transition); err != nil {
		t.Fatal(err)
	}
	released, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || released.Step != "comment_saved" || released.CommentID != "501" {
		t.Fatalf("released transition claim: %+v %v", released, err)
	}
	if err := s.ReleaseUnsentTransition(ctx, transition); changeReason(err) != "workflow_step_conflict" {
		t.Fatalf("transition claim release replay accepted: %v", err)
	}
	if err := s.ClaimTransition(ctx, released); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTransition(ctx, commented); changeReason(err) != "workflow_step_conflict" {
		t.Fatalf("transition replay accepted: %v", err)
	}
}

func TestResumeCommentFirstWorkflowInheritsVerifiedComment(t *testing.T) {
	ctx := context.Background()
	s, err := Open(testRoot(t), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := testPlan("jiractl.plan.v3", "medium", "issue.transition", false)
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveChange(ctx, testChangeRef, "default", plan, []byte("signed")); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.Change(ctx, testChangeRef, "default")
	baseline := []byte(`{"ids":["10"],"complete":true}`)
	if err := s.ReserveChange(ctx, rec, baseline); err != nil {
		t.Fatal(err)
	}
	claimed, _ := s.Change(ctx, rec.Ref, rec.Profile)
	if err := s.RecordComment(ctx, claimed, "501"); err != nil {
		t.Fatal(err)
	}
	commented, _ := s.Change(ctx, rec.Ref, rec.Profile)
	newRef := "p_fedcba9876543210fedcba9876543210"
	newPlan := testPlan("jiractl.plan.v3", "medium", "issue.transition", false)
	if err := s.ResumeChange(ctx, commented, newRef, newPlan); err != nil {
		t.Fatal(err)
	}
	old, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || old.State != "failed" || old.Step != "superseded" {
		t.Fatalf("superseded old plan: %+v %v", old, err)
	}
	resumed, err := s.Change(ctx, newRef, rec.Profile)
	if err != nil || resumed.State != "planned" || resumed.Step != "comment_saved" || resumed.CommentID != "501" || !bytes.Equal(resumed.Baseline, baseline) {
		t.Fatalf("resumed plan: %+v %v", resumed, err)
	}
	// A resumed plan may itself expire before approval or reserve. Chaining must
	// keep the same verified comment and baseline without publishing again.
	thirdRef := "p_11111111111111111111111111111111"
	if err := s.ResumeChange(ctx, resumed, thirdRef, newPlan); err != nil {
		t.Fatal(err)
	}
	resumed, err = s.Change(ctx, thirdRef, rec.Profile)
	if err != nil || resumed.Step != "comment_saved" || resumed.CommentID != "501" || !bytes.Equal(resumed.Baseline, baseline) {
		t.Fatalf("chained resumed plan: %+v %v", resumed, err)
	}
	if err := s.ApproveChange(ctx, thirdRef, rec.Profile, newPlan, []byte("signed-again")); err != nil {
		t.Fatal(err)
	}
	approved, _ := s.Change(ctx, thirdRef, rec.Profile)
	if err := s.ReserveChange(ctx, approved, nil); err != nil {
		t.Fatal(err)
	}
	reserved, err := s.Change(ctx, thirdRef, rec.Profile)
	if err != nil || reserved.State != "applying" || reserved.Step != "comment_saved" || reserved.CommentID != "501" || !bytes.Equal(reserved.Baseline, baseline) {
		t.Fatalf("reserved resumed plan: %+v %v", reserved, err)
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
	plan, approval := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`)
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
			errs <- s.ReserveChange(ctx, rec, nil)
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

func TestChangeLedgerReservationMatrix(t *testing.T) {
	tests := []struct {
		name      string
		version   string
		risk      string
		operation string
		protected bool
		approved  bool
		wantOK    bool
	}{
		{name: "v2 low planned", version: "jiractl.plan.v2", risk: "low", operation: "comment.add", wantOK: true},
		{name: "v2 low protected planned", version: "jiractl.plan.v2", risk: "low", operation: "issue.update", protected: true},
		{name: "v2 medium planned", version: "jiractl.plan.v2", risk: "medium", operation: "comment.add"},
		{name: "v1 low planned", version: "jiractl.plan.v1", risk: "low", operation: "comment.add"},
		{name: "v2 low approved", version: "jiractl.plan.v2", risk: "low", operation: "comment.add", approved: true},
		{name: "v1 low protected approved", version: "jiractl.plan.v1", risk: "low", operation: "issue.update", protected: true, approved: true},
		{name: "v1 low approved", version: "jiractl.plan.v1", risk: "low", operation: "comment.add", approved: true, wantOK: true},
		{name: "v1 medium protected approved", version: "jiractl.plan.v1", risk: "medium", operation: "issue.update", protected: true, approved: true, wantOK: true},
		{name: "v2 medium protected approved", version: "jiractl.plan.v2", risk: "medium", operation: "issue.update", protected: true, approved: true, wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(testRoot(t), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			plan := testPlan(tt.version, tt.risk, tt.operation, tt.protected)
			if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
				t.Fatal(err)
			}
			if tt.approved {
				if err := s.ApproveChange(ctx, testChangeRef, "default", plan, []byte(`signed`)); err != nil {
					t.Fatal(err)
				}
			}
			rec, err := s.Change(ctx, testChangeRef, "default")
			if err != nil {
				t.Fatal(err)
			}
			err = s.ReserveChange(ctx, rec, []byte(`{"comment_ids":["11"]}`))
			if tt.wantOK && err != nil {
				t.Fatalf("eligible reservation failed: %v", err)
			}
			if !tt.wantOK && changeReason(err) != "reservation_plan_ineligible" {
				t.Fatalf("ineligible reservation result: %v", err)
			}
		})
	}
}

func TestChangeLedgerPlannedReservationPersistsWinningBaselineAcrossRestart(t *testing.T) {
	ctx := context.Background()
	root := testRoot(t)
	plan := testPlan("jiractl.plan.v2", "low", "issue.transition", false)
	first, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	rec, err := first.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	baselines := [][]byte{[]byte(`{"comment_ids":["11"],"complete":true}`), []byte(`{"comment_ids":["22"],"complete":false}`)}
	type result struct {
		baseline []byte
		err      error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i, current := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store, baseline []byte) {
			defer wg.Done()
			<-start
			results <- result{baseline: baseline, err: s.ReserveChange(ctx, rec, baseline)}
		}(current, baselines[i])
	}
	close(start)
	wg.Wait()
	close(results)
	var winner []byte
	claimed := 0
	for got := range results {
		if got.err == nil {
			winner = got.baseline
		} else if changeReason(got.err) == "already_claimed" {
			claimed++
		} else {
			t.Fatalf("unexpected reservation result: %v", got.err)
		}
	}
	if len(winner) == 0 || claimed != 1 {
		t.Fatalf("winner=%q claimed=%d", winner, claimed)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stored, err := reopened.Change(ctx, testChangeRef, "default")
	if err != nil || stored.State != "applying" || !bytes.Equal(stored.Baseline, winner) {
		t.Fatalf("persisted winner: %+v winner=%q err=%v", stored, winner, err)
	}
}

func TestChangeLedgerBaselineQuotaFailureIsAtomic(t *testing.T) {
	ctx := context.Background()
	plan := testPlan("jiractl.plan.v2", "low", "issue.transition", false)
	baseline := []byte(`{"comment_ids":["11"],"complete":true}`)
	quota := int64(changeRowOverheadBytes + len(plan) + maxChangeReceiptBytes + len(baseline) - 1)
	s, err := Open(testRoot(t), quota)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SaveChange(ctx, testChangeRef, "default", plan); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Change(ctx, testChangeRef, "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveChange(ctx, rec, baseline); code(err) != "STORAGE_ERROR" || changeReason(err) != "change_quota_exceeded" {
		t.Fatalf("reservation quota: %v", err)
	}
	stored, err := s.Change(ctx, testChangeRef, "default")
	if err != nil || stored.State != "planned" || stored.Receipt != nil || stored.Baseline != nil {
		t.Fatalf("quota failure changed record: %+v %v", stored, err)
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
			plan, approval, receipt := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`), []byte(`{"attempt":1}`)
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
			if err := s.ReserveChange(ctx, rec, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.FinishChange(ctx, rec.Ref, rec.Profile, terminal, receipt); err != nil {
				t.Fatal(err)
			}
			if err := s.ReserveChange(ctx, rec, nil); changeReason(err) != map[bool]string{true: "already_applied", false: "already_claimed"}[terminal == "applied"] {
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
	plan, approval := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`)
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
	if err := s.ReserveChange(ctx, rec, nil); code(err) != "STORAGE_ERROR" || changeReason(err) != "change_quota_exceeded" {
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
	plan, approval := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`)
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
			errs <- s.ReserveChange(ctx, rec, nil)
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
	plan, approval := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`)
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
	if err := s.ReserveChange(ctx, rec, nil); err != nil {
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
	plan, approval := testPlan("jiractl.plan.v1", "low", "comment.add", false), []byte(`signed`)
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
	if err := s.ReserveChange(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChange(ctx, rec.Ref, rec.Profile, "applied", make([]byte, maxChangeReceiptBytes+1)); changeReason(err) != "receipt_size" {
		t.Fatalf("oversize receipt accepted: %v", err)
	}
	stored, err := s.Change(ctx, rec.Ref, rec.Profile)
	if err != nil || stored.State != "applying" || stored.Receipt != nil {
		t.Fatalf("oversize failure changed applying state: %+v %v", stored, err)
	}
	if err := s.ReserveChange(ctx, rec, nil); changeReason(err) != "already_claimed" {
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
