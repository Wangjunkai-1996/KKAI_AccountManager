package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func inspectionPlanFixture(t *testing.T) (*Store, InspectionFinding) {
	t.Helper()
	s, _ := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "inspection-plan")
	b, err := s.GetSub2Import(ctx, "test", id)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE accounts SET sub2_policy='unknown' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	f := InspectionFinding{AccountID: id, RemoteID: b.Sub2AccountID, SourceVersion: a.CredentialVersion, Binding: &b, TargetWorkspace: "workspace", Category: "plus", State: "pending", Reason: "current_paid_workspace"}
	if err = s.RecordInspectionInventory(ctx, InspectionInventory{Destination: "test", Instance: "fixture", ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{b.Sub2AccountID}, ErrorIDs: []int64{b.Sub2AccountID}, Findings: []InspectionFinding{f}}); err != nil {
		t.Fatal(err)
	}
	if err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "pilot", Category: "plus", RemoteID: b.Sub2AccountID}); err != nil {
		t.Fatal(err)
	}
	claim, err := s.ClaimInspectionFinding(ctx, "test", time.Now())
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	if err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	return s, *claim
}

func TestInspectionPlanConfirmationFreeAndDedup(t *testing.T) {
	s, f := inspectionPlanFixture(t)
	ctx := context.Background()
	batch, err := s.CreateInspectionPlanConfirmation(ctx, f)
	if err != nil || batch.Counts.Accepted != 1 {
		t.Fatalf("create: %+v %v", batch, err)
	}
	replay, err := s.CreateInspectionPlanConfirmation(ctx, f)
	if err != nil || replay.ID != batch.ID {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	if _, _, err = s.CreatePlanConfirmation(ctx, "inspection-123-1", []int64{f.AccountID}); !errors.Is(err, ErrPlanConfirmationInvalid) {
		t.Fatalf("reserved key: %v", err)
	}
	if work, err := s.ClaimPlanConfirmation(ctx, false); err != nil || work != nil {
		t.Fatalf("disabled claim: %+v %v", work, err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil || work.Trigger != "inspection" {
		t.Fatalf("claim: %+v %v", work, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, f.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	attempt, err := s.BeginPlanConfirmation(ctx, lease, *work)
	if err != nil {
		t.Fatal(err)
	}
	work.AttemptID = attempt.ID
	if err = s.FinishPlanConfirmation(ctx, lease, *work, &Result{PlanType: "free", ChatGPTAccountID: "personal", AccessToken: "fixture-new", RefreshToken: "fixture-rt"}, nil, PlanCompleted, "", nil); err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAccountByID(ctx, f.AccountID)
	if err != nil || !a.IsFreeLocal() || a.CredentialVersion != attempt.ID {
		t.Fatalf("Free result: %+v %v", a, err)
	}
	b, err := s.GetSub2Import(ctx, f.Destination, f.AccountID)
	if err != nil || b.CredentialVersion != f.Binding.CredentialVersion {
		t.Fatalf("personal credentials changed old binding: %+v %v", b, err)
	}
}

func TestInspectionPlanConfirmationPauseAndReplacement(t *testing.T) {
	for _, change := range []string{"pause", "binding"} {
		t.Run(change, func(t *testing.T) {
			s, f := inspectionPlanFixture(t)
			ctx := context.Background()
			batch, err := s.CreateInspectionPlanConfirmation(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			if change == "pause" {
				err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "observe"})
			} else {
				_, err = s.db.Exec("UPDATE sub2_imports SET operation_id='replacement' WHERE id=?", f.Binding.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if work, err := s.ClaimPlanConfirmation(ctx, true); err != nil || work != nil {
				t.Fatalf("changed claim: %+v %v", work, err)
			}
			got, err := s.GetPlanConfirmation(ctx, batch.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := PlanQueued
			if change == "binding" {
				want = PlanSuperseded
			}
			if got.Items[0].State != want {
				t.Fatalf("receipt: %+v", got)
			}
		})
	}
}

func TestInspectionPlanConfirmationFollowsExistingOwner(t *testing.T) {
	s, f := inspectionPlanFixture(t)
	ctx := context.Background()
	owner, err := s.CreateInspectionPlanConfirmation(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	// Model a normal confirmation already holding this exact account/source.
	if _, err = s.db.Exec(`UPDATE plan_confirmation_batches SET request_key='existing-personal-owner' WHERE id=?`, owner.ID); err != nil {
		t.Fatal(err)
	}
	joined, err := s.CreateInspectionPlanConfirmation(ctx, f)
	if err != nil || joined.Counts.AlreadyRunning != 1 || joined.Counts.Accepted != 0 {
		t.Fatalf("did not reuse the active owner: %+v %v", joined, err)
	}
	item, err := s.InspectionPlanConfirmationItem(ctx, f)
	if err != nil || item == nil || item.ID != owner.Items[0].ID || item.State != PlanQueued {
		t.Fatalf("did not expose the owner's current state: %+v %v", item, err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil || work.ID != item.ID {
		t.Fatalf("owner claim: %+v %v", work, err)
	}
	if duplicate, err := s.ClaimPlanConfirmation(ctx, true); err != nil || duplicate != nil {
		t.Fatalf("duplicate OAuth work: %+v %v", duplicate, err)
	}
	next := time.Now().UTC().Add(time.Minute).Truncate(time.Millisecond)
	if err = s.SettlePlanConfirmation(ctx, *work, PlanRetryWait, "rate_limited", &next); err != nil {
		t.Fatal(err)
	}
	item, err = s.InspectionPlanConfirmationItem(ctx, f)
	if err != nil || item == nil || item.State != PlanRetryWait || item.ReasonCode == nil || *item.ReasonCode != "rate_limited" || item.NextRetryAt == nil || !item.NextRetryAt.Equal(next) {
		t.Fatalf("owner retry reason/time not followed: %+v %v", item, err)
	}
	if _, err = s.db.Exec(`UPDATE plan_confirmation_items SET state='requires_action',reason_code='mfa_rejected',next_retry_at=NULL WHERE id=?`, work.ID); err != nil {
		t.Fatal(err)
	}
	item, err = s.InspectionPlanConfirmationItem(ctx, f)
	if err != nil || item == nil || item.State != PlanRequiresAction || item.ReasonCode == nil || *item.ReasonCode != "mfa_rejected" || item.NextRetryAt != nil {
		t.Fatalf("owner interaction outcome not followed: %+v %v", item, err)
	}
}

func TestInspectionPlanConfirmationPauseBeforeBegin(t *testing.T) {
	s, f := inspectionPlanFixture(t)
	ctx := context.Background()
	if _, err := s.CreateInspectionPlanConfirmation(ctx, f); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil {
		t.Fatalf("claim: %+v %v", work, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, f.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "observe"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.BeginPlanConfirmation(ctx, lease, *work); !errors.Is(err, ErrInspectionConfirmationDeferred) {
		t.Fatalf("scope pause after claim allowed OAuth: %v", err)
	}
	var attempts int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM login_attempts WHERE plan_confirmation_item_id=?`, work.ID).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("paused work created an OAuth attempt: count=%d err=%v", attempts, err)
	}
}

func TestInspectionPlanConfirmationRecoversInterruptedPaidAccount(t *testing.T) {
	s, f := inspectionPlanFixture(t)
	ctx := context.Background()
	if _, err := s.CreateInspectionPlanConfirmation(ctx, f); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil {
		t.Fatalf("claim: %+v %v", work, err)
	}
	if err = s.RecoverPlanConfirmations(ctx); err != nil {
		t.Fatal(err)
	}
	item, err := s.InspectionPlanConfirmationItem(ctx, f)
	if err != nil || item == nil || item.State != PlanRetryWait || item.ReasonCode == nil || *item.ReasonCode != "inspection_confirmation_deferred" || item.NextRetryAt == nil {
		t.Fatalf("restart lost authorized paid-account confirmation: %+v %v", item, err)
	}
}
