package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

var ErrInvalidFreeAccountFilter = errors.New("invalid Free account filter")

type FreeAccountFilter struct {
	View, Status, Candidate, Q, Sort string
	Page, PageSize                   int
}

type FreeAccountRow struct {
	latestNonFreePaid   bool               // Used by the image supply overview for historical enrollment.
	ImageSupply         *ImageSupplyStatus `json:"image_supply"`
	ImageActions        []string           `json:"image_actions"`
	AccountID           int64              `json:"account_id"`
	Email               string             `json:"email"`
	CredentialVersion   int64              `json:"credential_version"`
	CurrentPlan         *string            `json:"current_plan"`
	PlanObservedAt      *time.Time         `json:"plan_observed_at"`
	LastFreeAt          *time.Time         `json:"last_free_at"`
	Source              string             `json:"source"`
	Eligibility         string             `json:"eligibility"`
	ExpiresAt           *time.Time         `json:"expires_at"`
	HasLoginCredentials bool               `json:"has_login_credentials"`
	HasOAuth            bool               `json:"has_oauth"`
	CanConfirm          bool               `json:"can_confirm"`
	ActiveItemID        *int64             `json:"active_item_id"`
	LastResultCode      *string            `json:"last_result_code"`
	CandidateReasons    []string           `json:"candidate_reasons"`
}

type FreeAccountCounts struct {
	Total               int `json:"total"`
	Available           int `json:"available"`
	NeedsReconfirmation int `json:"needs_reconfirmation"`
	PlanUnconfirmed     int `json:"plan_unconfirmed"`
	NeedsCredentials    int `json:"needs_credentials"`
}

type FreeAccountList struct {
	Success      bool              `json:"success"`
	Rows         []FreeAccountRow  `json:"rows"`
	Counts       FreeAccountCounts `json:"counts"`
	Page         int               `json:"page"`
	PageSize     int               `json:"page_size"`
	MatchedTotal int               `json:"matched_total"`
	AsOf         time.Time         `json:"as_of"`
}

func (f *FreeAccountFilter) normalize() error {
	if f.View == "" {
		f.View = "free"
	}
	if f.Status == "" {
		f.Status = "all"
		if f.View == "free" {
			f.Status = "available"
		}
	}
	if f.Candidate == "" {
		f.Candidate = "all"
	}
	if f.Sort == "" {
		f.Sort = "confirmed_desc"
	}
	if f.Page == 0 {
		f.Page = 1
	}
	if f.PageSize == 0 {
		f.PageSize = 25
	}
	f.Q = strings.TrimSpace(f.Q)
	if !slices.Contains([]string{"free", "candidates"}, f.View) ||
		!slices.Contains([]string{"all", "available", "needs_reconfirmation", "needs_credentials", "plan_unconfirmed"}, f.Status) ||
		!slices.Contains([]string{"all", "historical_paid", "workspace_issue"}, f.Candidate) ||
		!slices.Contains([]string{"confirmed_desc", "expires_asc", "email_asc"}, f.Sort) ||
		(f.View == "free" && f.Candidate != "all") || f.Page < 1 || f.PageSize < 1 || f.PageSize > 100 {
		return ErrInvalidFreeAccountFilter
	}
	return nil
}

// One statement gives all counts and the requested page the same database snapshot.
// observations contains the actual observation for a version, including blank plan
// observations. The account's legacy display label is only a candidate hint.
const freeObservationCTE = `
WITH candidates AS (
 SELECT id,email,status,plan_type,length(password_cipher)>0 AS has_login,
        COALESCE(length(access_token_cipher)>0 AND length(refresh_token_cipher)>0,0) AS has_oauth
 FROM accounts
 WHERE status NOT IN ('deleted','deactivated','deleted_or_deactivated','discarded')
 AND sub2_policy NOT IN ('official_unavailable','discarded')
 AND (?2=0 OR id=?2) AND (?1='' OR instr(lower(email),lower(?1))>0 OR CAST(id AS TEXT)=?1)
), observations AS (
 SELECT la.id,la.account_id,la.finished_at,la.access_token_expires_at,
        CASE WHEN la.observation_source IN ('oauth_login','token_refresh') THEN lower(trim(COALESCE(la.plan_type,''))) END AS observed,
        lower(trim(COALESCE(la.plan_type,''))) AS hint
 FROM login_attempts la JOIN candidates a ON a.id=la.account_id WHERE la.status='success'
), versions AS (
 SELECT account_id,MAX(id) AS current_id,
        MAX(CASE WHEN observed='free' THEN id END) AS last_free,
        MAX(CASE WHEN observed IN (%PAID%) THEN id END) AS last_paid,
        MAX(CASE WHEN observed NOT IN ('','free') THEN id END) AS last_non_free,
        MAX(CASE WHEN hint IN (%PAID%) THEN id END) AS paid_hint
 FROM observations GROUP BY account_id
), free_run AS (
 SELECT v.account_id,MIN(f.id) AS first_id FROM versions v
 JOIN observations f ON f.account_id=v.account_id AND f.observed='free'
 WHERE f.id>COALESCE((SELECT MAX(b.id) FROM observations b WHERE b.account_id=v.account_id
   AND b.id<v.last_free AND (b.observed IS NULL OR b.observed NOT IN ('','free'))),0)
 GROUP BY v.account_id
), free_origin AS (
 SELECT run.account_id, MAX(o.id) AS prior_id
 FROM free_run run JOIN observations o ON o.account_id=run.account_id
 WHERE o.id<run.first_id
 GROUP BY run.account_id
)
`

const freeAccountObservations = freeObservationCTE + `
SELECT a.id,a.email,a.status,COALESCE(v.current_id,0),cur.observed,cur.finished_at,
       cur.access_token_expires_at,fr.finished_at,COALESCE(v.last_free,0)>COALESCE(v.last_paid,0),
       origin.prior_id IS NULL,prior.observed,COALESCE(nonfree.observed IN (%PAID%),0),
       (v.paid_hint IS NOT NULL OR lower(trim(COALESCE(a.plan_type,''))) IN (%PAID%)),
       a.has_login,a.has_oauth,
       EXISTS(SELECT 1 FROM account_lifecycle_events e WHERE e.account_id=a.id AND e.source='workspace_issue'
          AND (e.source_credential_version=COALESCE(v.current_id,0) OR e.source_credential_version IS NULL)),
       EXISTS(SELECT 1 FROM account_lifecycle_events e WHERE e.account_id=a.id
          AND e.source_credential_version=v.current_id AND (e.source='workspace_issue' OR (e.source='login_identity' AND e.code='identity_changed'))),
       EXISTS(SELECT 1 FROM account_checks ck WHERE ck.account_id=a.id AND ck.state='finished'
          AND ck.request_attempted=1 AND ck.credential_attempt_id=v.current_id AND
          (ck.http_status=401 OR ck.stream_error_status=401 OR ck.error_code IN (%BLOCKED%)
            OR ck.stream_error_code IN (%BLOCKED%) OR ck.outcome IN (%BLOCKED%))),
       EXISTS(SELECT 1 FROM login_attempts f WHERE f.account_id=a.id AND f.status='failed'
          AND f.id>v.current_id AND f.started_at>=cur.finished_at AND f.finished_at>=f.started_at
          AND f.stage='token_refresh' AND (f.http_status=401 OR f.error_code IN (%REVOKED%))),
       (SELECT id FROM plan_confirmation_items i WHERE i.account_id=a.id AND i.disposition='accepted'
           AND i.state IN ('queued','running','retry_wait') LIMIT 1),
       (SELECT COALESCE(outcome,reason_code) FROM plan_confirmation_items i WHERE i.account_id=a.id
           AND i.disposition='accepted' AND i.finished_at IS NOT NULL ORDER BY i.finished_at DESC,i.id DESC LIMIT 1)
FROM candidates a LEFT JOIN versions v ON v.account_id=a.id LEFT JOIN observations cur ON cur.id=v.current_id
 LEFT JOIN observations fr ON fr.id=v.last_free LEFT JOIN free_origin origin ON origin.account_id=a.id
 LEFT JOIN observations prior ON prior.id=origin.prior_id LEFT JOIN observations nonfree ON nonfree.id=v.last_non_free
`

const freeListPaidPlans = "'plus','team','business','self_serve_business','self_serve_business_prolite','business_pro','business_prolite','pro','enterprise'"
const freeListInvalidCredentials = "'token_revoked','credential_revoked','unauthorized','auth_failed','authentication_failed','credential_missing','credential_incomplete','access_token_expired','token_expired'"

func observedTime(v sql.NullInt64) *time.Time {
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	t := time.Unix(v.Int64, 0).UTC()
	return &t
}

func readFreeObservation(record scanner, asOf time.Time) (FreeAccountRow, bool, error) {
	var row FreeAccountRow
	var accountStatus string
	var observed, previousPaid sql.NullString
	var finished, expiry, lastFree sql.NullInt64
	var archive, firstIsFree, historicalPaid, workspace, blockedByEvent, blockedByCheck, rejectedRefresh bool
	if err := record.Scan(&row.AccountID, &row.Email, &accountStatus, &row.CredentialVersion, &observed, &finished, &expiry, &lastFree, &archive, &firstIsFree, &previousPaid, &row.latestNonFreePaid, &historicalPaid,
		&row.HasLoginCredentials, &row.HasOAuth, &workspace, &blockedByEvent, &blockedByCheck, &rejectedRefresh, &row.ActiveItemID, &row.LastResultCode); err != nil {
		return FreeAccountRow{}, false, err
	}
	row.CandidateReasons = []string{}
	if !archive {
		if historicalPaid {
			row.CandidateReasons = append(row.CandidateReasons, "historical_paid")
		}
		if workspace {
			row.CandidateReasons = append(row.CandidateReasons, "workspace_issue")
		}
	}
	if observed.Valid {
		row.PlanObservedAt = observedTime(finished)
		if isFreePlan(observed.String) || isSub2PaidPlan(observed.String) {
			row.CurrentPlan = &observed.String
		}
	}
	row.LastFreeAt, row.ExpiresAt = observedTime(lastFree), observedTime(expiry)
	row.Source = "unknown"
	if archive {
		switch {
		case isR1PaidPlan(previousPaid.String):
			row.Source = "paid_to_free"
		case !previousPaid.Valid && firstIsFree:
			row.Source = "first_free"
		}
	}
	row.CanConfirm = row.HasLoginCredentials && row.ActiveItemID == nil && accountStatus != "running"
	switch {
	case archive && isFreePlan(observed.String) && row.HasOAuth && row.ExpiresAt != nil && row.ExpiresAt.After(asOf) && !blockedByEvent && !blockedByCheck && !rejectedRefresh:
		row.Eligibility = "available"
	case !row.HasLoginCredentials:
		row.Eligibility = "needs_credentials"
	case archive && row.CurrentPlan == nil:
		row.Eligibility = "plan_unconfirmed"
	default:
		row.Eligibility = "needs_reconfirmation"
	}
	return row, archive, nil
}

// A rejected refresh tests the stored credential. A 401 during browser login
// or the exchange of a new authorization code does not test the stored token.
var freeAccountQuery = strings.NewReplacer(
	"%PAID%", freeListPaidPlans,
	"%BLOCKED%", freeListInvalidCredentials,
	"%REVOKED%", "'token_revoked','credential_revoked','refresh_token_revoked','refresh_token_invalidated','invalid_grant'",
).Replace(freeAccountObservations)

func planConfirmationEligibilityTx(ctx context.Context, tx *sql.Tx, id int64) (Account, string, error) {
	account, err := scanAccount(tx.QueryRowContext(ctx, accountSelect+" WHERE id=?", id))
	if errors.Is(err, ErrAccountNotFound) {
		return Account{}, "account_missing", nil
	}
	if err != nil {
		return Account{}, "", err
	}
	if account.IsTerminalUnavailable() {
		return account, "account_terminal", nil
	}
	row, archive, err := readFreeObservation(tx.QueryRowContext(ctx, freeAccountQuery, "", id), time.Now().UTC())
	if err != nil {
		return Account{}, "", err
	}
	if !archive && len(row.CandidateReasons) == 0 {
		return account, "outside_scope", nil
	}
	if !row.HasLoginCredentials {
		return account, "credentials_missing", nil
	}
	return account, "", nil
}

func (s *Store) ListFreeAccounts(ctx context.Context, filter FreeAccountFilter) (FreeAccountList, error) {
	if err := filter.normalize(); err != nil {
		return FreeAccountList{}, err
	}
	list := FreeAccountList{Success: true, Rows: []FreeAccountRow{}, Page: filter.Page, PageSize: filter.PageSize, AsOf: time.Now().UTC()}
	order := "fr.finished_at DESC NULLS LAST, a.id"
	switch filter.Sort {
	case "expires_asc":
		order = "cur.access_token_expires_at ASC NULLS LAST, a.id"
	case "email_asc":
		order = "a.email COLLATE NOCASE, a.id"
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return FreeAccountList{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, freeAccountQuery+" ORDER BY "+order, filter.Q, 0)
	if err != nil {
		return FreeAccountList{}, err
	}
	defer rows.Close()
	for rows.Next() {
		row, archive, err := readFreeObservation(rows, list.AsOf)
		if err != nil {
			return FreeAccountList{}, err
		}
		if (filter.View == "free") != archive || (!archive && len(row.CandidateReasons) == 0) || (filter.Candidate != "all" && !slices.Contains(row.CandidateReasons, filter.Candidate)) {
			continue
		}
		switch row.Eligibility {
		case "available":
			list.Counts.Available++
		case "needs_credentials":
			list.Counts.NeedsCredentials++
		case "plan_unconfirmed":
			list.Counts.PlanUnconfirmed++
		case "needs_reconfirmation":
			list.Counts.NeedsReconfirmation++
		}
		list.Counts.Total++
		if filter.Status != "all" && filter.Status != row.Eligibility {
			continue
		}
		if list.MatchedTotal/filter.PageSize == filter.Page-1 {
			list.Rows = append(list.Rows, row)
		}
		list.MatchedTotal++
	}
	if err := rows.Err(); err != nil {
		return list, err
	}
	if err := rows.Close(); err != nil {
		return list, err
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return list, err
	}
	for i := range list.Rows {
		imageRow, err := imageSupplyRow(ctx, tx, cfg, list.Rows[i].AccountID, false, list.AsOf)
		if err != nil {
			return list, err
		}
		list.Rows[i].ImageSupply, list.Rows[i].ImageActions = imageRow.ImageSupply, imageRow.ImageActions
	}
	return list, nil
}
