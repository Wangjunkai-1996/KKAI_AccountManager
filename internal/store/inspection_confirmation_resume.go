package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
)

// InspectionConfirmationResume exposes only coordinates needed for an explicit
// administrator retry. Eligibility never grants permission to start OAuth.
type InspectionConfirmationResume struct {
	Destination       string `json:"destination"`
	FindingID         int64  `json:"finding_id"`
	Generation        int64  `json:"generation"`
	ItemID            int64  `json:"item_id"`
	SourceVersion     int64  `json:"source_version"`
	ExpectedUpdatedAt int64  `json:"expected_updated_at"`
	Eligible          bool   `json:"eligible"`
	BlockReason       string `json:"block_reason,omitempty"`
}

// InspectionResumeFailurePolicy reuses the consumer's existing failure policy
// without making the persistence layer depend on server or browser code.
type InspectionResumeFailurePolicy func(Failure) (code string, requiresAction bool)

type InspectionResumeConflict struct{ Reason string }

func (e *InspectionResumeConflict) Error() string { return "inspection resume: " + e.Reason }

func inspectionResumeTx(ctx context.Context, tx *sql.Tx, batchID, destination string, timeoutLimit int, classify InspectionResumeFailurePolicy) (*InspectionConfirmationResume, error) {
	var key, batchState string
	if err := tx.QueryRowContext(ctx, `SELECT request_key,state FROM plan_confirmation_batches WHERE id=?`, batchID).Scan(&key, &batchState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrPlanConfirmationNotFound
		}
		return nil, err
	}
	if !strings.HasPrefix(key, "inspection-") {
		return nil, nil
	}
	r := &InspectionConfirmationResume{}
	var accountID, attemptID, ownerID int64
	var state, reason, disposition, taskState, taskReason string
	var count, retries, history int
	var identity, unresolved, busy bool
	err := tx.QueryRowContext(ctx, `SELECT f.destination,f.id,f.generation,i.id,i.source_version,i.updated_at,
 i.account_id,COALESCE(i.attempt_id,0),COALESCE(i.owner_item_id,0),i.state,COALESCE(i.reason_code,''),i.disposition,
 (SELECT COUNT(*) FROM plan_confirmation_items siblings WHERE siblings.batch_id=b.id),i.retry_count,
 f.task_state,f.task_reason,`+inspectionPlanIdentityCurrent+`,`+inspectionUnresolvedWrite+`,
 (f.owner_task_id<>0 OR EXISTS(SELECT 1 FROM plan_confirmation_items other WHERE other.account_id=i.account_id
  AND other.id<>i.id AND other.disposition='accepted' AND other.state IN ('queued','running','retry_wait'))
 OR EXISTS(SELECT 1 FROM account_recovery_tasks t WHERE t.account_id=i.account_id AND t.state IN
 ('queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule'))),
 (SELECT COUNT(*) FROM login_attempts h WHERE h.plan_confirmation_item_id=i.id)
 FROM plan_confirmation_batches b JOIN plan_confirmation_items i ON i.batch_id=b.id
 JOIN sub2_inspection_findings f ON b.request_key=printf('inspection-%d-%d',f.id,f.source_version) AND f.account_id=i.account_id
 WHERE b.id=? ORDER BY i.id LIMIT 1`, batchID).Scan(&r.Destination, &r.FindingID, &r.Generation, &r.ItemID, &r.SourceVersion, &r.ExpectedUpdatedAt,
		&accountID, &attemptID, &ownerID, &state, &reason, &disposition, &count, &retries, &taskState, &taskReason, &identity, &unresolved, &busy, &history)
	if errors.Is(err, sql.ErrNoRows) {
		r.BlockReason = "inspection_source_missing"
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	block := func(reason string) (*InspectionConfirmationResume, error) { r.BlockReason = reason; return r, nil }
	if r.Destination != destination || destination == "" {
		return block("destination_changed")
	}
	if batchState != "completed" || count != 1 || disposition != "accepted" || state != PlanCanceled || reason != "stopped" || ownerID != 0 {
		return block("confirmation_not_resumable")
	}
	if !identity {
		return block("version_changed")
	}
	if unresolved {
		return block("write_receipt_pending")
	}
	if busy {
		return block("account_busy")
	}
	if taskState != "pending" && taskState != "retry_wait" && !(taskState == "requires_action" && (taskReason == "stopped" || taskReason == "purpose_confirmation_stopped")) {
		return block("inspection_task_changed")
	}
	_, why, err := planConfirmationEligibilityTx(ctx, tx, accountID)
	if err == nil && why == "outside_scope" {
		why, err = inspectionPlanCredentialsReason(ctx, tx, accountID)
	}
	if err != nil {
		return nil, err
	}
	if why != "" {
		return block(why)
	}
	if attemptID == 0 {
		if history != 0 {
			return block("attempt_unconfirmed")
		}
	} else {
		var status, code, stage string
		var httpStatus int
		var retryable, uncertain bool
		err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(error_code,''),COALESCE(stage,''),http_status,COALESCE(retryable,0),
 EXISTS(SELECT 1 FROM login_attempts h WHERE h.plan_confirmation_item_id=? AND
 (h.id>? OR h.account_id<>? OR h.status IN ('running','success')))
 FROM login_attempts WHERE id=? AND account_id=? AND plan_confirmation_item_id=?`,
			r.ItemID, attemptID, accountID, attemptID, accountID, r.ItemID).Scan(&status, &code, &stage, &httpStatus, &retryable, &uncertain)
		if errors.Is(err, sql.ErrNoRows) {
			return block("attempt_unconfirmed")
		}
		if err != nil {
			return nil, err
		}
		if status != "failed" || !retryable || uncertain || code == "" || classify == nil || accountstate.IsWorkspaceIssueCode(code) {
			return block("attempt_not_retryable")
		}
		classified, action := classify(Failure{Stage: stage, Code: code, HTTPStatus: httpStatus, Retryable: retryable})
		if action {
			return block("attempt_not_retryable")
		}
		// Old joined deadline/page errors persisted only "timeout", losing
		// their page sentinel. Exhausted ambiguous receipts need manual review.
		if code == "timeout" && httpStatus == 0 && stage != "proxy" && (timeoutLimit <= 0 || retries >= timeoutLimit) {
			return block("attempt_unconfirmed")
		}
		if classified == "auth_page_timeout" {
			rows, err := tx.QueryContext(ctx, `SELECT COALESCE(stage,''),COALESCE(error_code,''),http_status,retryable FROM login_attempts WHERE plan_confirmation_item_id=? AND account_id=? AND status='failed'`, r.ItemID, accountID)
			if err != nil {
				return nil, err
			}
			failures := 0
			for rows.Next() {
				var failure Failure
				if err = rows.Scan(&failure.Stage, &failure.Code, &failure.HTTPStatus, &failure.Retryable); err != nil {
					rows.Close()
					return nil, err
				}
				if code, _ := classify(failure); code == "auth_page_timeout" {
					failures++
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
			if timeoutLimit <= 0 || max(retries, failures) >= timeoutLimit {
				return block("auth_page_timeout_exhausted")
			}
		}
	}
	r.Eligible = true
	return r, nil
}

func (s *Store) InspectionConfirmationResume(ctx context.Context, batchID, destination string, timeoutLimit int, classify InspectionResumeFailurePolicy) (*InspectionConfirmationResume, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return inspectionResumeTx(ctx, tx, batchID, destination, timeoutLimit, classify)
}

func (s *Store) ResumeInspectionConfirmation(ctx context.Context, batchID, destination string, expected InspectionConfirmationResume, timeoutLimit int, classify InspectionResumeFailurePolicy) (PlanConfirmationBatch, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlanConfirmationBatch{}, err
	}
	defer tx.Rollback()
	r, err := inspectionResumeTx(ctx, tx, batchID, destination, timeoutLimit, classify)
	if err != nil {
		return PlanConfirmationBatch{}, err
	}
	conflict := "confirmation_not_resumable"
	if r != nil {
		conflict = r.BlockReason
		if r.Destination != expected.Destination || r.FindingID != expected.FindingID || r.Generation != expected.Generation ||
			r.ItemID != expected.ItemID || r.SourceVersion != expected.SourceVersion || r.ExpectedUpdatedAt != expected.ExpectedUpdatedAt {
			conflict = "inspection_resume_changed"
		}
	}
	if r == nil || !r.Eligible || conflict != "" {
		return PlanConfirmationBatch{}, &InspectionResumeConflict{Reason: conflict}
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_batches SET state='active',finished_at=NULL WHERE id=?`, batchID); err != nil {
		return PlanConfirmationBatch{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET state='retry_wait',reason_code='inspection_confirmation_deferred',
 next_retry_at=?,finished_at=NULL,updated_at=MAX(updated_at+1,?) WHERE id=?`, now, now, r.ItemID); err != nil {
		return PlanConfirmationBatch{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET task_state='retry_wait',task_reason='purpose_confirmation_pending',
 next_retry_at=?,claim_version=claim_version+1 WHERE id=? AND task_state='requires_action' AND task_reason IN ('stopped','purpose_confirmation_stopped')`, now, r.FindingID); err != nil {
		return PlanConfirmationBatch{}, err
	}
	batch, err := readPlanConfirmationTx(ctx, tx, batchID)
	if err != nil {
		return PlanConfirmationBatch{}, err
	}
	return batch, tx.Commit()
}

// An explicit Stop of a legacy erroneously canceled receipt must fence a
// concurrent administrator resume, even though that receipt is completed.
func stopCanceledInspectionTx(ctx context.Context, tx *sql.Tx, id string, now int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE plan_confirmation_batches AS b SET state='stopped',finished_at=? WHERE id=? AND state='completed'
 AND (SELECT COUNT(*) FROM plan_confirmation_items i WHERE i.batch_id=b.id)=1
 AND EXISTS(SELECT 1 FROM plan_confirmation_items i JOIN sub2_inspection_findings f
 ON b.request_key=printf('inspection-%d-%d',f.id,f.source_version) AND f.account_id=i.account_id
 WHERE i.batch_id=b.id AND i.disposition='accepted' AND i.state='canceled' AND i.reason_code='stopped' AND i.owner_item_id IS NULL)`, now, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET updated_at=MAX(updated_at+1,?) WHERE batch_id=?`, now, id)
	return err
}
