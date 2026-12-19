package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
)

var (
	ErrImageInvalid      = errors.New("invalid image supply request")
	ErrImageConflict     = errors.New("image supply conflict")
	ErrImageStale        = errors.New("image supply version changed")
	ErrImagePaused       = errors.New("image supply paused")
	ErrImageUnconfigured = errors.New("image supply not configured")
)

const imageSettingsKey = "image_supply_settings_v1"
const imageWorkStates = "('queued','running','retry_wait')"

var imageInstance = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
var imageRequestKey = regexp.MustCompile("^[A-Za-z0-9_.-]{1,128}$")

type ImageSupplySettings struct {
	Enabled               bool       `json:"enabled"`
	Revision              int64      `json:"revision"`
	Configured            bool       `json:"configured"`
	PausedReason          string     `json:"paused_reason"`
	PausedAt              *time.Time `json:"paused_at,omitempty"`
	ConflictReason        string     `json:"conflict_reason,omitempty"`
	ConflictCount         int64      `json:"conflict_count,omitempty"`
	RecoveryBlockReason   string     `json:"recovery_block_reason,omitempty"`
	LastReconciledAt      *time.Time `json:"last_reconciled_at"`
	InventoryEpochPending bool       `json:"inventory_epoch_pending,omitempty"`
}

type imageConfig struct {
	ImageSupplySettings
	Source                   string               `json:"source"`
	Target                   string               `json:"target"`
	BreakerReason            string               `json:"breaker_reason,omitempty"`
	BreakerAccounts          []int64              `json:"breaker_accounts,omitempty"`
	BreakerWindow            *time.Time           `json:"breaker_window_started_at,omitempty"`
	BreakerOpened            *time.Time           `json:"breaker_opened_at,omitempty"`
	ConflictGeneration       int64                `json:"conflict_generation,omitempty"`
	ConflictEvents           map[string]time.Time `json:"conflict_events,omitempty"`
	MissingReceipts          map[int64]bool       `json:"missing_receipts,omitempty"`
	RecoveryRemovalTaskID    int64                `json:"recovery_removal_task_id,omitempty"`
	InventoryEpoch           string               `json:"inventory_epoch,omitempty"`
	InventoryEpochCandidate  string               `json:"inventory_epoch_candidate,omitempty"`
	InventoryEpochGeneration int64                `json:"inventory_epoch_generation,omitempty"`
	RetiredInventoryEpochs   map[string]bool      `json:"retired_inventory_epochs,omitempty"`
}

func imagePausedReason(cfg imageConfig) string {
	if cfg.PausedReason != "" {
		return cfg.PausedReason
	}
	if cfg.BreakerOpened != nil {
		return cfg.BreakerReason
	}
	return ""
}

func (cfg imageConfig) public() ImageSupplySettings {
	cfg.PausedReason = imagePausedReason(cfg)
	if !integrityPause(cfg.PausedReason) {
		cfg.PausedAt, cfg.ConflictCount, cfg.ConflictReason, cfg.RecoveryBlockReason = nil, 0, "", ""
	}
	cfg.ConflictReason = imageConflictCode(cfg.ConflictReason)
	cfg.RecoveryBlockReason = imageRecoveryCode(cfg.RecoveryBlockReason)
	return cfg.ImageSupplySettings
}

func (s *Store) migrateImageSupply() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
CREATE TABLE IF NOT EXISTS image_bindings (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 source_instance TEXT NOT NULL, target_instance TEXT NOT NULL, auth_account_id INTEGER NOT NULL CHECK(auth_account_id>0),
 source_auth_version INTEGER NOT NULL DEFAULT 0, control_revision INTEGER NOT NULL DEFAULT 0,
 managed_revision INTEGER NOT NULL DEFAULT 0, accepted_revision INTEGER NOT NULL DEFAULT 0,
 active_revision INTEGER NOT NULL DEFAULT 0, credential_revision INTEGER NOT NULL DEFAULT 0,
 desired_state TEXT NOT NULL DEFAULT '', intent_reason TEXT NOT NULL DEFAULT '',
 permanent INTEGER NOT NULL DEFAULT 0 CHECK(permanent IN(0,1)),
 terminal_blocked INTEGER NOT NULL DEFAULT 0 CHECK(terminal_blocked IN(0,1)),
 web_user_id TEXT NOT NULL DEFAULT '', observation_id TEXT NOT NULL DEFAULT '',
 review_streak INTEGER NOT NULL DEFAULT 0, remote_json TEXT NOT NULL DEFAULT '{}',
 state TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL,
 UNIQUE(source_instance,target_instance,auth_account_id),
 CHECK(source_auth_version>=0 AND control_revision>=0 AND managed_revision>=0 AND accepted_revision>=0 AND active_revision>=0 AND credential_revision>=0)
);
CREATE TABLE IF NOT EXISTS image_tasks (
 id INTEGER PRIMARY KEY AUTOINCREMENT, binding_id INTEGER NOT NULL REFERENCES image_bindings(id) ON DELETE RESTRICT,
 operation_id TEXT UNIQUE, request_key TEXT UNIQUE, request_hash TEXT, effective_task_id INTEGER REFERENCES image_tasks(id) ON DELETE RESTRICT,
 desired_state TEXT, reason TEXT, managed_revision INTEGER, source_auth_version INTEGER NOT NULL DEFAULT 0,
 invalid_active_revision INTEGER, invalid_credential_revision INTEGER, source_observation_id TEXT,
 permanent INTEGER NOT NULL DEFAULT 0 CHECK(permanent IN(0,1)), automatic INTEGER NOT NULL DEFAULT 0 CHECK(automatic IN(0,1)),
 state TEXT NOT NULL, phase TEXT, claim_generation INTEGER NOT NULL DEFAULT 0,
 attempts INTEGER NOT NULL DEFAULT 0, sent INTEGER NOT NULL DEFAULT 0 CHECK(sent IN(0,1)),
 next_retry_at INTEGER, payload_cipher BLOB, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
 CHECK((operation_id IS NOT NULL AND request_key IS NULL AND effective_task_id IS NULL AND phase IS NOT NULL)
    OR (operation_id IS NULL AND request_key IS NOT NULL AND effective_task_id IS NOT NULL AND phase IS NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS image_tasks_managed ON image_tasks(binding_id,managed_revision) WHERE operation_id IS NOT NULL AND managed_revision IS NOT NULL AND phase<>'review';
CREATE UNIQUE INDEX IF NOT EXISTS image_tasks_one_active ON image_tasks(binding_id) WHERE state IN ('queued','running','retry_wait');
CREATE UNIQUE INDEX IF NOT EXISTS image_tasks_invalid_revision ON image_tasks(binding_id,invalid_active_revision,invalid_credential_revision) WHERE invalid_active_revision IS NOT NULL;
CREATE INDEX IF NOT EXISTS image_tasks_due ON image_tasks(state,phase,next_retry_at,id);
`)
	if err != nil {
		return err
	}
	if err = migrateImageOperationHistory(tx); err != nil {
		return err
	}
	if err = migrateImageBatchLogin(tx); err != nil {
		return err
	}
	if err = migrateImageLoginProgress(tx); err != nil {
		return err
	}
	if err = closeImageVerification(context.Background(), tx, 0, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

type imageQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) imageSettings(ctx context.Context, q imageQuerier) (imageConfig, error) {
	var cfg imageConfig
	var cipher []byte
	err := q.QueryRowContext(ctx, `SELECT value_cipher FROM store_meta WHERE key=?`, imageSettingsKey).Scan(&cipher)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	plain, err := s.open(cipher)
	if err != nil {
		return cfg, err
	}
	return cfg, json.Unmarshal([]byte(plain), &cfg)
}

func (s *Store) saveImageSettings(ctx context.Context, tx *sql.Tx, cfg imageConfig) error {
	if cfg.PausedReason != "reconcile_conflict" || cfg.RecoveryBlockReason != "pending_write" || cfg.InventoryEpochPending || !cfg.Configured {
		cfg.RecoveryRemovalTaskID = 0
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	cipher, err := s.seal(string(raw))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO store_meta(key,value_cipher) VALUES(?,?)
ON CONFLICT(key) DO UPDATE SET value_cipher=excluded.value_cipher`, imageSettingsKey, cipher)
	return err
}

func (s *Store) ConfigureImageSupply(ctx context.Context, source, target string) error {
	if source != "" && !imageInstance.MatchString(source) || target != "" && !imageInstance.MatchString(target) || (source == "") != (target == "") {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	switch {
	case source == "":
		cfg.Configured = false
	case cfg.Source != "" && (cfg.Source != source || cfg.Target != target):
		cfg.Configured = false
		if !integrityPause(cfg.PausedReason) {
			cfg.PausedReason = "target_instance_mismatch"
		}
	default:
		cfg.Source, cfg.Target, cfg.Configured = source, target, true
		if cfg.PausedReason == "target_instance_mismatch" || cfg.PausedReason == "configuration" {
			cfg.PausedReason = ""
		}
	}
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ImageSupplySettings(ctx context.Context) (ImageSupplySettings, error) {
	cfg, err := s.imageSettings(ctx, s.db)
	return cfg.public(), err
}

func (s *Store) SetImageSupplyEnabled(ctx context.Context, enabled bool, expected int64) (ImageSupplySettings, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ImageSupplySettings{}, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return cfg.public(), err
	}
	if cfg.Revision != expected {
		return cfg.public(), ErrImageStale
	}
	if cfg.Enabled == enabled {
		return cfg.public(), nil
	}
	if enabled && !cfg.Configured {
		return cfg.public(), ErrImageUnconfigured
	}
	cfg.Enabled = enabled
	cfg.Revision++
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return cfg.public(), err
	}
	if err = s.enqueueAvailableImageAccountsTx(ctx, tx, cfg); err != nil {
		return cfg.public(), err
	}
	if err = s.enqueueImageAccountReviewsTx(ctx, tx, cfg); err != nil {
		return cfg.public(), err
	}
	return cfg.public(), tx.Commit()
}

func imageBreakerCode(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "invalid_client", "egress_unavailable", "cloudflare", "cloudflare_challenge", "region", "region_blocked", "region_unsupported", "unsupported_region":
		return true
	default:
		return false
	}
}

// Keep fixed failure evidence before reducing it to a retry classification.
// Only integration failures contribute to the shared login breaker.
func (s *Store) RecordImageLoginFailure(ctx context.Context, task ImageTask, failure Failure, observations ...ImageLoginBrowserObservation) error {
	_, err := s.SettleImageLoginFailure(ctx, task, failure, "", observations...)
	return err
}

// StopImageLoginFailure commits a final failure with its local disposition,
// including when this same attempt trips the shared breaker.
func (s *Store) StopImageLoginFailure(ctx context.Context, task ImageTask, failure Failure, reason string, observations ...ImageLoginBrowserObservation) error {
	if reason == "" {
		reason = "login_failed"
	}
	_, err := s.SettleImageLoginFailure(ctx, task, failure, reason, observations...)
	return err
}

// SettleImageLoginFailure returns whether this failure ended the task. An empty
// stopReason still allows a proven email verification failure to remove the
// binding and the repeated challenge limit to stop the login.
func (s *Store) SettleImageLoginFailure(ctx context.Context, task ImageTask, failure Failure, stopReason string, observations ...ImageLoginBrowserObservation) (bool, error) {
	if task.Phase != "login" || task.Sent || task.DesiredState != "active" {
		return false, ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = s.checkImageTaskTx(ctx, tx, task, false); err != nil {
		return false, err
	}
	var email string
	var attempts int
	var hasMailbox bool
	if err = tx.QueryRowContext(ctx, `SELECT a.email,t.attempts,COALESCE(length(a.email_code_url_cipher),0)>0 FROM image_tasks t JOIN accounts a ON a.id=? WHERE t.id=?`, task.AccountID, task.ID).Scan(&email, &attempts, &hasMailbox); err != nil {
		return false, err
	}
	code, stage := failure.Code, failure.Stage
	if len(code) > 64 || !imageRequestKey.MatchString(code) {
		code = "login_failed"
	}
	if len(stage) > 64 || !imageRequestKey.MatchString(stage) {
		stage = "unknown"
	}
	attemptKey := fmt.Sprintf("image-login-failure:%s:%d", task.OperationID, attempts)
	if err = recordLifecycleEventTx(ctx, tx, LifecycleEvent{AccountID: task.AccountID, Email: email,
		Source: "image_login_failure", Status: stage, Code: code, HTTPStatus: failure.HTTPStatus,
		Reason: "个人生图网页登录失败", DedupeKey: attemptKey}); err != nil {
		return false, err
	}
	request := "image-login:" + task.OperationID
	loginAttempt := task.Phase == "login" && task.DesiredState == "active" && attempts > 0
	evidence, err := imageLoginEvidenceTx(ctx, tx, task)
	if err != nil {
		return false, err
	}
	failedAt := time.Now().UTC()
	evidence.Outcome, evidence.Reason, evidence.ObservedAt = "unknown", imageTaskReason(code), &failedAt
	thisAttempt := loginAttempt && evidence.ClaimGeneration == task.ClaimGeneration && evidence.BrowserStartedAt != nil &&
		!evidence.BrowserStartedAt.IsZero() && !evidence.BrowserStartedAt.After(failedAt)
	if thisAttempt {
		evidence.FailureAt = &failedAt
		attachBrowserEvidence(evidence, task, observations, "failed")
	}
	if thisAttempt && attempts > 1 && stopReason == "" && code == "username_already_exists" {
		var repeated bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_lifecycle_events
 WHERE account_id=? AND source='image_login_failure' AND code=? AND dedupe_key GLOB ? AND dedupe_key<>?)`,
			task.AccountID, code, "image-login-failure:"+task.OperationID+":*", attemptKey).Scan(&repeated); err != nil {
			return false, err
		}
		if repeated {
			stopReason = code
		}
	}
	if loginAttempt && stage == "challenge" && code == "cloudflare_challenge" {
		var count int
		// Claims and interrupted logins have no recorded challenge event.
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_lifecycle_events
 WHERE account_id=? AND source='image_login_failure' AND status='challenge' AND code='cloudflare_challenge'
 AND dedupe_key GLOB ?`, task.AccountID, "image-login-failure:"+task.OperationID+":*").Scan(&count); err != nil {
			return false, err
		}
		evidence.ChallengeFailures = &count
		if task.EnrollmentSource == ImageSourceDirect && attempts >= 2 && count >= 2 {
			stopReason = "challenge"
		}
	}
	removal := false
	if loginAttempt && !(hasMailbox && mailboxVerificationFailure(code, stage)) && (task.EnrollmentSource == ImageSourceDirect || task.Reason == "reauthorize") &&
		imagePoolRemovalFailure(task.EnrollmentSource, task.Reason, code, stage, failure.HTTPStatus) &&
		(stopReason != "" || code == "email_verification_required") && !failure.Retryable &&
		thisAttempt &&
		evidence.AcceptedAt == nil && evidence.Removal == nil && evidence.PoolRemoval == nil && !evidence.Stopped {
		removal, err = requestImageRemovalTx(ctx, tx, task, evidence, code, failedAt)
		if err != nil {
			return false, err
		}
	}
	if err = saveImageLoginEvidenceTx(ctx, tx, task.ID, evidence); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM lifecycle_request_bindings WHERE request_key IN (?1,'quarantine:'||?1)`, request); err != nil {
		return false, err
	}
	if err = s.recordImageBreakerTx(ctx, tx, task, failure.Code); err != nil {
		return false, err
	}
	if stopReason != "" && !removal {
		if err = s.settleImageTaskTx(ctx, tx, task, "review_required", stopReason, nil, true); err != nil {
			return false, err
		}
	}
	return stopReason != "" || removal, tx.Commit()
}

func (s *Store) recordImageBreakerTx(ctx context.Context, tx *sql.Tx, task ImageTask, reason string) error {
	if !imageBreakerCode(reason) {
		return nil
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	reason = strings.ToLower(strings.TrimSpace(reason))
	if cfg.BreakerOpened != nil {
		return nil
	}
	now := time.Now().UTC()
	if cfg.BreakerReason != reason || cfg.BreakerWindow == nil || now.Sub(*cfg.BreakerWindow) > 10*time.Minute {
		cfg.BreakerReason, cfg.BreakerAccounts, cfg.BreakerWindow = reason, nil, &now
	}
	for _, accountID := range cfg.BreakerAccounts {
		if accountID == task.AccountID {
			return nil
		}
	}
	cfg.BreakerAccounts = append(cfg.BreakerAccounts, task.AccountID)
	if len(cfg.BreakerAccounts) >= 3 {
		cfg.BreakerOpened = &now
	}
	return s.saveImageSettings(ctx, tx, cfg)
}

func (s *Store) SetImageSupplyStatus(ctx context.Context, pausedReason string, checkedAt *time.Time) error {
	if checkedAt == nil && integrityPause(pausedReason) {
		return s.RecordImageConflict(ctx, pausedReason, nil, NewImageConflictEvent())
	}
	return s.setImageSupplyStatus(ctx, pausedReason, checkedAt, nil, "", nil)
}

func (s *Store) CompleteImageSupplySync(ctx context.Context, at time.Time, seen map[int64]string, block string, guard *ImageSyncGuard) error {
	if seen == nil || at.IsZero() {
		return ErrImageInvalid
	}
	return s.setImageSupplyStatus(ctx, "", &at, seen, block, guard)
}

func (s *Store) setImageSupplyStatus(ctx context.Context, pausedReason string, checkedAt *time.Time, seen map[int64]string, block string, guard *ImageSyncGuard) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	if checkedAt != nil {
		if cfg.InventoryEpochPending || seen != nil && !guard.matches(cfg) {
			return ErrImageStale
		}
		if err = s.completeImageSupplySyncTx(ctx, tx, &cfg, *checkedAt, seen, block); err != nil {
			return err
		}
		return tx.Commit()
	}
	if integrityPause(cfg.PausedReason) {
		// Recovered connectivity cannot prove that the target's data is current.
		return nil
	}
	cfg.PausedReason = pausedReason
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) completeImageSupplySyncTx(ctx context.Context, tx *sql.Tx, cfg *imageConfig, at time.Time, seen map[int64]string, block string) error {
	if seen != nil {
		if cfg.LastReconciledAt != nil && !at.After(*cfg.LastReconciledAt) {
			return ErrImageStale
		}
		if err := cfg.checkImageCoverage(ctx, tx, seen, block); err != nil {
			return err
		}
	}
	cfg.RecoveryRemovalTaskID = 0
	cfg.LastReconciledAt = &at
	switch cfg.PausedReason {
	case "configuration", "integration_auth", "target_instance_mismatch", "target_unavailable":
		cfg.PausedReason = ""
	}
	if err := s.saveImageSettings(ctx, tx, *cfg); err != nil {
		return err
	}
	if err := s.enqueueAvailableImageAccountsTx(ctx, tx, *cfg); err != nil {
		return err
	}
	return s.enqueueImageAccountReviewsTx(ctx, tx, *cfg)
}

// Reuse the Free list's current availability evidence to enroll existing
// accounts. Only unbound accounts are considered so active work and explicit
// pause/remove decisions survive repeated synchronization.
func (s *Store) enqueueAvailableImageAccountsTx(ctx context.Context, tx *sql.Tx, cfg imageConfig) error {
	if !cfg.Configured || !cfg.Enabled || cfg.InventoryEpochPending || imagePausedReason(cfg) != "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, freeAccountQuery+` WHERE cur.observed='free'
 AND NOT EXISTS(SELECT 1 FROM image_bindings b WHERE b.auth_account_id=a.id AND b.source_instance=?3 AND b.target_instance=?4)`,
		"", 0, cfg.Source, cfg.Target)
	if err != nil {
		return err
	}
	var accounts []FreeAccountRow
	now := time.Now().UTC()
	for rows.Next() {
		row, _, err := readFreeObservation(rows, now)
		if err != nil {
			rows.Close()
			return err
		}
		if row.Eligibility == "available" && row.HasLoginCredentials {
			accounts = append(accounts, row)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, account := range accounts {
		if err = s.reconcileImagePlanTx(ctx, tx, account.AccountID, account.CredentialVersion); err != nil {
			return err
		}
	}
	return nil
}

type ImageCredentials struct {
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	ExpectedEmail string `json:"expected_email"`
}

type ImageObservation struct {
	ID                 string    `json:"id"`
	Kind               string    `json:"kind"`
	Stage              string    `json:"stage"`
	Code               string    `json:"code"`
	SourceEndpoint     *string   `json:"source_endpoint"`
	ObservedWebUserID  *string   `json:"observed_web_user_id"`
	HTTPStatus         *int      `json:"http_status"`
	ManagedRevision    int64     `json:"managed_revision"`
	CredentialRevision int64     `json:"credential_revision"`
	CheckedAt          time.Time `json:"checked_at"`
}

type ImageRemoteAccount struct {
	ImageUsageSnapshot
	InventoryEpoch         string            `json:"_inventory_epoch,omitempty"`
	RowRevision            *int64            `json:"row_revision,omitempty"`
	ProjectionAt           *time.Time        `json:"_projection_at,omitempty"`
	ProjectionStale        bool              `json:"_projection_stale,omitempty"`
	InventoryRowDigest     string            `json:"_row_digest,omitempty"`
	InventoryUsageDigest   string            `json:"_usage_digest,omitempty"`
	InventoryUsageRevision *int64            `json:"_usage_revision,omitempty"`
	ProjectionRowRevision  int64             `json:"_projection_row_revision,omitempty"`
	QuotaUncertain         bool              `json:"quota_uncertain,omitempty"`
	SourceInstance         string            `json:"source_instance"`
	OperationID            string            `json:"operation_id"`
	DesiredState           string            `json:"desired_state"`
	State                  string            `json:"state"`
	AccountID              int64             `json:"account_id"`
	AcceptedRevision       int64             `json:"accepted_revision"`
	ActiveRevision         int64             `json:"active_revision"`
	CredentialRevision     int64             `json:"credential_revision"`
	Permanent              bool              `json:"permanent"`
	TerminalBlocked        bool              `json:"terminal_blocked"`
	WebUserID              *string           `json:"web_user_id"`
	WorkspaceID            *string           `json:"workspace_id"`
	PlanType               *string           `json:"plan_type"`
	QuotaRemaining         *int              `json:"quota_remaining"`
	QuotaMode              string            `json:"quota_mode,omitempty"`
	QuotaResetAt           *time.Time        `json:"quota_reset_at"`
	QuotaCheckedAt         *time.Time        `json:"quota_checked_at,omitempty"`
	QuotaRecheckNotBefore  *time.Time        `json:"quota_recheck_not_before,omitempty"`
	DispatchBlockReason    string            `json:"dispatch_block_reason,omitempty"`
	CooldownUntil          *time.Time        `json:"cooldown_until,omitempty"`
	CheckedAt              *time.Time        `json:"checked_at"`
	NextCheckAt            *time.Time        `json:"next_check_at"`
	Observation            *ImageObservation `json:"observation"`
}

type imageBinding struct {
	ID, AccountID, SourceVersion, ControlRevision, ManagedRevision, AcceptedRevision, ActiveRevision, CredentialRevision, UpdatedAt int64
	SourceInstance, TargetInstance, DesiredState, IntentReason, State, Reason, WebUserID, ObservationID, EnrollmentSource           string
	Permanent, TerminalBlocked                                                                                                      bool
	ReviewStreak                                                                                                                    int
	Remote                                                                                                                          ImageRemoteAccount
}

const imageBindingColumns = `id,auth_account_id,source_auth_version,control_revision,managed_revision,accepted_revision,active_revision,credential_revision,updated_at,source_instance,target_instance,desired_state,intent_reason,state,reason,web_user_id,observation_id,permanent,terminal_blocked,review_streak,remote_json,enrollment_source`

const imageBindingSelect = `SELECT ` + imageBindingColumns + ` FROM image_bindings`

func (b *imageBinding) scanValues(remote *string) []any {
	return []any{&b.ID, &b.AccountID, &b.SourceVersion, &b.ControlRevision, &b.ManagedRevision, &b.AcceptedRevision, &b.ActiveRevision,
		&b.CredentialRevision, &b.UpdatedAt, &b.SourceInstance, &b.TargetInstance, &b.DesiredState, &b.IntentReason, &b.State, &b.Reason, &b.WebUserID,
		&b.ObservationID, &b.Permanent, &b.TerminalBlocked, &b.ReviewStreak, remote, &b.EnrollmentSource}
}

func scanImageBinding(row scanner) (imageBinding, error) {
	var b imageBinding
	var remote string
	err := row.Scan(b.scanValues(&remote)...)
	if err == nil {
		err = json.Unmarshal([]byte(remote), &b.Remote)
	}
	return b, err
}

func imageBindingFor(ctx context.Context, q imageQuerier, cfg imageConfig, aid int64) (imageBinding, error) {
	b, err := scanImageBinding(q.QueryRowContext(ctx, imageBindingSelect+` WHERE source_instance=? AND target_instance=? AND auth_account_id=?`, cfg.Source, cfg.Target, aid))
	if errors.Is(err, sql.ErrNoRows) {
		return imageBinding{}, nil
	}
	return b, err
}

type imageSource struct {
	Email, Status, Policy, Plan, Workspace string
	Version, CredentialsRevision           int64
	HasLogin, TrustedPlan                  bool
}

const imageCurrentPlan = `CASE WHEN observation_source IN ('oauth_login','token_refresh') THEN lower(trim(coalesce(plan_type,''))) ELSE '' END`
const imagePlanPrefix = `WITH plan_versions AS (SELECT id,account_id,` + imageCurrentPlan + ` AS plan,COALESCE(chatgpt_account_id,'') AS workspace,observation_source IN ('oauth_login','token_refresh') AS trusted FROM login_attempts WHERE status='success') `

func imageSourceFor(ctx context.Context, q imageQuerier, accountID int64) (imageSource, error) {
	var a imageSource
	query := imagePlanPrefix + `SELECT a.email,a.status,a.sub2_policy,COALESCE(cur.id,0),COALESCE(cur.plan,''),length(a.password_cipher)>0,a.login_credentials_revision,COALESCE(cur.workspace,''),COALESCE(cur.trusted,0)
 FROM accounts a LEFT JOIN plan_versions cur
 ON cur.id=(SELECT MAX(id) FROM plan_versions WHERE account_id=a.id) WHERE a.id=?`
	err := q.QueryRowContext(ctx, query, accountID).Scan(&a.Email, &a.Status, &a.Policy, &a.Version, &a.Plan, &a.HasLogin, &a.CredentialsRevision, &a.Workspace, &a.TrustedPlan)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	return a, err
}

func (a imageSource) eligible() bool {
	return a.HasLogin && a.Plan == "free" && !(Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable()
}

func (a imageSource) imageEligible(b imageBinding) bool {
	if b.EnrollmentSource != ImageSourceDirect {
		return a.eligible()
	}
	return a.HasLogin && !(Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable()
}

func makeImageBinding(ctx context.Context, tx *sql.Tx, cfg imageConfig, aid int64, source string) (imageBinding, error) {
	_, err := tx.ExecContext(ctx, `INSERT INTO image_bindings(source_instance,target_instance,auth_account_id,updated_at,enrollment_source)
 VALUES(?,?,?,?,?) ON CONFLICT(source_instance,target_instance,auth_account_id) DO NOTHING`, cfg.Source, cfg.Target, aid, time.Now().UnixMilli(), source)
	if err != nil {
		return imageBinding{}, err
	}
	return imageBindingFor(ctx, tx, cfg, aid)
}

func newImageOperationID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

type imageIntent struct {
	Desired, Reason, ObservationID     string
	Version                            int64
	Permanent, Automatic, BreakerTrial bool
	InvalidActive, InvalidCredential   int64
}

func enqueueImageTaskTx(ctx context.Context, tx *sql.Tx, b imageBinding, intent imageIntent) (int64, string, error) {
	now := time.Now().UnixMilli()
	phase, state := "apply", "delivering"
	switch intent.Desired {
	case "active":
		phase, state = "login", "queued"
		if intent.Reason == "reauthorize" {
			state = "recovering"
		}
	case "removed":
		state = "removing"
	}
	op, err := newImageOperationID()
	if err != nil {
		return 0, "", err
	}
	if err = supersedeImageTasks(ctx, tx, b.ID, now, true); err != nil {
		return 0, "", err
	}
	rev := max(b.ManagedRevision, b.AcceptedRevision) + 1
	var inputRevision int64
	if intent.Desired == "active" {
		if err = tx.QueryRowContext(ctx, `SELECT login_credentials_revision FROM accounts WHERE id=?`, b.AccountID).Scan(&inputRevision); err != nil {
			return 0, "", err
		}
		if inputRevision <= 0 {
			return 0, "", ErrImageCredentialsReview
		}
	}
	var invalidActive, invalidCredential any
	if intent.InvalidActive > 0 {
		invalidActive, invalidCredential = intent.InvalidActive, intent.InvalidCredential
	}
	id, err := tx.ExecContext(ctx, `INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,managed_revision,source_auth_version,permanent,
 automatic,state,phase,source_observation_id,invalid_active_revision,invalid_credential_revision,created_at,updated_at,
 enrollment_source,input_credential_revision,breaker_trial)
 VALUES(?,?,?,?,?,?,?,?,'queued',?,?,?,?,?,?,?,?,?)`, b.ID, op, intent.Desired, intent.Reason, rev, intent.Version, intent.Permanent, intent.Automatic,
		phase, nullString(intent.ObservationID), invalidActive, invalidCredential, now, now, b.EnrollmentSource, inputRevision, intent.BreakerTrial)
	if err != nil {
		return 0, "", err
	}
	tid, err := id.LastInsertId()
	if err != nil {
		return 0, "", err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_bindings SET managed_revision=?,source_auth_version=?,desired_state=?,intent_reason=?,
 permanent=?,control_revision=control_revision+1,state=?,reason=?,updated_at=? WHERE id=?`, rev, intent.Version, intent.Desired, intent.Reason,
		intent.Permanent, state, intent.Reason, now, b.ID)
	return tid, op, err
}

func (s *Store) reconcileImagePlanTx(ctx context.Context, tx *sql.Tx, accountID, version int64) error {
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil || cfg.Source == "" {
		return err
	}
	a, err := imageSourceFor(ctx, tx, accountID)
	if err != nil || a.Version != version {
		return err
	}
	b, err := imageBindingFor(ctx, tx, cfg, accountID)
	if err != nil {
		return err
	}
	if b.ID == 0 {
		if !a.eligible() {
			return nil
		}
		b, err = makeImageBinding(ctx, tx, cfg, accountID, imageSourceAuthFree)
		if err != nil {
			return err
		}
		_, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "active", Reason: "enroll", Version: version, Automatic: true})
		return err
	}
	if b.Permanent || b.TerminalBlocked || b.IntentReason == "operator_remove" || b.IntentReason == "operator_pause" {
		return nil
	}
	if b.EnrollmentSource == ImageSourceDirect {
		// A separate ordinary workspace cannot replace the target's personal evidence.
		if b.DesiredState == "active" && b.WebUserID != "" && a.TrustedPlan &&
			b.Remote.ActiveRevision > 0 && b.Remote.WorkspaceID != nil &&
			a.Workspace != "" && a.Workspace == strings.TrimSpace(*b.Remote.WorkspaceID) && a.Plan != "free" {
			_, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "paused", Reason: "plan_unconfirmed", Version: a.Version})
			return err
		}
		return nil
	}
	// A normal AUTH review may produce this new source version itself. Resume
	// only the exact image review that owns that attempt, never an unrelated
	// manual login or a stale result from a superseded image intent.
	var reviewed bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_tasks t
 JOIN plan_confirmation_batches batch ON batch.request_key=printf('image-%d-%d',t.id,t.source_auth_version)
	JOIN plan_confirmation_items review_item ON review_item.batch_id=batch.id AND review_item.account_id=?1
	JOIN plan_confirmation_items item ON item.id=CASE WHEN review_item.disposition='already_running'
	 THEN review_item.owner_item_id ELSE review_item.id END AND item.account_id=?1
 JOIN login_attempts attempt ON attempt.id=item.attempt_id AND attempt.plan_confirmation_item_id=item.id
 WHERE t.binding_id=?2 AND t.managed_revision=?3 AND t.phase='review' AND t.state IN `+imageWorkStates+`
	AND t.source_auth_version=?4 AND review_item.source_version=?4 AND item.source_version=?4 AND item.state='running'
	AND attempt.id=?5 AND attempt.status='success')`,
		accountID, b.ID, b.ManagedRevision, b.SourceVersion, version).Scan(&reviewed); err != nil {
		return err
	}
	if reviewed && a.eligible() && b.DesiredState == "active" {
		_, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "active", Reason: "reauthorize", Version: version, Automatic: true})
		return err
	}
	intent := imageIntent{Version: version, Automatic: true}
	switch {
	case a.Plan == "free" && a.eligible() && b.IntentReason == "plan_unconfirmed" && cfg.Enabled && imagePausedReason(cfg) == "" && b.ReviewStreak < 2:
		intent.Desired, intent.Reason = "active", "resume"
	case a.Plan == "free" && a.eligible() && b.IntentReason == "plan_paid":
		intent.Desired, intent.Reason = "active", "enroll"
	case isSub2PaidPlan(a.Plan) && b.DesiredState != "removed":
		intent.Desired, intent.Reason = "removed", "plan_paid"
	case a.Plan != "free" && !isSub2PaidPlan(a.Plan) && b.DesiredState == "active":
		intent.Desired, intent.Reason = "paused", "plan_unconfirmed"
	}
	if intent.Desired != "" {
		_, _, err = enqueueImageTaskTx(ctx, tx, b, intent)
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_bindings SET source_auth_version=? WHERE id=?`, version, b.ID)
	if err != nil {
		return err
	}
	// A new AUTH observation invalidates an in-flight browser snapshot. Keep a
	// possibly sent operation frozen for read-back, and repeat only unsent work.
	if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET source_auth_version=?,
	 state=CASE WHEN phase='review' THEN 'queued' WHEN state='running' OR sent=0 AND phase='apply' THEN 'queued' ELSE state END,
 phase=CASE WHEN sent=0 AND phase='apply' THEN 'login' ELSE phase END,
 login_progress_json=CASE WHEN sent=0 THEN NULL ELSE login_progress_json END,
 claim_generation=claim_generation+1,
 payload_cipher=CASE WHEN sent=0 THEN NULL ELSE payload_cipher END,
 next_retry_at=CASE WHEN state='running' OR sent=0 AND phase IN ('apply','review') THEN NULL ELSE next_retry_at END,
 updated_at=? WHERE binding_id=? AND desired_state='active' AND state IN `+imageWorkStates,
		version, time.Now().UnixMilli(), b.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_bindings SET state=CASE WHEN EXISTS(SELECT 1 FROM image_tasks
 WHERE binding_id=?1 AND managed_revision=image_bindings.managed_revision AND phase='login' AND state='queued')
 THEN CASE WHEN intent_reason='reauthorize' THEN 'recovering' ELSE 'queued' END
 WHEN EXISTS(SELECT 1 FROM image_tasks WHERE binding_id=?1 AND managed_revision=image_bindings.managed_revision AND phase='review' AND state='review_required')
 THEN 'review_required' ELSE state END WHERE id=?1`, b.ID)
	return err
}

func retireImageBindingsTx(ctx context.Context, tx *sql.Tx, accountID int64, reason string) error {
	rows, err := tx.QueryContext(ctx, imageBindingSelect+` WHERE auth_account_id=? AND permanent=0`, accountID)
	if err != nil {
		return err
	}
	var bindings []imageBinding
	for rows.Next() {
		b, err := scanImageBinding(rows)
		if err != nil {
			rows.Close()
			return err
		}
		bindings = append(bindings, b)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, b := range bindings {
		if _, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "removed", Reason: reason, Permanent: true, Version: b.SourceVersion}); err != nil {
			return err
		}
	}
	return nil
}

type ImageSupplyAction struct {
	RequestKey            string `json:"request_key"`
	AccountID             int64  `json:"account_id"`
	Action                string `json:"action"`
	ExpectedRevision      int64  `json:"expected_revision"`
	ExpectedSourceVersion int64  `json:"expected_source_version"`
}

type ImageSupplyStatus struct {
	ImageUsageSnapshot
	Schedulable           bool                   `json:"schedulable"`
	QuotaMode             string                 `json:"quota_mode,omitempty"`
	EnrollmentSource      string                 `json:"enrollment_source"`
	Revision              int64                  `json:"revision"`
	State                 string                 `json:"state"`
	Reason                string                 `json:"reason"`
	QuotaRemaining        *int                   `json:"quota_remaining"`
	QuotaResetAt          *time.Time             `json:"quota_reset_at"`
	QuotaCheckedAt        *time.Time             `json:"quota_checked_at,omitempty"`
	QuotaRecheckNotBefore *time.Time             `json:"quota_recheck_not_before,omitempty"`
	DispatchBlockReason   string                 `json:"dispatch_block_reason,omitempty"`
	CooldownUntil         *time.Time             `json:"cooldown_until,omitempty"`
	QuotaObservationCode  string                 `json:"quota_observation_code,omitempty"`
	CheckedAt             *time.Time             `json:"checked_at"`
	NextRetryAt           *time.Time             `json:"next_retry_at"`
	NextCheckAt           *time.Time             `json:"next_check_at,omitempty"`
	CurrentTask           *ImageSupplyTaskStatus `json:"current_task,omitempty"`
	UpdatedAt             time.Time              `json:"updated_at"`
	Stale                 bool                   `json:"stale"`
}

// Attempts counts browser logins started by this task, including those before
// it advanced to delivery. Claiming an existing task does not add an attempt.
type ImageSupplyTaskStatus struct {
	VerificationClosure *ImageVerificationClosure `json:"verification_closure,omitempty"`

	Stopped           bool `json:"stopped,omitempty"`
	retryBlocked      bool
	OperationID       string                    `json:"operation_id"`
	RequiredAction    string                    `json:"required_action"`
	Phase             string                    `json:"phase"`
	State             string                    `json:"state"`
	Automatic         bool                      `json:"automatic"`
	Reauthorization   bool                      `json:"reauthorization"`
	BlockedBySettings bool                      `json:"blocked_by_settings"`
	Attempts          int                       `json:"attempts"`
	CreatedAt         time.Time                 `json:"created_at"`
	UpdatedAt         time.Time                 `json:"updated_at"`
	NextRetryAt       *time.Time                `json:"next_retry_at,omitempty"`
	Trigger           *ImageSupplyReauthTrigger `json:"trigger,omitempty"`
}

type ImageSupplyReauthTrigger struct {
	Stage      string    `json:"stage"`
	Code       string    `json:"code"`
	HTTPStatus int       `json:"http_status"`
	CheckedAt  time.Time `json:"checked_at"`
}

func currentImageTask(ctx context.Context, q imageQuerier, cfg imageConfig, b imageBinding) (*ImageSupplyTaskStatus, error) {
	var task ImageSupplyTaskStatus
	var op imageLoginOperation
	var next, invalidActive, invalidCredential sql.NullInt64
	var observation, lastReason sql.NullString
	var created, updated int64
	var sent, active, breakerTrial bool
	err := q.QueryRowContext(ctx, `SELECT phase,state,automatic,reason='reauthorize',attempts,created_at,updated_at,next_retry_at,
 invalid_active_revision,invalid_credential_revision,source_observation_id,sent,desired_state='active',breaker_trial,operation_id,last_reason,
 login_progress_json,source_auth_version,input_credential_revision,result_json,verification_closed_at,verification_close_reason,
 CASE WHEN phase='apply' AND desired_state='removed' THEN `+operatorRetrySQL+` ELSE 0 END
 FROM image_tasks t WHERE binding_id=? AND managed_revision=? AND operation_id IS NOT NULL
 AND (state IN `+imageWorkStates+` OR (state='review_required' AND ?='review_required'))
 ORDER BY (state='review_required'),id DESC LIMIT 1`, b.ID, b.ManagedRevision, b.State).Scan(
		&task.Phase, &task.State, &task.Automatic, &task.Reauthorization, &task.Attempts, &created, &updated,
		&next, &invalidActive, &invalidCredential, &observation, &sent, &active, &breakerTrial, &task.OperationID, &lastReason,
		&op.Progress, &op.SourceVersion, &op.InputRevision, &op.Result, &op.closedAt, &op.closeReason, &op.operatorRemoval)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task.CreatedAt, task.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
	if next.Valid && task.State == "retry_wait" {
		t := time.UnixMilli(next.Int64).UTC()
		task.NextRetryAt = &t
	}
	task.BlockedBySettings = (task.State == "queued" || task.State == "retry_wait") &&
		(!cfg.Configured || !sent && (cfg.PausedReason != "" || active &&
			(task.Automatic && !cfg.Enabled || cfg.BreakerOpened != nil && (!breakerTrial || created <= imageBreakerOpenedMillis(cfg)))))
	task.RequiredAction = "none"
	op.Phase, op.Sent, op.State, op.Reason = task.Phase, sent, task.State, imageTaskReason(lastReason.String)
	task.Stopped, task.retryBlocked = op.stopStatus()
	if task.VerificationClosure, err = op.verificationClosure(); err != nil {
		return nil, err
	}
	if b.DesiredState == "removed" && b.EnrollmentSource == ImageSourceDirect {
		task.retryBlocked = !op.operatorRemoval
	}
	if !task.retryBlocked && lastReason.Valid && task.State == "review_required" && b.EnrollmentSource == ImageSourceDirect &&
		cfg.Configured && imagePausedReason(cfg) == "" && !b.Permanent && !b.TerminalBlocked && b.DesiredState == "active" {
		task.RequiredAction = imageLoginRequired(imageTaskReason(lastReason.String))
	}
	ob := b.Remote.Observation
	if active && task.Automatic && task.Reauthorization && observation.Valid && observation.String != "" && ob != nil &&
		ob.ID == observation.String && !ob.CheckedAt.IsZero() && invalidActive.Int64 > 0 && ob.ManagedRevision == invalidActive.Int64 &&
		invalidCredential.Int64 > 0 && ob.CredentialRevision == invalidCredential.Int64 && imageAuthInvalid(ob, b.WebUserID) {
		switch ob.Stage {
		case "identity", "plan", "quota", "refresh", "generate", "poll", "download":
			task.Trigger = &ImageSupplyReauthTrigger{Stage: ob.Stage, Code: ob.Code, HTTPStatus: *ob.HTTPStatus, CheckedAt: ob.CheckedAt.UTC()}
		}
	}
	return &task, nil
}

type ImageSupplyRow struct {
	AccountID     int64              `json:"account_id"`
	Email         *string            `json:"email"`
	SourceVersion int64              `json:"source_version"`
	ImageSupply   *ImageSupplyStatus `json:"image_supply"`
	ImageActions  []string           `json:"image_actions"`
}

type ImageSupplyReceipt struct {
	OperationID  string                 `json:"operation_id"`
	AccountID    int64                  `json:"account_id"`
	ImageSupply  *ImageSupplyStatus     `json:"image_supply"`
	ImageActions []string               `json:"image_actions"`
	Operation    *ImageOperationHistory `json:"operation,omitempty"`
}

type ImageSupplyFilter struct {
	View, Q, Sort  string
	Page, PageSize int
}
type ImageSupplyOverview struct {
	GeneratedImages        int64 `json:"generated_images"`
	FreeAvailable          int   `json:"free_available"`
	FreeReady              int   `json:"free_ready"`
	FreeReadyAuthFree      int   `json:"free_ready_auth_free"`
	FreeReadyDirectImage   int   `json:"free_ready_direct_image"`
	FreeCovered            int   `json:"free_covered"`
	FreeCoveredAuthFree    int   `json:"free_covered_auth_free"`
	FreeCoveredDirectImage int   `json:"free_covered_direct_image"`
	BindingsAuthFree       int   `json:"bindings_auth_free"`
	BindingsDirectImage    int   `json:"bindings_direct_image"`
	FreeBoundOther         int   `json:"free_bound_other"`
	FreeUnbound            int   `json:"free_unbound"`
	Backfill               int   `json:"backfill"`
	FirstFree              int   `json:"first_free"`
	Unknown                int   `json:"unknown"`
	NeedsCredentials       int   `json:"needs_credentials"`
	Unconfigured           int   `json:"unconfigured"`
	Bindings               int   `json:"bindings"`
	Ready                  int   `json:"ready"`
	QuotaRemaining         int64 `json:"quota_remaining"`
	QuotaUnknown           int   `json:"quota_unknown"`
	QuotaTotal             int64 `json:"quota_total"`
	QuotaTotalUnknown      int   `json:"quota_total_unknown"`
	QuotaMax               int64 `json:"quota_max"`
}

type ImageSupplyList struct {
	Overview      *ImageSupplyOverview `json:"overview,omitempty"`
	OverviewStale *bool                `json:"overview_stale,omitempty"`
	Rows          []ImageSupplyRow     `json:"rows"`
	Total         int                  `json:"total"`
	Page          int                  `json:"page"`
	PageSize      int                  `json:"page_size"`
	AsOf          time.Time            `json:"as_of"`
}

func noImageRetry(actions []string) []string {
	for i, action := range actions {
		if action == "retry" {
			return append(actions[:i], actions[i+1:]...)
		}
	}
	return actions
}

func imageActions(cfg imageConfig, a imageSource, b imageBinding, backfill, operatorRetry bool) []string {
	actions := []string{}
	if !cfg.Configured || cfg.InventoryEpochPending || b.Permanent || b.TerminalBlocked || (Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable() {
		return actions
	}
	if b.ID == 0 {
		if a.eligible() {
			if backfill {
				return append(actions, "backfill")
			}
			return append(actions, "enroll")
		}
		return actions
	}
	if a.imageEligible(b) {
		switch {
		case b.EnrollmentSource == ImageSourceDirect && b.DesiredState == "removed" && b.State != "removed":
			if b.IntentReason == "operator_remove" && operatorRetry {
				actions = append(actions, "retry")
			}
		case b.State == "review_required" || b.State == "retry_wait":
			actions = append(actions, "retry")
		case b.DesiredState == "paused" && b.State == "paused":
			actions = append(actions, "resume")
		case b.DesiredState == "removed" && b.State == "removed":
			actions = append(actions, "enroll")
		}
	}
	if b.DesiredState == "active" {
		actions = append(actions, "pause")
	}
	if b.DesiredState != "removed" {
		actions = append(actions, "remove")
	}
	return actions
}

func imageSupplyRow(ctx context.Context, q imageQuerier, cfg imageConfig, aid int64, backfill bool, now time.Time) (ImageSupplyRow, error) {
	row := ImageSupplyRow{AccountID: aid, ImageActions: []string{}}
	b, err := imageBindingFor(ctx, q, cfg, aid)
	if err != nil {
		return row, err
	}
	a, err := imageSourceFor(ctx, q, aid)
	if err != nil {
		return row, err
	}
	row.SourceVersion = a.Version
	if a.Email != "" {
		row.Email = &a.Email
	}
	row.ImageActions = imageActions(cfg, a, b, backfill, false)
	if b.ID != 0 {
		task, err := currentImageTask(ctx, q, cfg, b)
		if err != nil {
			return row, err
		}
		if task != nil && task.retryBlocked {
			row.ImageActions = noImageRetry(row.ImageActions)
		} else if task != nil && b.DesiredState == "removed" && b.EnrollmentSource == ImageSourceDirect {
			row.ImageActions = imageActions(cfg, a, b, backfill, true)
		}
		if task != nil && task.State == "retry_wait" && task.Phase == "verify" {
			replace, err := canReplaceImageRemoval(ctx, q, cfg, a, b)
			if err != nil {
				return row, err
			}
			if replace {
				row.ImageActions = append(row.ImageActions, "remove")
			}
		}
		status := ImageSupplyStatus{EnrollmentSource: b.EnrollmentSource, ImageUsageSnapshot: b.Remote.ImageUsageSnapshot, Revision: b.ControlRevision, State: b.State, Reason: b.Reason,
			QuotaRemaining: b.Remote.QuotaRemaining, QuotaResetAt: b.Remote.QuotaResetAt, CheckedAt: b.Remote.CheckedAt,
			DispatchBlockReason: b.dispatchBlockReason(cfg.Source, aid),
			UpdatedAt:           time.UnixMilli(b.UpdatedAt).UTC(),
			Stale:               cfg.snapshotStale(now) || cfg.MissingReceipts[aid] || b.Remote.ProjectionStale}
		status.Schedulable = !status.Stale && b.snapshotAvailable(cfg.Source, aid, now)
		status.QuotaMode = b.quotaDiagnostic(cfg.Source, aid, now)
		if b.currentActiveRemote(cfg.Source, aid) && (b.State != "ready" || b.Remote.State == "ready") {
			status.QuotaCheckedAt = b.Remote.QuotaCheckedAt
			status.QuotaRecheckNotBefore = b.Remote.QuotaRecheckNotBefore
			status.CooldownUntil = b.Remote.CooldownUntil
			if ob := b.Remote.Observation; ob != nil && ob.ID != "" && ob.ManagedRevision == b.ActiveRevision && ob.CredentialRevision == b.CredentialRevision {
				switch ob.Code {
				case "quota_unknown", "quota_exhausted", "upstream_429", "upstream_timeout", "upstream_5xx":
					status.QuotaObservationCode = ob.Code
				}
			}
		}
		total := status.successfulImages()
		status.SuccessfulImagesTotal = &total
		if task != nil {
			status.CurrentTask, status.NextRetryAt = task, task.NextRetryAt
		} else if b.State == "quota_wait" && b.Remote.State == "quota_wait" && b.Remote.ActiveRevision == b.ManagedRevision {
			status.NextCheckAt = b.Remote.NextCheckAt
		}
		row.ImageSupply = &status
	}
	return row, nil
}

// Older receipts store only their recent events. Match ImageUsageSnapshot.successfulImages.
const successfulImagesSQL = `COALESCE(json_extract(remote_json,'$.successful_images_total'),
 (SELECT COUNT(*) FROM json_each(remote_json,'$.recent_usage')
  WHERE json_extract(value,'$.seq')>0 AND json_extract(value,'$.outcome')='success'))`

// Exclude completed permanent removals and older terminal records from the pool.
const retiredImageSupplySQL = `(state='removed' AND (permanent=1 OR EXISTS (
 SELECT 1 FROM accounts WHERE id=auth_account_id
 AND (status IN ('deleted','deactivated','deleted_or_deactivated','discarded')
      OR sub2_policy IN ('official_unavailable','discarded')))))`

func imageDispatchBlockReason(reason string) string {
	switch reason {
	case "", "quota_zero", "quota_unknown", "quota_stale", "upstream_rate_limited", "maintenance_lease", "generation_lease", "image_poll_cooldown":
		return reason
	default:
		return "unknown"
	}
}

func (b imageBinding) dispatchBlockReason(source string, accountID int64) string {
	if b.currentActiveRemote(source, accountID) && (b.State != "ready" || b.Remote.State == "ready") {
		if b.Remote.QuotaUncertain && b.Remote.DispatchBlockReason == "" {
			return "quota_unknown"
		}
		return imageDispatchBlockReason(b.Remote.DispatchBlockReason)
	}
	if b.State == "ready" {
		return "unknown"
	}
	return ""
}

func (b imageBinding) currentActiveRemote(source string, accountID int64) bool {
	return b.DesiredState == "active" && !b.Permanent && b.ManagedRevision == b.ActiveRevision && b.effectiveActiveRemote(source, accountID)
}

func (b imageBinding) effectiveActiveRemote(source string, accountID int64) bool {
	r := b.Remote
	return b.ActiveRevision > 0 && b.AcceptedRevision == b.ActiveRevision && b.CredentialRevision > 0 && !b.TerminalBlocked &&
		r.SourceInstance == source && r.AccountID == accountID && r.DesiredState == "active" &&
		r.AcceptedRevision == b.ActiveRevision && r.ActiveRevision == b.ActiveRevision &&
		r.CredentialRevision == b.CredentialRevision && !r.TerminalBlocked
}

// Pool counts exclude completed permanent removals. Lifetime generation totals
// retain their history. Free coverage uses the Free account list's availability.
func imageSupplyOverview(ctx context.Context, tx *sql.Tx, cfg imageConfig, asOf time.Time) (*ImageSupplyOverview, error) {
	result := &ImageSupplyOverview{}
	type bindingSummary struct {
		state, source string
		covered       bool
	}
	states := make(map[int64]bindingSummary)
	rows, err := tx.QueryContext(ctx, `SELECT auth_account_id,state,enrollment_source, (state='ready' OR (state='quota_wait' AND accepted_revision=active_revision AND active_revision=managed_revision AND active_revision>0 AND credential_revision>0 AND terminal_blocked=0)),
 desired_state,managed_revision,accepted_revision,active_revision,credential_revision,permanent,terminal_blocked,web_user_id,remote_json,
 `+successfulImagesSQL+`,`+retiredImageSupplySQL+`
 FROM image_bindings WHERE source_instance=? AND target_instance=?`, cfg.Source, cfg.Target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b imageBinding
		var id, generated int64
		var binding bindingSummary
		var raw string
		var retired bool
		if err := rows.Scan(&id, &binding.state, &binding.source, &binding.covered,
			&b.DesiredState, &b.ManagedRevision, &b.AcceptedRevision, &b.ActiveRevision, &b.CredentialRevision, &b.Permanent, &b.TerminalBlocked,
			&b.WebUserID, &raw, &generated, &retired); err != nil {
			return nil, err
		}
		states[id] = binding
		result.GeneratedImages += generated
		if retired {
			continue
		}
		result.Bindings++
		if binding.source == ImageSourceDirect {
			result.BindingsDirectImage++
		} else {
			result.BindingsAuthFree++
		}
		if binding.state != "ready" ||
			b.DesiredState != "active" || b.ManagedRevision <= 0 || b.AcceptedRevision != b.ManagedRevision ||
			b.ActiveRevision != b.ManagedRevision || b.CredentialRevision <= 0 || b.TerminalBlocked {
			continue
		}
		if err := json.Unmarshal([]byte(raw), &b.Remote); err != nil {
			return nil, err
		}
		b.State = binding.state
		r := b.Remote
		b.EnrollmentSource = binding.source
		if !cfg.MissingReceipts[id] && b.snapshotAvailable(cfg.Source, id, asOf) {
			result.Ready++
			if r.QuotaRemaining == nil {
				result.QuotaUnknown++
				result.QuotaTotalUnknown++
				continue
			}
			quota := int64(*r.QuotaRemaining)
			result.QuotaRemaining += quota
			result.QuotaMax = max(result.QuotaMax, quota)
			if r.QuotaTotal != nil && *r.QuotaTotal >= 0 {
				result.QuotaTotal += int64(*r.QuotaTotal)
			} else {
				result.QuotaTotalUnknown++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	freeRows, err := tx.QueryContext(ctx, freeAccountQuery+" WHERE cur.observed='free'", "", 0)
	if err != nil {
		return nil, err
	}
	defer freeRows.Close()
	for freeRows.Next() {
		row, _, err := readFreeObservation(freeRows, asOf)
		if err != nil {
			return nil, err
		}
		if row.Eligibility != "available" {
			continue
		}
		result.FreeAvailable++
		if binding, bound := states[row.AccountID]; bound {
			if binding.covered {
				result.FreeCovered++
				if binding.source == ImageSourceDirect {
					result.FreeCoveredDirectImage++
				} else {
					result.FreeCoveredAuthFree++
				}
			}
			if binding.state == "ready" {
				result.FreeReady++
				if binding.source == ImageSourceDirect {
					result.FreeReadyDirectImage++
				} else {
					result.FreeReadyAuthFree++
				}
			} else {
				result.FreeBoundOther++
			}
			continue
		}
		result.FreeUnbound++
		switch {
		case !row.HasLoginCredentials:
			result.NeedsCredentials++
		case !cfg.Configured:
			result.Unconfigured++
		case row.latestNonFreePaid:
			result.Backfill++
		case row.Source == "first_free":
			result.FirstFree++
		default:
			result.Unknown++
		}
	}
	return result, freeRows.Err()
}

func (s *Store) ListImageSupplyAccounts(ctx context.Context, filter ImageSupplyFilter) (ImageSupplyList, error) {
	if filter.View == "" {
		filter.View = "bindings"
	}
	if filter.Page == 0 {
		filter.Page = 1
	}
	if filter.PageSize == 0 {
		filter.PageSize = 25
	}
	list := ImageSupplyList{Rows: []ImageSupplyRow{}, Page: filter.Page, PageSize: filter.PageSize, AsOf: time.Now().UTC()}
	// Stored UTC timestamps can have fractional seconds. Dropping the Z
	// preserves their chronological order when one timestamp has no fraction.
	order := "rtrim(last_used_at,'Z') DESC NULLS LAST,b.auth_account_id"
	if filter.View != "bindings" && filter.Sort != "" {
		return list, ErrImageInvalid
	}
	switch filter.Sort {
	case "", "last_used_desc":
	case "generated_desc":
		order = "generated DESC," + order
	case "generated_asc":
		order = "generated ASC," + order
	case "quota_asc", "quota_desc":
		direction := "ASC"
		if filter.Sort == "quota_desc" {
			direction = "DESC"
		}
		order = "CASE WHEN quota>=0 THEN quota END " + direction + " NULLS LAST,b.auth_account_id"
	default:
		return list, ErrImageInvalid
	}
	if filter.View != "bindings" && filter.View != "backfill" || filter.Page < 1 || filter.PageSize < 1 || filter.PageSize > 100 {
		return list, ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return list, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return list, err
	}
	if filter.View == "bindings" {
		stale := cfg.snapshotStale(list.AsOf)
		list.OverviewStale = &stale
		list.Overview, err = imageSupplyOverview(ctx, tx, cfg, list.AsOf)
		if err != nil {
			return list, err
		}
	}
	if cfg.Source == "" {
		return list, nil
	}
	var rows *sql.Rows
	search := strings.ToLower(strings.TrimSpace(filter.Q))
	if filter.View == "bindings" {
		rows, err = tx.QueryContext(ctx, `SELECT b.auth_account_id FROM
 (SELECT auth_account_id,source_instance,target_instance,json_extract(remote_json,'$.quota_remaining') AS quota,
         json_extract(remote_json,'$.last_used_at') AS last_used_at, `+successfulImagesSQL+` AS generated
  FROM image_bindings WHERE NOT `+retiredImageSupplySQL+`) b
 LEFT JOIN accounts a ON a.id=b.auth_account_id
 WHERE b.source_instance=?2 AND b.target_instance=?3 AND (?1='' OR instr(lower(coalesce(a.email,'')),?1)>0 OR cast(b.auth_account_id AS TEXT)=?1)
 ORDER BY `+order, search, cfg.Source, cfg.Target)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT id FROM accounts WHERE (?1='' OR instr(lower(email),?1)>0 OR cast(id AS TEXT)=?1) ORDER BY id`, search)
	}
	if err != nil {
		return list, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return list, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return list, err
	}
	if err = rows.Close(); err != nil {
		return list, err
	}
	for _, id := range ids {
		if filter.View == "bindings" && list.Total/filter.PageSize != filter.Page-1 {
			list.Total++
			continue
		}
		row, err := imageSupplyRow(ctx, tx, cfg, id, filter.View == "backfill", list.AsOf)
		if err != nil {
			return list, err
		}
		if filter.View == "backfill" && (row.ImageSupply != nil || len(row.ImageActions) == 0) {
			continue
		}
		if list.Total/filter.PageSize == filter.Page-1 {
			list.Rows = append(list.Rows, row)
		}
		list.Total++
	}
	return list, nil
}

func (s *Store) ApplyImageSupplyAction(ctx context.Context, req ImageSupplyAction) (ImageSupplyReceipt, bool, error) {
	receipt := ImageSupplyReceipt{AccountID: req.AccountID}
	if !imageRequestKey.MatchString(req.RequestKey) || strings.HasPrefix(req.RequestKey, imageLoginKeyPrefix) || req.AccountID <= 0 || req.ExpectedRevision < 0 || req.ExpectedSourceVersion < 0 {
		return receipt, false, ErrImageInvalid
	}
	switch req.Action {
	case "enroll", "backfill", "retry", "pause", "resume", "remove":
	default:
		return receipt, false, ErrImageInvalid
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return receipt, false, err
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return receipt, false, err
	}
	defer tx.Rollback()
	var saved string
	err = tx.QueryRowContext(ctx, `SELECT old.request_hash,task.operation_id FROM image_tasks old JOIN image_tasks task ON task.id=old.effective_task_id
 WHERE old.request_key=?`, req.RequestKey).Scan(&saved, &receipt.OperationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return receipt, false, err
	}
	replay := err == nil
	if replay && saved != hash {
		return receipt, false, ErrImageConflict
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return receipt, replay, err
	}
	now := time.Now()
	if !replay {
		if !cfg.Configured {
			return receipt, false, ErrImageUnconfigured
		}
		if cfg.InventoryEpochPending {
			return receipt, false, ErrImagePaused
		}
		b, err := imageBindingFor(ctx, tx, cfg, req.AccountID)
		if err != nil {
			return receipt, false, err
		}
		a, err := imageSourceFor(ctx, tx, req.AccountID)
		if err != nil {
			return receipt, false, err
		}
		if b.ControlRevision != req.ExpectedRevision || a.Version != req.ExpectedSourceVersion {
			return receipt, false, ErrImageStale
		}
		var current imageLoginOperation
		if req.Action == "retry" {
			current, err = currentImageLoginOperation(ctx, tx, b)
			if err != nil {
				return receipt, false, err
			}
			if _, blocked := current.stopStatus(); blocked {
				return receipt, false, ErrImageConflict
			}
		}
		allowed := false
		for _, action := range imageActions(cfg, a, b, req.Action == "backfill", current.operatorRemoval) {
			if action == req.Action {
				allowed = true
			}
		}
		if !allowed && req.Action == "remove" {
			allowed, err = canReplaceImageRemoval(ctx, tx, cfg, a, b)
			if err != nil {
				return receipt, false, err
			}
		}
		if !allowed {
			return receipt, false, ErrImageConflict
		}
		if b.ID == 0 {
			b, err = makeImageBinding(ctx, tx, cfg, req.AccountID, imageSourceAuthFree)
			if err != nil {
				return receipt, false, err
			}
		}
		intent := imageIntent{Desired: "active", Reason: "enroll", Version: a.Version}
		var taskID int64
		switch req.Action {
		case "pause":
			intent.Desired, intent.Reason = "paused", "operator_pause"
		case "remove":
			intent.Desired, intent.Reason = "removed", "operator_remove"
		case "resume":
			intent.Reason = "resume"
		case "retry":
			intent.Desired, intent.Reason = b.DesiredState, b.IntentReason
			if intent.Desired == "" {
				intent.Desired, intent.Reason = "active", "reauthorize"
			}
			if intent.Desired == "active" && (b.State == "review_required" || cfg.BreakerOpened != nil) {
				intent.Reason = "reauthorize"
			}
			if current.operatorRemoval && b.EnrollmentSource == ImageSourceDirect && b.DesiredState == "removed" {
				taskID, receipt.OperationID = current.ID, current.OperationID
				if _, err = tx.ExecContext(ctx, "UPDATE image_tasks SET state='queued',next_retry_at=NULL,updated_at=? WHERE id=?", now.UnixMilli(), taskID); err != nil {
					return receipt, false, err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE image_bindings SET state='removing',control_revision=control_revision+1,updated_at=? WHERE id=?", now.UnixMilli(), b.ID); err != nil {
					return receipt, false, err
				}
			} else if b.State == "retry_wait" && cfg.BreakerOpened == nil {
				err = tx.QueryRowContext(ctx, `SELECT id,operation_id FROM image_tasks WHERE binding_id=? AND managed_revision=? AND state='retry_wait'`, b.ID, b.ManagedRevision).Scan(&taskID, &receipt.OperationID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return receipt, false, err
				}
				if taskID > 0 {
					if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='queued',automatic=0,next_retry_at=NULL,updated_at=? WHERE id=?`, now.UnixMilli(), taskID); err != nil {
						return receipt, false, err
					}
					if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET control_revision=control_revision+1,updated_at=? WHERE id=?`, now.UnixMilli(), b.ID); err != nil {
						return receipt, false, err
					}
				}
			}
		}
		if intent.Desired == "active" && cfg.PausedReason != "" {
			return receipt, false, ErrImagePaused
		}
		if intent.Desired == "active" && cfg.BreakerOpened != nil {
			if now.UnixMilli() <= imageBreakerOpenedMillis(cfg) {
				return receipt, false, ErrImagePaused
			}
			intent.BreakerTrial = true
		}
		if taskID == 0 {
			taskID, receipt.OperationID, err = enqueueImageTaskTx(ctx, tx, b, intent)
			if err != nil {
				return receipt, false, err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO image_tasks(binding_id,request_key,request_hash,effective_task_id,enrollment_source,state,created_at,updated_at,reason)
 VALUES(?,?,?,?,?,'receipt',?,?,?)`, b.ID, req.RequestKey, hash, taskID, b.EnrollmentSource, now.UnixMilli(), now.UnixMilli(), req.Action); err != nil {
			return receipt, false, err
		}
	}
	row, err := imageSupplyRow(ctx, tx, cfg, req.AccountID, false, now)
	if err != nil {
		return receipt, replay, err
	}
	receipt.ImageActions, receipt.ImageSupply = row.ImageActions, row.ImageSupply
	receipt.Operation, err = imageOperationHistory(ctx, tx, cfg, receipt.OperationID)
	if err != nil {
		return receipt, replay, err
	}
	return receipt, replay, tx.Commit()
}

type ImageTask struct {
	lastReason                                                                string
	ID, BindingID, AccountID, ManagedRevision, SourceVersion, ClaimGeneration int64
	SourceInstance, TargetInstance, OperationID, DesiredState, Reason, Phase  string
	Permanent, Automatic, Sent, BreakerTrial                                  bool
	EnrollmentSource, InventoryEpoch                                          string
	InputCredentialRevision                                                   int64
	Credentials                                                               *ImageCredentials
	Attempts                                                                  int
}

const imageTaskColumns = `t.id,t.binding_id,b.auth_account_id,t.managed_revision,t.source_auth_version,t.claim_generation,
 b.source_instance,b.target_instance,t.operation_id,t.desired_state,t.reason,t.phase,t.permanent,t.automatic,t.sent,t.attempts,t.payload_cipher,t.enrollment_source,t.input_credential_revision,t.breaker_trial,coalesce(t.last_reason,'')`

func (s *Store) scanImageTask(row scanner) (ImageTask, error) {
	var task ImageTask
	var cipher []byte
	err := row.Scan(&task.ID, &task.BindingID, &task.AccountID, &task.ManagedRevision, &task.SourceVersion, &task.ClaimGeneration,
		&task.SourceInstance, &task.TargetInstance, &task.OperationID, &task.DesiredState, &task.Reason, &task.Phase, &task.Permanent, &task.Automatic, &task.Sent, &task.Attempts, &cipher, &task.EnrollmentSource, &task.InputCredentialRevision, &task.BreakerTrial, &task.lastReason)
	if err != nil || len(cipher) == 0 {
		return task, err
	}
	raw, err := s.open(cipher)
	if err != nil {
		return task, err
	}
	task.Credentials = &ImageCredentials{}
	err = json.Unmarshal([]byte(raw), task.Credentials)
	return task, err
}

func (s *Store) recoverImageTasks() error {
	_, err := s.db.Exec(`UPDATE image_tasks SET state='retry_wait',claim_generation=claim_generation+1,
 last_reason=coalesce(last_reason,'interrupted'),next_retry_at=?,updated_at=? WHERE state='running'`,
		time.Now().UnixMilli(), time.Now().UnixMilli())
	return err
}

func (s *Store) ClaimImageTask(ctx context.Context, lane string) (*ImageTask, error) {
	if lane != "login" && lane != "control" {
		return nil, ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil || !cfg.Configured || cfg.InventoryEpochPending {
		return nil, err
	}
	now := time.Now().UnixMilli()
	var task ImageTask
	for {
		task, err = s.scanImageTask(tx.QueryRowContext(ctx, `SELECT `+imageTaskColumns+` FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 WHERE b.source_instance=? AND b.target_instance=? AND b.managed_revision=t.managed_revision AND b.enrollment_source=t.enrollment_source
 AND t.state IN ('queued','retry_wait') AND (t.next_retry_at IS NULL OR t.next_retry_at<=?)
 AND t.verification_closed_at IS NULL
 AND NOT (t.sent=1 AND t.phase='verify' AND t.state='retry_wait' AND coalesce(t.last_reason,'') IN (?,?))
 AND ((? AND t.phase='login') OR (? AND t.phase<>'login'))
 AND (t.sent=1 OR t.id=? OR (? AND t.desired_state<>'active') OR
   (? AND (t.automatic=0 OR ?) AND
     (? OR (t.breaker_trial=1 AND t.created_at>?))))
 ORDER BY CASE t.desired_state WHEN 'removed' THEN 0 WHEN 'paused' THEN 1 ELSE 2 END,coalesce(t.next_retry_at,0),t.id LIMIT 1`,
			cfg.Source, cfg.Target, now, imageRemovalStopped, imageQuotaStopped, lane == "login", lane == "control",
			cfg.recoveryRemovalTaskID(), cfg.PausedReason == "", cfg.PausedReason == "", cfg.Enabled,
			cfg.BreakerOpened == nil, imageBreakerOpenedMillis(cfg)))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, tx.Commit()
		}
		if err != nil {
			return nil, err
		}
		if !task.Sent && task.ID == cfg.RecoveryRemovalTaskID {
			allowed, err := canDispatchImageRecoveryRemoval(ctx, tx, cfg, task)
			if err != nil {
				return nil, err
			}
			if !allowed {
				// Keep the task queued and give read-back work a chance to run.
				cfg.RecoveryRemovalTaskID = 0
				continue
			}
		}
		if task.Sent || !task.requiresRemovalProof() {
			break
		}
		proven, err := provenImageRemoval(ctx, tx, task)
		if err != nil {
			return nil, err
		}
		if proven {
			break
		}
		if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='review_required',last_reason='source_changed',next_retry_at=NULL,updated_at=? WHERE id=?`, now, task.ID); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET state='review_required',reason='source_changed',control_revision=control_revision+1,updated_at=? WHERE id=?`, now, task.BindingID); err != nil {
			return nil, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='running',claim_generation=claim_generation+1,next_retry_at=NULL,updated_at=? WHERE id=?`, now, task.ID); err != nil {
		return nil, err
	}
	task.ClaimGeneration++
	task.InventoryEpoch = cfg.InventoryEpoch
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &task, nil
}

func imageBreakerOpenedMillis(cfg imageConfig) int64 {
	if cfg.BreakerOpened == nil {
		return 0
	}
	return cfg.BreakerOpened.UnixMilli()
}

func (s *Store) checkImageTaskTx(ctx context.Context, tx *sql.Tx, task ImageTask, activeWrite bool) error {
	return s.validateImageTaskTx(ctx, tx, task, activeWrite, false)
}

func (s *Store) validateImageTaskTx(ctx context.Context, tx *sql.Tx, task ImageTask, activeWrite, missingCredentials bool) error {
	var source string
	var created, inputRevision, authVersion int64
	var trial, sent, automatic bool
	err := tx.QueryRowContext(ctx, `SELECT t.enrollment_source,t.created_at,t.input_credential_revision,t.source_auth_version,t.breaker_trial,t.sent,t.automatic
 FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 WHERE t.id=? AND t.operation_id=? AND t.state='running' AND t.claim_generation=? AND t.phase=?
 AND b.id=? AND b.auth_account_id=? AND b.source_instance=? AND b.target_instance=?
 AND b.managed_revision=t.managed_revision AND t.managed_revision=? AND b.enrollment_source=t.enrollment_source
 AND t.desired_state=? AND t.permanent=?`, task.ID, task.OperationID, task.ClaimGeneration, task.Phase, task.BindingID,
		task.AccountID, task.SourceInstance, task.TargetInstance, task.ManagedRevision, task.DesiredState, task.Permanent).
		Scan(&source, &created, &inputRevision, &authVersion, &trial, &sent, &automatic)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrImageStale
	}
	if err != nil {
		return err
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	if !cfg.Configured || cfg.Source != task.SourceInstance || cfg.Target != task.TargetInstance {
		return ErrImageUnconfigured
	}
	if cfg.InventoryEpoch != task.InventoryEpoch {
		return ErrImageInventoryEpochChanged
	}
	if activeWrite && (cfg.PausedReason != "" || cfg.InventoryEpochPending) {
		allowed, err := canDispatchImageRecoveryRemoval(ctx, tx, cfg, task)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrImagePaused
		}
	}
	if source != task.EnrollmentSource {
		return ErrImageStale
	}
	if task.DesiredState != "active" {
		return nil
	}
	a, err := imageSourceFor(ctx, tx, task.AccountID)
	if err != nil {
		return err
	}
	// Allow read-back of a potentially dispatched operation after an input edit.
	checkInput := activeWrite || !sent || task.Phase == "login"
	if task.Phase == "login" && sent || source != task.EnrollmentSource || inputRevision != task.InputCredentialRevision || authVersion != task.SourceVersion ||
		(source != ImageSourceDirect && authVersion != a.Version) || a.Email == "" ||
		(Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable() {
		return ErrImageStale
	}
	if checkInput && inputRevision != a.CredentialsRevision && (inputRevision > 0 || source == ImageSourceDirect || a.CredentialsRevision > 1) {
		if sent {
			return ErrImageReadOnly
		}
		return ErrImageStale
	}
	if missingCredentials && !activeWrite && task.Phase == "login" && !a.HasLogin {
		// Missing login material is itself the local failure being settled.
		return nil
	}
	if task.Phase != "review" && checkInput && !a.imageEligible(imageBinding{EnrollmentSource: source}) {
		return ErrImageStale
	}
	if activeWrite && (automatic && !cfg.Enabled ||
		cfg.BreakerOpened != nil && (!trial || created <= imageBreakerOpenedMillis(cfg))) {
		return ErrImagePaused
	}
	return nil
}

func (s *Store) CheckImageTask(ctx context.Context, task ImageTask) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return s.checkImageTaskTx(ctx, tx, task, task.Phase == "login" || !task.Sent)
}

// CheckImagePointMissing fences off replays when the target has lost an
// already accepted binding. Absence before the first receipt is expected.
func (s *Store) CheckImagePointMissing(ctx context.Context, task ImageTask, epoch ...string) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.checkImageTaskTx(ctx, tx, task, false); err != nil {
		if errors.Is(err, ErrImageStale) {
			return ErrImageInventoryEpochChanged
		}
		return err
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	if err = cfg.checkInventoryResponse(responseEpoch(epoch), &task); err != nil {
		return err
	}
	var observed bool
	err = tx.QueryRowContext(ctx, `SELECT b.accepted_revision>0 OR b.active_revision>0 OR t.unreported_active_observed_at IS NOT NULL
 FROM image_bindings b JOIN image_tasks t ON t.binding_id=b.id WHERE b.id=? AND t.id=?`, task.BindingID, task.ID).Scan(&observed)
	if errors.Is(err, sql.ErrNoRows) || observed {
		return ErrImageStale
	}
	return err
}

func (s *Store) MarkImageLoginStarted(ctx context.Context, task ImageTask) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.checkImageTaskTx(ctx, tx, task, true); err != nil {
		return err
	}
	request := "image-login:" + task.OperationID
	if _, err = tx.ExecContext(ctx, `DELETE FROM lifecycle_request_bindings WHERE request_key IN (?1,'quarantine:'||?1)`, request); err != nil {
		return err
	}
	if err = freezeLifecycleBindingsTx(ctx, tx, request, task.AccountID); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET attempts=attempts+1,last_reason=NULL,updated_at=? WHERE id=?`, now, task.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET state=CASE WHEN intent_reason='reauthorize' THEN 'recovering' ELSE 'logging_in' END,updated_at=? WHERE id=?`, now, task.BindingID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SaveImageLoginResult(ctx context.Context, task ImageTask, credentials ImageCredentials, observations ...ImageLoginBrowserObservation) error {
	if task.Phase != "login" || credentials.AccessToken == "" || credentials.RefreshToken == "" || credentials.ExpectedEmail == "" {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.checkImageTaskTx(ctx, tx, task, false); err != nil {
		return err
	}
	a, err := imageSourceFor(ctx, tx, task.AccountID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(a.Email, credentials.ExpectedEmail) {
		return ErrImageConflict
	}
	raw, err := json.Marshal(credentials)
	if err != nil {
		return err
	}
	cipher, err := s.seal(string(raw))
	if err != nil {
		return err
	}
	finishedAt := time.Now().UTC()
	now := finishedAt.UnixMilli()
	evidence, err := imageLoginEvidenceTx(ctx, tx, task)
	if err != nil {
		return err
	}
	evidence.Outcome, evidence.ObservedAt, evidence.FailureAt, evidence.Reason = "succeeded", &finishedAt, nil, nil
	attachBrowserEvidence(evidence, task, observations, "done")
	if err = saveImageLoginEvidenceTx(ctx, tx, task.ID, evidence); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET phase='apply',state='queued',last_reason=NULL,payload_cipher=?,updated_at=? WHERE id=?`, cipher, now, task.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET state='delivering',updated_at=? WHERE id=?`, now, task.BindingID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM lifecycle_request_bindings WHERE request_key IN (?1,'quarantine:'||?1)`, "image-login:"+task.OperationID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) MarkImageTaskSent(ctx context.Context, task ImageTask) error {
	if task.Phase != "apply" && task.Phase != "verify" {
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
	if task.requiresRemovalProof() {
		proven, err := provenImageRemoval(ctx, tx, task)
		if err != nil {
			return err
		}
		if !proven {
			return ErrImageReadOnly
		}
	}
	// A concurrent inventory scan may have observed activation since the point
	// read. Never replay a write that is waiting only on local quota verification.
	res, err := tx.ExecContext(ctx, `UPDATE image_tasks SET sent=1,last_reason=NULL,updated_at=?
 WHERE id=? AND unreported_active_observed_at IS NULL`, time.Now().UnixMilli(), task.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrImageConflict
	}
	return tx.Commit()
}

func (s *Store) SettleImageTask(ctx context.Context, task ImageTask, state, reason string, next *time.Time) error {
	switch state {
	case "queued", "retry_wait", "review_required", "canceled":
	default:
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stop := state == "review_required" && task.Phase == "login" && (reason == "credentials_missing" || reason == "credentials_incomplete")
	if stop {
		if task.DesiredState != "active" || task.Sent {
			return ErrImageStale
		}
		if err = s.validateImageTaskTx(ctx, tx, task, false, reason == "credentials_missing"); err != nil {
			return err
		}
		next = nil
	}
	if err := s.settleImageTaskTx(ctx, tx, task, state, reason, next, stop); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) settleImageTaskTx(ctx context.Context, tx *sql.Tx, task ImageTask, state, reason string, next *time.Time, stop bool) error {
	now := time.Now().UnixMilli()
	var nextAt any
	if next != nil {
		nextAt = next.UnixMilli()
	}
	// Stop polling after a repeated observation on the same claimed operation.
	// Keep the sent checkpoint, payload and unresolved result intact.
	taskReason := reason
	if state == "retry_wait" && task.Sent && task.Phase == "verify" && task.EnrollmentSource == ImageSourceDirect &&
		!task.Permanent && reason == task.lastReason {
		switch {
		case reason == "removal_unconfirmed" && task.Reason == "operator_remove" && task.DesiredState == "removed" && !task.Automatic:
			taskReason, nextAt = imageRemovalStopped, nil
		case reason == "quota_unreported" && task.Reason == "enroll" && task.DesiredState == "active":
			taskReason, nextAt = imageQuotaStopped, nil
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE image_tasks SET phase=CASE WHEN sent=1 AND phase='apply' THEN 'verify' ELSE phase END,
 state=?,last_reason=?,next_retry_at=?,updated_at=?,payload_cipher=CASE WHEN ? IN ('review_required','canceled') THEN NULL ELSE payload_cipher END
 WHERE id=? AND operation_id=? AND claim_generation=? AND state='running' AND phase=? AND EXISTS
 (SELECT 1 FROM image_bindings b WHERE b.id=image_tasks.binding_id AND b.managed_revision=image_tasks.managed_revision)`,
		state, imageTaskReason(taskReason), nextAt, now, state, task.ID, task.OperationID, task.ClaimGeneration, task.Phase)
	if err != nil {
		return err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		if err != nil {
			return err
		}
		return ErrImageStale
	}
	if taskReason != reason {
		if err := closeImageVerification(ctx, tx, task.ID, now); err != nil {
			return err
		}
	}
	if state == "review_required" && task.Phase == "login" {
		evidence, err := imageLoginEvidenceTx(ctx, tx, task)
		if err != nil {
			return err
		}
		if reason == "account_unavailable" && task.EnrollmentSource == imageSourceAuthFree && !task.Sent {
			var eligible bool
			if err = tx.QueryRowContext(ctx, `SELECT b.review_streak=0 AND t.attempts>0 AND b.desired_state='active'
 AND b.permanent=0 AND b.terminal_blocked=0 AND t.source_auth_version=b.source_auth_version
 FROM image_bindings b JOIN image_tasks t ON t.binding_id=b.id WHERE t.id=?`, task.ID).Scan(&eligible); err != nil {
				return err
			}
			stop = !eligible
		}
		if evidence.BrowserStartedAt != nil && evidence.FailureAt != nil && evidence.ClaimGeneration == task.ClaimGeneration {
			evidence.Outcome = "failed"
		} else if stop {
			evidence.Outcome, evidence.FailureAt, evidence.BrowserSteps = "unknown", nil, nil
			evidence.Reason = imageTaskReason(reason)
			at := time.UnixMilli(now).UTC()
			evidence.ObservedAt = &at
		}
		if stop {
			evidence.Stopped = true
			if err = stopImageRepairTx(ctx, tx, task.ID, now); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM lifecycle_request_bindings WHERE request_key IN (?1,'quarantine:'||?1)`, "image-login:"+task.OperationID); err != nil {
				return err
			}
		}
		if stop || evidence.Outcome == "failed" {
			if err = saveImageLoginEvidenceTx(ctx, tx, task.ID, evidence); err != nil {
				return err
			}
		}
	}
	if state == "review_required" && task.Phase == "review" {
		if err = stopImageReviewTx(ctx, tx, task, reason, now); err != nil {
			return err
		}
	}
	if state == "retry_wait" && task.Phase == "review" {
		state = "review_required"
	}
	if state == "retry_wait" && task.Sent {
		state = "validating"
	}
	if state != "queued" {
		if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET state=?,reason=?,updated_at=?,
 control_revision=control_revision+(CASE WHEN state<>? AND (? IN ('review_required','retry_wait') OR state IN ('review_required','retry_wait')) THEN 1 ELSE 0 END)
 WHERE id=?`, state, reason, now, state, state, task.BindingID); err != nil {
			return err
		}
	}
	if !stop && state == "review_required" && reason == "account_unavailable" && task.Phase == "login" && !task.Sent && task.EnrollmentSource != ImageSourceDirect {
		cfg, err := s.imageSettings(ctx, tx)
		if err != nil {
			return err
		}
		if err = s.enqueueImageAccountReviewsTx(ctx, tx, cfg); err != nil {
			return err
		}
	}
	return nil
}

// Upgrade old unresolved Web logins, including pre-upgrade failures. A binding
// gets one normal AUTH review until it has actually become usable again.
func (s *Store) enqueueImageAccountReviewsTx(ctx context.Context, tx *sql.Tx, cfg imageConfig) error {
	if !cfg.Configured || !cfg.Enabled || cfg.InventoryEpochPending || imagePausedReason(cfg) != "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.auth_account_id FROM image_bindings b
 JOIN image_tasks t ON t.binding_id=b.id AND t.managed_revision=b.managed_revision
 WHERE b.source_instance=? AND b.target_instance=? AND b.desired_state='active' AND b.enrollment_source='auth_free'
 AND b.permanent=0 AND b.terminal_blocked=0 AND b.review_streak=0
 AND b.state='review_required' AND b.reason='account_unavailable'
 AND b.intent_reason NOT IN ('operator_pause','operator_remove')
 AND t.phase='login' AND t.state='review_required' AND t.sent=0 AND t.attempts>0
 AND (t.login_progress_json IS NULL OR CASE WHEN json_valid(t.login_progress_json)
  THEN json_type(t.login_progress_json,'$.stopped') IS NULL
   AND json_extract(t.login_progress_json,'$.source_version')=t.source_auth_version
   AND json_extract(t.login_progress_json,'$.input_revision')=t.input_credential_revision END)
 AND t.source_auth_version=b.source_auth_version`, cfg.Source, cfg.Target)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		b, err := imageBindingFor(ctx, tx, cfg, id)
		if err != nil {
			return err
		}
		a, err := imageSourceFor(ctx, tx, id)
		if err != nil {
			return err
		}
		if !a.eligible() || a.Version != b.SourceVersion {
			continue
		}
		// This is local failure evidence, not a new remote observation.
		if err = s.enqueueImageReviewTx(ctx, tx, b, a, "", "account_confirmation_required"); err != nil {
			return err
		}
	}
	return nil
}

func imageAuthInvalid(ob *ImageObservation, webUser string) bool {
	if ob == nil || ob.Kind != "auth_invalid" || ob.SourceEndpoint == nil || ob.HTTPStatus == nil ||
		strings.TrimSpace(webUser) == "" || ob.ObservedWebUserID == nil || strings.TrimSpace(*ob.ObservedWebUserID) != strings.TrimSpace(webUser) {
		return false
	}
	status := *ob.HTTPStatus
	if *ob.SourceEndpoint == "web_oauth_refresh" {
		return ob.Stage == "refresh" && status >= 400 && status < 500 && (ob.Code == "invalid_grant" || ob.Code == "token_revoked")
	}
	switch *ob.SourceEndpoint {
	case "web_me", "web_accounts", "web_conversation_init", "web_generation", "web_poll":
		return ob.Code == "upstream_401" && status == 401 || ob.Code == "token_revoked" &&
			(status >= 400 && status < 500 || *ob.SourceEndpoint == "web_generation" && status == 200)
	default:
		return false
	}
}

type imageReconcileError struct {
	cause  error
	reason string
}

func (e *imageReconcileError) Error() string { return e.cause.Error() }
func (e *imageReconcileError) Unwrap() error { return e.cause }

// ImageReconcileConflictReason reports a fixed diagnostic code without row data.
func ImageReconcileConflictReason(err error) string {
	var conflict *imageReconcileError
	if errors.As(err, &conflict) {
		return conflict.reason
	}
	return ""
}

func (s *Store) reconcileImageAccount(ctx context.Context, target string, row ImageRemoteAccount, guard *ImageSyncGuard, task *ImageTask) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	if guard != nil && !guard.matches(cfg) {
		return ErrImageInventoryEpochChanged
	}
	if cfg.Target != target || cfg.Source != row.SourceInstance || !cfg.Configured {
		return &imageReconcileError{ErrImageConflict, "configuration_mismatch"}
	}
	if task != nil {
		if task.AccountID != row.AccountID {
			return ErrImageInvalid
		}
		if err = s.checkImageTaskTx(ctx, tx, *task, false); err != nil {
			if errors.Is(err, ErrImageStale) {
				return ErrImageInventoryEpochChanged
			}
			return err
		}
	}
	if err = cfg.checkInventoryResponse(row.InventoryEpoch, task); err != nil {
		return err
	}
	if err = s.reconcileImageAccountTx(ctx, tx, &cfg, row); err != nil {
		var markErr error
		switch {
		case errors.Is(err, ErrImageInventoryProtocol):
			markErr = markImageInventoryRowStale(ctx, tx, cfg, row.AccountID)
		case ImageReconcileConflictReason(err) == "quota_unreported":
			// Commit the exact delivery acknowledgement and pending diagnostic
			// together. Neither confirms installation or a usable balance.
			_, markErr = tx.ExecContext(ctx, `UPDATE image_bindings SET reason='quota_unreported',updated_at=?
 WHERE source_instance=? AND target_instance=? AND auth_account_id=? AND managed_revision=?
 AND state='validating' AND reason<>'quota_unreported'`, time.Now().UnixMilli(), cfg.Source, cfg.Target, row.AccountID, row.ActiveRevision)
		default:
			return err
		}
		if markErr != nil {
			return markErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		return err
	}
	return tx.Commit()
}

func (s *Store) reconcileImageAccountTx(ctx context.Context, tx *sql.Tx, cfg *imageConfig, row ImageRemoteAccount) error {
	if row.AccountID <= 0 || row.ActiveRevision < 0 || row.ActiveRevision > row.AcceptedRevision || row.CredentialRevision < 0 {
		return ErrImageInvalid
	}
	if err := row.validateInventoryRevision(); err != nil {
		return err
	}
	b, err := imageBindingFor(ctx, tx, *cfg, row.AccountID)
	if err != nil || b.ID == 0 {
		return err
	}
	if err = row.mergeInventoryRow(b.Remote); err != nil {
		return err
	}
	if row.AcceptedRevision < b.AcceptedRevision || row.ActiveRevision < b.ActiveRevision || row.CredentialRevision < b.CredentialRevision {
		return &imageReconcileError{ErrImageStale, "revision_regressed"}
	}
	var receiptID, receiptCreated int64
	var receiptState, receiptResult, receiptReason string
	var firstActive sql.NullInt64
	var breakerTrial bool
	if err = tx.QueryRowContext(ctx, `SELECT id,created_at,breaker_trial,state,result_json,coalesce(reason,''),unreported_active_observed_at FROM image_tasks WHERE binding_id=? AND managed_revision=? AND operation_id=?
 AND desired_state=? AND permanent=? AND sent=1 AND phase IN ('apply','verify')`, b.ID, row.AcceptedRevision, row.OperationID,
		row.DesiredState, row.Permanent).Scan(&receiptID, &receiptCreated, &breakerTrial, &receiptState, &receiptResult, &receiptReason, &firstActive); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if receiptID == 0 {
		return &imageReconcileError{ErrImageConflict, "receipt_missing"}
	}
	pendingReceipt := receiptState == "queued" || receiptState == "running" || receiptState == "retry_wait"
	// A pending write and a saved final result cannot both be authoritative.
	// Do not let a no-op history update leave a contradictory task marked done.
	if pendingReceipt && receiptResult != "{}" {
		return &imageReconcileError{ErrImageConflict, "saved_receipt_mismatch"}
	}
	webUser := b.WebUserID
	if row.WebUserID != nil {
		observedUser := strings.TrimSpace(*row.WebUserID)
		if observedUser == "" || webUser != "" && strings.TrimSpace(webUser) != observedUser {
			return &imageReconcileError{ErrImageConflict, "web_user_mismatch"}
		}
	}
	installed := !row.TerminalBlocked && row.DesiredState == "active" && row.ActiveRevision == row.AcceptedRevision &&
		(row.State == "ready" || row.State == "quota_wait" || row.State == "reauth_required")
	// Resume and reauthorization both validate fresh credentials for the existing
	// identity. A missing numeric quota does not invalidate that installed binding.
	recoveredUnreported := installed && row.State == "ready" && row.QuotaMode == "unreported" &&
		row.QuotaRemaining == nil && !row.QuotaUncertain && row.QuotaCheckedAt != nil && row.CheckedAt != nil &&
		row.QuotaCheckedAt.Equal(*row.CheckedAt) && !row.quotaExpired(time.Now().UTC()) &&
		b.DesiredState == "active" && (b.IntentReason == "reauthorize" || b.IntentReason == "resume") && receiptReason == b.IntentReason &&
		b.ManagedRevision == row.ActiveRevision && b.WebUserID != "" && b.Remote.WorkspaceID != nil &&
		imageInstalledProfile(b, row) && sameImageIdentity(b.Remote.WorkspaceID, row.WorkspaceID)
	ob := row.Observation
	activeObservation := ob != nil && ob.ID != "" && ob.ManagedRevision > 0 && ob.ManagedRevision == row.ActiveRevision && ob.CredentialRevision > 0 && ob.CredentialRevision == row.CredentialRevision
	// An identity endpoint 401 can identify the exact installed revision without
	// returning a user ID. A new login must still prove identity before installation.
	unidentified401 := (b.DesiredState == "active" || b.DesiredState == "removed" && b.ManagedRevision > row.ActiveRevision) &&
		b.effectiveActiveRemote(cfg.Source, row.AccountID) &&
		b.ManagedRevision >= row.ActiveRevision && b.AcceptedRevision == row.AcceptedRevision &&
		b.ActiveRevision == row.ActiveRevision && b.CredentialRevision == row.CredentialRevision &&
		b.Remote.OperationID == row.OperationID && b.WebUserID != "" && imageInstalledProfile(b, row) &&
		sameImageIdentity(b.Remote.WebUserID, row.WebUserID) && sameImageIdentity(b.Remote.WorkspaceID, row.WorkspaceID) &&
		receiptState == "done" && row.State == "reauth_required" && activeObservation &&
		ob.Kind == "auth_invalid" && ob.Stage == "identity" && ob.Code == "upstream_401" &&
		ob.SourceEndpoint != nil && *ob.SourceEndpoint == "web_me" &&
		ob.HTTPStatus != nil && *ob.HTTPStatus == 401 && ob.ObservedWebUserID == nil
	if installed {
		if !imageInstalledIdentity(b, row) && !recoveredUnreported {
			quotaWait := row.State == "quota_wait"
			authInvalid := row.State == "reauth_required" && row.WebUserID != nil && activeObservation && imageAuthInvalid(ob, *row.WebUserID)
			storedReady := receiptState == "done" && row.State == "ready" && row.QuotaRemaining == nil
			currentEnrollment := b.EnrollmentSource == ImageSourceDirect && receiptReason == "enroll" && b.IntentReason == "enroll" &&
				b.DesiredState == "active" && !b.Permanent && !row.Permanent && !b.TerminalBlocked &&
				b.ManagedRevision == row.ActiveRevision && b.AcceptedRevision == row.AcceptedRevision &&
				(b.ActiveRevision == 0 || b.ActiveRevision == row.ActiveRevision) && imageInstalledProfile(b, row)
			unreported := row.State == "ready" && row.QuotaMode == "unreported" && row.QuotaRemaining == nil
			if currentEnrollment && pendingReceipt && b.State == "validating" && unreported {
				now := time.Now().UTC()
				observedAt := now.Truncate(time.Millisecond)
				if firstActive.Valid {
					if firstActive.Int64 <= 0 {
						return ErrImageInvalid
					}
					observedAt = time.UnixMilli(firstActive.Int64).UTC()
				}
				if err = recordImageLoginAcceptanceTx(ctx, tx, receiptID, observedAt); err != nil {
					return err
				}
				if err = saveUnreportedImageActivationTx(ctx, tx, b, row, now.UnixMilli()); err != nil {
					return err
				}
				return finishUnreportedImageEnrollmentTx(ctx, tx, receiptID, imageResult(row, "applied", imageTaskReason("quota_unreported"), observedAt), now.UnixMilli())
			}
			appliedEnrollment := (currentEnrollment || b.DesiredState == "paused" && b.IntentReason == "operator_pause" &&
				b.EnrollmentSource == ImageSourceDirect && receiptReason == "enroll") &&
				receiptState == "done" && firstActive.Valid && (unreported || quotaWait)
			if appliedEnrollment {
				var result imageOperationResult
				if err := json.Unmarshal([]byte(receiptResult), &result); err != nil {
					return err
				}
				if result.Outcome == "applied" {
					if result.AcceptedRevision != row.AcceptedRevision || result.ActiveRevision != row.ActiveRevision ||
						result.CredentialRevision <= 0 || result.CredentialRevision > row.CredentialRevision ||
						result.ObservedAt == nil || result.ObservedAt.UnixMilli() != firstActive.Int64 || firstActive.Int64 <= 0 ||
						(currentEnrollment && !b.effectiveActiveRemote(cfg.Source, row.AccountID)) ||
						!imageInstalledProfile(b, row) || b.Remote.OperationID != row.OperationID {
						return &imageReconcileError{ErrImageConflict, "saved_receipt_mismatch"}
					}
					if !currentEnrollment {
						return saveImageVersionOnlyTx(ctx, tx, b, row)
					}
					if err = saveUnreportedImageActivationTx(ctx, tx, b, row, time.Now().UnixMilli()); err != nil {
						return err
					}
					// Carry the local no-dispatch decision to the actual dispatcher.
					if unreported && cfg.PausedReason == "" && !cfg.InventoryEpochPending {
						_, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "paused", Reason: "operator_pause", Version: b.SourceVersion, Automatic: true})
						if err == nil {
							_, err = tx.ExecContext(ctx, "UPDATE image_bindings SET state='quota_wait',reason='quota_unreported' WHERE id=?", b.ID)
						}
					}
					return err
				}
			}
			if b.EnrollmentSource == ImageSourceDirect && unreported &&
				!b.TerminalBlocked && !b.Permanent && b.DesiredState == "active" &&
				b.ManagedRevision == row.ActiveRevision && imageInstalledProfile(b, row) && pendingReceipt {
				// Preserve the observation on the exact operation even for older
				// tasks without login progress. Do not manufacture a final result.
				now := time.Now().UTC()
				if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET unreported_active_observed_at=?
 WHERE id=? AND unreported_active_observed_at IS NULL`, now.UnixMilli(), receiptID); err != nil {
					return err
				}
				if err = recordImageLoginAcceptanceTx(ctx, tx, receiptID, now); err != nil {
					return err
				}
				if err = saveImageVersionOnlyTx(ctx, tx, b, row); err != nil {
					return err
				}
				return &imageReconcileError{ErrImageConflict, "quota_unreported"}
			}
			if !unidentified401 && (b.EnrollmentSource != ImageSourceDirect || !quotaWait && !authInvalid && !storedReady) || row.QuotaRemaining != nil && !row.quotaUnverified() ||
				b.TerminalBlocked || !imageInstalledProfile(b, row) {
				return &imageReconcileError{ErrImageConflict, "installed_state_invalid"}
			}
			switch receiptState {
			case "queued", "running", "retry_wait":
				// Missing quota keeps this candidate pending without consuming its payload.
				if quotaWait && b.DesiredState == "active" && !b.Permanent && row.ActiveRevision == b.ManagedRevision {
					if err = recordImageLoginAcceptanceTx(ctx, tx, receiptID, time.Now().UTC()); err != nil {
						return err
					}
					return saveImageVersionOnlyTx(ctx, tx, b, row)
				}
				return &imageReconcileError{ErrImageConflict, "pending_receipt_mismatch"}
			case "done":
				if !b.effectiveActiveRemote(cfg.Source, row.AccountID) || b.Remote.OperationID != row.OperationID ||
					b.WebUserID == "" || b.Remote.WebUserID == nil || strings.TrimSpace(*b.Remote.WebUserID) != strings.TrimSpace(b.WebUserID) ||
					b.Remote.WorkspaceID == nil || b.Remote.PlanType == nil || !imageInstalledProfile(b, b.Remote) {
					return &imageReconcileError{ErrImageConflict, "cached_profile_mismatch"}
				}
				var result imageOperationResult
				if err := json.Unmarshal([]byte(receiptResult), &result); err != nil {
					return err
				}
				if result.Outcome != "installed" || result.AcceptedRevision != b.AcceptedRevision ||
					result.ActiveRevision != b.ActiveRevision || result.CredentialRevision <= 0 || result.CredentialRevision > b.CredentialRevision {
					return &imageReconcileError{ErrImageConflict, "saved_receipt_mismatch"}
				}
				if unidentified401 {
					row.QuotaRemaining, row.QuotaTotal, row.CycleSuccessRanges = nil, nil, nil
				}
				if b.Permanent {
					// Let permanent removal deliver after its point read without writing the old active receipt.
					if b.DesiredState == "removed" && row.AcceptedRevision < b.ManagedRevision {
						return saveImageVersionOnlyTx(ctx, tx, b, row)
					}
					return &imageReconcileError{ErrImageConflict, "permanent_binding"}
				}
			default:
				return &imageReconcileError{ErrImageConflict, "unexpected_receipt_state"}
			}
		}
		webUser = strings.TrimSpace(*row.WebUserID)
	}
	if err = recordImageLoginAcceptanceTx(ctx, tx, receiptID, time.Now().UTC()); err != nil {
		return err
	}
	operationResult := imageReceiptResult(b, row, receiptCreated, time.Now().UTC())
	if recoveredUnreported {
		operationResult = imageResult(row, "installed", nil, imageObservationTime(*row.CheckedAt, receiptCreated, time.Now().UTC()))
	}
	if row.AcceptedRevision < b.ManagedRevision && operationResult.Outcome != "" {
		if err = archiveSupersededImageResult(ctx, tx, receiptID, row.OperationID, operationResult); err != nil {
			return err
		}
	}
	now := time.Now().UnixMilli()
	if row.RowRevision == nil {
		row.mergeUsage(b.Remote)
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET remote_json=?,accepted_revision=?,active_revision=?,credential_revision=?,
 terminal_blocked=terminal_blocked OR ?,web_user_id=? WHERE id=?`, string(raw), row.AcceptedRevision, row.ActiveRevision, row.CredentialRevision, row.TerminalBlocked, webUser, b.ID); err != nil {
		return err
	}
	b.AcceptedRevision, b.ActiveRevision, b.CredentialRevision = row.AcceptedRevision, row.ActiveRevision, row.CredentialRevision
	if activeObservation && row.TerminalBlocked && row.State == "removed" && ob.Kind == "official_terminal" && b.WebUserID != "" && ob.ObservedWebUserID != nil &&
		strings.TrimSpace(*ob.ObservedWebUserID) == strings.TrimSpace(b.WebUserID) && ob.SourceEndpoint != nil && (*ob.SourceEndpoint == "web_me" || *ob.SourceEndpoint == "web_accounts") &&
		(ob.Code == "account_deleted" || ob.Code == "account_deactivated") && ob.ID != b.ObservationID {
		a, err := imageSourceFor(ctx, tx, row.AccountID)
		if err != nil {
			return err
		}
		compatibleProof := b.EnrollmentSource != ImageSourceDirect ||
			(!b.Remote.TerminalBlocked && (b.Remote.State == "ready" || b.Remote.State == "quota_wait" || b.Remote.State == "reauth_required" ||
				b.Remote.State == "pending_validation" || b.Remote.State == "draining") &&
				b.Remote.WebUserID != nil && b.Remote.WorkspaceID != nil && row.WorkspaceID != nil &&
				strings.TrimSpace(*b.Remote.WorkspaceID) != "" && *b.Remote.WorkspaceID == *row.WorkspaceID &&
				b.Remote.ActiveRevision == row.ActiveRevision && b.Remote.CredentialRevision == row.CredentialRevision &&
				b.Remote.PlanType != nil && strings.EqualFold(*b.Remote.PlanType, "free") && *b.Remote.WebUserID == b.WebUserID)
		if a.Email != "" && compatibleProof && a.Version == b.SourceVersion && !(Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable() {
			status := accountstate.OfficialStatus(ob.Code)
			if err = recordLifecycleEventTx(ctx, tx, LifecycleEvent{AccountID: row.AccountID, Email: a.Email, Source: "official", Status: status,
				Reason: "生图服务确认个人账号终态", Code: ob.Code, DedupeKey: "image:" + ob.ID, ObservedAt: ob.CheckedAt}); err != nil {
				return err
			}
			if err = finalizeOfficialUnavailableTx(ctx, tx, row.AccountID, "生图服务确认个人账号终态", 0); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET observation_id=? WHERE id=?`, ob.ID, b.ID); err != nil {
				return err
			}
			return nil
		}
	}
	state, reason := "", ""
	confirmedInvalid := activeObservation && imageAuthInvalid(ob, webUser)
	if row.AcceptedRevision == b.ManagedRevision {
		desired, permanent := row.DesiredState, row.Permanent
		if err = recordImageReceiptResult(ctx, tx, receiptID, operationResult); err != nil {
			return err
		}
		switch {
		case row.State == "review_required" && desired == "active" && !row.TerminalBlocked:
			state, reason = "review_required", "plan_unconfirmed"
			if ob != nil {
				reason = ob.Code
			}
			if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='review_required',last_reason=?,payload_cipher=NULL,next_retry_at=NULL,updated_at=?
 WHERE id=? AND state IN `+imageWorkStates, imageTaskReason(reason), now, receiptID); err != nil {
				return err
			}
		case row.ActiveRevision == b.ManagedRevision && (desired == "active" && !row.TerminalBlocked &&
			(row.State == "ready" || row.State == "quota_wait" || row.State == "reauth_required" && (confirmedInvalid || unidentified401)) ||
			desired == "paused" && row.State == "paused" || desired == "removed" && row.State == "removed" && (!permanent || row.TerminalBlocked)):
			state, reason = row.State, b.IntentReason
			result, err := tx.ExecContext(ctx, `UPDATE image_tasks SET state='done',last_reason=NULL,payload_cipher=NULL,next_retry_at=NULL,updated_at=?
 WHERE id=? AND state IN `+imageWorkStates, now, receiptID)
			if err != nil {
				return err
			}
			if operationResult.Outcome == "removed" && !permanent && b.EnrollmentSource == ImageSourceDirect && receiptReason == "operator_remove" {
				if err = archiveReplacedImageRemovalsTx(ctx, tx, b.ID, row, time.UnixMilli(now).UTC()); err != nil {
					return err
				}
			}
			if state == "ready" || state == "quota_wait" {
				if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET review_streak=0 WHERE id=?`, b.ID); err != nil {
					return err
				}
				completed, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if completed == 1 && len(cfg.BreakerAccounts) > 0 && (cfg.BreakerOpened == nil || breakerTrial && cfg.PausedReason == "" && receiptCreated > cfg.BreakerOpened.UnixMilli()) {
					cfg.BreakerReason, cfg.BreakerAccounts, cfg.BreakerWindow, cfg.BreakerOpened = "", nil, nil, nil
					if err = s.saveImageSettings(ctx, tx, *cfg); err != nil {
						return err
					}
				}
			}
		case desired == "active" && !row.TerminalBlocked && (row.State == "draining" || row.State == "pending_validation"):
			state, reason = "validating", b.IntentReason
		}
	}
	if row.TerminalBlocked && !b.Permanent && b.DesiredState == "active" {
		state, reason = "review_required", "official_terminal_unconfirmed"
		if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='review_required',last_reason='official_terminal_unconfirmed',payload_cipher=NULL,next_retry_at=NULL,updated_at=?
 WHERE binding_id=? AND desired_state='active' AND state IN `+imageWorkStates, now, b.ID); err != nil {
			return err
		}
	}
	if state != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE image_bindings SET control_revision=control_revision+(CASE WHEN state<>? THEN 1 ELSE 0 END),
 state=?,reason=?,updated_at=CASE WHEN state<>? OR reason<>? THEN ? ELSE updated_at END WHERE id=?`,
			state, state, reason, state, reason, now, b.ID); err != nil {
			return err
		}
	}
	// Retain the installed revision for the independent integrity check. Once
	// recovered, the next scan can enqueue reauthorization through this same path.
	if (!cfg.InventoryEpochPending || row.InventoryEpoch == cfg.InventoryEpochCandidate) && !integrityPause(cfg.PausedReason) && (confirmedInvalid || unidentified401) && !row.TerminalBlocked && !b.Permanent && b.DesiredState == "active" && row.State == "reauth_required" &&
		b.ManagedRevision == row.ActiveRevision && row.AcceptedRevision == row.ActiveRevision {
		a, err := imageSourceFor(ctx, tx, row.AccountID)
		if err != nil {
			return err
		}
		if a.imageEligible(b) {
			var already bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_tasks WHERE binding_id=? AND invalid_active_revision=? AND invalid_credential_revision=?)`, b.ID, row.ActiveRevision, row.CredentialRevision).Scan(&already)
			if err != nil {
				return err
			}
			if !already {
				_, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "active", Reason: "reauthorize", Version: a.Version, Automatic: true,
					ObservationID: ob.ID, InvalidActive: row.ActiveRevision, InvalidCredential: row.CredentialRevision})
				if err != nil {
					return err
				}
			}
		}
	}
	// A plan conflict on an installed personal binding gets one fresh login.
	// The new management revision prevents the same receipt from queuing again.
	if cfg.Enabled && !cfg.InventoryEpochPending && imagePausedReason(*cfg) == "" &&
		b.EnrollmentSource == ImageSourceDirect && b.currentActiveRemote(cfg.Source, row.AccountID) &&
		receiptState == "done" && row.DesiredState == "active" && row.State == "review_required" &&
		!row.TerminalBlocked && !row.Permanent && !row.ProjectionStale && row.OperationID == b.Remote.OperationID &&
		row.ActiveRevision == b.ManagedRevision && row.AcceptedRevision == row.ActiveRevision &&
		row.CredentialRevision == b.CredentialRevision && b.WebUserID != "" && b.Remote.WorkspaceID != nil &&
		imageInstalledProfile(b, row) && activeObservation && !ob.CheckedAt.IsZero() &&
		ob.Kind == "plan_unconfirmed" && ob.Stage == "plan" && ob.Code == "plan_conflict" &&
		ob.SourceEndpoint != nil && *ob.SourceEndpoint == "web_accounts" &&
		(ob.ObservedWebUserID == nil || sameImageIdentity(ob.ObservedWebUserID, row.WebUserID)) {
		a, err := imageSourceFor(ctx, tx, row.AccountID)
		if err != nil {
			return err
		}
		if a.Version == b.SourceVersion && a.imageEligible(b) {
			_, _, err = enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "active", Reason: "reauthorize", Version: a.Version,
				Automatic: true, ObservationID: ob.ID})
			return err
		}
	}
	if !row.TerminalBlocked && !b.Permanent && b.DesiredState == "active" && ob != nil && ob.ID != "" && ob.ID != b.ObservationID &&
		row.State == "review_required" && row.AcceptedRevision == b.ManagedRevision && ob.ManagedRevision == b.ManagedRevision &&
		ob.CredentialRevision == row.CredentialRevision {
		switch ob.Kind {
		case "workspace_issue", "plan_unconfirmed", "plan_paid", "identity_conflict":
			a, err := imageSourceFor(ctx, tx, row.AccountID)
			if err != nil {
				return err
			}
			if a.Email != "" {
				err = s.enqueueImageReviewTx(ctx, tx, b, a, ob.ID, ob.Code)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Store) enqueueImageReviewTx(ctx context.Context, tx *sql.Tx, b imageBinding, a imageSource, id, reason string) error {
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE image_bindings SET state='review_required',reason=?,review_streak=review_streak+1,
		observation_id=CASE WHEN ?<>'' THEN ? ELSE observation_id END,updated_at=?,control_revision=control_revision+1 WHERE id=?`, reason, id, id, now, b.ID); err != nil {
		return err
	}
	if b.ReviewStreak > 0 || b.EnrollmentSource == ImageSourceDirect {
		return nil
	}
	// Review shares the failed operation's management revision. Its diagnosis
	// remains available to the operator while the review is pending.
	if err := supersedeImageTasks(ctx, tx, b.ID, now, false); err != nil {
		return err
	}
	op, err := newImageOperationID()
	if err != nil {
		return err
	}
	result := "{}"
	if reason == "account_confirmation_required" && id == "" {
		err = tx.QueryRowContext(ctx, `SELECT json_object('login_task_id',id,'login_operation_id',operation_id)
 FROM image_tasks WHERE binding_id=? AND managed_revision=? AND phase='login' AND state='review_required'
 AND sent=0 AND source_auth_version=? AND enrollment_source='auth_free'`, b.ID, b.ManagedRevision, a.Version).Scan(&result)
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,source_auth_version,managed_revision,automatic,state,phase,source_observation_id,created_at,updated_at,enrollment_source,input_credential_revision,result_json)
 VALUES(?,?,'active',?,?,?,1,'queued','review',?,?,?,?,?,?)`, b.ID, op, "plan_unconfirmed", a.Version, b.ManagedRevision, id, now, now, b.EnrollmentSource, a.CredentialsRevision, result)
	return err
}

// CreateImagePlanConfirmation joins an existing local plan-confirmation queue;
// its reserved request key lets the consumer apply the image automation switch.
func (s *Store) CreateImagePlanConfirmation(ctx context.Context, task ImageTask) (bool, error) {
	if task.Phase != "review" || task.EnrollmentSource == ImageSourceDirect {
		return false, ErrImageInvalid
	}
	key := fmt.Sprintf("image-%d-%d", task.ID, task.SourceVersion)
	batch, _, err := s.createPlanConfirmation(ctx, key, []int64{task.AccountID}, 0, task)
	if err != nil {
		return false, err
	}
	if batch.State == "active" || batch.State == "stopping" {
		return true, nil
	}
	reason := "plan_review_completed"
	for _, item := range batch.Items {
		if item.AccountID == task.AccountID && item.OwnerBatchID != nil {
			owner, err := s.GetPlanConfirmation(ctx, *item.OwnerBatchID)
			if err != nil {
				return false, err
			}
			for _, result := range owner.Items {
				if result.AccountID != task.AccountID || result.SourceVersion != task.SourceVersion {
					continue
				}
				if planConfirmationActive(result.State) {
					return true, nil
				}
				item = result
				break
			}
		}
		if item.AccountID == task.AccountID && item.ReasonCode != nil && *item.ReasonCode != "" {
			reason = *item.ReasonCode
		}
	}
	err = s.SettleImageTask(ctx, task, "review_required", reason, nil)
	if errors.Is(err, ErrImageStale) {
		return false, nil
	}
	return false, err
}
