package store

import (
	"testing"
	"time"
)

func TestImageSupplyAutomaticallyEnrollsFreeObservations(t *testing.T) {
	for _, source := range []string{"first_free", "unknown_history", "token_refresh"} {
		t.Run(source, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
				t.Fatal(err)
			}
			var account Account
			if source != "first_free" {
				account = imageSupplyOAuth(t, s, "automatic@example.test", "", "auth-at", "auth-rt")
			}
			if source == "token_refresh" {
				expiry := time.Now().Add(time.Hour).Unix()
				if err := s.UpdateOAuthResultByID(ctx, account.ID, Result{PlanType: "free", AccessToken: "auth-new-at", RefreshToken: "auth-new-rt", AccessTokenExpiresAt: &expiry}); err != nil {
					t.Fatal(err)
				}
			} else {
				account = imageSupplyOAuth(t, s, "automatic@example.test", "free", "auth-free-at", "auth-free-rt")
			}
			task, err := s.ClaimImageTask(ctx, "login")
			if err != nil || task == nil || task.AccountID != account.ID || !task.Automatic || task.Reason != "enroll" {
				t.Fatalf("automatic Free enrollment task=%+v err=%v", task, err)
			}
			if err = s.CheckImageTask(ctx, *task); err != nil {
				t.Fatalf("new observation produced an invalid task: %v", err)
			}
			if source == "unknown_history" {
				for _, plan := range []string{"plus", "", "free"} {
					imageSupplyOAuth(t, s, account.Email, plan, "auth-new-at", "auth-new-rt")
				}
				reenrolled, err := s.ClaimImageTask(ctx, "login")
				if err != nil || reenrolled == nil || reenrolled.AccountID != account.ID || !reenrolled.Automatic || reenrolled.ManagedRevision <= task.ManagedRevision {
					t.Fatalf("Free after a paid removal and unknown observation was not re-enrolled: task=%+v err=%v", reenrolled, err)
				}
			}
		})
	}
}

func TestImageSupplyEnableEnrollsAvailableExistingFreeAccounts(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	accounts := make(map[string]Account)
	for _, fixture := range []struct {
		name  string
		plans []string
	}{
		{"first", []string{"free"}},
		{"unknown_history", []string{"", "free"}},
		{"paid_history", []string{"enterprise", "free"}},
		{"expired", []string{"free"}},
		{"unknown_current", []string{"free", ""}},
		{"missing_login", []string{"free"}},
		{"terminal", []string{"free"}},
	} {
		for _, plan := range fixture.plans {
			accounts[fixture.name] = imageSupplyOAuth(t, s, fixture.name+"@example.test", plan, "auth-at", "auth-rt")
		}
	}
	for _, update := range []struct {
		query string
		args  []any
	}{
		{"UPDATE login_attempts SET access_token_expires_at=?", []any{time.Now().Add(time.Hour).Unix()}},
		{"UPDATE login_attempts SET access_token_expires_at=? WHERE account_id=?", []any{time.Now().Add(-time.Hour).Unix(), accounts["expired"].ID}},
		{"UPDATE accounts SET password_cipher=X'' WHERE id=?", []any{accounts["missing_login"].ID}},
		{"UPDATE accounts SET status='deactivated',sub2_policy='official_unavailable' WHERE id=?", []any{accounts["terminal"].ID}},
	} {
		if _, err := s.db.ExecContext(ctx, update.query, update.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{})
	if err != nil || list.Total != 3 {
		t.Fatalf("available existing Free accounts were not enrolled: %+v err=%v", list, err)
	}
	want := map[int64]bool{accounts["first"].ID: true, accounts["unknown_history"].ID: true, accounts["paid_history"].ID: true}
	for _, row := range list.Rows {
		if !want[row.AccountID] || row.ImageSupply == nil || row.ImageSupply.State != "queued" {
			t.Fatalf("unexpected automatic enrollment: %+v", row)
		}
		delete(want, row.AccountID)
	}
	if len(want) != 0 {
		t.Fatalf("missing available accounts: %v", want)
	}
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim automatic enrollment: task=%+v err=%v", task, err)
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		now := time.Now().UTC()
		if err = s.SetImageSupplyStatus(ctx, "", &now); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.CheckImageTask(ctx, *task); err != nil {
		t.Fatalf("repeated synchronization invalidated the running claim or source version: %v", err)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM image_tasks WHERE operation_id IS NOT NULL").Scan(&count); err != nil || count != 3 {
		t.Fatalf("repeated synchronization created duplicate work: count=%d err=%v", count, err)
	}
}

func TestImageSupplyAutomaticEnrollmentRespectsControls(t *testing.T) {
	for _, condition := range []struct {
		name string
		want int
	}{
		{"enabled", 1}, {"disabled", 0}, {"paused", 0}, {"breaker", 0}, {"unconfigured", 0}, {"management_recovered", 1},
	} {
		t.Run(condition.name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			imageSupplyOAuth(t, s, "existing@example.test", "free", "auth-at", "auth-rt")
			if _, err := s.db.ExecContext(ctx, "UPDATE login_attempts SET access_token_expires_at=?", time.Now().Add(time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
			// Model an enabled installation upgraded with previously unbound accounts.
			cfg := imageConfig{ImageSupplySettings: ImageSupplySettings{Enabled: true, Configured: true}, Source: "auth", Target: "image"}
			switch condition.name {
			case "disabled":
				cfg.Enabled = false
			case "paused":
				cfg.PausedReason = "reconcile_conflict"
			case "breaker":
				opened := time.Now().UTC()
				cfg.BreakerOpened, cfg.BreakerReason = &opened, "invalid_client"
			case "unconfigured":
				cfg.Configured = false
			case "management_recovered":
				cfg.PausedReason = "target_unavailable"
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err = s.SetImageSupplyStatus(ctx, "", &now); err != nil {
				t.Fatal(err)
			}
			var count int
			if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM image_tasks WHERE operation_id IS NOT NULL").Scan(&count); err != nil || count != condition.want {
				t.Fatalf("automatic enrollment gate: count=%d want=%d err=%v", count, condition.want, err)
			}
		})
	}
	for _, action := range []string{"pause", "remove"} {
		t.Run("operator_"+action, func(t *testing.T) {
			s, ctx, account := imageSupplyConfigured(t, true)
			row := imageSupplyBindingRow(t, s, ctx, account.ID)
			if _, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "operator-" + action, AccountID: account.ID, Action: action,
				ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion}); err != nil {
				t.Fatal(err)
			}
			imageSupplyOAuth(t, s, account.Email, "free", "auth-new-at", "auth-new-rt")
			if _, err := s.db.ExecContext(ctx, "UPDATE login_attempts SET access_token_expires_at=?", time.Now().Add(time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := s.SetImageSupplyStatus(ctx, "", &now); err != nil {
				t.Fatal(err)
			}
			var reason string
			var count int
			if err := s.db.QueryRowContext(ctx, "SELECT intent_reason FROM image_bindings WHERE auth_account_id=?", account.ID).Scan(&reason); err != nil || reason != "operator_"+action {
				t.Fatalf("operator intent was changed: reason=%q err=%v", reason, err)
			}
			if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM image_tasks WHERE desired_state='active' AND state IN "+imageWorkStates).Scan(&count); err != nil || count != 0 {
				t.Fatalf("operator action was reversed: active tasks=%d err=%v", count, err)
			}
		})
	}
}
