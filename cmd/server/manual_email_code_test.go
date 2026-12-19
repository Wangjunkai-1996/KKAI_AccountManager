package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestManualEmailCodeBindsStreamSessionAndAcceptsOnce(t *testing.T) {
	session := adminSessionProof{1}
	otherSession := adminSessionProof{2}
	submit := func(proof adminSessionProof, id, code string) int {
		t.Helper()
		body, err := json.Marshal(map[string]string{"challenge_id": id, "code": code})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(context.Background(), adminSessionKey{}, proof)
		req := httptest.NewRequest(http.MethodPost, "/api/login/email-code", strings.NewReader(string(body))).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handleManualEmailCode(rec, req)
		return rec.Code
	}
	type outcome struct {
		code string
		err  error
	}
	start := func(ctx context.Context) (string, <-chan outcome) {
		t.Helper()
		requests := make(chan manualEmailCodeEvent)
		result := make(chan outcome, 1)
		go func() {
			code, err := waitForManualEmailCode(session, requests)(ctx)
			result <- outcome{code, err}
		}()
		select {
		case event := <-requests:
			return event.ChallengeID, result
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return "", nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	id, result := start(ctx)
	if status := submit(otherSession, id, "012345"); status != http.StatusGone {
		t.Fatalf("wrong session received HTTP %d", status)
	}
	if status := submit(session, id, "12345x"); status != http.StatusBadRequest {
		t.Fatalf("invalid code received HTTP %d", status)
	}
	if status := submit(session, id, "012345"); status != http.StatusNoContent {
		t.Fatalf("valid code received HTTP %d", status)
	}
	if status := submit(session, id, "012345"); status != http.StatusGone {
		t.Fatalf("duplicate submission received HTTP %d", status)
	}
	select {
	case got := <-result:
		if got.code != "012345" || got.err != nil {
			t.Fatal("the live attempt did not receive the submitted code")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	canceledCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	id, result = start(canceledCtx)
	closeStream()
	if status := submit(session, id, "012345"); status != http.StatusGone {
		t.Fatalf("canceled attempt received HTTP %d", status)
	}
	select {
	case got := <-result:
		if got.code != "" || !errors.Is(got.err, context.Canceled) {
			t.Fatal("closed stream retained the manual challenge")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
