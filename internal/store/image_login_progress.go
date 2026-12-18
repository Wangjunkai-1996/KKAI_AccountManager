package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const imageLoginProgressVersion = 1

// ImageLoginProgress describes the original operation, independent of the
// current binding and the disposition of the browser's request.
type ImageLoginProgress struct {
	Stopped           bool                   `json:"stopped,omitempty"`
	Outcome           string                 `json:"outcome"`
	BrowserAttempt    *int                   `json:"browser_attempt"`
	BrowserStage      *string                `json:"browser_stage"`
	ChallengeFailures *int                   `json:"challenge_failures"`
	ReasonCode        *string                `json:"reason_code"`
	ObservedAt        *time.Time             `json:"observed_at"`
	Retirement        *ImageLoginRetirement  `json:"retirement"`
	Removal           *ImageLoginPoolRemoval `json:"removal,omitempty"`
}

type ImageLoginPoolRemoval struct {
	State     string     `json:"state"`
	RemovedAt *time.Time `json:"removed_at"`
}

type ImageLoginRetirement struct {
	ReasonCode   string     `json:"reason_code"`
	RetiredAt    time.Time  `json:"retired_at"`
	RemovalState string     `json:"removal_state"`
	RemovedAt    *time.Time `json:"removed_at"`
}

type ImageLoginStep struct {
	State      string     `json:"state"`
	ObservedAt *time.Time `json:"observed_at"`
	ReasonCode *string    `json:"reason_code"`
}

type ImageLoginBrowserStep struct {
	Stage      string     `json:"stage"`
	State      string     `json:"state"`
	ObservedAt *time.Time `json:"observed_at"`
}

// ImageLoginBrowserObservation is a short-lived snapshot of one browser claim.
// No part of a raw browser message belongs here.
type ImageLoginBrowserObservation struct {
	TaskID, ClaimGeneration int64
	OperationID             string
	Steps                   []ImageLoginBrowserStep
}

type ImageLoginTimeline struct {
	Steps        map[string]ImageLoginStep `json:"steps"`
	BrowserSteps []ImageLoginBrowserStep   `json:"browser_steps"`
}

type ImageLoginQueryOptions struct {
	TimelineRequestKey string
	Browser            ImageLoginBrowserObservation
}

type imageLoginRemoval struct {
	TaskID      int64     `json:"task_id"`
	OperationID string    `json:"operation_id"`
	Revision    int64     `json:"managed_revision"`
	RetiredAt   time.Time `json:"retired_at,omitzero"`
}

type imageLoginEvidence struct {
	Stopped           bool                    `json:"stopped,omitempty"`
	Outcome           string                  `json:"outcome"`
	SourceVersion     int64                   `json:"source_version"`
	InputRevision     int64                   `json:"input_revision"`
	ClaimGeneration   int64                   `json:"claim_generation"`
	BrowserAttempt    *int                    `json:"browser_attempt,omitempty"`
	BrowserStartedAt  *time.Time              `json:"browser_started_at,omitempty"`
	BrowserSteps      []ImageLoginBrowserStep `json:"browser_steps,omitempty"`
	ChallengeFailures *int                    `json:"challenge_failures,omitempty"`
	FailureAt         *time.Time              `json:"failure_at,omitempty"`
	Reason            *string                 `json:"reason_code,omitempty"`
	ObservedAt        *time.Time              `json:"observed_at,omitempty"`
	AcceptedAt        *time.Time              `json:"accepted_at,omitempty"`
	Removal           *imageLoginRemoval      `json:"removal,omitempty"`
	PoolRemoval       *imageLoginRemoval      `json:"pool_removal,omitempty"`
}

func migrateImageLoginProgress(tx *sql.Tx) error {
	var present bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('image_tasks') WHERE name='login_progress_json')`).Scan(&present); err != nil || present {
		return err
	}
	_, err := tx.Exec(`ALTER TABLE image_tasks ADD COLUMN login_progress_json TEXT
 CHECK(login_progress_json IS NULL OR length(login_progress_json)<=4096)`)
	return err
}

func ValidImageLoginBrowserStage(stage string) bool {
	switch stage {
	case "browser", "authorize", "email", "password", "mfa", "oauth", "consent", "token":
		return true
	default:
		return false
	}
}

func decodeImageLoginEvidence(raw sql.NullString, source, input int64, sent bool) *imageLoginEvidence {
	if !raw.Valid || len(raw.String) > 4096 {
		return nil
	}
	var evidence imageLoginEvidence
	// A damaged optional link must not erase the original failure or reopen it.
	payload := struct {
		*imageLoginEvidence
		PoolRemoval json.RawMessage `json:"pool_removal"`
	}{imageLoginEvidence: &evidence}
	if json.Unmarshal([]byte(raw.String), &payload) != nil || evidence.InputRevision != input || !sent && evidence.SourceVersion != source {
		return nil
	}
	if payload.PoolRemoval != nil {
		var link imageLoginRemoval
		if json.Unmarshal(payload.PoolRemoval, &link) != nil {
			link = imageLoginRemoval{}
		}
		evidence.PoolRemoval = &link
	}
	if evidence.Stopped && (sent || evidence.Outcome == "succeeded" || evidence.AcceptedAt != nil || evidence.Removal != nil || evidence.PoolRemoval != nil) {
		return nil
	}
	switch evidence.Outcome {
	case "unknown", "succeeded", "failed":
	default:
		return nil
	}
	return &evidence
}

func imageLoginEvidenceTx(ctx context.Context, tx *sql.Tx, task ImageTask) (*imageLoginEvidence, error) {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT login_progress_json FROM image_tasks WHERE id=?`, task.ID).Scan(&raw); err != nil {
		return nil, err
	}
	if evidence := decodeImageLoginEvidence(raw, task.SourceVersion, task.InputCredentialRevision, task.Sent); evidence != nil {
		return evidence, nil
	}
	evidence := &imageLoginEvidence{Outcome: "unknown", SourceVersion: task.SourceVersion, InputRevision: task.InputCredentialRevision}
	if task.Attempts == 0 {
		count := 0
		evidence.BrowserAttempt = &count
	}
	return evidence, nil
}

func saveImageLoginEvidenceTx(ctx context.Context, tx *sql.Tx, taskID int64, evidence *imageLoginEvidence) error {
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_tasks SET login_progress_json=? WHERE id=?`, string(raw), taskID)
	return err
}

// BeginImageLoginBrowserAttempt runs after the network preflight and before
// invoking the browser. The legacy attempts counter continues to own retries.
func (s *Store) BeginImageLoginBrowserAttempt(ctx context.Context, task ImageTask) error {
	if task.Phase != "login" {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.checkImageTaskTx(ctx, tx, task, true); err != nil {
		return err
	}
	evidence, err := imageLoginEvidenceTx(ctx, tx, task)
	if err != nil {
		return err
	}
	if evidence.BrowserStartedAt != nil && evidence.ClaimGeneration == task.ClaimGeneration {
		return nil
	}
	if evidence.BrowserAttempt != nil {
		count := *evidence.BrowserAttempt + 1
		evidence.BrowserAttempt = &count
	}
	now := time.Now().UTC()
	evidence.Outcome, evidence.ClaimGeneration = "unknown", task.ClaimGeneration
	evidence.BrowserStartedAt, evidence.ObservedAt = &now, &now
	evidence.Reason, evidence.FailureAt, evidence.AcceptedAt = nil, nil, nil
	evidence.BrowserSteps = nil
	if err = saveImageLoginEvidenceTx(ctx, tx, task.ID, evidence); err != nil {
		return err
	}
	return tx.Commit()
}

func safeBrowserSteps(steps []ImageLoginBrowserStep, final string) []ImageLoginBrowserStep {
	out := make([]ImageLoginBrowserStep, 0, min(len(steps), 8))
	seen := make(map[string]bool, 8)
	for _, step := range steps {
		if !ValidImageLoginBrowserStage(step.Stage) || seen[step.Stage] {
			continue
		}
		seen[step.Stage] = true
		step.State = "done"
		if step.ObservedAt != nil {
			at := step.ObservedAt.UTC()
			step.ObservedAt = &at
		}
		out = append(out, step)
	}
	if len(out) > 0 {
		out[len(out)-1].State = final
	}
	return out
}

func attachBrowserEvidence(evidence *imageLoginEvidence, task ImageTask, observations []ImageLoginBrowserObservation, final string) {
	if len(observations) == 0 || evidence.ClaimGeneration != task.ClaimGeneration || evidence.BrowserStartedAt == nil {
		return
	}
	observation := observations[0]
	if observation.TaskID == task.ID && observation.OperationID == task.OperationID && observation.ClaimGeneration == task.ClaimGeneration {
		evidence.BrowserSteps = safeBrowserSteps(observation.Steps, final)
	}
}

func recordImageLoginRetirementTx(ctx context.Context, tx *sql.Tx, task ImageTask, evidence *imageLoginEvidence, at time.Time) error {
	evidence.Outcome, evidence.ObservedAt = "failed", &at
	var removal imageLoginRemoval
	err := tx.QueryRowContext(ctx, `SELECT m.id,m.operation_id,m.managed_revision
 FROM image_tasks m JOIN image_bindings b ON b.id=m.binding_id
 WHERE b.id=? AND m.managed_revision=b.managed_revision AND m.managed_revision>?
 AND m.desired_state='removed' AND m.permanent=1`, task.BindingID, task.ManagedRevision).Scan(&removal.TaskID, &removal.OperationID, &removal.Revision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	removal.RetiredAt = at
	evidence.Removal = &removal
	return saveImageLoginEvidenceTx(ctx, tx, task.ID, evidence)
}

// A local Free review shares a management revision but not the login outcome.
// Only its exact originating task may be closed alongside this review.
func stopImageReviewTx(ctx context.Context, tx *sql.Tx, task ImageTask, reason string, now int64) error {
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT result_json FROM image_tasks WHERE id=?`, task.ID).Scan(&raw); err != nil {
		return err
	}
	var result imageOperationResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return err
	}
	if result.LoginTaskID == 0 {
		return nil
	}
	at := time.UnixMilli(now).UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE image_tasks SET result_json=json_set(result_json,
 '$.stopped',json('true'),'$.observed_at',?,'$.reason',?) WHERE id=?`,
		at.Format(time.RFC3339Nano), imageTaskReason(reason), task.ID); err != nil {
		return err
	}
	var progress sql.NullString
	var source, input int64
	err := tx.QueryRowContext(ctx, `SELECT login_progress_json,source_auth_version,input_credential_revision
 FROM image_tasks WHERE id=? AND operation_id=? AND binding_id=? AND managed_revision=? AND source_auth_version=?
 AND phase='login' AND sent=0 AND state='review_required' AND enrollment_source='auth_free'`,
		result.LoginTaskID, result.LoginOperationID, task.BindingID, task.ManagedRevision, task.SourceVersion).Scan(&progress, &source, &input)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	evidence := decodeImageLoginEvidence(progress, source, input, false)
	if evidence == nil {
		evidence = &imageLoginEvidence{Outcome: "unknown", SourceVersion: source, InputRevision: input, Reason: imageTaskReason("account_unavailable")}
	}
	evidence.Stopped = true
	if err = saveImageLoginEvidenceTx(ctx, tx, result.LoginTaskID, evidence); err != nil {
		return err
	}
	return stopImageRepairTx(ctx, tx, result.LoginTaskID, now)
}

func recordImageLoginAcceptanceTx(ctx context.Context, tx *sql.Tx, taskID int64, at time.Time) error {
	var raw sql.NullString
	var source, input int64
	if err := tx.QueryRowContext(ctx, `SELECT login_progress_json,source_auth_version,input_credential_revision FROM image_tasks WHERE id=?`, taskID).Scan(&raw, &source, &input); err != nil {
		return err
	}
	evidence := decodeImageLoginEvidence(raw, source, input, true)
	if evidence == nil || evidence.AcceptedAt != nil {
		return nil
	}
	evidence.AcceptedAt = &at
	return saveImageLoginEvidenceTx(ctx, tx, taskID, evidence)
}

func projectImageLoginProgress(receipt *ImageLoginReceipt, op imageLoginOperation, opts ImageLoginQueryOptions) {
	evidence := decodeImageLoginEvidence(op.Progress, op.SourceVersion, op.InputRevision, op.Sent)
	var stages []ImageLoginBrowserStep
	if evidence != nil {
		attempt := evidence.BrowserAttempt
		if attempt != nil && *attempt <= 0 {
			attempt = nil
		}
		progress := &ImageLoginProgress{
			Stopped: evidence.Stopped,
			Outcome: evidence.Outcome, BrowserAttempt: attempt, ChallengeFailures: evidence.ChallengeFailures,
			ObservedAt: evidence.ObservedAt,
		}
		if evidence.Reason != nil {
			progress.ReasonCode = imageTaskReason(*evidence.Reason)
		}
		final := "unknown"
		switch {
		case evidence.Outcome == "succeeded":
			final = "done"
		case evidence.FailureAt != nil:
			final = "failed"
		case op.Phase == "login" && op.State == "running" && receipt.Relation == "current" && evidence.ClaimGeneration == op.ClaimGeneration:
			final = "running"
		}
		browser := opts.Browser
		if final == "running" && evidence.BrowserStartedAt != nil &&
			browser.TaskID == op.ID && browser.OperationID == op.OperationID && browser.ClaimGeneration == op.ClaimGeneration {
			stages = safeBrowserSteps(browser.Steps, final)
			if len(stages) > 0 {
				last := stages[len(stages)-1]
				progress.BrowserStage, progress.ObservedAt = &last.Stage, last.ObservedAt
			}
		} else {
			stages = safeBrowserSteps(evidence.BrowserSteps, final)
		}
		if evidence.PoolRemoval != nil {
			progress.Removal = imageLoginPoolRemovalReceipt(evidence, op)
		} else if evidence.Removal != nil && progress.ReasonCode != nil {
			progress.Retirement = imageLoginRetirementReceipt(*progress.ReasonCode, *evidence.Removal, op.RemovalResult)
		}
		receipt.LoginProgress = progress
	}
	if opts.TimelineRequestKey != "" && opts.TimelineRequestKey == receipt.RequestKey {
		receipt.Timeline = imageLoginTimeline(receipt, op, evidence, stages)
	}
}

func imageLoginPoolRemovalReceipt(evidence *imageLoginEvidence, op imageLoginOperation) *ImageLoginPoolRemoval {
	result := &ImageLoginPoolRemoval{State: "unconfirmed"}
	link := evidence.PoolRemoval
	if evidence.Removal != nil || evidence.AcceptedAt != nil || evidence.Outcome != "failed" ||
		evidence.Reason == nil || *evidence.Reason != "email_verification_required" ||
		evidence.ClaimGeneration != op.ClaimGeneration || evidence.BrowserStartedAt == nil || evidence.BrowserStartedAt.IsZero() ||
		evidence.FailureAt == nil || evidence.FailureAt.Before(*evidence.BrowserStartedAt) ||
		link.TaskID <= 0 || !imageOperationID.MatchString(link.OperationID) || link.Revision <= op.ManagedRevision || !link.RetiredAt.IsZero() {
		return result
	}
	raw := op.PoolRemovalResult
	if raw.Valid && raw.String == "pending" {
		result.State = "pending"
		return result
	}
	var confirmed imageOperationResult
	if raw.Valid && json.Unmarshal([]byte(raw.String), &confirmed) == nil && confirmed.Outcome == "removed" && !confirmed.Stopped &&
		confirmed.ObservedAt != nil && !confirmed.ObservedAt.IsZero() && !confirmed.ObservedAt.Before(*evidence.FailureAt) &&
		confirmed.AcceptedRevision == link.Revision && confirmed.ActiveRevision == link.Revision {
		at := confirmed.ObservedAt.UTC()
		result.State, result.RemovedAt = "confirmed", &at
	}
	return result
}

func imageLoginRetirementReceipt(reason string, removal imageLoginRemoval, raw sql.NullString) *ImageLoginRetirement {
	result := &ImageLoginRetirement{ReasonCode: reason, RetiredAt: removal.RetiredAt.UTC(), RemovalState: "unknown"}
	if removal.TaskID <= 0 || removal.Revision <= 0 || !imageOperationID.MatchString(removal.OperationID) {
		return result
	}
	result.RemovalState = "pending"
	var confirmed imageOperationResult
	if raw.Valid && json.Unmarshal([]byte(raw.String), &confirmed) == nil && confirmed.Outcome == "removed" &&
		confirmed.ObservedAt != nil && confirmed.AcceptedRevision == removal.Revision && confirmed.ActiveRevision == removal.Revision {
		at := confirmed.ObservedAt.UTC()
		result.RemovalState, result.RemovedAt = "confirmed", &at
	}
	return result
}

func imageLoginTimeline(receipt *ImageLoginReceipt, op imageLoginOperation, evidence *imageLoginEvidence, stages []ImageLoginBrowserStep) *ImageLoginTimeline {
	registered := time.UnixMilli(op.CreatedAt).UTC()
	admission := ImageLoginStep{State: "done", ObservedAt: &registered}
	login, apply, verify := ImageLoginStep{State: "unknown"}, ImageLoginStep{State: "pending"}, ImageLoginStep{State: "pending"}
	if stages == nil {
		stages = []ImageLoginBrowserStep{}
	}
	accepted := false
	browserStarted := evidence != nil && evidence.BrowserStartedAt != nil && evidence.ClaimGeneration == op.ClaimGeneration
	if evidence != nil {
		if op.State != "running" || browserStarted {
			login.ObservedAt = evidence.BrowserStartedAt
		}
		if evidence.AcceptedAt != nil {
			accepted = true
			apply = ImageLoginStep{State: "done", ObservedAt: evidence.AcceptedAt}
		}
	}
	switch receipt.OperationOutcome {
	case "applied":
		accepted = true
		apply = ImageLoginStep{State: "done", ObservedAt: receipt.OperationObservedAt}
		verify = ImageLoginStep{State: "unknown", ReasonCode: receipt.OperationReason}
	case "installed":
		accepted = true
		verify = ImageLoginStep{State: "done", ObservedAt: receipt.OperationObservedAt}
	case "validation_failed":
		accepted = true
		verify = ImageLoginStep{State: "failed", ObservedAt: receipt.OperationObservedAt, ReasonCode: receipt.OperationReason}
	case "superseded_unconfirmed":
		verify.State = "unknown"
	default:
		exactBinding := receipt.BindingOperationID != nil && *receipt.BindingOperationID == op.OperationID && receipt.AcceptedRevision == op.ManagedRevision
		if exactBinding || accepted && receipt.Relation == "current" {
			accepted = true
			if op.State == "running" {
				verify.State = "running"
			} else {
				verify.State = "waiting"
			}
		}
	}
	if accepted {
		apply.State = "done"
	}
	progress := receipt.LoginProgress
	switch {
	case receipt.TaskStopped && op.Phase == "review":
		login, apply, verify = ImageLoginStep{State: "skipped"}, ImageLoginStep{State: "skipped"}, ImageLoginStep{State: "skipped"}
		stages = []ImageLoginBrowserStep{}
	case !accepted && !op.Sent && op.Phase == "login" && progress != nil && progress.Stopped:
		login = ImageLoginStep{State: progress.Outcome, ObservedAt: progress.ObservedAt, ReasonCode: progress.ReasonCode}
		apply, verify = ImageLoginStep{State: "skipped"}, ImageLoginStep{State: "skipped"}
	case receipt.Disposition == "already_bound":
		login, apply = ImageLoginStep{State: "skipped"}, ImageLoginStep{State: "skipped"}
		stages = []ImageLoginBrowserStep{}
	case progress != nil && progress.Outcome == "succeeded":
		login = ImageLoginStep{State: "done", ObservedAt: progress.ObservedAt}
	case progress != nil && progress.Outcome == "failed":
		login = ImageLoginStep{State: "failed", ObservedAt: progress.ObservedAt, ReasonCode: progress.ReasonCode}
		apply.State, verify.State = "skipped", "skipped"
	case op.Phase == "login" && receipt.Relation == "current":
		switch op.State {
		case "queued":
			login.State = "pending"
		case "running":
			login.State = "pending"
			if browserStarted {
				login.State = "running"
			}
		case "retry_wait":
			login.State, login.ReasonCode = "waiting", receipt.TaskReason
			if progress != nil && progress.ReasonCode != nil {
				login.ObservedAt, login.ReasonCode = progress.ObservedAt, progress.ReasonCode
			}
		case "review_required":
			login.State, login.ReasonCode = "waiting", receipt.TaskReason
		}
	}
	if !accepted && receipt.Relation == "current" {
		switch op.Phase {
		case "apply", "verify":
			switch op.State {
			case "running":
				apply.State = "running"
			case "retry_wait", "queued":
				apply.State = "waiting"
			case "review_required":
				apply.State, apply.ReasonCode = "failed", receipt.TaskReason
			}
		}
	}
	if receipt.Relation == "superseded" && verify.State == "pending" && login.State != "failed" {
		verify.State = "unknown"
	}
	if c := receipt.VerificationClosure; c != nil && receipt.OperationOutcome == "unknown" {
		verify = ImageLoginStep{State: c.State, ObservedAt: &c.ClosedAt, ReasonCode: &c.Reason}
		if !accepted {
			apply.State = "unknown"
		}
	}
	return &ImageLoginTimeline{
		Steps:        map[string]ImageLoginStep{"admission": admission, "login": login, "apply": apply, "verify": verify},
		BrowserSteps: stages,
	}
}
