package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func inspectionPaidFixture(t *testing.T, advanced bool) (*Store, InspectionFinding, PlanConfirmationWork) {
	t.Helper()
	s, f := inspectionPlanFixture(t)
	ctx := context.Background()
	if _, err := s.CreateInspectionPlanConfirmation(ctx, f); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil {
		t.Fatalf("claim confirmation: %+v %v", work, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, f.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := s.BeginPlanConfirmation(ctx, lease, *work)
	if err != nil {
		lease.Release()
		t.Fatal(err)
	}
	work.AttemptID = attempt.ID
	err = s.FinishPlanConfirmation(ctx, lease, *work, &Result{PlanType: "plus", ChatGPTAccountID: f.TargetWorkspace,
		AccessToken: "confirmed-paid-at", RefreshToken: "confirmed-paid-rt"}, nil, PlanCompleted, "", nil)
	lease.Release()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err = s.SettleInspectionFinding(ctx, f, "retry_wait", "purpose_confirmation_pending", &now, 0); err != nil {
		t.Fatal(err)
	}
	if advanced {
		fresh := f
		fresh.ID, fresh.Generation, fresh.SourceVersion = 0, 0, attempt.ID
		fresh.Category, fresh.State, fresh.Reason = "normal", "observed", "normal_recovery"
		if err = s.RecordInspectionInventory(ctx, InspectionInventory{Destination: f.Destination, Instance: "fixture", ObservedAt: now.Add(time.Millisecond),
			Complete: true, RemoteIDs: []int64{f.RemoteID}, ErrorIDs: []int64{f.RemoteID}, Findings: []InspectionFinding{fresh}}); err != nil {
			t.Fatal(err)
		}
	}
	return s, f, *work
}

func TestInspectionPaidRecoveryHandoff(t *testing.T) {
	for _, order := range []string{"worker_first", "observer_first", "restart"} {
		t.Run(order, func(t *testing.T) {
			s, origin, confirmation := inspectionPaidFixture(t, order != "worker_first")
			ctx := context.Background()
			if order == "restart" {
				var path string
				if err := s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				s, err = Open(path, filepath.Join(filepath.Dir(path), "secret.key"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			work, err := s.ClaimInspectionPaidRecovery(ctx, origin.Destination, time.Now())
			if err != nil || work == nil || work.OriginID != origin.ID || work.ItemID != confirmation.ID || work.Version != confirmation.AttemptID {
				t.Fatalf("lost exact confirmation handoff: %+v %v", work, err)
			}
			if other, err := s.ClaimInspectionPaidRecovery(ctx, origin.Destination, time.Now()); err != nil || other != nil {
				t.Fatalf("parallel duplicate claim: %+v %v", other, err)
			}
			seen := *work.Finding.Binding
			seen.ObservedRemoteOperation = strptr(seen.OperationID)
			task, err := s.CreateInspectionPaidRecovery(ctx, *work, seen)
			if err != nil || task.ResultCredentialAttemptID != confirmation.AttemptID || task.SourceCredentialAttemptID != work.Finding.SourceVersion || task.CheckID != 0 || task.State != RecoveryQueued || task.BindingSnapshot == nil || task.BindingSnapshot.InspectionPlanItemID != confirmation.ID || task.BindingSnapshot.ExpectedWorkspace != origin.TargetWorkspace {
				t.Fatalf("bad recovery checkpoint: %+v %v", task, err)
			}
			again, err := s.CreateInspectionPaidRecovery(ctx, *work, seen)
			if err != nil || again.ID != task.ID {
				t.Fatalf("handoff replay created another task: %+v %v", again, err)
			}
			if next, err := s.ClaimInspectionPaidRecovery(ctx, origin.Destination, time.Now().Add(time.Hour)); err != nil || next != nil {
				t.Fatalf("polling duplicated handoff: %+v %v", next, err)
			}
			var attempts, checks int
			if err = s.db.QueryRow(`SELECT COUNT(*) FROM login_attempts WHERE plan_confirmation_item_id=?`, confirmation.ID).Scan(&attempts); err != nil || attempts != 1 {
				t.Fatalf("OAuth repeated: %d %v", attempts, err)
			}
			if err = s.db.QueryRow(`SELECT COUNT(*) FROM account_checks WHERE credential_attempt_id=?`, confirmation.AttemptID).Scan(&checks); err != nil || checks != 0 {
				t.Fatalf("handoff fabricated probe evidence: %d %v", checks, err)
			}
		})
	}
}

func TestInspectionPaidRecoveryRejectsChangedAuthority(t *testing.T) {
	for _, change := range []string{"scope", "disabled", "binding", "workspace", "latest", "unrelated_receipt", "unknown_write", "healthy_then_error"} {
		t.Run(change, func(t *testing.T) {
			s, f, confirmation := inspectionPaidFixture(t, false)
			ctx := context.Background()
			var err error
			switch change {
			case "scope":
				err = s.SetInspectionScope(ctx, f.Destination, InspectionScope{Mode: "observe"})
			case "disabled":
				_, err = s.db.Exec(`INSERT INTO recovery_settings(id,enabled) VALUES(1,0) ON CONFLICT(id) DO UPDATE SET enabled=0`)
			case "binding":
				_, err = s.db.Exec(`UPDATE sub2_imports SET operation_id='replacement' WHERE id=?`, f.Binding.ID)
			case "workspace":
				_, err = s.db.Exec(`UPDATE login_attempts SET chatgpt_account_id='other-workspace' WHERE id=?`, confirmation.AttemptID)
			case "latest":
				_, err = s.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,plan_type,chatgpt_account_id,observation_source) VALUES(?,'success',1,2,'plus','workspace','oauth_login')`, f.AccountID)
			case "unrelated_receipt":
				_, err = s.db.Exec(`UPDATE plan_confirmation_batches SET request_key='unrelated-manual' WHERE id=?`, confirmation.BatchID)
			case "unknown_write":
				_, err = s.db.Exec(`UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE id=?`, f.ID)
			case "healthy_then_error":
				now := time.Now().Add(time.Second)
				err = s.RecordInspectionInventory(ctx, InspectionInventory{Destination: f.Destination, Instance: "fixture", ObservedAt: now, Complete: true, RemoteIDs: []int64{f.RemoteID}})
				if err == nil {
					f.SourceVersion, f.Category, f.State, f.Reason = confirmation.AttemptID, "normal", "observed", "normal_recovery"
					err = s.RecordInspectionInventory(ctx, InspectionInventory{Destination: f.Destination, Instance: "fixture", ObservedAt: now.Add(time.Second), Complete: true,
						RemoteIDs: []int64{f.RemoteID}, ErrorIDs: []int64{f.RemoteID}, Findings: []InspectionFinding{f}})
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if work, err := s.ClaimInspectionPaidRecovery(ctx, f.Destination, time.Now().Add(time.Hour)); err != nil || work != nil {
				t.Fatalf("changed authority replayed confirmation: %+v %v", work, err)
			}
		})
	}
}

func TestInspectionPaidRecoveryPauseBetweenClaimAndCreate(t *testing.T) {
	s, f, _ := inspectionPaidFixture(t, false)
	ctx := context.Background()
	work, err := s.ClaimInspectionPaidRecovery(ctx, f.Destination, time.Now())
	if err != nil || work == nil {
		t.Fatalf("claim: %+v %v", work, err)
	}
	if err = s.SetInspectionScope(ctx, f.Destination, InspectionScope{Mode: "observe"}); err != nil {
		t.Fatal(err)
	}
	seen := *work.Finding.Binding
	seen.ObservedRemoteOperation = strptr(seen.OperationID)
	if _, err = s.CreateInspectionPaidRecovery(ctx, *work, seen); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("scope pause bypassed: %v", err)
	}
}
