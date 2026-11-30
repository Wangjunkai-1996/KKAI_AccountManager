package store

import (
	"errors"
	"testing"
)

func TestRetireImageLoginAccount(t *testing.T) {
	s, ctx, a := imageSupplyConfigured(t, true)
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim: %v", err)
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, a.Email, "account_unavailable", 403); !errors.Is(err, ErrImageInvalid) {
		t.Fatalf("generic code: %v", err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, "other@example.test", "account_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("wrong email: %v", err)
	}
	stale := *task
	stale.ClaimGeneration++
	if err = s.RetireImageLoginAccount(ctx, stale, a.Email, "account_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("old claim: %v", err)
	}
	stale = *task
	stale.SourceVersion--
	if err = s.RetireImageLoginAccount(ctx, stale, a.Email, "account_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("old version: %v", err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, a.Email, "deleted_or_deactivated", 403); err != nil {
		t.Fatal(err)
	}
	account, err := s.GetAccountByID(ctx, a.ID)
	if err != nil || !account.IsOfficialUnavailable() {
		t.Fatalf("expected retired: %v", err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil || control.AccountID != a.ID || control.DesiredState != "removed" || !control.Permanent {
		t.Fatalf("missing permanent removal: %+v, %v", control, err)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_lifecycle_events WHERE account_id=? AND code='deleted_or_deactivated'
 AND source='official' AND http_status=403 AND dedupe_key=?`, a.ID, "image-login-terminal:"+task.OperationID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one audited event, count=%d, err=%v", count, err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, a.Email, "deleted_or_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("replay: %v", err)
	}
}
