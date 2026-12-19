package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
)

type adminSessionProof = [sha256.Size]byte
type manualEmailStreamKey struct{}

type manualEmailCodeEvent struct {
	Type        string `json:"type"`
	ChallengeID string `json:"challenge_id"`
}

type pendingManualEmailCode struct {
	session adminSessionProof
	ctx     context.Context
	code    chan string
}

var manualEmailCodes sync.Map

func waitForManualEmailCode(session adminSessionProof, events chan<- manualEmailCodeEvent) func(context.Context) (string, error) {
	offered := false
	return func(ctx context.Context) (string, error) {
		if offered {
			return "", errors.New("manual email verification already offered")
		}
		offered = true
		id := rand.Text()
		pending := &pendingManualEmailCode{session: session, ctx: ctx, code: make(chan string, 1)}
		manualEmailCodes.Store(id, pending)
		defer manualEmailCodes.Delete(id)
		select {
		case events <- manualEmailCodeEvent{Type: "manual_email_code", ChallengeID: id}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		select {
		case code := <-pending.code:
			return code, ctx.Err()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func handleManualEmailCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		respondJSONStatus(w, http.StatusMethodNotAllowed, LoginResponse{Message: "请求必须使用 POST"})
		return
	}
	session, ok := r.Context().Value(adminSessionKey{}).(adminSessionProof)
	if !ok {
		respondJSONStatus(w, http.StatusUnauthorized, LoginResponse{Message: "请重新登录管理页面"})
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		respondJSONStatus(w, http.StatusUnsupportedMediaType, LoginResponse{Message: "请求必须使用 application/json"})
		return
	}
	var req struct {
		ChallengeID string `json:"challenge_id"`
		Code        string `json:"code"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	decoder := json.NewDecoder(r.Body)
	if decoder.Decode(&req) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		len(req.Code) != 6 || strings.ContainsFunc(req.Code, func(r rune) bool { return r < '0' || r > '9' }) {
		respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: "请输入 6 位数字验证码"})
		return
	}
	value, ok := manualEmailCodes.Load(req.ChallengeID)
	if ok {
		pending := value.(*pendingManualEmailCode)
		if session == pending.session && pending.ctx.Err() == nil && manualEmailCodes.CompareAndDelete(req.ChallengeID, pending) {
			pending.code <- req.Code
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	respondJSONStatus(w, http.StatusGone, LoginResponse{Message: "本次验证码提交已结束，请查看登录结果"})
}
