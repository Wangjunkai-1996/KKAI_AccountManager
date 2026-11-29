package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ResolveQuarantinedBinding is called under the account lease after a fresh
// management read of the original remote ID. The read cannot authorize a new
// import, a credential write, or a scheduling change.
func (s *Store) ResolveQuarantinedBinding(ctx context.Context, frozen Sub2Import, currentVersion int64, outcome, verifiedWorkspace string) (Sub2Import, error) {
	if frozen.State != Sub2CleanupQuarantined || !frozen.CreateAcknowledged || frozen.ID <= 0 ||
		frozen.AccountID <= 0 || frozen.Sub2AccountID <= 0 || frozen.OperationID == "" || frozen.DestinationKey == "" {
		return Sub2Import{}, ErrAccountRecoveryStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Sub2Import{}, err
	}
	defer tx.Rollback()
	var account Account
	var version int64
	err = tx.QueryRowContext(ctx, `SELECT a.email,a.status,a.sub2_policy,
		COALESCE((SELECT MAX(id) FROM login_attempts WHERE account_id=a.id AND status='success'),0)
		FROM sub2_imports i JOIN accounts a ON a.id=i.account_id
		WHERE i.id=? AND i.account_id=? AND i.destination_key=? AND i.sub2_account_id=?
		AND i.operation_id=? AND i.credential_version=? AND i.state='cleanup_quarantined' AND i.create_acknowledged=1
		AND NOT EXISTS(SELECT 1 FROM sub2_imports other WHERE other.destination_key=i.destination_key
			AND other.sub2_account_id=i.sub2_account_id AND other.id<>i.id)`,
		frozen.ID, frozen.AccountID, frozen.DestinationKey, frozen.Sub2AccountID, frozen.OperationID, frozen.CredentialVersion).
		Scan(&account.Email, &account.Status, &account.Sub2Policy, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return Sub2Import{}, ErrAccountRecoveryStale
	}
	if err != nil {
		return Sub2Import{}, err
	}
	if currentVersion != version {
		return Sub2Import{}, ErrAccountRecoveryVersionChanged
	}
	nextVersion := frozen.CredentialVersion
	state, message := "", ""
	switch outcome {
	case "missing":
		state, message = Sub2RemoteMissing, Sub2MissingMessage
		if err := recordLifecycleEventTx(ctx, tx, LifecycleEvent{
			AccountID: frozen.AccountID, Email: account.Email, Source: "sub2", Status: "deleted",
			Reason: message, Code: "not_found", HTTPStatus: 404,
			DedupeKey: fmt.Sprintf("sub2:%s:%d:not_found", frozen.DestinationKey, frozen.Sub2AccountID),
		}); err != nil {
			return Sub2Import{}, err
		}
		if err := retireSub2WorkTx(ctx, tx, frozen); err != nil {
			return Sub2Import{}, err
		}
	case "free", "paid", "official":
		if strings.TrimSpace(verifiedWorkspace) == "" || frozen.CredentialVersion <= 0 {
			return Sub2Import{}, ErrAccountRecoveryStale
		}
		var originalPlan, currentPlan, currentWorkspace string
		var loginFrozen bool
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(old.plan_type,''),COALESCE(cur.plan_type,''),COALESCE(cur.chatgpt_account_id,''),
			EXISTS(SELECT 1 FROM account_lifecycle_events proof WHERE proof.account_id=old.account_id
				AND proof.source='quarantine_plan' AND proof.source_credential_version=cur.id
				AND proof.binding_id=? AND proof.destination_key=? AND proof.remote_id=? AND proof.operation_id=?
				AND proof.binding_version=old.id AND proof.code=lower(trim(cur.plan_type))
				AND proof.observed_at=cur.finished_at AND cur.observation_source='oauth_login')
			FROM login_attempts old JOIN login_attempts cur ON cur.account_id=old.account_id
			WHERE old.id=? AND cur.id=? AND old.account_id=? AND old.chatgpt_account_id=?
			AND old.status='success' AND cur.status='success'
			AND old.observation_source IN ('oauth_login','token_refresh') AND cur.observation_source IN ('oauth_login','token_refresh')`,
			frozen.ID, frozen.DestinationKey, frozen.Sub2AccountID, frozen.OperationID,
			frozen.CredentialVersion, version, frozen.AccountID, verifiedWorkspace).Scan(&originalPlan, &currentPlan, &currentWorkspace, &loginFrozen)
		if errors.Is(err, sql.ErrNoRows) {
			return Sub2Import{}, ErrAccountRecoveryStale
		}
		if err != nil {
			return Sub2Import{}, err
		}
		switch outcome {
		case "free":
			if !loginFrozen || account.IsTerminalUnavailable() || !account.IsFreeLocal() || !isFreePlan(currentPlan) || !isR1PaidPlan(originalPlan) || version <= frozen.CredentialVersion {
				return Sub2Import{}, ErrSub2PlanIneligible
			}
			// The existing R1 cleanup worker uses this exact preceding observation.
			var priorPlan, priorWorkspace, priorSource string
			err := tx.QueryRowContext(ctx, `SELECT COALESCE(plan_type,''),COALESCE(chatgpt_account_id,''),COALESCE(observation_source,'') FROM login_attempts
				WHERE account_id=? AND status='success' AND id<? AND trim(COALESCE(plan_type,''))<>''
				ORDER BY id DESC LIMIT 1`, frozen.AccountID, version).Scan(&priorPlan, &priorWorkspace, &priorSource)
			if err != nil {
				return Sub2Import{}, err
			}
			if !isR1PaidPlan(priorPlan) || priorWorkspace != verifiedWorkspace || (priorSource != "oauth_login" && priorSource != "token_refresh") {
				return Sub2Import{}, ErrAccountRecoveryStale
			}
			state, nextVersion = "cleanup_pending", version
		case "paid":
			if !loginFrozen || !account.AllowsSub2() || account.Status != "active" || !isSub2PaidPlan(currentPlan) ||
				currentWorkspace != verifiedWorkspace || version <= frozen.CredentialVersion {
				return Sub2Import{}, ErrSub2PlanIneligible
			}
			state = "imported"
		case "official":
			var authorized bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sub2_imports i
				JOIN account_lifecycle_events e ON e.account_id=i.account_id WHERE i.id=?
				AND e.source_credential_version=? AND e.binding_version=i.credential_version AND `+quarantinePersonalGrant+`)`,
				frozen.ID, version).Scan(&authorized)
			if err != nil {
				return Sub2Import{}, err
			}
			if !account.IsOfficialUnavailable() || !authorized {
				return Sub2Import{}, ErrAccountRecoveryStale
			}
			state, nextVersion = "cleanup_pending", version
		}
	default:
		return Sub2Import{}, ErrAccountRecoveryStale
	}
	now := time.Now().Unix()
	res, err := tx.ExecContext(ctx, `UPDATE sub2_imports SET state=?,credential_version=?,last_error=?,payload_cipher=X'',updated_at=?
		WHERE id=? AND account_id=? AND destination_key=? AND sub2_account_id=? AND operation_id=?
		AND credential_version=? AND state='cleanup_quarantined'`, state, nextVersion, message, now,
		frozen.ID, frozen.AccountID, frozen.DestinationKey, frozen.Sub2AccountID, frozen.OperationID, frozen.CredentialVersion)
	if err != nil {
		return Sub2Import{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return Sub2Import{}, err
		}
		return Sub2Import{}, ErrAccountRecoveryStale
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,
		source_credential_version,binding_id,destination_key,remote_id,operation_id,binding_version)
		VALUES(?,?,'sub2_quarantine',?,?,?,?,?,?,?,?,?,?)`, frozen.AccountID, account.Email, state, outcome,
		fmt.Sprintf("quarantine-resolved:%d:%d:%s:%s", frozen.ID, version, frozen.OperationID, outcome), now, version,
		frozen.ID, frozen.DestinationKey, frozen.Sub2AccountID, frozen.OperationID, frozen.CredentialVersion)
	if err != nil {
		return Sub2Import{}, err
	}
	updated, err := scanSub2Import(tx.QueryRowContext(ctx, sub2ImportSelect+" WHERE i.id=?", frozen.ID))
	if err != nil {
		return Sub2Import{}, err
	}
	return updated, tx.Commit()
}

// Evaluated against grant e and binding i. The immutable parent is the
// observation captured by the request that saw this binding in quarantine.
const quarantinePersonalGrant = `e.source='cleanup_authorization' AND e.parent_event_id IS NOT NULL
	AND e.binding_id=i.id AND e.destination_key=i.destination_key AND e.remote_id=i.sub2_account_id
	AND e.operation_id=i.operation_id AND e.dedupe_key='quarantine-personal:'||i.id||':'||e.parent_event_id
	AND NOT EXISTS(SELECT 1 FROM account_lifecycle_events fix WHERE fix.source='workspace_correction'
		AND fix.parent_event_id IN (e.id,e.parent_event_id))
	AND EXISTS(SELECT 1 FROM account_lifecycle_events origin WHERE origin.id=e.parent_event_id
		AND origin.account_id=e.account_id AND origin.source='official' AND origin.status=e.status
		AND origin.observed_at=e.observed_at AND COALESCE(origin.code,'')=COALESCE(e.code,'')
		AND (EXISTS(SELECT 1 FROM login_attempts failed
			WHERE origin.dedupe_key='login_attempt:'||failed.id AND failed.account_id=origin.account_id
			AND failed.status='failed' AND failed.finished_at=origin.observed_at AND failed.id>e.source_credential_version
			AND COALESCE(failed.error_code,'')=COALESCE(origin.code,'')
			AND (lower(trim(origin.code)) IN ('deleted','account_deleted','user_deleted','deactivated',
				'account_deactivated','user_deactivated','account_disabled','user_disabled','deleted_or_deactivated')
				OR (origin.status='deleted_or_deactivated' AND lower(trim(COALESCE(origin.code,''))) NOT IN
					('payment_required','deactivated_workspace','subscription_expired')
					AND lower(trim(COALESCE(failed.error_message,''))) LIKE '%you do not have an account because it has been deleted or deactivated.%')))
		OR EXISTS(SELECT 1 FROM account_checks c WHERE origin.dedupe_key='account_check:'||c.id
			AND c.account_id=origin.account_id AND c.credential_attempt_id=e.source_credential_version
			AND c.state='finished' AND c.request_attempted=1 AND c.finished_at/1000=origin.observed_at
			AND origin.code IN (c.error_code,c.stream_error_code) AND lower(trim(origin.code)) IN
			('deleted','account_deleted','user_deleted','deactivated','account_deactivated','user_deactivated',
				'account_disabled','user_disabled','deleted_or_deactivated'))))`

func recordQuarantinePersonalGrantTx(ctx context.Context, tx *sql.Tx, request string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,
		observed_at,parent_event_id,source_credential_version,binding_id,destination_key,remote_id,operation_id,binding_version)
		SELECT origin.account_id,origin.email,'cleanup_authorization',origin.status,origin.code,
		'quarantine-personal:'||i.id||':'||origin.id,origin.observed_at,origin.id,b.source_version,
		i.id,i.destination_key,i.sub2_account_id,i.operation_id,i.credential_version
		FROM lifecycle_request_bindings b JOIN sub2_imports i ON i.id=b.binding_id AND i.account_id=b.account_id
		AND i.destination_key=b.destination AND i.sub2_account_id=b.sub2_id AND i.operation_id=b.operation
		AND i.credential_version=b.binding_version AND i.state='cleanup_quarantined' AND i.create_acknowledged=1
		JOIN account_lifecycle_events origin ON origin.account_id=b.account_id AND origin.dedupe_key=?
		WHERE b.request_key='quarantine:'||? AND origin.source='official'
		AND origin.status IN ('deleted','deactivated','deleted_or_deactivated')
		AND b.source_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=b.account_id AND status='success')
		ON CONFLICT(dedupe_key) DO NOTHING`, request, request)
	return err
}

// Preserve only safe metadata from a successful OAuth request whose original
// binding was already quarantined when that specific request began.
func recordQuarantinedPlanTx(ctx context.Context, tx *sql.Tx, attemptID int64, plan string) error {
	if !isFreePlan(plan) && !isSub2PaidPlan(plan) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,
		source_credential_version,binding_id,destination_key,remote_id,operation_id,binding_version)
		SELECT a.id,a.email,'quarantine_plan','confirmed',lower(trim(la.plan_type)),
		'quarantine-plan:'||i.id||':'||la.id,la.finished_at,la.id,i.id,i.destination_key,i.sub2_account_id,i.operation_id,i.credential_version
		FROM login_attempts la JOIN accounts a ON a.id=la.account_id
		JOIN lifecycle_request_bindings b ON b.account_id=a.id AND b.request_key='quarantine:login_attempt:'||la.id
		JOIN sub2_imports i ON i.id=b.binding_id AND i.account_id=b.account_id AND i.destination_key=b.destination
		AND i.operation_id=b.operation AND i.sub2_account_id=b.sub2_id AND i.credential_version=b.binding_version
		WHERE la.id=? AND la.status='success' AND la.observation_source='oauth_login'
		AND i.state='cleanup_quarantined' AND i.create_acknowledged=1 AND b.binding_version>0 AND b.binding_version<=b.source_version
		AND b.source_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=a.id AND status='success' AND id<la.id)`, attemptID)
	return err
}
