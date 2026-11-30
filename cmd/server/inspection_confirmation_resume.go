package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func inspectionResumeFailurePolicy(f store.Failure) (string, bool) {
	if f.Code == "auth_page_timeout" && f.Retryable {
		return f.Code, false
	}
	classified := classifyRecoveryLoginInfo(login.LoginErrorInfo{Stage: f.Stage, Code: f.Code, HTTPStatus: f.HTTPStatus, Retryable: f.Retryable}, 0)
	return classified.Code, classified.RequiresAction
}

func (s *planConfirmationService) handleInspectionResume(w http.ResponseWriter, r *http.Request, batchID string) {
	if r.Method != http.MethodPost {
		confirmationError(w, 405, "method_not_allowed", "恢复仅支持 POST")
		return
	}
	values, ok := confirmationBody(w, r, "destination", "finding_id", "generation", "item_id", "source_version", "expected_updated_at")
	if !ok {
		return
	}
	var expected store.InspectionConfirmationResume
	if len(values) != 6 || json.Unmarshal(values["destination"], &expected.Destination) != nil || strings.TrimSpace(expected.Destination) == "" {
		confirmationError(w, 400, "invalid_request", "需要完整的巡检恢复坐标")
		return
	}
	for key, dst := range map[string]*int64{"finding_id": &expected.FindingID, "generation": &expected.Generation,
		"item_id": &expected.ItemID, "source_version": &expected.SourceVersion, "expected_updated_at": &expected.ExpectedUpdatedAt} {
		if json.Unmarshal(values[key], dst) != nil || *dst <= 0 {
			confirmationError(w, 400, "invalid_request", "巡检恢复坐标无效")
			return
		}
	}
	if s.recovery == nil || s.recovery.sub2 == nil || expected.Destination != s.recovery.sub2.destinationKey {
		confirmationJSON(w, 409, map[string]any{"success": false, "code": "inspection_resume_conflict", "block_reason": "destination_changed"})
		return
	}
	batch, err := s.store.ResumeInspectionConfirmation(r.Context(), batchID, s.recovery.sub2.destinationKey, expected, recoveryAuthPageTimeoutMaxFailures, inspectionResumeFailurePolicy)
	var conflict *store.InspectionResumeConflict
	if errors.As(err, &conflict) {
		confirmationJSON(w, 409, map[string]any{"success": false, "code": "inspection_resume_conflict", "block_reason": conflict.Reason})
		return
	}
	s.respondBatch(w, r, 200, batch, err)
	if err == nil {
		log.Printf("巡检确认已由管理员重新排队: batch_id=%s item_id=%d finding_id=%d generation=%d source_version=%d previous_updated_at=%d", batchID, expected.ItemID, expected.FindingID, expected.Generation, expected.SourceVersion, expected.ExpectedUpdatedAt)
		s.notify()
	}
}
