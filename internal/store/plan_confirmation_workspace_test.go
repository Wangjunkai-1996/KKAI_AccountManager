package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestPlanConfirmationWorkspaceDedupPauseAndOwnership(t *testing.T) {
	for _, manualFirst := range []bool{false, true} {
		label := "auto"
		if manualFirst {
			label = "manual overlap"
		}
		t.Run(label, func(t *testing.T) {
			ctx := context.Background()
			s, _ := testStore(t)
			a, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "workspace-owner@example.test", Password: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "team", ChatGPTAccountID: "test-workspace", AccessToken: "example-at", RefreshToken: "example-rt"}, nil); err != nil {
				t.Fatal(err)
			}
			attempt.Release()
			var owner string
			if manualFirst {
				batch, _, err := s.CreatePlanConfirmation(ctx, "manual", []int64{a.ID})
				if err != nil {
					t.Fatal(err)
				}
				owner = batch.ID
			}
			for _, key := range []string{"workspace:test:auth", "workspace:test:sub2"} {
				tx, err := s.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err = recordWorkspaceEvidenceTx(ctx, tx, a.ID, attempt.ID, "deactivated_workspace", key, "", nil); err != nil {
					tx.Rollback()
					t.Fatal(err)
				}
				if err = tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err = s.EnqueueWorkspaceConfirmations(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var batches, active int
			if err = s.db.QueryRow("SELECT count(*) FROM plan_confirmation_batches WHERE trigger='workspace'").Scan(&batches); err != nil || batches != 1 {
				t.Fatalf("batches=%d err=%v", batches, err)
			}
			if err = s.db.QueryRow("SELECT count(*) FROM plan_confirmation_items WHERE account_id=? AND disposition='accepted'", a.ID).Scan(&active); err != nil || active != 1 {
				t.Fatalf("owners=%d err=%v", active, err)
			}
			if manualFirst {
				var autoBatch string
				if err = s.db.QueryRow("SELECT id FROM plan_confirmation_batches WHERE trigger='workspace'").Scan(&autoBatch); err != nil {
					t.Fatal(err)
				}
				batch, err := s.StopPlanConfirmation(ctx, autoBatch)
				if err != nil || batch.Counts.AlreadyRunning != 1 || batch.Items[0].OwnerBatchID == nil || *batch.Items[0].OwnerBatchID != owner {
					t.Fatalf("overlap=%+v err=%v", batch, err)
				}
				work, err := s.ClaimPlanConfirmation(ctx, false)
				if err != nil || work == nil || work.Trigger != "manual" {
					t.Fatalf("manual during pause=%+v err=%v", work, err)
				}
				return
			}
			if work, err := s.ClaimPlanConfirmation(ctx, false); err != nil || work != nil {
				t.Fatalf("auto claimed while off=%+v err=%v", work, err)
			}
			work, err := s.ClaimPlanConfirmation(ctx, true)
			if err != nil || work == nil || work.SourceVersion != attempt.ID || work.Trigger != "workspace" {
				t.Fatalf("resume=%+v err=%v", work, err)
			}
		})
	}
}

func TestPlanConfirmationWorkspaceVersionFenceAndLookup(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	a, err := s.UpsertCredentials(ctx, Credentials{Email: "version-fence@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	recordPlan := func() int64 {
		t.Helper()
		var id int64
		err := s.db.QueryRow(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,observation_source,plan_type,chatgpt_account_id) VALUES(?,'success',1,2,'oauth_login','team','ws-fixture') RETURNING id`, a.ID).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	event := func(version int64, key string) int64 {
		t.Helper()
		var id int64
		err := s.db.QueryRow(`INSERT INTO account_lifecycle_events(account_id,email,source,status,code,observed_at,dedupe_key,source_credential_version,workspace_id)
			VALUES(?,?,'workspace_issue','requires_action','deactivated_workspace',1,?,?,'ws-fixture') RETURNING id`, a.ID, a.Email, key, version).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	v1 := recordPlan()
	oldEvent := event(v1, "evt-old")
	b, _, err := s.CreatePlanConfirmation(ctx, "manual-owner", []int64{a.ID})
	if err != nil {
		t.Fatal(err)
	}
	v2 := recordPlan()
	freshEvent := event(v2, "evt-new")
	oldKey := fmt.Sprintf("workspace-%d", oldEvent)
	newKey := fmt.Sprintf("workspace-%d", freshEvent)
	stale, _, err := s.createPlanConfirmation(ctx, oldKey, []int64{a.ID}, oldEvent)
	if err != nil || stale.Counts.Skipped != 1 || stale.Items[0].SourceVersion != v1 || stale.Items[0].ReasonCode == nil || *stale.Items[0].ReasonCode != "version_changed" {
		t.Fatalf("old event=%+v err=%v", stale, err)
	}
	if _, _, err = s.createPlanConfirmation(ctx, newKey, []int64{a.ID}, freshEvent); !errors.Is(err, errWorkspaceOwnerVersion) {
		t.Fatalf("stale owner took receipt err=%v", err)
	}
	if err = s.EnqueueWorkspaceConfirmations(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM plan_confirmation_batches WHERE request_key=?", newKey).Scan(&count); err != nil || count != 0 {
		t.Fatalf("waiting event claimed %d err=%v", count, err)
	}
	if _, err = s.StopPlanConfirmation(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.EnqueueWorkspaceConfirmations(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow(`SELECT count(*) FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id WHERE b.request_key=? AND i.source_version=? AND i.disposition='accepted'`, newKey, v2).Scan(&count); err != nil || count != 1 {
		t.Fatalf("fresh event receipts=%d err=%v", count, err)
	}
	got, found, err := s.LookupPlanConfirmation(ctx, "manual-owner", []int64{a.ID, a.ID})
	if !found || err != nil || got.ID != b.ID || got.State != "stopped" {
		t.Fatalf("lookup=%+v found=%v err=%v", got, found, err)
	}
	if _, found, err = s.LookupPlanConfirmation(ctx, "manual-owner", []int64{a.ID + 1}); found || !errors.Is(err, ErrPlanConfirmationConflict) {
		t.Fatalf("lookup conflict found=%v err=%v", found, err)
	}
	if _, found, err = s.LookupPlanConfirmation(ctx, "new-key", []int64{a.ID}); found || err != nil {
		t.Fatalf("lookup missing found=%v err=%v", found, err)
	}
}
