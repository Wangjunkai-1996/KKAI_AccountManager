package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	imageLoginKeyPrefix = "image-login-"
	imageSourceAuthFree = "auth_free"
	ImageSourceDirect   = "direct_image"
)

var (
	ErrImageRequestConflict   = errors.New("image login request key conflict")
	ErrImageCredentialsReview = errors.New("image login credentials require review")
	ErrImageTerminal          = errors.New("image login account terminal")
	ErrImageReadOnly          = errors.New("image task can only reconcile its prior write")
	ErrImageUnavailable       = errors.New("image supply unavailable")
)

func ValidImageLoginRequestKey(key string) bool {
	return strings.HasPrefix(key, imageLoginKeyPrefix) && imageOperationID.MatchString(strings.TrimPrefix(key, imageLoginKeyPrefix))
}

type ImageLoginRequest struct {
	RequestKey           string
	Email                string
	Password             string
	TOTPSecret           string
	EmailCodeURL         string
	Supplier             string
	ExpectedOperationID  *string
	ExpectedRevision     *int64
	AdmissionUnavailable bool `json:"-"`
}

type ImageLoginReceipt struct {
	RemoteEffect        string                    `json:"remote_effect,omitempty"`
	VerificationClosure *ImageVerificationClosure `json:"verification_closure,omitempty"`

	Schedulable             bool                `json:"schedulable"`
	QuotaMode               string              `json:"quota_mode,omitempty"`
	QuotaRecheckNotBefore   *time.Time          `json:"quota_recheck_not_before,omitempty"`
	DispatchBlockReason     string              `json:"dispatch_block_reason,omitempty"`
	TaskStopped             bool                `json:"task_stopped,omitempty"`
	RequestKey              string              `json:"request_key"`
	AccountID               int64               `json:"account_id"`
	Email                   *string             `json:"email"`
	Supplier                string              `json:"supplier,omitempty"`
	OperationID             string              `json:"operation_id"`
	Disposition             string              `json:"disposition"`
	EnrollmentSource        string              `json:"enrollment_source"`
	ManagedRevision         int64               `json:"managed_revision"`
	TaskState               string              `json:"task_state"`
	TaskPhase               *string             `json:"task_phase"`
	TaskReason              *string             `json:"task_reason"`
	OperationOutcome        string              `json:"operation_outcome"`
	OperationReason         *string             `json:"operation_reason"`
	OperationObservedAt     *time.Time          `json:"operation_observed_at"`
	Relation                string              `json:"relation"`
	SupersededByOperationID *string             `json:"superseded_by_operation_id"`
	ControlRevision         int64               `json:"control_revision"`
	BindingOperationID      *string             `json:"binding_operation_id"`
	BindingState            *string             `json:"binding_state"`
	BindingManagedRevision  int64               `json:"binding_managed_revision"`
	AcceptedRevision        int64               `json:"accepted_revision"`
	ActiveRevision          int64               `json:"active_revision"`
	CredentialRevision      int64               `json:"credential_revision"`
	QuotaRemaining          *int                `json:"quota_remaining"`
	QuotaCheckedAt          *time.Time          `json:"quota_checked_at,omitempty"`
	QuotaResetAt            *time.Time          `json:"quota_reset_at"`
	CheckedAt               *time.Time          `json:"checked_at"`
	ObservationKind         *string             `json:"observation_kind"`
	ObservationCode         *string             `json:"observation_code"`
	RetryAllowed            bool                `json:"retry_allowed"`
	ImageActions            []string            `json:"image_actions"`
	RequiredAction          string              `json:"required_action"`
	Stale                   bool                `json:"stale"`
	NextRetryAt             *time.Time          `json:"next_retry_at"`
	NextCheckAt             *time.Time          `json:"next_check_at"`
	LoginProgress           *ImageLoginProgress `json:"login_progress"`
	Timeline                *ImageLoginTimeline `json:"timeline"`
}

type ImageLoginQueryItem struct {
	RequestKey string             `json:"request_key"`
	Found      bool               `json:"found"`
	Receipt    *ImageLoginReceipt `json:"receipt"`
}

func (r ImageLoginReceipt) Stopped() bool {
	return r.TaskStopped || r.LoginProgress != nil && r.LoginProgress.Stopped
}

type ImageLoginQuery struct {
	ProgressVersion int                   `json:"progress_version"`
	Success         bool                  `json:"success"`
	AsOf            time.Time             `json:"as_of"`
	Items           []ImageLoginQueryItem `json:"items"`
}

func migrateImageBatchLogin(tx *sql.Tx) error {
	for _, column := range []struct{ table, name, definition string }{
		{"accounts", "login_credentials_revision", "INTEGER NOT NULL DEFAULT 0 CHECK(login_credentials_revision>=0)"},
		{"image_bindings", "enrollment_source", "TEXT NOT NULL DEFAULT 'auth_free' CHECK(enrollment_source IN ('auth_free','direct_image'))"},
		{"image_bindings", "supplier", "TEXT NOT NULL DEFAULT ''"},
		{"image_tasks", "enrollment_source", "TEXT NOT NULL DEFAULT 'auth_free' CHECK(enrollment_source IN ('auth_free','direct_image'))"},
		{"image_tasks", "input_credential_revision", "INTEGER NOT NULL DEFAULT 0 CHECK(input_credential_revision>=0)"},
		{"image_tasks", "breaker_trial", "INTEGER NOT NULL DEFAULT 0 CHECK(breaker_trial IN (0,1))"},
		{"image_tasks", "login_supplier", "TEXT NOT NULL DEFAULT ''"},
	} {
		var present bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", column.table, column.name).Scan(&present); err != nil {
			return err
		}
		if present {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE " + column.table + " ADD COLUMN " + column.name + " " + column.definition); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE accounts SET login_credentials_revision=1 WHERE login_credentials_revision=0 AND length(password_cipher)>0`); err != nil {
		return err
	}
	if err := migrateCredentialRepairImageTx(tx); err != nil {
		return err
	}
	// Compatibility with binaries that update encrypted fields without supplying a version.
	if _, err := tx.Exec(`DROP TRIGGER IF EXISTS legacy_login_credentials_revision`); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE TRIGGER legacy_login_credentials_revision
	 AFTER UPDATE OF password_cipher,totp_cipher,email_code_url_cipher,proxy_cipher ON accounts
 WHEN NEW.login_credentials_revision=OLD.login_credentials_revision
	 AND (NEW.password_cipher IS NOT OLD.password_cipher OR NEW.totp_cipher IS NOT OLD.totp_cipher OR NEW.email_code_url_cipher IS NOT OLD.email_code_url_cipher OR NEW.proxy_cipher IS NOT OLD.proxy_cipher)
 BEGIN
   UPDATE accounts SET login_credentials_revision=login_credentials_revision+1 WHERE id=NEW.id;
   UPDATE image_bindings SET control_revision=control_revision+1,state='review_required',
   reason='credentials_changed',updated_at=unixepoch()*1000 WHERE auth_account_id=NEW.id AND EXISTS(
     SELECT 1 FROM image_tasks t WHERE t.binding_id=image_bindings.id AND t.managed_revision=image_bindings.managed_revision
      AND t.sent=0 AND t.phase<>'review' AND t.desired_state='active' AND t.state IN ` + imageWorkStates + `);
   UPDATE image_tasks SET state='review_required',last_reason='credentials_changed',payload_cipher=NULL,next_retry_at=NULL,
   claim_generation=claim_generation+1,updated_at=unixepoch()*1000
   WHERE binding_id IN (SELECT id FROM image_bindings WHERE auth_account_id=NEW.id AND state='review_required')
   AND sent=0 AND phase<>'review' AND desired_state='active' AND state IN ` + imageWorkStates + `;
 END`)
	return err
}

func (s *Store) acquireCredentialEmail(email string) (func(), error) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if _, exists := s.active[email]; exists {
		return nil, ErrAccountBusy
	}
	s.active[email] = struct{}{}
	return func() {
		s.activeMu.Lock()
		delete(s.active, email)
		s.activeMu.Unlock()
	}, nil
}

type storedLoginCredentials struct {
	Credentials
	ID             int64
	Status, Policy string
}

func (s *Store) storedLoginCredentials(ctx context.Context, tx *sql.Tx, email string) (storedLoginCredentials, error) {
	var a storedLoginCredentials
	var password, totp, emailCodeURL, proxy []byte
	err := tx.QueryRowContext(ctx, `SELECT id,status,sub2_policy,password_cipher,totp_cipher,email_code_url_cipher,proxy_cipher FROM accounts WHERE email=?`, email).
		Scan(&a.ID, &a.Status, &a.Policy, &password, &totp, &emailCodeURL, &proxy)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	a.Email = email
	for _, item := range []struct {
		cipher []byte
		value  *string
	}{
		{password, &a.Password}, {totp, &a.TOTPSecret}, {emailCodeURL, &a.EmailCodeURL}, {proxy, &a.Proxy},
	} {
		if *item.value, err = s.open(item.cipher); err != nil {
			return a, err
		}
	}
	return a, nil
}

// saveLoginCredentialsTx is called under the email lease.
func (s *Store) saveLoginCredentialsTx(ctx context.Context, tx *sql.Tx, credentials Credentials) error {
	a, err := s.storedLoginCredentials(ctx, tx, credentials.Email)
	if err != nil {
		return err
	}
	if a.ID != 0 {
		if err = (Account{Status: a.Status, Sub2Policy: a.Policy}).terminalError(); err != nil {
			return err
		}
		if credentials.ManualEmailCode && credentials.EmailCodeURL == "" {
			credentials.EmailCodeURL = a.EmailCodeURL
		}
		if a.Password == credentials.Password && a.TOTPSecret == credentials.TOTPSecret && a.EmailCodeURL == credentials.EmailCodeURL && a.Proxy == credentials.Proxy {
			return nil
		}
	}
	password, err := s.seal(credentials.Password)
	if err != nil {
		return err
	}
	totp, err := s.seal(credentials.TOTPSecret)
	if err != nil {
		return err
	}
	proxy, err := s.seal(credentials.Proxy)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	emailCodeURL, err := s.seal(credentials.EmailCodeURL)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO accounts(email,password_cipher,totp_cipher,email_code_url_cipher,proxy_cipher,created_at,updated_at,login_credentials_revision)
 VALUES(?,?,?,?,?,?,?,1) ON CONFLICT(email) DO UPDATE SET password_cipher=excluded.password_cipher,
 totp_cipher=excluded.totp_cipher,email_code_url_cipher=excluded.email_code_url_cipher,proxy_cipher=excluded.proxy_cipher,updated_at=excluded.updated_at,
	 login_credentials_revision=accounts.login_credentials_revision+1`, credentials.Email, password, totp, emailCodeURL, proxy, now, now); err != nil {
		return err
	}
	if a.ID == 0 {
		return nil
	}
	return invalidateImageCredentialsTx(ctx, tx, a.ID)
}

// Invalidate unsent work while leaving already-sent work available for safe read-back.
func invalidateImageCredentialsTx(ctx context.Context, tx *sql.Tx, accountID int64) error {
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE image_bindings SET control_revision=control_revision+1,
 state='review_required',reason='credentials_changed',updated_at=?
 WHERE auth_account_id=? AND EXISTS(SELECT 1 FROM image_tasks t WHERE t.binding_id=image_bindings.id
 AND t.managed_revision=image_bindings.managed_revision AND t.sent=0 AND t.phase<>'review'
 AND t.desired_state='active' AND t.state IN `+imageWorkStates+`)`, now, accountID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE image_tasks SET state='review_required', last_reason='credentials_changed',
 payload_cipher=NULL, next_retry_at=NULL, claim_generation=claim_generation+1,updated_at=?
 WHERE binding_id IN (SELECT id FROM image_bindings WHERE auth_account_id=?)
 AND sent=0 AND phase<>'review' AND desired_state='active' AND state IN `+imageWorkStates, now, accountID)
	return err
}

func (s *Store) imageLoginRequestHash(cfg imageConfig, req ImageLoginRequest) string {
	// Preserve pre-upgrade request hashes when the optional credential is absent.
	fields := []any{"image-login-request:v1", cfg.Source, cfg.Target, req.RequestKey,
		req.Email, req.Password, req.TOTPSecret, req.ExpectedOperationID, req.ExpectedRevision}
	if req.EmailCodeURL != "" {
		fields = append(fields, req.EmailCodeURL)
	}
	raw, _ := json.Marshal(fields)
	digest := hmac.New(sha256.New, s.imageRequestHMACKey)
	digest.Write(raw)
	return "v1:" + hex.EncodeToString(digest.Sum(nil))
}

type imageLoginOperation struct {
	unreportedActiveAt                                       sql.NullInt64
	closedAt                                                 sql.NullInt64
	closeReason                                              sql.NullString
	ID, ManagedRevision                                      int64
	OperationID, Source, State, Phase, DesiredState          string
	Automatic, Sent                                          bool
	Reason                                                   *string
	Result                                                   string
	NextRetryAt                                              sql.NullInt64
	CreatedAt, ClaimGeneration, SourceVersion, InputRevision int64
	Progress, RemovalResult, PoolRemovalResult               sql.NullString
	operatorRemoval                                          bool
}

// Missing evidence is valid on legacy tasks. Damaged evidence never grants a retry.
func (op imageLoginOperation) stopStatus() (stopped, blocked bool) {
	switch op.Phase {
	case "verify":
		if op.Sent && op.State == "retry_wait" && op.Reason != nil && (*op.Reason == imageRemovalStopped || *op.Reason == imageQuotaStopped) {
			return true, true
		}
	case "review":
		var result imageOperationResult
		if json.Unmarshal([]byte(op.Result), &result) != nil {
			return false, true
		}
		return result.Stopped, result.Stopped || result.LoginTaskID != 0
	case "login":
		if op.Progress.Valid {
			evidence := decodeImageLoginEvidence(op.Progress, op.SourceVersion, op.InputRevision, op.Sent)
			if evidence == nil {
				return false, true
			}
			return evidence.Stopped, evidence.Stopped || evidence.PoolRemoval != nil
		}
	}
	return false, false
}

const imageLoginOperationColumns = `id,managed_revision,operation_id,enrollment_source,state,phase,desired_state,automatic,sent,last_reason,result_json,next_retry_at,created_at,claim_generation,source_auth_version,input_credential_revision,login_progress_json,verification_closed_at,verification_close_reason,unreported_active_observed_at`

// A primary-key lookup follows the exact removal link stored with the
// originating login. Invalid or absent optional evidence yields NULL.
const imageLoginRemovalResultSQL = `CASE WHEN json_valid(t.login_progress_json) THEN (SELECT m.result_json FROM image_tasks m
 WHERE m.id=json_extract(t.login_progress_json,'$.removal.task_id')
 AND m.binding_id=t.binding_id AND m.managed_revision>t.managed_revision
 AND m.desired_state='removed' AND m.permanent=1 AND m.sent=1 AND m.phase IN ('apply','verify')
 AND m.operation_id=json_extract(t.login_progress_json,'$.removal.operation_id')
 AND m.managed_revision=json_extract(t.login_progress_json,'$.removal.managed_revision')) END,
 CASE WHEN json_valid(t.login_progress_json) THEN (SELECT CASE
   WHEN m.state IN ('queued','running','retry_wait','superseded_pending') AND m.result_json='{}' THEN 'pending'
   WHEN m.sent=1 AND m.state IN ('done','superseded') AND json_valid(m.result_json) THEN m.result_json
 END FROM image_tasks m
 WHERE m.id=json_extract(t.login_progress_json,'$.pool_removal.task_id')
 AND (t.enrollment_source='direct_image' OR t.reason='reauthorize') AND t.desired_state='active' AND t.phase='login' AND t.sent=0 AND t.state='canceled'
 AND m.binding_id=t.binding_id AND m.enrollment_source=t.enrollment_source AND m.managed_revision>t.managed_revision
 AND m.desired_state='removed' AND m.reason='operator_remove' AND m.automatic=1 AND m.permanent=0
 AND m.phase IN ('apply','verify') AND (m.sent=1 OR (m.phase='apply' AND m.state<>'superseded_pending'))
 AND m.operation_id=json_extract(t.login_progress_json,'$.pool_removal.operation_id')
 AND m.managed_revision=json_extract(t.login_progress_json,'$.pool_removal.managed_revision')) END,
 CASE WHEN t.phase='apply' AND t.desired_state='removed' THEN ` + operatorRetrySQL + ` ELSE 0 END`

func (op *imageLoginOperation) scanValues() []any {
	return []any{&op.ID, &op.ManagedRevision, &op.OperationID, &op.Source, &op.State, &op.Phase, &op.DesiredState, &op.Automatic, &op.Sent, &op.Reason, &op.Result, &op.NextRetryAt,
		&op.CreatedAt, &op.ClaimGeneration, &op.SourceVersion, &op.InputRevision, &op.Progress, &op.closedAt, &op.closeReason, &op.unreportedActiveAt, &op.RemovalResult, &op.PoolRemovalResult, &op.operatorRemoval}
}

func readImageLoginOperation(row scanner) (imageLoginOperation, error) {
	var op imageLoginOperation
	err := row.Scan(op.scanValues()...)
	if errors.Is(err, sql.ErrNoRows) {
		return op, nil
	}
	return op, err
}

func currentImageLoginOperation(ctx context.Context, tx *sql.Tx, b imageBinding) (imageLoginOperation, error) {
	return readImageLoginOperation(tx.QueryRowContext(ctx, `SELECT `+qualifiedImageColumns("t", imageLoginOperationColumns)+","+imageLoginRemovalResultSQL+` FROM image_tasks t
 WHERE binding_id=? AND managed_revision=? AND operation_id IS NOT NULL ORDER BY id DESC LIMIT 1`, b.ID, b.ManagedRevision))
}

func imageLoginDisposition(b imageBinding, op imageLoginOperation) string {
	if b.DesiredState != "active" || op.DesiredState != "active" {
		return ""
	}
	switch op.State {
	case "queued", "running", "retry_wait":
		return "already_running"
	case "done":
		if b.ManagedRevision == b.ActiveRevision && b.ActiveRevision == b.AcceptedRevision &&
			(b.State == "ready" || b.State == "quota_wait") {
			return "already_bound"
		}
	}
	return ""
}

func imageLoginRequired(reason *string) string {
	if reason == nil {
		return "none"
	}
	switch *reason {
	case "incorrect_password", "invalid_password", "password_rejected", "credentials_rejected", "credentials_incomplete", "credentials_missing",
		"invalid_otp", "invalid_totp", "invalid_mfa", "totp_rejected", "verification_code_rejected":
		return "edit_credentials"
	case "identity_mismatch", "official_terminal_unconfirmed", "account_unavailable":
		return "review_identity"
	case "plan_unconfirmed", "plan_conflict", "plan_missing", "paid_plan", "workspace_issue", "deactivated_workspace":
		return "review_plan"
	case "integration_auth", "invalid_payload", "target_instance_mismatch", "target_state_regressed", "reconcile_conflict", "binding_conflict":
		return "repair_configuration"
	}
	return "none"
}

func retryImageLogin(cfg imageConfig, a imageSource, b imageBinding, op imageLoginOperation) bool {
	if _, blocked := op.stopStatus(); blocked {
		return false
	}
	if !cfg.Configured || cfg.InventoryEpochPending || imagePausedReason(cfg) != "" || b.Permanent || b.TerminalBlocked ||
		b.DesiredState != "active" || op.ManagedRevision != b.ManagedRevision || op.DesiredState != "active" ||
		op.State != "review_required" || !a.imageEligible(b) {
		return false
	}
	if b.EnrollmentSource == ImageSourceDirect && op.Reason != nil {
		switch *op.Reason {
		case "plan_missing", "plan_conflict", "paid_plan":
			return true
		}
	}
	// These diagnoses require review or an explicit input repair.
	return imageLoginRequired(op.Reason) == "none"
}

func imageLoginReceipt(cfg imageConfig, a imageSource, b imageBinding, current, op imageLoginOperation, key, disposition string, now time.Time, opts ImageLoginQueryOptions) (ImageLoginReceipt, error) {
	out := ImageLoginReceipt{RequestKey: key, AccountID: b.AccountID, OperationID: op.OperationID, EnrollmentSource: op.Source, Supplier: b.Supplier,
		Disposition: disposition, ManagedRevision: op.ManagedRevision, TaskState: op.State, OperationOutcome: "unknown",
		ControlRevision: b.ControlRevision, BindingManagedRevision: b.ManagedRevision, Relation: "current",
		RequiredAction: "none", ImageActions: imageActions(cfg, a, b, false, current.operatorRemoval),
		Stale: cfg.snapshotStale(now) || cfg.MissingReceipts[b.AccountID] || b.Remote.ProjectionStale}
	if a.Email != "" {
		out.Email = &a.Email
	}
	if op.Phase != "" {
		out.TaskPhase = &op.Phase
	}
	if op.Reason != nil {
		out.TaskReason = imageTaskReason(*op.Reason)
	}
	var result imageOperationResult
	if err := json.Unmarshal([]byte(op.Result), &result); err != nil {
		return out, err
	}
	closure, err := op.verificationClosure()
	if err != nil {
		return out, err
	}
	out.VerificationClosure = closure
	out.RemoteEffect, _, err = op.remoteActivation()
	if err != nil {
		return out, err
	}
	out.TaskStopped = op.Phase == "review" && result.Stopped
	switch result.Outcome {
	case "":
	case "applied", "installed", "paused", "removed", "validation_failed", "superseded_unconfirmed":
		out.OperationOutcome = result.Outcome
	default:
		return out, ErrImageInvalid
	}
	out.OperationObservedAt = result.ObservedAt
	if result.Reason != nil {
		out.OperationReason = imageTaskReason(*result.Reason)
	}
	if op.ManagedRevision != b.ManagedRevision || current.ID != 0 && current.ID != op.ID || op.State == "superseded_pending" || op.State == "superseded" {
		out.Relation = "superseded"
		if current.ID != 0 && current.ID != op.ID {
			out.SupersededByOperationID = &current.OperationID
		}
	}
	if b.Remote.OperationID != "" {
		row := b.Remote
		out.BindingOperationID, out.BindingState = &row.OperationID, &row.State
		out.AcceptedRevision, out.ActiveRevision, out.CredentialRevision = row.AcceptedRevision, row.ActiveRevision, row.CredentialRevision
		out.QuotaRemaining, out.QuotaResetAt, out.CheckedAt, out.NextCheckAt = row.QuotaRemaining, row.QuotaResetAt, row.CheckedAt, row.NextCheckAt
		out.QuotaCheckedAt = row.QuotaCheckedAt
		out.QuotaRecheckNotBefore = row.QuotaRecheckNotBefore
		out.DispatchBlockReason = b.dispatchBlockReason(cfg.Source, b.AccountID)
		out.Schedulable = !out.Stale && b.snapshotAvailable(cfg.Source, b.AccountID, now)
		out.QuotaMode = b.quotaDiagnostic(cfg.Source, b.AccountID, now)
		if ob := row.Observation; ob != nil {
			switch ob.Kind {
			case "auth_invalid", "official_terminal", "workspace_issue", "plan_unconfirmed", "plan_paid", "identity_conflict", "rate_limit", "transient", "integration_error":
				out.ObservationKind = &ob.Kind
			default:
				unknown := "unknown_error"
				out.ObservationKind = &unknown
			}
			out.ObservationCode = imageTaskReason(ob.Code)
		}
	}
	if op.NextRetryAt.Valid {
		retry := time.UnixMilli(op.NextRetryAt.Int64).UTC()
		out.NextRetryAt = &retry
	}
	if out.Relation == "current" {
		out.RetryAllowed = retryImageLogin(cfg, a, b, op)
		out.RequiredAction = imageLoginRequired(out.TaskReason)
		if out.RequiredAction == "none" {
			out.RequiredAction = imageLoginRequired(out.OperationReason)
		}
		if !cfg.Configured || cfg.PausedReason != "" {
			out.RequiredAction = "repair_configuration"
		}
		if b.Permanent || b.TerminalBlocked || b.DesiredState != "active" || out.OperationOutcome == "installed" || out.OperationOutcome == "applied" {
			out.RequiredAction = "view_supply"
		}
	}
	projectImageLoginProgress(&out, op, opts)
	if _, blocked := op.stopStatus(); blocked {
		out.RetryAllowed, out.RequiredAction = false, "none"
		if op.Phase == "verify" {
			out.TaskStopped = true
		}
		if out.Stopped() {
			out.NextRetryAt = nil
		}
	}
	if _, blocked := current.stopStatus(); blocked {
		out.ImageActions = noImageRetry(out.ImageActions)
	}
	return out, nil
}

func (s *Store) SubmitImageLoginRequest(ctx context.Context, req ImageLoginRequest) (ImageLoginReceipt, bool, error) {
	req.Email = normalizeEmail(req.Email)
	req.Supplier = strings.TrimSpace(req.Supplier)
	if !ValidImageLoginRequestKey(req.RequestKey) || req.Email == "" || len(req.Password) < 8 || len(req.Password) > 4096 ||
		utf8.RuneCountInString(req.Supplier) > 64 || strings.IndexFunc(req.Supplier, unicode.IsControl) >= 0 ||
		(req.ExpectedOperationID == nil) != (req.ExpectedRevision == nil) ||
		req.ExpectedRevision != nil && (*req.ExpectedRevision < 0 || !imageOperationID.MatchString(*req.ExpectedOperationID)) {
		return ImageLoginReceipt{}, false, ErrImageInvalid
	}
	receipt, replayed, needLease, err := s.submitImageLoginRequest(ctx, req, nil)
	if err != nil || !needLease {
		return receipt, replayed, err
	}
	release, err := s.acquireCredentialEmail(req.Email)
	if err != nil {
		return receipt, false, err
	}
	defer release()
	priorAccountID := receipt.AccountID
	receipt, replayed, _, err = s.submitImageLoginRequest(ctx, req, &priorAccountID)
	return receipt, replayed, err
}

func (s *Store) submitImageLoginRequest(ctx context.Context, req ImageLoginRequest, priorAccountID *int64) (ImageLoginReceipt, bool, bool, error) {
	var out ImageLoginReceipt
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, false, false, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return out, false, false, err
	}
	now := time.Now().UTC()
	hash := s.imageLoginRequestHash(cfg, req)
	var saved, disposition, supplier string
	var accountID, taskID int64
	err = tx.QueryRowContext(ctx, `SELECT r.request_hash,r.reason,r.login_supplier,r.effective_task_id,b.auth_account_id FROM image_tasks r
 JOIN image_bindings b ON b.id=r.binding_id WHERE r.request_key=?`, req.RequestKey).Scan(&saved, &disposition, &supplier, &taskID, &accountID)
	replayed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, false, false, err
	}
	if replayed && (!hmac.Equal([]byte(saved), []byte(hash)) || supplier != req.Supplier) {
		return out, false, false, ErrImageRequestConflict
	}
	if !replayed {
		err = tx.QueryRowContext(ctx, `SELECT id FROM accounts WHERE email=?`, req.Email).Scan(&accountID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, false, false, err
		}
	}
	out.AccountID = accountID
	a, err := imageSourceFor(ctx, tx, accountID)
	if err != nil {
		return out, replayed, false, err
	}
	b, err := imageBindingFor(ctx, tx, cfg, accountID)
	if err != nil {
		return out, replayed, false, err
	}
	current, err := currentImageLoginOperation(ctx, tx, b)
	if err != nil {
		return out, replayed, false, err
	}
	if replayed {
		op, err := readImageLoginOperation(tx.QueryRowContext(ctx, `SELECT `+qualifiedImageColumns("t", imageLoginOperationColumns)+","+imageLoginRemovalResultSQL+` FROM image_tasks t WHERE id=? AND binding_id=?`, taskID, b.ID))
		if err != nil {
			return out, true, false, err
		}
		if op.ID == 0 {
			return out, true, false, ErrImageUnavailable
		}
		out, err = imageLoginReceipt(cfg, a, b, current, op, req.RequestKey, disposition, now, ImageLoginQueryOptions{})
		if supplier != "" {
			out.Supplier = supplier
		}
		return out, true, false, err
	}
	if current.ID != 0 {
		out, err = imageLoginReceipt(cfg, a, b, current, current, req.RequestKey, "", now, ImageLoginQueryOptions{})
		if err != nil {
			return out, false, false, err
		}
	}
	if req.ExpectedRevision != nil && (current.OperationID != *req.ExpectedOperationID || b.ControlRevision != *req.ExpectedRevision) {
		return out, false, false, ErrImageStale
	}
	if b.Permanent || b.TerminalBlocked || (Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable() {
		return out, false, false, ErrImageTerminal
	}
	if req.AdmissionUnavailable {
		return out, false, false, ErrImageUnavailable
	}
	if !cfg.Configured {
		return out, false, false, ErrImageUnconfigured
	}
	if cfg.InventoryEpochPending || imagePausedReason(cfg) != "" {
		return out, false, false, ErrImagePaused
	}
	if b.ID != 0 && (b.DesiredState != "active" || !a.imageEligible(b)) {
		if !a.HasLogin && b.DesiredState == "active" {
			return out, false, false, ErrImageCredentialsReview
		}
		return out, false, false, ErrImageConflict
	}
	if req.ExpectedRevision != nil && !out.RetryAllowed {
		return out, false, false, ErrImageConflict
	}
	if req.ExpectedRevision == nil && imageLoginDisposition(b, current) == "" && (current.State == "review_required" || b.State == "review_required") {
		if out.RequiredAction == "edit_credentials" {
			return out, false, false, ErrImageCredentialsReview
		}
		return out, false, false, ErrImageConflict
	}
	disposition = imageLoginDisposition(b, current)
	if disposition != "" {
		taskID = current.ID
		if !cfg.Enabled && current.Automatic && !current.Sent && current.Phase != "review" && disposition == "already_running" {
			if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET automatic=0 WHERE id=?`, taskID); err != nil {
				return out, false, false, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET control_revision=control_revision+1 WHERE id=?`, b.ID); err != nil {
				return out, false, false, err
			}
			b.ControlRevision++
		}
	} else {
		if priorAccountID == nil {
			return out, false, true, nil
		}
		if *priorAccountID != 0 && accountID != *priorAccountID {
			return out, false, false, ErrImageStale
		}
		if accountID != 0 {
			saved, err := s.storedLoginCredentials(ctx, tx, req.Email)
			if err != nil {
				return out, false, false, err
			}
			mailboxConflict := req.EmailCodeURL != "" && saved.EmailCodeURL != "" && saved.EmailCodeURL != req.EmailCodeURL
			if saved.Password != req.Password || req.TOTPSecret != "" && saved.TOTPSecret != req.TOTPSecret || mailboxConflict {
				return out, false, false, ErrImageCredentialsReview
			}
			if a.Status == "running" {
				return out, false, false, ErrAccountBusy
			}
			// A legacy account may have been saved before the mailbox field existed.
			if saved.EmailCodeURL == "" && req.EmailCodeURL != "" {
				saved.EmailCodeURL = req.EmailCodeURL
				if err = s.saveLoginCredentialsTx(ctx, tx, saved.Credentials); err != nil {
					return out, false, false, err
				}
			}
		} else {
			if err = s.saveLoginCredentialsTx(ctx, tx, Credentials{Email: req.Email, Password: req.Password, TOTPSecret: req.TOTPSecret, EmailCodeURL: req.EmailCodeURL}); err != nil {
				return out, false, false, err
			}
			if err = tx.QueryRowContext(ctx, `SELECT id FROM accounts WHERE email=?`, req.Email).Scan(&accountID); err != nil {
				return out, false, false, err
			}
			a, err = imageSourceFor(ctx, tx, accountID)
			if err != nil {
				return out, false, false, err
			}
		}
		if b.ID == 0 {
			b, err = makeImageBinding(ctx, tx, cfg, accountID, ImageSourceDirect)
			if err != nil {
				return out, false, false, err
			}
		}
		reason := "enroll"
		if current.ID != 0 {
			reason = "reauthorize"
		}
		taskID, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "active", Reason: reason, Version: a.Version})
		if err != nil {
			return out, false, false, err
		}
		b, err = imageBindingFor(ctx, tx, cfg, accountID)
		if err != nil {
			return out, false, false, err
		}
		current, err = currentImageLoginOperation(ctx, tx, b)
		if err != nil {
			return out, false, false, err
		}
		disposition = "accepted"
	}
	if b.Supplier == "" && req.Supplier != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET supplier=? WHERE id=? AND supplier=''`, req.Supplier, b.ID); err != nil {
			return out, false, false, err
		}
		b.Supplier = req.Supplier
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO image_tasks(binding_id,request_key,request_hash,effective_task_id,
 reason,enrollment_source,login_supplier,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,'receipt',?,?)`,
		b.ID, req.RequestKey, hash, taskID, disposition, current.Source, req.Supplier, now.UnixMilli(), now.UnixMilli()); err != nil {
		return out, false, false, err
	}
	out, err = imageLoginReceipt(cfg, a, b, current, current, req.RequestKey, disposition, now, ImageLoginQueryOptions{})
	if req.Supplier != "" {
		out.Supplier = req.Supplier
	}
	if err != nil {
		return out, false, false, err
	}
	return out, false, false, tx.Commit()
}

func (s *Store) QueryImageLoginRequests(ctx context.Context, keys []string, options ...ImageLoginQueryOptions) (ImageLoginQuery, error) {
	query := ImageLoginQuery{Success: true, ProgressVersion: imageLoginProgressVersion, Items: make([]ImageLoginQueryItem, len(keys))}
	if len(keys) < 1 || len(keys) > 100 {
		return query, ErrImageInvalid
	}
	index := make(map[string]int, len(keys))
	args := make([]any, 0, len(keys))
	for i, key := range keys {
		_, dup := index[key]
		if !ValidImageLoginRequestKey(key) || dup {
			return query, ErrImageInvalid
		}
		index[key] = i
		args = append(args, key)
		query.Items[i].RequestKey = key
	}
	var opts ImageLoginQueryOptions
	if len(options) > 0 {
		opts = options[0]
		if _, found := index[opts.TimelineRequestKey]; opts.TimelineRequestKey != "" && !found {
			return query, ErrImageInvalid
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return query, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return query, err
	}
	query.AsOf = time.Now().UTC()
	args = append(args, cfg.Source, cfg.Target)
	rows, err := tx.QueryContext(ctx, imagePlanPrefix+`SELECT r.request_key,r.reason,r.login_supplier,
 `+qualifiedImageColumns("b", imageBindingColumns)+`,`+qualifiedImageColumns("t", imageLoginOperationColumns)+","+imageLoginRemovalResultSQL+`,
 COALESCE(current.id,0),COALESCE(current.operation_id,''),COALESCE(current.phase,''),current.login_progress_json,
 COALESCE(current.source_auth_version,0),COALESCE(current.input_credential_revision,0),COALESCE(current.sent,0),
 COALESCE(current.result_json,'{}'),COALESCE(current.state,''),current.last_reason,COALESCE(a.email,''),COALESCE(a.status,''),
 COALESCE(a.sub2_policy,''),COALESCE(p.plan,''),COALESCE(length(a.password_cipher)>0,0)
 FROM image_tasks r JOIN image_bindings b ON b.id=r.binding_id
 JOIN image_tasks t ON t.id=r.effective_task_id AND t.binding_id=b.id
 LEFT JOIN accounts a ON a.id=b.auth_account_id
 LEFT JOIN plan_versions p ON p.id=(SELECT MAX(id) FROM plan_versions WHERE account_id=a.id)
 LEFT JOIN image_tasks current ON current.id=(SELECT MAX(id) FROM image_tasks WHERE binding_id=b.id AND managed_revision=b.managed_revision AND operation_id IS NOT NULL)
 WHERE r.request_key IN (?`+strings.Repeat(",?", len(keys)-1)+`) AND b.source_instance=? AND b.target_instance=?`, args...)
	if err != nil {
		return query, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, disposition, supplier, raw string
		var a imageSource
		var b imageBinding
		var op, current imageLoginOperation
		fields := append([]any{&key, &disposition, &supplier}, b.scanValues(&raw)...)
		fields = append(fields, op.scanValues()...)
		fields = append(fields, &current.ID, &current.OperationID, &current.Phase, &current.Progress, &current.SourceVersion,
			&current.InputRevision, &current.Sent, &current.Result, &current.State, &current.Reason, &a.Email, &a.Status, &a.Policy, &a.Plan, &a.HasLogin)
		if err = rows.Scan(fields...); err != nil {
			return query, err
		}
		if err = json.Unmarshal([]byte(raw), &b.Remote); err != nil {
			return query, err
		}
		out, err := imageLoginReceipt(cfg, a, b, current, op, key, disposition, query.AsOf, opts)
		if err != nil {
			return query, err
		}
		if supplier != "" {
			out.Supplier = supplier
		}
		query.Items[index[key]] = ImageLoginQueryItem{RequestKey: key, Found: true, Receipt: &out}
	}
	if err = rows.Err(); err != nil {
		return query, err
	}
	if err = rows.Close(); err != nil {
		return query, err
	}
	return query, tx.Commit()
}

// Both arguments are literals from the query above.
func qualifiedImageColumns(table, columns string) string {
	return table + "." + strings.ReplaceAll(columns, ",", ","+table+".")
}
