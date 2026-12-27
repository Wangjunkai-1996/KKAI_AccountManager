package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestReloginBatchAutomaticReviewAndResume(t *testing.T) {
	for _, outcome := range []string{"egress_change_unconfirmed", "interrupted", "success_without_delivery"} {
		t.Run(outcome, func(t *testing.T) {
			f, s, calls := batchFixture(t)
			ctx := context.Background()
			b := createBatchHTTP(t, s, f.account.ID)
			i := b.Items[0]
			if outcome != "success_without_delivery" {
				attempt, err := f.store.StartAttempt(ctx, f.account.Email)
				if err != nil {
					t.Fatal(err)
				}
				defer attempt.Release()
				if err = f.store.FinishAttempt(ctx, attempt.ID, false, nil, &store.Failure{Code: outcome}); err != nil {
					t.Fatal(err)
				}
				attempt.Release()
				i.AttemptID = attempt.ID
				i.Code = outcome
				if outcome == "interrupted" {
					if _, err = f.db.Exec("UPDATE login_attempts SET status='interrupted' WHERE id=?", attempt.ID); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				i.AttemptID = f.account.CredentialVersion
			}
			i.State = "review"
			i.RouteID = 1
			if err := f.store.SaveReloginBatchItem(ctx, i); err != nil {
				t.Fatal(err)
			}
			// Admission succeeds while the prior item is still protected.
			w := httptest.NewRecorder()
			body := fmt.Sprintf(`{"request_key":"login-22222222-2222-4222-8222-222222222222","account_ids":[%d],"route_id":1}`, f.account.ID)
			s.handle(w, httptest.NewRequest(http.MethodPost, "/api/relogin-batches", strings.NewReader(body)))
			var response struct{ Batch store.ReloginBatch }
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != 201 || response.Batch.Counts["waiting"] != 1 {
				t.Fatal("admission rejected", w.Code, w.Body.String())
			}
			if err := s.reviewDue(); err != nil {
				t.Fatal(err)
			}
			old, err := f.store.GetReloginBatch(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if old.Items[0].State != "failed" || old.Items[0].ReviewedAt == 0 || *calls != 0 || f.applyCalls != 0 {
				t.Fatal("review did not settle read-only", old.Items[0].Message, *calls)
			}
			if strings.Contains(old.Items[0].Message, "等待项可继续") {
				t.Fatal("review must not imply that the failed item will run again")
			}
			if outcome == "egress_change_unconfirmed" && !strings.Contains(old.Items[0].Message, "当前绑定与所选出口一致") {
				t.Fatal(old.Items[0].Message)
			}
			if err = s.step(); err != nil {
				t.Fatal(err)
			}
			newBatch, err := f.store.GetReloginBatch(ctx, response.Batch.ID)
			if err != nil {
				t.Fatal(err)
			}
			if *calls != 1 || newBatch.Items[0].State != "delivering" {
				t.Fatal("waiting intent did not continue", newBatch.Items[0], *calls)
			}
		})
	}
}

func TestReloginBatchReviewOutageDefersAndResumes(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	i := b.Items[0]
	i.State = "review"
	attempt, err := f.store.StartAttempt(ctx, f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if err = f.store.FinishAttempt(ctx, attempt.ID, false, nil, &store.Failure{Code: "egress_change_unconfirmed"}); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	i.AttemptID = attempt.ID
	i.RouteID = 1
	if err := f.store.SaveReloginBatchItem(ctx, i); err != nil {
		t.Fatal(err)
	}
	base, client := sub2Importer.baseURL, sub2Importer.client
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	sub2Importer.baseURL, sub2Importer.client = bad.URL, bad.Client()
	if err := s.reviewDue(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if b.Items[0].State != "review" || b.Items[0].ReviewAfter <= time.Now().UnixMilli() {
		t.Fatal("outage incorrectly settled", b.Items[0])
	}
	if _, ok, err := f.store.NextReloginReview(ctx); err != nil || ok {
		t.Fatal("review spins without backoff", err)
	}
	sub2Importer.baseURL, sub2Importer.client = base, client
	if err := f.store.ReconcileReloginBatch(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.reviewDue(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if b.Items[0].State != "failed" || *calls != 0 {
		t.Fatal("recovered read not settled", b.Items[0])
	}
}

func TestReloginBatchReviewCompletedReceiptNoReplay(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	i := b.Items[0]
	d := newAccountDeliveryService(f.store, sub2Importer, f.service)
	defer d.Stop()
	d.runOnce()
	delivery, err := f.store.GetAccountDelivery(ctx, i.DeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := f.store.ClaimAccountRecoveryTask(ctx, delivery.RecoveryTaskID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.process(task)
	i.State = "review"
	i.DeliveryID = 0
	if err = f.store.SaveReloginBatchItem(ctx, i); err != nil {
		t.Fatal(err)
	}
	if err = s.reviewDue(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if b.Items[0].State != "success" || *calls != 1 || f.applyCalls != 1 {
		t.Fatal("receipt replayed or not reconciled", b.Items[0], *calls, f.applyCalls)
	}
}

func TestReloginBatchReviewRejectsForeignReceipt(t *testing.T) {
	for _, wrong := range []string{"destination", "unlinked_destination", "remote", "operation"} {
		t.Run(wrong, func(t *testing.T) {
			f, s, calls := batchFixture(t)
			ctx := context.Background()
			b := createBatchHTTP(t, s, f.account.ID)
			if err := s.step(); err != nil {
				t.Fatal(err)
			}
			b, _ = f.store.GetReloginBatch(ctx, b.ID)
			i := b.Items[0]
			i.State = "review"
			deliveryID := i.DeliveryID
			if wrong == "unlinked_destination" {
				i.DeliveryID = 0
			}
			if err := f.store.SaveReloginBatchItem(ctx, i); err != nil {
				t.Fatal(err)
			}
			query := map[string]string{
				"unlinked_destination": "UPDATE account_deliveries SET destination_key='other' WHERE id=?",
				"destination":          "UPDATE account_deliveries SET destination_key='other' WHERE id=?",
				"remote":               "UPDATE account_deliveries SET original_remote_id=999 WHERE id=?",
				"operation":            "UPDATE account_deliveries SET import_operation_id='other' WHERE id=?",
			}[wrong]
			if _, err := f.db.Exec(query, deliveryID); err != nil {
				t.Fatal(err)
			}
			if err := s.reviewDue(); err != nil {
				t.Fatal(err)
			}
			b, _ = f.store.GetReloginBatch(ctx, b.ID)
			if b.Items[0].State != "review" || b.Items[0].ReviewAfter <= time.Now().UnixMilli() || *calls != 1 || f.applyCalls != 0 {
				t.Fatal("mismatched receipt released", b.Items[0])
			}
		})
	}
}
