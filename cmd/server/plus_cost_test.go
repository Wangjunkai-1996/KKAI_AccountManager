package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const plusPath = "/api/plus-costs"

func TestPlusCostSupplierFromPurchase(t *testing.T) {
	history := newTestHistory(t)
	previous := sub2Importer
	sub2Importer = &sub2ImportService{store: history, baseURL: "http://unused.invalid", adminAPIKey: "fixture", destinationKey: "fixture"}
	t.Cleanup(func() { sub2Importer = previous })
	batch := &store.PlusBatchInput{BatchID: "batch-initial"}
	options := store.DefaultDeliveryOptions()
	options.Merchant, options.Deadline = "  来源甲  ", "2026-12-31"
	req := LoginRequest{Email: "plus@example.test", Password: "fixture", PlusBatch: batch, AutoDeliver: true, DeliveryOptions: &options}
	_, err := runWithHistory(t.Context(), req, func(context.Context) (*login.LoginResult, error) {
		return &login.LoginResult{Email: req.Email, PlanType: "plus", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := history.ListPlusCosts(t.Context(), "fixture")
	if err != nil || len(rows) != 1 || rows[0].Supplier != "来源甲" || batch.Supplier != "" {
		t.Fatalf("wrong purchase supplier: %+v %v", rows, err)
	}
}

func TestPlusCostAPI(t *testing.T) {
	f := newConfirmationFixture(t)
	service := &sub2ImportService{store: f.store, destinationKey: "private-fixture-destination"}
	f.handler = f.auth.wrap(corsMiddleware(service.handlePlusCosts))
	list := func(want int) []store.PlusCost {
		t.Helper()
		response := f.call(t, "GET", plusPath, "", 200)
		var data struct {
			Success bool             `json:"success"`
			Records []store.PlusCost `json:"records"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &data); err != nil || !data.Success || data.Records == nil || len(data.Records) != want {
			t.Fatalf("want %d rows: %s", want, response.Body)
		}
		return data.Records
	}
	list(0)
	// Synthetic results go through the actual batch metadata and history path.
	add := func(email, plan, batch string) {
		t.Helper()
		body := fmt.Sprintf(`{"email":%q,"password":"private-fixture-password","plus_batch":{"batch_id":%q,"price_fen":500}}`, email, batch)
		r := httptest.NewRequest(http.MethodPost, "/api/login/stream", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		req, _, err := decodeLoginRequest(httptest.NewRecorder(), r)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runWithHistory(t.Context(), req, func(context.Context) (*login.LoginResult, error) {
			return &login.LoginResult{PlanType: plan, AccessToken: "private-fixture-access", RefreshToken: "private-fixture-refresh"}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	add("one@example.test", "plus", "batch-one")
	add("two@example.test", "plus", "batch-one")
	add("three@example.test", "team", "batch-one")
	add("one@example.test", "plus", "batch-two")
	for _, r := range list(2) {
		if r.PriceFen == nil || *r.PriceFen != 500 || r.BatchID != "batch-one" || r.Pending || r.EndedAt != 0 {
			t.Fatalf("wrong batch or price: %+v", r)
		}
	}
	f.call(t, "POST", plusPath, `{"action":"price","batch_id":"batch-one","price_fen":625}`, 200)
	rows := list(2)
	for _, row := range rows {
		if row.PriceFen == nil || *row.PriceFen != 625 {
			t.Fatal("correction did not affect the entire batch")
		}
	}
	first := rows[0]
	request := fmt.Sprintf(`{"action":"end","id":%d,"reason":"自愿停止使用"}`, first.ID)
	f.call(t, "POST", plusPath, request, 200)
	f.call(t, "POST", plusPath, request, 409)
	if current, err := f.store.GetAccountByID(t.Context(), first.AccountID); err != nil || current.Status != "active" {
		t.Fatalf("manual end changed the underlying account: %+v %v", current, err)
	}
	for _, row := range list(2) {
		if row.ID == first.ID && (row.EndedAt == 0 || !strings.Contains(row.Reason, "自愿停止使用")) {
			t.Fatalf("missing closing record: %+v", row)
		}
	}
	refund := func(id, fen int64, status int) {
		t.Helper()
		f.call(t, "POST", plusPath, fmt.Sprintf(`{"action":"refund","id":%d,"refund_fen":%d}`, id, fen), status)
	}
	refund(rows[1].ID, 100, 409)
	refund(first.ID, 626, 409)
	refund(first.ID, 225, 200)
	refund(first.ID, 225, 200)
	got := list(2)
	if got[0].RefundFen != 225 || got[0].RefundedAt <= 0 || *got[0].PriceFen != 625 || got[1].RefundFen != 0 {
		t.Fatalf("partial refund: %+v", got)
	}
	refund(first.ID, 625, 200)
	f.call(t, "POST", plusPath, `{"action":"price","batch_id":"batch-one","price_fen":624}`, 409)
	if row := list(2)[0]; row.RefundFen != 625 || *row.PriceFen != 625 || !row.Settled || row.USD == nil || *row.USD != 0 {
		t.Fatalf("full refund: %+v", row)
	}
	refund(first.ID, 0, 200)
	if row := list(2)[0]; row.RefundFen != 0 || row.RefundedAt != 0 || *row.PriceFen != 625 {
		t.Fatalf("clear refund: %+v", row)
	}
	f.account(t, "unpriced@example.test", "plus")
	f.account(t, "more@example.test", "plus")
	var ids []int64
	for _, row := range list(4) {
		if row.PriceFen == nil {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("unpriced ids: %v", ids)
	}
	group := fmt.Sprintf(`{"action":"group","ids":[%d,%d],"price_fen":0}`, ids[0], ids[1])
	f.call(t, "POST", plusPath, group, 200)
	f.call(t, "POST", plusPath, group, 409)
	for _, row := range list(4) {
		if (row.ID == ids[0] || row.ID == ids[1]) && (row.PriceFen == nil || *row.PriceFen != 0 || !strings.HasPrefix(row.BatchID, "backfill-")) {
			t.Fatalf("missing explicit zero price: %+v", row)
		}
	}
}

func TestPlusCostValidation(t *testing.T) {
	f := newConfirmationFixture(t)
	service := &sub2ImportService{store: f.store}
	f.handler = f.auth.wrap(corsMiddleware(service.handlePlusCosts))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, httptest.NewRequest("GET", f.auth.config.Origin+plusPath, nil))
	if w.Code != 401 {
		t.Fatalf("anonymous read returned %d", w.Code)
	}
	f.call(t, "DELETE", plusPath, "", 405)
	f.call(t, "GET", plusPath+"?extra=1", "", 400)
	for _, body := range []string{
		`{"action":"price","batch_id":"batch-test","price_fen":null}`,
		`{"action":"price","batch_id":"batch-test","price_fen":-1}`,
		`{"action":"price","batch_id":"batch-test","price_fen":1.2}`,
		`{"action":"price","batch_id":"batch-test","price_fen":1,"price_fen":2}`,
		`{"action":"group","ids":[1,1],"price_fen":10}`,
		`{"action":"refund","id":1,"refund_fen":null}`,
		`{"action":"refund","id":1,"refund_fen":-1}`,
		`{"action":"refund","id":1,"refund_fen":1.5}`,
		`{"action":"refund","id":1,"price_fen":1}`,
		`{"action":"refund","id":1,"refund_fen":0,"refund_fen":1}`,
		`{"action":"end","id":1,"reason":"  "}`,
		`{"action":"end","id":1,"reason":"bad\ntext"}`,
		`{"action":"end","id":1,"reason":"test","extra":1}`,
	} {
		f.call(t, "POST", plusPath, body, 400)
	}
	for _, batch := range []string{
		`{"batch_id":"legacy-1","price_fen":123}`,
		`{"batch_id":"batch-one","price_fen":100000000}`,
		`{"batch_id":"batch-one","price_fen":-1}`,
	} {
		req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"plus_batch":`+batch+`}`))
		req.Header.Set("Content-Type", "application/json")
		if _, code, err := decodeLoginRequest(httptest.NewRecorder(), req); err == nil || code != 400 {
			t.Fatalf("unexpected price validation %d %v", code, err)
		}
	}
}

func TestPlusCostResolvePurchase(t *testing.T) {
	f := newConfirmationFixture(t)
	service := &sub2ImportService{store: f.store, destinationKey: "local"}
	f.handler = f.auth.wrap(corsMiddleware(service.handlePlusCosts))
	ctx := t.Context()
	batch := &store.PlusBatchInput{BatchID: "batch-shared"}
	for i := range 3 {
		_, a, err := f.store.BeginAttempt(ctx, store.Credentials{Email: fmt.Sprintf("fixture%d@example.test", i), Password: "private-fixture-password", PlusBatch: batch})
		if err != nil {
			t.Fatal(err)
		}
		err = f.store.FinishAttempt(ctx, a.ID, i == 0, &store.Result{PlanType: "plus"}, &store.Failure{Code: "account_deactivated"})
		a.Release()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() []store.PlusCost {
		t.Helper()
		var out struct {
			Records []store.PlusCost `json:"records"`
		}
		if err := json.Unmarshal(f.call(t, "GET", plusPath, "", 200).Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Records
	}
	before := read()
	if len(before) != 3 || !before[0].Pending || !before[1].Pending || before[2].Pending {
		t.Fatalf("hidden batch members: %+v", before)
	}
	f.call(t, "POST", plusPath, `{"action":"price","batch_id":"batch-shared","price_fen":500}`, 200)
	resolve := func(index int, purchased bool, status int) {
		f.call(t, "POST", plusPath, fmt.Sprintf(`{"action":"resolve","id":%d,"purchased":%t}`, before[index].ID, purchased), status)
	}
	f.call(t, "POST", plusPath, fmt.Sprintf(`{"action":"refund","id":%d,"refund_fen":100}`, before[0].ID), 409)
	resolve(2, false, 409)
	resolve(0, true, 200)
	resolve(0, false, 409)
	resolve(1, false, 200)
	after := read()
	if len(after) != 2 || after[0].Pending || !after[0].Settled || after[0].USD == nil || *after[0].USD != 0 || !strings.Contains(after[0].Reason, "官方停用") {
		t.Fatalf("resolution: %+v", after)
	}
	if a, err := f.store.GetAccountByID(ctx, before[0].AccountID); err != nil || !a.IsTerminalUnavailable() || a.PlanType == "plus" {
		t.Fatalf("account was changed: %+v, %v", a, err)
	}
}
